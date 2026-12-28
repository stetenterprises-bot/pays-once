package main

// The tracer. It runs the code under test, stops it just before every system call that can leave a trace outside its
// memory (a write to a file or to a service), asks the sandbox whether this is the moment to die, and goes on or kills it.
//
// Between two such calls a crash leaves the same world behind, whenever it comes. So a kill before each of them, plus the
// two moments around each provider call that the stand-in controls, covers every moment a crash can matter.
//
// SIGKILL sent to a process in a seccomp stop skips the call it was about to make (seccomp(2), kernel/seccomp.c: "force
// skip" on a fatal signal), so "just before" is exact.

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	ptraceGetEventMsg  = 0x4201
	optClone           = 0x8
	optFork            = 0x2
	optVfork           = 0x4
	optExec            = 0x10
	optSeccomp         = 0x80
	optExitKill        = 0x100000
	eventExec          = 4
	eventSeccomp       = 7
	seccompRetTrace    = 0x7ff00000
	seccompRetAllow    = 0x7fff0000
	seccompRetErrno    = 0x00050000
	prSetNoNewPrivs    = 38
	prSetSeccomp       = 22
	atSysinfoEhdr      = 33
	futexClockRealtime = 256
)

type bpf struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

// filter builds the seccomp program: which calls stop for the tracer.
func filter(effects, clock bool) []bpf {
	const ld, jeq, jge, jset, ret = 0x20, 0x15, 0x35, 0x45, 0x06
	nr := func() bpf { return bpf{ld, 0, 0, 0} }
	arg := func(i int) bpf { return bpf{ld, 0, 0, uint32(16 + 8*i)} }
	trace, allow := bpf{ret, 0, 0, seccompRetTrace}, bpf{ret, 0, 0, seccompRetAllow}
	p := []bpf{nr()}
	always := func(n uint32) { p = append(p, bpf{jeq, 0, 1, n}, trace) }
	// io_uring would hide writes from the filter; without it libraries fall back to ordinary calls.
	p = append(p, bpf{jeq, 0, 1, sysIoUringSetup}, bpf{ret, 0, 0, seccompRetErrno | uint32(syscall.ENOSYS)})
	if effects {
		for _, n := range sysAlways {
			always(n)
		}
		// Writes: descriptors 0 to 2 are the console.
		for _, n := range sysWrites {
			p = append(p, bpf{jeq, 0, 4, n}, arg(0), bpf{jge, 0, 1, 3}, trace, allow)
		}
		for n, flagArg := range sysOpens {
			p = append(p, bpf{jeq, 0, 4, n}, arg(flagArg), bpf{jset, 0, 1, syscall.O_CREAT | syscall.O_TRUNC}, trace, allow)
		}
	}
	if clock {
		for _, n := range sysClockPlain {
			always(n)
		}
		p = append(p, bpf{jeq, 0, 5, uint32(syscall.SYS_CLOCK_GETTIME)}, arg(0), bpf{jeq, 1, 0, 0}, bpf{jeq, 0, 1, 5}, trace, allow)
		p = append(p, bpf{jeq, 0, 4, uint32(syscall.SYS_FUTEX)}, arg(1), bpf{jset, 0, 1, futexClockRealtime}, trace, allow)
	}
	return append(p, allow)
}

// execMain is "pays-once __exec": it installs the filter on itself and becomes the command.
func execMain(args []string) {
	runtime.LockOSThread()
	effects, clock := args[0] == "1", args[1] == "1"
	prog := filter(effects, clock)
	fprog := struct {
		n    uint16
		_    [6]byte
		addr uintptr
	}{n: uint16(len(prog)), addr: uintptr(unsafe.Pointer(&prog[0]))}
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 {
		fatal("no_new_privs: %v", e)
	}
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetSeccomp, 2, uintptr(unsafe.Pointer(&fprog)), 0, 0, 0); e != 0 {
		fatal("seccomp: %v", e)
	}
	runtime.KeepAlive(prog)
	bin, err := exec.LookPath(args[2])
	if err != nil {
		fatal("%v", err)
	}
	fatal("%v", syscall.Exec(bin, args[2:], os.Environ()))
}

func fatal(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "pays-once: "+f+"\n", a...)
	os.Exit(125)
}

type tracer struct {
	sock    net.Conn
	in      *bufio.Reader
	root    string
	clock   *os.File
	ports   map[string]string // socket inode -> service name
	known   map[int]bool
	effects bool
}

// traceMain is "pays-once __trace <effects> <clockfile|-> <root> <uid> cmd...". Descriptor 3 is the line to the sandbox.
func traceMain(args []string) {
	runtime.LockOSThread()
	f := os.NewFile(3, "sandbox")
	sock, err := net.FileConn(f)
	if err != nil {
		fatal("trace socket: %v", err)
	}
	f.Close()
	t := &tracer{sock: sock, in: bufio.NewReader(sock), root: args[2], ports: map[string]string{}, known: map[int]bool{}, effects: args[0] == "1"}
	clock := "0"
	if args[1] != "-" {
		clock = "1"
		if t.clock, err = os.Open(args[1]); err != nil {
			fatal("clock: %v", err)
		}
	}
	cmd := exec.Command("/proc/self/exe", append([]string{"__exec", args[0], clock}, args[4:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	if uid, _ := strconv.Atoi(args[3]); uid > 0 {
		// The code runs as an ordinary user without rights over the sandbox.
		cmd.SysProcAttr.Cloneflags = syscall.CLONE_NEWUSER
		cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: uid, HostID: os.Getuid(), Size: 1}}
		cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: uid, HostID: os.Getgid(), Size: 1}}
	}
	if err := cmd.Start(); err != nil {
		fatal("cannot start: %v", err)
	}
	os.Stdin.Close()
	t.loop(cmd.Process.Pid)
}

func (t *tracer) loop(main int) {
	started := false
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WALL, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			os.Exit(0) // nobody left
		}
		if ws.Exited() || ws.Signaled() {
			delete(t.known, pid)
			if pid == main {
				code := ws.ExitStatus()
				if ws.Signaled() {
					code = 128 + int(ws.Signal())
				}
				fmt.Fprintf(t.sock, "X %d\n", code)
			}
			continue
		}
		if !ws.Stopped() {
			continue
		}
		sig := 0
		event := int(uint32(ws) >> 16)
		switch {
		case !started && pid == main:
			started = true
			t.known[pid] = true
			if err := syscall.PtraceSetOptions(pid, optClone|optFork|optVfork|optExec|optSeccomp|optExitKill); err != nil {
				fatal("trace: %v", err)
			}
		case event == eventSeccomp:
			t.known[pid] = true
			t.stop(pid)
		case event == eventExec:
			t.known[pid] = true
			if t.clock != nil {
				stripVdso(pid)
			}
		case event != 0:
		case ws.StopSignal() == syscall.SIGSTOP && !t.known[pid]:
			t.known[pid] = true // a new thread or child reporting in
		case ws.StopSignal() == syscall.SIGTRAP:
		default:
			sig = int(ws.StopSignal())
		}
		_ = syscall.PtraceCont(pid, sig)
	}
}

func (t *tracer) stop(pid int) {
	c, ok := readCall(pid)
	if !ok {
		return
	}
	if t.clock != nil && t.time(pid, c) {
		return
	}
	if !t.effects {
		return
	}
	label := t.label(pid, c)
	if label == "" {
		return
	}
	fmt.Fprintf(t.sock, "E %s\n", label)
	answer, err := t.in.ReadByte()
	if err != nil || answer == 'k' {
		for p := range t.known {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
		os.Exit(0) // PTRACE_O_EXITKILL takes the rest
	}
}

func (t *tracer) offset() int64 {
	var b [8]byte
	if n, _ := t.clock.ReadAt(b[:], 0); n != 8 {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(b[:]))
}

// time answers a read of the wall clock with the sandbox's clock. The monotonic clock is left alone: sleeps and timeouts
// that are already running keep their length.
func (t *tracer) time(pid int, c call) bool {
	var ts syscall.Timespec
	switch {
	case c.nr == syscall.SYS_CLOCK_GETTIME:
		_ = clockGettime(&ts)
		ts.Sec += t.offset()
		c.answer(pid, uintptr(c.a[1]), words(uint64(ts.Sec), uint64(ts.Nsec)), 0)
		return true
	case c.nr == sysGettimeofday:
		_ = clockGettime(&ts)
		ts.Sec += t.offset()
		c.answer(pid, uintptr(c.a[0]), words(uint64(ts.Sec), uint64(ts.Nsec/1000)), 0)
		return true
	case c.nr == sysTime && sysTime != 0:
		_ = clockGettime(&ts)
		ts.Sec += t.offset()
		c.answer(pid, uintptr(c.a[0]), words(uint64(ts.Sec)), ts.Sec)
		return true
	case c.nr == syscall.SYS_FUTEX:
		// A wait until a wall-clock time: the kernel's clock has not moved, so give it the real time.
		if c.a[3] != 0 && t.offset() != 0 {
			if b := peek(pid, uintptr(c.a[3]), 16); len(b) == 16 {
				s := binary.LittleEndian.Uint64(b) - uint64(t.offset())
				c.redirect(pid, 3, words(s, binary.LittleEndian.Uint64(b[8:])))
			}
		}
		return true
	}
	return false
}

func clockGettime(ts *syscall.Timespec) error {
	_, _, e := syscall.RawSyscall(syscall.SYS_CLOCK_GETTIME, 0, uintptr(unsafe.Pointer(ts)), 0)
	if e != 0 {
		return e
	}
	return nil
}

func words(v ...uint64) []byte {
	b := make([]byte, 0, 8*len(v))
	for _, x := range v {
		b = binary.LittleEndian.AppendUint64(b, x)
	}
	return b
}

func peek(pid int, addr uintptr, n int) []byte {
	if addr == 0 || n <= 0 {
		return nil
	}
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/mem")
	if err != nil {
		return nil
	}
	defer f.Close()
	b := make([]byte, n)
	got, _ := f.ReadAt(b, int64(addr))
	return b[:got]
}

func cstring(pid int, addr uintptr) string {
	b := peek(pid, addr, 512)
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// stripVdso makes the C library and the Go runtime read the clock through real system calls, where the tracer can answer.
func stripVdso(pid int) {
	sp := stackPointer(pid)
	b := peek(pid, sp, 1<<17)
	at := func(i int) uint64 {
		if i+8 > len(b) {
			return 0
		}
		return binary.LittleEndian.Uint64(b[i:])
	}
	i := 8 * (1 + int(at(0)) + 1) // argc, argv, NULL
	for at(i) != 0 {
		i += 8
	}
	for i += 8; i+16 <= len(b) && at(i) != 0; i += 16 {
		if at(i) == atSysinfoEhdr {
			_, _ = syscall.PtracePokeData(pid, sp+uintptr(i), words(1)) // AT_IGNORE
			return
		}
	}
}

var serviceAt = map[int]string{5432: "postgres", 6379: "redis", 3306: "mysql", 27017: "mongo", 5672: "rabbitmq"}

func (t *tracer) fdName(pid int, fd uint64) string {
	s, _ := os.Readlink("/proc/" + strconv.Itoa(pid) + "/fd/" + strconv.Itoa(int(int32(fd))))
	return s
}

func (t *tracer) label(pid int, c call) string {
	kind, args := c.kind()
	switch kind {
	case "connect":
		b := peek(pid, uintptr(args[1]), min(int(args[2]), 110))
		name := ""
		if len(b) >= 4 {
			switch binary.LittleEndian.Uint16(b) {
			case syscall.AF_INET, syscall.AF_INET6:
				name = serviceAt[int(binary.BigEndian.Uint16(b[2:]))]
			case syscall.AF_UNIX:
				if strings.Contains(string(b[2:]), "PGSQL") {
					name = "postgres"
				}
			}
		}
		t.ports[t.fdName(pid, args[0])] = name
		return ""
	case "write", "writev", "sendto", "sendmsg":
		where := t.fdName(pid, args[0])
		if strings.HasPrefix(where, "socket:") {
			name := t.ports[where]
			if name == "" {
				return ""
			}
			return serviceLabel(name, payload(pid, kind, args))
		}
		if !strings.HasPrefix(where, "/") {
			return ""
		}
		return t.file("write", where)
	case "truncate-fd", "copy":
		return t.file("write", t.fdName(pid, args[0]))
	case "open":
		p := t.path(pid, args[0], cstring(pid, uintptr(args[1])))
		if _, err := os.Lstat("/proc/" + strconv.Itoa(pid) + "/root" + p); err == nil && args[2]&syscall.O_TRUNC == 0 {
			return "" // it exists and is only opened
		}
		return t.file("create", p)
	case "rename":
		a, b := t.file("rename", t.path(pid, args[0], cstring(pid, uintptr(args[1])))), t.file("", t.path(pid, args[2], cstring(pid, uintptr(args[3]))))
		if a == "" || b == "" {
			return ""
		}
		return a + " to" + b
	case "delete":
		return t.file("delete", t.path(pid, args[0], cstring(pid, uintptr(args[1]))))
	}
	return ""
}

func (t *tracer) path(pid int, dir uint64, p string) string {
	if strings.HasPrefix(p, "/") {
		return filepath.Clean(p)
	}
	base := ""
	if int32(dir) == -100 {
		base, _ = os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	} else {
		base = t.fdName(pid, dir)
	}
	return filepath.Join(base, p)
}

var noise = regexp.MustCompile(`^/(proc|dev|sys)/|__pycache__|\.pyc|/node_modules/\.cache/|/\.cache/|/v8-compile-cache|/bootsnap|/hsperfdata`)

func (t *tracer) file(verb, p string) string {
	if p == "" || p[0] != '/' || noise.MatchString(p) {
		return ""
	}
	if strings.HasPrefix(p, t.root+"/") {
		p = p[len(t.root)+1:]
	}
	return verb + " " + plain(strings.TrimSuffix(p, " (deleted)"))
}

var variable = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F-]{20,}|[0-9]{4,}|[0-9]*[a-f][0-9a-f]*[0-9][0-9a-f]{6,}|[0-9]+[a-f][0-9a-f]{6,}`)

// plain takes ids and times out of a name, so that the same moment has the same name in every run.
func plain(s string) string { return variable.ReplaceAllString(s, "*") }

func payload(pid int, kind string, a [6]uint64) []byte {
	const most = 2048
	iov := func(addr uintptr, n int) []byte {
		out := []byte{}
		v := peek(pid, addr, 16*min(n, 16))
		for i := 0; i+16 <= len(v) && len(out) < most; i += 16 {
			out = append(out, peek(pid, uintptr(binary.LittleEndian.Uint64(v[i:])), min(int(binary.LittleEndian.Uint64(v[i+8:])), most))...)
		}
		return out
	}
	switch kind {
	case "writev":
		return iov(uintptr(a[1]), int(a[2]))
	case "sendmsg":
		h := peek(pid, uintptr(a[1]), 32)
		if len(h) < 32 {
			return nil
		}
		return iov(uintptr(binary.LittleEndian.Uint64(h[16:])), int(binary.LittleEndian.Uint64(h[24:])))
	}
	return peek(pid, uintptr(a[1]), min(int(a[2]), most))
}

var (
	sqlWrite = regexp.MustCompile("(?i)\\b(insert\\s+into|update|delete\\s+from|merge\\s+into|create\\s+(?:unique\\s+)?(?:table|index)|alter\\s+table|call)\\s+[\"`]?([\\w.\"`]+)")
	sqlEnd   = regexp.MustCompile(`(?i)\b(commit|prepare transaction)\b`)
	sqlRead  = regexp.MustCompile(`(?i)\b(select|begin|start transaction|set|show|rollback|discard|deallocate)\b`)
	respCmd  = regexp.MustCompile(`^\*\d+\r\n\$\d+\r\n(\w+)\r\n(?:\$\d+\r\n([^\r]{1,60}))?`)
	respRead = map[string]bool{"GET": true, "PING": true, "HELLO": true, "INFO": true, "CLIENT": true, "MGET": true, "EXISTS": true, "TTL": true, "HGET": true, "HGETALL": true, "SELECT": true, "AUTH": true, "COMMAND": true, "SCAN": true, "LRANGE": true, "ZRANGE": true, "SMEMBERS": true, "SUBSCRIBE": true, "TYPE": true, "KEYS": true}
)

// serviceLabel names a message to a database, or returns "" when it changes nothing there.
func serviceLabel(name string, b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if name == "redis" {
		m := respCmd.FindSubmatch(b)
		if m == nil {
			return ""
		}
		cmd := strings.ToUpper(string(m[1]))
		if respRead[cmd] {
			return ""
		}
		if strings.HasPrefix(cmd, "EVAL") {
			return "redis " + cmd
		}
		return strings.TrimSpace("redis " + cmd + " " + plain(string(m[2])))
	}
	if m := sqlWrite.FindSubmatch(b); m != nil {
		return name + " " + strings.ToUpper(strings.Join(strings.Fields(string(m[1])), " ")) + " " + strings.Trim(string(m[2]), "\"`")
	}
	if m := sqlEnd.FindSubmatch(b); m != nil {
		return name + " " + strings.ToUpper(string(m[1]))
	}
	if sqlRead.Match(b) || name == "postgres" && b[0] != 'B' && b[0] != 'E' {
		return "" // reads, and the sign-in
	}
	if name == "postgres" || name == "mysql" && len(b) > 4 && b[4] == 0x17 {
		return name + " run a prepared statement"
	}
	return ""
}
