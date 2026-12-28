package main

// The sandbox: a private user, network, mount and process namespace. The code inside sees a loopback network where every
// host name leads to the stand-ins, a copy of its own folder that is thrown away, and no credentials from the machine.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/stetenterprises-bot/pays-once/sim"
)

type Job struct {
	Dir      string     `json:"dir"`
	Config   *Config    `json:"config"`
	Plan     Plan       `json:"plan"`
	Record   bool       `json:"record"` // list every effect, not only when a fault needs it
	CA       *authority `json:"ca"`
	Bundles  []string   `json:"bundles"`  // certificate bundles inside the project
	Postgres string     `json:"postgres"` // a prepared, empty database folder
	PGBin    string     `json:"pgbin"`
	MySQL    string     `json:"mysql"`
	MyBin    string     `json:"mybin"`
}

type Outcome struct {
	Error    string         `json:"error,omitempty"`
	Calls    []Call         `json:"calls"`
	Steps    []Step         `json:"steps"`
	Ledger   []*sim.Payment `json:"ledger"`
	Attempts []Attempt      `json:"attempts"`
	Fired    int            `json:"fired"` // how many of the plan's faults happened
	SaysPaid string         `json:"says_paid,omitempty"`
	Unknown  []string       `json:"unknown,omitempty"` // hosts without a stand-in
	Log      string         `json:"log,omitempty"`
	Hooks    int            `json:"hooks"`
	MS       int64          `json:"ms"`
}

type unit struct {
	name   string
	cmd    *exec.Cmd
	sock   net.Conn
	exited chan int
	alive  atomic.Bool
	stdin  io.WriteCloser
	stdout io.Reader
}

type box struct {
	job    *Job
	out    Outcome
	t0     time.Time
	mu     sync.Mutex // guards out, counts, units
	counts map[string]int
	world  *sim.World
	offset atomic.Int64
	clock  *os.File
	last   atomic.Int64 // unix nanos of the last sign of life
	flying atomic.Int64 // provider calls being answered
	units  map[string]*unit
	round  int
	dead   chan struct{} // closed when a fault killed something; replaced after recovery
	logs   *tail
	hurt   atomic.Bool // the code was given an error, so it may be waiting to retry
	held   chan struct{}
	mcp    *mcpClient
	late   []sim.Hook
	rivals map[string]chan struct{}
}

func (b *box) step(kind, name string, n int, f string, a ...any) {
	// A worker that looks at its queue all day long repeats the same writes; only new ones are a sign of progress.
	if kind != "effect" || b.count("since "+name) <= 2 {
		b.last.Store(time.Now().UnixNano())
	}
	if kind != "effect" {
		b.mu.Lock()
		for k := range b.counts {
			if strings.HasPrefix(k, "since ") {
				delete(b.counts, k)
			}
		}
		b.mu.Unlock()
	}
	b.mu.Lock()
	b.out.Steps = append(b.out.Steps, Step{MS: time.Since(b.t0).Milliseconds(), Kind: kind, Name: name, N: n, Text: fmt.Sprintf(f, a...)})
	b.mu.Unlock()
}

func (b *box) count(k string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counts[k]++
	return b.counts[k]
}

func (b *box) fault(on, name string, n int) string {
	for _, f := range b.job.Plan.Faults {
		if f.On == on && f.Name == name && f.N == n {
			b.mu.Lock()
			b.out.Fired++
			b.mu.Unlock()
			return f.Do
		}
	}
	return ""
}

// tail keeps the last part of what the code printed.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 1<<16 {
		t.b = append([]byte(nil), t.b[len(t.b)-1<<15:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.b) }

func sandboxMain() {
	log.SetOutput(io.Discard)
	var job Job
	if err := json.NewDecoder(os.Stdin).Decode(&job); err != nil {
		fatal("sandbox: %v", err)
	}
	sim.Use(job.Config.StandIns)
	b := &box{job: &job, t0: time.Now(), counts: map[string]int{}, units: map[string]*unit{}, dead: make(chan struct{}), logs: &tail{}, held: make(chan struct{}, 8)}
	b.world = sim.NewWorld(func() time.Time { return time.Now().Add(time.Duration(b.offset.Load()) * time.Second) })
	if err := b.run(); err != nil {
		b.out.Error = err.Error()
	}
	b.mu.Lock()
	b.world.Mu.Lock()
	b.out.Ledger, b.out.Log, b.out.MS = b.world.Ledger, b.logs.String(), time.Since(b.t0).Milliseconds()
	if b.out.Ledger == nil {
		b.out.Ledger = []*sim.Payment{}
	}
	_ = json.NewEncoder(os.Stdout).Encode(&b.out)
	os.Exit(0) // the process namespace ends with us, and everything in it
}

const (
	msRec, msPrivate, msBind, msRdonly, msRemount = 0x4000, 0x40000, 0x1000, 0x1, 0x20
)

func mount(src, dst, kind string, flags uintptr, data string) error {
	if err := syscall.Mount(src, dst, kind, flags, data); err != nil {
		return fmt.Errorf("mount %s on %s: %w", kind+src, dst, err)
	}
	return nil
}

func readOnlyRoot() error {
	attr := struct{ set, clr, prop, ns uint64 }{set: 1} // MOUNT_ATTR_RDONLY
	path, _ := syscall.BytePtrFromString("/")
	_, _, e := syscall.Syscall6(442, ^uintptr(99), uintptr(unsafe.Pointer(path)), 0x8000, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if e != 0 {
		return e
	}
	return nil
}

var systemBundles = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem", "/etc/ssl/ca-bundle.pem"}

// secrets are places under a home folder that hold credentials. The code under test never sees them.
var secrets = []string{".ssh", ".aws", ".azure", ".config/gcloud", ".config/gh", ".config/stripe", ".docker", ".kube", ".gnupg", ".claude", ".ccr", ".netrc", ".npmrc", ".pypirc", ".git-credentials", ".gitconfig", ".wrangler", ".config/.wrangler", ".bash_history", ".terraform.d"}

func (b *box) seal() error {
	if err := syscall.Mount("", "/", "", msRec|msPrivate, ""); err != nil {
		return fmt.Errorf("private mounts: %w", err)
	}
	home, _ := os.UserHomeDir()
	dir := b.job.Dir
	if err := readOnlyRoot(); err != nil {
		return fmt.Errorf("read-only root: %w", err)
	}
	const s = "/mnt"
	if err := mount("tmpfs", s, "tmpfs", 0, "mode=755"); err != nil {
		return err
	}
	over := func(name, lower string) (string, error) {
		up, work, merged := s+"/"+name+".up", s+"/"+name+".work", s+"/"+name
		for _, d := range []string{up, work, merged} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
		}
		return merged, mount("overlay", merged, "overlay", 0, "lowerdir="+strings.ReplaceAll(strings.ReplaceAll(lower, `\`, `\\`), ":", `\:`)+",upperdir="+up+",workdir="+work)
	}
	project, err := over("project", dir)
	if err != nil {
		return err
	}
	// Before the home folder: the databases are kept there, and in a container a layer on that layer would be one too many.
	if b.job.Postgres != "" {
		pg, err := over("pg", b.job.Postgres)
		if err == nil {
			err = os.Chmod(pg, 0o700) // the server refuses a folder that others can read
		}
		if err != nil {
			return err
		}
	}
	if b.job.MySQL != "" {
		if _, err := over("my", b.job.MySQL); err != nil {
			return err
		}
	}
	if home != "" && home != "/" && !strings.HasPrefix(home+"/", dir+"/") {
		h, err := over("home", home)
		if err != nil {
			return err
		}
		for _, x := range secrets {
			p := filepath.Join(h, x)
			if st, err := os.Lstat(p); err == nil {
				if st.IsDir() {
					err = mount("tmpfs", p, "tmpfs", 0, "mode=700")
				} else {
					err = os.Remove(p)
				}
				if err != nil {
					return fmt.Errorf("hide %s: %w", x, err)
				}
			}
		}
		if err := mount(h, home, "", msBind|msRec, ""); err != nil {
			return err
		}
	}
	for _, d := range []string{"/tmp", "/var/tmp", "/run", "/dev/shm"} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			if err := mount("tmpfs", d, "tmpfs", 0, "mode=1777"); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := mount(project, dir, "", msBind|msRec, ""); err != nil {
		return err
	}
	if err := mount("proc", "/proc", "proc", 0, ""); err != nil {
		return err
	}
	// Certificates.
	ca := []byte("\n" + b.job.CA.CertPEM)
	all := ca
	for _, p := range systemBundles {
		if x, err := os.ReadFile(p); err == nil {
			all = append(append([]byte{}, x...), ca...)
			break
		}
	}
	if err := os.WriteFile(s+"/ca.pem", all, 0o644); err != nil {
		return err
	}
	_ = os.WriteFile(s+"/ca-only.pem", ca, 0o644)
	if strings.HasPrefix(b.job.Config.Trigger.Command, inside) { // init asks an MCP server for its tools
		if x, err := os.ReadFile("/proc/self/exe"); err == nil {
			_ = os.WriteFile(inside, x, 0o755)
		}
	}
	for _, p := range systemBundles {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			_ = mount(s+"/ca.pem", real, "", msBind, "")
		}
	}
	for _, p := range b.job.Bundles {
		if f, err := os.OpenFile(filepath.Join(dir, p), os.O_APPEND|os.O_WRONLY, 0); err == nil {
			_, _ = f.Write(ca)
			f.Close()
		}
	}
	// Names.
	hosts := "127.0.0.1 localhost\n"
	for _, p := range sim.All {
		for _, h := range p.Hosts() {
			hosts += "127.0.0.1 " + h + "\n"
		}
	}
	for p, text := range map[string]string{"/etc/hosts": hosts, "/etc/resolv.conf": "nameserver 127.0.0.1\n"} {
		tmp := s + "/" + filepath.Base(p)
		if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			_ = mount(tmp, real, "", msBind, "")
		}
	}
	return os.Chdir(dir)
}

func loopbackUp() error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	req := struct {
		name  [16]byte
		flags uint16
		_     [22]byte
	}{flags: syscall.IFF_UP | syscall.IFF_RUNNING}
	copy(req.name[:], "lo")
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCSIFFLAGS, uintptr(unsafe.Pointer(&req))); e != 0 {
		return e
	}
	return nil
}

// names answers every question with 127.0.0.1, so that an unknown host reaches a stand-in that says so.
func (b *box) names() {
	pc, err := net.ListenPacket("udp", "127.0.0.1:53")
	if err != nil {
		return
	}
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		q := buf[:n]
		i := 12
		for i < n && q[i] != 0 {
			i += int(q[i]) + 1
		}
		if i+5 > n {
			continue
		}
		a := append([]byte{q[0], q[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, q[12:i+5]...)
		if binary.BigEndian.Uint16(q[i+1:]) == 1 {
			a[7] = 1
			a = append(a, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
		}
		_, _ = pc.WriteTo(a, from)
	}
}

func (b *box) env() []string {
	keep := map[string]bool{"PATH": true, "HOME": true, "LANG": true, "LC_ALL": true, "TERM": true, "GOROOT": true, "GOPATH": true, "GOFLAGS": true, "JAVA_HOME": true, "NVM_DIR": true, "PYENV_ROOT": true, "GEM_HOME": true, "GEM_PATH": true, "NODE_PATH": true, "TZ": true}
	e := map[string]string{"NODE_EXTRA_CA_CERTS": "/mnt/ca-only.pem", "SSL_CERT_FILE": "/mnt/ca.pem", "REQUESTS_CA_BUNDLE": "/mnt/ca.pem", "CURL_CA_BUNDLE": "/mnt/ca.pem", "AWS_CA_BUNDLE": "/mnt/ca.pem", "GIT_SSL_CAINFO": "/mnt/ca.pem",
		"PYTHONDONTWRITEBYTECODE": "1", "PYTHONUNBUFFERED": "1", "GOTOOLCHAIN": "local", "GOPROXY": "off", "PAYS_ONCE": "1", "PGHOST": "", "USER": "app"}
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); keep[k] {
			e[k] = v
		}
	}
	for _, s := range b.job.Config.Services {
		switch s {
		case "postgres":
			e["DATABASE_URL"], e["PGHOST"], e["PGUSER"], e["PGPASSWORD"], e["PGDATABASE"], e["PGPORT"] = "postgres://app:app@127.0.0.1:5432/app", "127.0.0.1", "app", "app", "app", "5432"
		case "mysql":
			e["MYSQL_URL"], e["MYSQL_HOST"], e["MYSQL_PORT"], e["MYSQL_USER"], e["MYSQL_PASSWORD"], e["MYSQL_DATABASE"] = "mysql://app:app@127.0.0.1:3306/app", "127.0.0.1", "3306", "app", "app", "app"
			if e["DATABASE_URL"] == "" {
				e["DATABASE_URL"] = e["MYSQL_URL"]
			}
		case "redis":
			e["REDIS_URL"], e["REDIS_HOST"], e["REDIS_PORT"] = "redis://127.0.0.1:6379", "127.0.0.1", "6379"
		}
	}
	for k, v := range b.job.Config.Env {
		e[k] = v
	}
	out := []string{}
	for k, v := range e {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	sort.Strings(out)
	return out
}

// launch starts one part of the code under the tracer.
func (b *box) launch(name, command string, extra io.Writer, pipes, faults bool) (*unit, error) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	mine, theirs := os.NewFile(uintptr(pair[0]), "mine"), os.NewFile(uintptr(pair[1]), "theirs")
	defer theirs.Close()
	conn, err := net.FileConn(mine)
	mine.Close()
	if err != nil {
		return nil, err
	}
	effects, clock := "0", "-"
	if faults && (b.job.Record || b.effectFaults()) {
		effects = "1"
	}
	if b.job.Plan.Jump != 0 {
		clock = b.clock.Name()
	}
	c := exec.Command("/proc/self/exe", "__trace", effects, clock, b.job.Dir, "1000", "sh", "-c", command)
	c.Dir, c.Env, c.ExtraFiles = b.job.Dir, b.env(), []*os.File{theirs}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	u := &unit{name: name, cmd: c, sock: conn, exited: make(chan int, 1)}
	c.Stderr = b.logs
	if pipes {
		if u.stdin, err = c.StdinPipe(); err != nil {
			return nil, err
		}
		if u.stdout, err = c.StdoutPipe(); err != nil {
			return nil, err
		}
	} else if extra != nil {
		c.Stdout = io.MultiWriter(b.logs, extra)
	} else {
		c.Stdout = b.logs
	}
	c.WaitDelay = 300 * time.Millisecond
	if err := c.Start(); err != nil {
		return nil, err
	}
	u.alive.Store(true)
	b.mu.Lock()
	b.units[name] = u
	b.mu.Unlock()
	go b.listen(u)
	return u, nil
}

func (b *box) effectFaults() bool {
	for _, f := range b.job.Plan.Faults {
		if f.On == "effect" {
			return true
		}
	}
	return false
}

func (b *box) listen(u *unit) {
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	code, exited := -1, false
	for {
		n, err := u.sock.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			line := string(buf[:i])
			buf = append(buf[:0], buf[i+1:]...)
			if strings.HasPrefix(line, "X ") {
				code, _ = strconv.Atoi(line[2:])
				exited = true
				u.exited <- code
				continue
			}
			name := line[2:]
			c := b.count("effect " + name)
			if b.fault("effect", name, c) == doKill {
				b.step("fault", name, c, "The code is killed just before: %s", name)
				b.markDead()
				_, _ = u.sock.Write([]byte("k"))
				continue
			}
			b.step("effect", name, c, "%s", name)
			_, _ = u.sock.Write([]byte("c"))
		}
		if err != nil {
			break
		}
	}
	_ = u.cmd.Wait()
	u.alive.Store(false)
	b.last.Store(time.Now().UnixNano())
	if !exited {
		u.exited <- -1
	}
	u.sock.Close()
}

func (b *box) markDead() {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.dead:
	default:
		close(b.dead)
	}
}

func (b *box) isDead() bool {
	select {
	case <-b.dead:
		return true
	default:
		return false
	}
}

// kill ends a part of the code at once. The tracer's end takes every traced process with it.
func (b *box) kill(u *unit) {
	if u == nil || !u.alive.Load() {
		return
	}
	_ = u.cmd.Process.Kill()
	for i := 0; i < 2000 && u.alive.Load(); i++ {
		time.Sleep(time.Millisecond)
	}
	// The tracer is gone; wait until the kernel has cleared its children.
	for i := 0; i < 2000 && b.leftover(u.cmd.Process.Pid); i++ {
		time.Sleep(time.Millisecond)
	}
}

func (b *box) leftover(pgid int) bool {
	d, _ := os.ReadDir("/proc")
	for _, e := range d {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == 1 {
			continue
		}
		s, _ := os.ReadFile("/proc/" + e.Name() + "/stat")
		if i := bytes.LastIndexByte(s, ')'); i > 0 {
			if f := strings.Fields(string(s[i+1:])); len(f) > 2 && f[2] == strconv.Itoa(pgid) && f[0] != "Z" && f[0] != "X" {
				return true
			}
		}
	}
	return false
}

// caller finds which part of the code owns the other end of a connection.
func (b *box) caller(addr net.Addr) *unit {
	b.mu.Lock()
	var live []*unit
	for _, u := range b.units {
		if u.alive.Load() {
			live = append(live, u)
		}
	}
	b.mu.Unlock()
	if len(live) == 1 {
		return live[0]
	}
	port := addr.(*net.TCPAddr).Port
	inode := ""
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		t, _ := os.ReadFile(f)
		for _, l := range strings.Split(string(t), "\n") {
			if x := strings.Fields(l); len(x) > 9 && strings.HasSuffix(x[1], fmt.Sprintf(":%04X", port)) {
				inode = "socket:[" + x[9] + "]"
			}
		}
	}
	if inode != "" && inode != "socket:[0]" {
		pids, _ := filepath.Glob("/proc/[0-9]*")
		for _, p := range pids {
			fds, _ := os.ReadDir(p + "/fd")
			for _, fd := range fds {
				if l, _ := os.Readlink(p + "/fd/" + fd.Name()); l == inode {
					s, _ := os.ReadFile(p + "/stat")
					if i := bytes.LastIndexByte(s, ')'); i > 0 {
						f := strings.Fields(string(s[i+1:]))
						for _, u := range live {
							if len(f) > 2 && f[2] == strconv.Itoa(u.cmd.Process.Pid) {
								return u
							}
						}
					}
				}
			}
		}
	}
	for _, u := range live {
		if u.name == "trigger" {
			return u
		}
	}
	if len(live) > 0 {
		return live[0]
	}
	return nil
}

func drop(rw http.ResponseWriter) {
	if h, ok := rw.(http.Hijacker); ok {
		if c, _, err := h.Hijack(); err == nil {
			if t, ok := c.(*tls.Conn); ok {
				c = t.NetConn()
			}
			if t, ok := c.(*net.TCPConn); ok {
				_ = t.SetLinger(0)
			}
			c.Close()
		}
	}
}

func (b *box) serve(rw http.ResponseWriter, hr *http.Request) {
	b.flying.Add(1)
	defer func() { b.flying.Add(-1); b.last.Store(time.Now().UnixNano()) }()
	raw, err := io.ReadAll(io.LimitReader(hr.Body, 8<<20))
	if err != nil {
		return // the code died while it was sending
	}
	host := hr.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	p := sim.ForHost(host)
	if n := b.job.Config.Hosts[host]; n != "" {
		p = sim.Named(n)
	}
	if p == nil {
		n := b.count("host " + host)
		if n == 1 {
			b.mu.Lock()
			b.out.Unknown = append(b.out.Unknown, host)
			b.mu.Unlock()
		}
		b.step("call", "", 0, "%s %s%s (no stand-in for this host: answered 200 {})", hr.Method, host, hr.URL.Path)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte("{}"))
		return
	}
	name := p.Name() + " " + p.Route(hr.Method, hr.URL.Path)
	n := b.count("call " + name)
	do := b.fault("call", name, n)
	who := b.caller(must(net.ResolveTCPAddr("tcp", hr.RemoteAddr)))
	b.mu.Lock()
	index := len(b.out.Calls)
	c := Call{Index: index + 1, Name: name, N: n, Fault: do, Round: b.round, Body: clip(string(raw), 600)}
	if who != nil {
		c.Unit = who.name
	}
	b.out.Calls = append(b.out.Calls, c)
	b.mu.Unlock()
	set := func(f func(*Call)) { b.mu.Lock(); f(&b.out.Calls[index]); b.mu.Unlock() }

	b.world.Mu.Lock()
	req := &sim.Request{Method: hr.Method, Host: host, Path: hr.URL.Path, Query: hr.URL.Query(), Header: hr.Header, Raw: raw, Body: sim.Decode(hr.Header.Get("Content-Type"), raw), Call: index + 1}
	key := sim.First(hr.Header.Get("Idempotency-Key"), hr.Header.Get("PayPal-Request-Id"), hr.Header.Get("X-Idempotency-Key"), sim.Str(req.Body["idem"]))
	set(func(c *Call) { c.Key = key })
	die := func(f string, a ...any) {
		b.step("fault", name, n, f, a...)
		b.markDead()
		if who != nil {
			b.kill(who)
		}
	}
	short := hr.Method + " " + hr.URL.Path
	switch do {
	case doKill:
		b.world.Mu.Unlock()
		die("The code is killed as it sends %s. The provider never sees it.", short)
		drop(rw)
		return
	case doLoseCall:
		b.world.Mu.Unlock()
		b.hurt.Store(true)
		b.step("fault", name, n, "%s is lost on the way. The provider never sees it.", short)
		drop(rw)
		return
	case do500, do429:
		b.world.Mu.Unlock()
		b.hurt.Store(true)
		status := map[string]int{do500: 500, do429: 429}[do]
		b.step("fault", name, n, "The provider answers %s with %d and does nothing.", short, status)
		set(func(c *Call) { c.Status = status })
		answer(rw, &sim.Response{Status: status, Body: p.Failure(status)})
		return
	}
	if b.job.Plan.Again == "together" && hr.Method != "GET" && b.round == 1 {
		// Two requests at once are a race. The first provider call waits a moment for its rival, so that the race comes out
		// the same way every time: code that checks first and pays later lets both through, code that takes a lock does not.
		b.world.Mu.Unlock()
		b.meet(name)
		b.world.Mu.Lock()
	}
	before, hooks := len(b.world.Ledger), len(b.world.Hooks)
	resp := sim.Clone(p.Handle(b.world, req))
	paid := b.world.Ledger[before:]
	news := append([]sim.Hook{}, b.world.Hooks[hooks:]...)
	b.world.Mu.Unlock()
	set(func(c *Call) { c.Status, c.Paid = resp.Status, len(paid) })
	withKey := ""
	if key != "" {
		withKey = ", key " + clip(key, 40)
	}
	b.step("call", name, n, "%s%s -> %d", short, withKey, resp.Status)
	for _, x := range paid {
		b.step("paid", name, n, "The provider makes a %s: %s %s to %s (%s)", x.Kind, x.Amount, strings.ToUpper(x.Currency), x.Party, x.ID)
	}
	b.deliver(news)
	switch do {
	case doKillAfter:
		die("The code is killed before it hears the answer to %s.", short)
		drop(rw)
		return
	case doLoseAnswer:
		b.hurt.Store(true)
		b.step("fault", name, n, "The answer to %s is lost: the connection drops.", short)
		drop(rw)
		return
	case do500Paid:
		b.hurt.Store(true)
		b.step("fault", name, n, "The provider did it, but answers 500 to %s.", short)
		answer(rw, &sim.Response{Status: 500, Body: p.Failure(500)})
		return
	case doHold:
		b.step("fault", name, n, "The answer to %s is slow. The caller gives up waiting and asks again.", short)
		b.held <- struct{}{}
		time.Sleep(1200 * time.Millisecond)
	}
	answer(rw, resp)
}

func (b *box) meet(name string) {
	b.mu.Lock()
	if b.rivals == nil {
		b.rivals = map[string]chan struct{}{}
	}
	c, waiting := b.rivals[name]
	if waiting {
		delete(b.rivals, name)
		b.mu.Unlock()
		close(c)
		return
	}
	c = make(chan struct{})
	b.rivals[name] = c
	b.mu.Unlock()
	select {
	case <-c:
	case <-time.After(700 * time.Millisecond):
		b.mu.Lock()
		if b.rivals[name] == c {
			delete(b.rivals, name)
		}
		b.mu.Unlock()
	}
}

func must[T any](v T, _ error) T { return v }

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func answer(rw http.ResponseWriter, r *sim.Response) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Request-Id", "req_sim")
	for k, v := range r.Header {
		rw.Header().Set(k, v)
	}
	body, raw := r.Body.(string)
	var out []byte
	if raw {
		out = []byte(body)
	} else if r.Body != nil {
		out, _ = json.Marshal(r.Body)
	}
	rw.WriteHeader(r.Status)
	_, _ = rw.Write(out)
}

// deliver sends the provider's own webhooks, once or twice, now or later, as the plan says.
func (b *box) deliver(hooks []sim.Hook) {
	for _, h := range hooks {
		for _, t := range b.job.Config.Webhooks {
			if t.Provider != h.Provider {
				continue
			}
			b.mu.Lock()
			b.out.Hooks++
			b.mu.Unlock()
			if b.job.Plan.Hooks == "late" {
				b.mu.Lock()
				b.late = append(b.late, h)
				b.mu.Unlock()
				continue
			}
			times := 1
			if b.job.Plan.Hooks == "twice" {
				times = 2
			}
			b.flying.Add(1)
			go func() {
				defer b.flying.Add(-1)
				for i := 0; i < times; i++ {
					b.hook(t, h)
				}
			}()
		}
	}
}

func (b *box) hook(t HookTarget, h sim.Hook) {
	body, _ := json.Marshal(h.Body)
	for try := 0; try < 3; try++ {
		status, _, err := b.post("POST", t.URL, sim.Named(t.Provider).Sign(t.Secret, body, h.ID, b.world.Now()), body)
		if err == nil && status < 300 {
			b.step("hook", h.Type, 0, "Webhook %s delivered -> %d", h.Type, status)
			return
		}
		b.step("hook", h.Type, 0, "Webhook %s not accepted; the provider will send it again", h.Type)
		time.Sleep(300 * time.Millisecond)
	}
}

var plainClient = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (b *box) post(method, url string, headers map[string]string, body []byte) (int, string, error) {
	r, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	resp, err := plainClient.Do(r)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(text), err
}

// quiet waits until nothing has happened for the settle time.
func (b *box) quiet() {
	need := time.Duration(b.job.Config.SettleMS) * time.Millisecond
	deadline := time.Now().Add(45 * time.Second)
	busy := 0
	for time.Now().Before(deadline) {
		// On a loaded computer a program can be slow without being done: one that is running, or waiting for its turn on
		// the processor, twice in a row is still at work. Not for ever: a worker that polls its queue looks the same.
		if b.working() {
			busy++
		} else {
			busy = 0
		}
		alive := false
		b.mu.Lock()
		for _, u := range b.units {
			alive = alive || u.alive.Load()
		}
		b.mu.Unlock()
		if !alive && b.flying.Load() == 0 {
			return
		}
		n := need
		if b.hurt.Load() && n < 2600*time.Millisecond {
			n = 2600 * time.Millisecond // libraries wait up to two seconds before a retry
		}
		still := time.Since(time.Unix(0, b.last.Load()))
		if b.flying.Load() == 0 && still >= n && (busy < 2 || still >= n+4*time.Second) {
			b.hurt.Store(false)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// working reports whether any process of the code under test is running or ready to run.
func (b *box) working() bool {
	groups := map[string]bool{}
	b.mu.Lock()
	for _, u := range b.units {
		if u.alive.Load() {
			groups[strconv.Itoa(u.cmd.Process.Pid)] = true
		}
	}
	b.mu.Unlock()
	d, _ := os.ReadDir("/proc")
	for _, e := range d {
		if n := e.Name(); n[0] < '0' || n[0] > '9' || groups[n] { // the group's leader is the tracer
			continue
		}
		s, _ := os.ReadFile("/proc/" + e.Name() + "/stat")
		if i := bytes.LastIndexByte(s, ')'); i > 0 {
			if f := strings.Fields(string(s[i+1:])); len(f) > 2 && groups[f[2]] && (f[0] == "R" || f[0] == "D") {
				return true
			}
		}
	}
	return false
}

func (b *box) ready() error {
	c := b.job.Config
	if c.Ready == "" {
		if c.Trigger.HTTP != nil || c.Trigger.Webhook != nil {
			u := ""
			if c.Trigger.HTTP != nil {
				u = c.Trigger.HTTP.URL
			} else {
				u = c.Trigger.Webhook.URL
			}
			r, err := http.NewRequest("GET", u, nil)
			if err != nil {
				return err
			}
			h := r.URL.Host
			if !strings.Contains(h, ":") {
				h += ":80"
			}
			return b.waitFor("tcp:" + h)
		}
		time.Sleep(150 * time.Millisecond)
		return nil
	}
	return b.waitFor(c.Ready)
}

func (b *box) waitFor(what string) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if a, ok := strings.CutPrefix(what, "tcp:"); ok {
			if !strings.Contains(a, ":") {
				a = "127.0.0.1:" + a
			}
			if c, err := net.DialTimeout("tcp", a, time.Second); err == nil {
				c.Close()
				return nil
			}
		} else if status, _, err := b.post("GET", what, nil, nil); err == nil && status < 500 {
			return nil
		}
		b.mu.Lock()
		u := b.units["start"]
		b.mu.Unlock()
		if u != nil && !u.alive.Load() {
			if b.isDead() {
				return errDied
			}
			return errors.New(`"start" ended before it was ready`)
		}
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("not ready after 30 seconds: %s", what)
}

var errDied = errors.New("died")

func (b *box) start() error {
	if b.job.Config.Start == "" {
		return nil
	}
	for try := 0; ; try++ {
		if _, err := b.launch("start", b.job.Config.Start, nil, false, true); err != nil {
			return err
		}
		err := b.ready()
		if err == errDied && try < 3 { // a second fault hit while it was coming back
			b.revive()
			continue
		}
		return err
	}
}

func (b *box) revive() {
	b.mu.Lock()
	b.dead = make(chan struct{})
	b.mu.Unlock()
}

// ask uses the trigger once and says what its caller learned.
func (b *box) ask() Attempt {
	t := b.job.Config.Trigger
	var a Attempt
	switch {
	case t.Command != "":
		b.step("trigger", "", 0, "Run: %s", t.Command)
		a = b.command("trigger", t.Command)
	case t.HTTP != nil:
		m := sim.First(t.HTTP.Method, "POST")
		b.step("trigger", "", 0, "%s %s", m, t.HTTP.URL)
		a = b.request(m, t.HTTP.URL, t.HTTP.Headers, t.HTTP.Body)
	case t.Webhook != nil:
		e := map[string]any{"id": "evt_Trigger00000001", "object": "event", "created": b.t0.Unix(), "livemode": false}
		for k, v := range t.Webhook.Event {
			e[k] = v
		}
		body, _ := json.Marshal(e)
		b.step("trigger", "", 0, "Webhook %s to %s", sim.Str(sim.First(sim.Str(e["type"]), sim.Str(e["event_type"]))), t.Webhook.URL)
		h := map[string]string{}
		if p := sim.Named(t.Webhook.Provider); p != nil {
			h = p.Sign(t.Webhook.Secret, body, sim.Str(e["id"]), b.world.Now())
		}
		a = b.request("POST", t.Webhook.URL, h, body)
	case t.MCP != nil:
		b.step("trigger", "", 0, "The agent calls the tool %s", t.MCP.Tool)
		a = b.tool(t.MCP)
	}
	b.mu.Lock()
	b.out.Attempts = append(b.out.Attempts, a)
	b.mu.Unlock()
	word := "The caller is told it worked"
	if !a.OK {
		word = "The caller gets no good answer"
	}
	if t.Command == "" {
		b.hurt.Store(false) // the request that met the fault has been answered, so no retry is waiting inside it
	}
	b.step("answer", "", 0, "%s (%s)", word, a.Status)
	return a
}

func (b *box) request(method, url string, headers map[string]string, body []byte) Attempt {
	status, text, err := b.post(method, url, headers, body)
	if err != nil {
		return Attempt{false, "no answer", ""}
	}
	return Attempt{status >= 200 && status < 300, "HTTP " + strconv.Itoa(status), clip(text, 2000)}
}

func (b *box) command(name, command string) Attempt {
	var out bytes.Buffer
	u, err := b.launch(name, command, &out, false, true)
	if err != nil {
		return Attempt{false, err.Error(), ""}
	}
	select {
	case code := <-u.exited:
		for i := 0; i < 500 && u.alive.Load(); i++ { // let its output arrive
			time.Sleep(time.Millisecond)
		}
		if code < 0 || code == 137 {
			return Attempt{false, "it was killed", ""}
		}
		text := ""
		if !u.alive.Load() {
			text = clip(out.String(), 2000)
		}
		return Attempt{code == 0, "exit " + strconv.Itoa(code), text}
	case <-time.After(60 * time.Second):
		b.kill(u)
		return Attempt{false, "still running after 60 seconds", ""}
	}
}

func (b *box) run() error {
	if err := b.seal(); err != nil {
		return err
	}
	if err := loopbackUp(); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	go b.names()
	f, err := os.OpenFile("/mnt/clock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	b.clock = f
	_, _ = f.WriteAt(make([]byte, 8), 0)
	conf, err := b.job.CA.tls()
	if err != nil {
		return err
	}
	for _, port := range []string{"443", "80"} {
		l, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			return err
		}
		if port == "443" {
			l = tls.NewListener(l, conf)
		}
		srv := &http.Server{Handler: http.HandlerFunc(b.serve), ErrorLog: log.New(io.Discard, "", 0), TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}}
		go func() { _ = srv.Serve(l) }()
	}
	c := b.job.Config
	for provider, list := range c.Seed {
		for _, raw := range list {
			var o map[string]any
			if json.Unmarshal(raw, &o) == nil && sim.Str(o["id"]) != "" {
				b.world.Put(provider+":"+sim.Str(o["id"]), o)
				b.world.Put(sim.Str(o["id"]), o)
			}
		}
	}
	if err := b.services(); err != nil {
		return err
	}
	if c.Prepare != "" {
		u, err := b.launch("prepare", c.Prepare, nil, false, false)
		if err != nil {
			return err
		}
		if code := <-u.exited; code != 0 {
			return fmt.Errorf(`"prepare" ended with %d`, code)
		}
	}
	b.last.Store(time.Now().UnixNano())
	b.round = 1
	if err := b.start(); err != nil && err != errDied {
		return err
	}
	return b.history()
}

func (b *box) tick() {
	if b.job.Config.Tick == "" {
		return
	}
	b.step("tick", "", 0, "The scheduled job runs")
	b.command("tick", b.job.Config.Tick)
	b.quiet()
}

func (b *box) history() error {
	p, repeat := b.job.Plan, b.job.Config.Trigger.Repeat
	var a Attempt
	hold := false
	for _, f := range p.Faults {
		hold = hold || f.Do == doHold
	}
	switch {
	case p.Again == "together" || hold:
		done := make(chan Attempt, 2)
		go func() { done <- b.ask() }()
		if hold {
			select {
			case <-b.held:
			case <-time.After(20 * time.Second):
			}
			if repeat != "always" { // a caller who already has a good answer does not get tired of waiting
				select {
				case a = <-done:
				case <-time.After(300 * time.Millisecond):
				}
				if a.Status != "" {
					break
				}
			}
		}
		go func() { done <- b.ask() }()
		a = <-done
		if x := <-done; !x.OK {
			a = x
		}
	default:
		a = b.ask()
	}
	b.quiet()
	b.tick()
	extra := p.Again == "after"
	// Recovery: as long as something is down or the caller has no good answer, the world tries again.
	for round := 2; round <= 5; round++ {
		b.mu.Lock()
		u := b.units["start"]
		b.mu.Unlock()
		down := b.job.Config.Start != "" && (u == nil || !u.alive.Load())
		first := round == 2
		died := b.isDead()
		askAgain := !a.OK && repeat != "never" || extra
		if !down && !died && !askAgain && !(first && (p.Restart || p.Jump != 0)) {
			break
		}
		b.round = round
		if died {
			b.revive()
		}
		if first && (p.Jump != 0 || p.Restart) && !down && u != nil {
			b.step("start", "", 0, "The code is stopped in good order")
			b.kill(u)
			down = true
		}
		if first && p.Jump != 0 {
			b.offset.Store(p.Jump)
			var w [8]byte
			binary.LittleEndian.PutUint64(w[:], uint64(p.Jump))
			_, _ = b.clock.WriteAt(w[:], 0)
			b.step("clock", "", 0, "%s pass", span(p.Jump))
		}
		if down {
			b.step("start", "", 0, "The code is started again")
			if err := b.start(); err != nil && err != errDied {
				return err
			}
			b.quiet()
		}
		if first && len(b.late) > 0 {
			for _, h := range b.late {
				for _, t := range b.job.Config.Webhooks {
					if t.Provider == h.Provider {
						b.hook(t, h)
					}
				}
			}
			b.late = nil
			b.quiet()
		}
		if askAgain {
			extra = extra && !a.OK // a repeat after success happens once
			a = b.ask()
			b.quiet()
		}
		b.tick()
	}
	if s := b.job.Config.SaysPaid; s != "" {
		var out bytes.Buffer
		u, err := b.launch("says", s, &out, false, false)
		if err != nil {
			return err
		}
		<-u.exited
		for i := 0; i < 500 && u.alive.Load(); i++ {
			time.Sleep(time.Millisecond)
		}
		b.out.SaysPaid = strings.TrimSpace(out.String())
	}
	return nil
}

func span(s int64) string {
	d := time.Duration(s) * time.Second
	if d%(24*time.Hour) == 0 && d >= 72*time.Hour {
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	}
	return fmt.Sprintf("%d hours", int(d.Hours()))
}

func (b *box) services() error {
	for _, s := range b.job.Config.Services {
		var c *exec.Cmd
		port := "5432"
		switch s {
		case "postgres":
			c = exec.Command(filepath.Join(b.job.PGBin, "postgres"), "-D", "/mnt/pg", "-c", "listen_addresses=127.0.0.1", "-c", "unix_socket_directories=/tmp", "-c", "fsync=off", "-c", "shared_buffers=16MB")
		case "mysql":
			port = "3306"
			c = exec.Command(b.job.MyBin, "--no-defaults", "--datadir=/mnt/my", "--bind-address=127.0.0.1", "--port=3306", "--socket=/tmp/mysql.sock", "--pid-file=/tmp/mysql.pid", "--innodb-flush-log-at-trx-commit=0", "--innodb-buffer-pool-size=32M", "--skip-log-bin", "--skip-name-resolve")
		case "redis":
			port = "6379"
			c = exec.Command("redis-server", "--save", "", "--appendonly", "no", "--port", "6379", "--bind", "127.0.0.1")
		}
		c.Dir = "/tmp"
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		said := &tail{}
		c.Stdout, c.Stderr = said, said
		asUser(c)
		if err := c.Start(); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
		if err := b.waitFor("tcp:" + port); err != nil {
			return fmt.Errorf("%s did not start: %s", s, lastLines(said.String(), 5))
		}
	}
	return nil
}

func asUser(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getgid(), Size: 1}}}
}

// Many tool servers forget isError and only write the error down. The agent reads it all the same and tries again.
var softError = regexp.MustCompile(`(?i)^\W*(error|failed|failure|exception|request failed|an error)\b|"(success|ok)"\s*:\s*false|"error"\s*:\s*["{]`)

// mcpClient speaks the Model Context Protocol over a tool server's standard input and output.
type mcpClient struct {
	u    *unit
	next int
	in   *bufio.Reader
}

func (b *box) tool(t *MCPTrigger) Attempt {
	call := func(m *mcpClient, method string, params any) (map[string]any, error) {
		m.next++
		id := m.next
		msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := m.u.stdin.Write(append(msg, '\n')); err != nil {
			return nil, err
		}
		type reply struct {
			v   map[string]any
			err error
		}
		got := make(chan reply, 1)
		go func() {
			for {
				line, err := m.in.ReadBytes('\n')
				if err != nil {
					got <- reply{nil, err}
					return
				}
				var v map[string]any
				if json.Unmarshal(line, &v) != nil {
					continue // some servers also print their log here; real clients pass over it
				}
				if sim.Str(v["id"]) == strconv.Itoa(id) && v["method"] == nil {
					got <- reply{v, nil}
					return
				}
			}
		}()
		select {
		case r := <-got:
			return r.v, r.err
		case <-time.After(60 * time.Second):
			return nil, context.DeadlineExceeded
		}
	}
	if b.mcp == nil || !b.mcp.u.alive.Load() {
		u, err := b.launch("trigger", t.Command, nil, true, true)
		if err != nil {
			return Attempt{false, err.Error(), ""}
		}
		b.mcp = &mcpClient{u: u, in: bufio.NewReaderSize(u.stdout, 1<<16)}
		if _, err := call(b.mcp, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "pays-once", "version": version}}); err != nil {
			return Attempt{false, "the tool server did not answer", ""}
		}
		_, _ = b.mcp.u.stdin.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	}
	v, err := call(b.mcp, "tools/call", map[string]any{"name": t.Tool, "arguments": t.Arguments})
	if err != nil {
		return Attempt{false, "no answer", ""}
	}
	r := sim.Map(v["result"])
	text := ""
	for _, c := range sim.List(r["content"]) {
		text += sim.Str(sim.Map(c)["text"])
	}
	if v["error"] != nil {
		return Attempt{false, "error", clip(sim.Fingerprint(v["error"]), 2000)}
	}
	if softError.MatchString(text) {
		return Attempt{false, "the tool reports an error in its text", clip(text, 2000)}
	}
	return Attempt{r["isError"] != true, map[bool]string{true: "the tool reports an error", false: "the tool reports success"}[r["isError"] == true], clip(text, 2000)}
}
