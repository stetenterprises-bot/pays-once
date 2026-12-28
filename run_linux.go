package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Lab runs histories of one project, many at a time.
type Lab struct {
	Dir       string
	Config    *Config
	ca        *authority
	bundles   []string
	pg, bin   string
	my, mybin string
	slots     chan struct{}
	mu        sync.Mutex
	Count     int // histories run
	running   atomic.Int32
	Progress  func(int)
}

func newLab(dir string, c *Config, workers int) (*Lab, error) {
	ca, err := newAuthority()
	if err != nil {
		return nil, err
	}
	if workers <= 0 {
		workers = runtime.NumCPU()
		if c.Start != "" {
			workers *= 4 // servers spend most of a history waiting
		}
	}
	l := &Lab{Dir: dir, Config: c, ca: ca, slots: make(chan struct{}, workers)}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		switch d.Name() {
		case "cacert.pem", "ca-certificates.crt", "ca-bundle.crt", "roots.pem", "ca-bundle.pem":
			if rel, err := filepath.Rel(dir, p); err == nil {
				l.bundles = append(l.bundles, rel)
			}
		}
		return nil
	})
	for _, s := range c.Services {
		if s == "postgres" {
			if l.pg, l.bin, err = postgresTemplate(); err != nil {
				return nil, err
			}
		}
		if s == "mysql" {
			if l.my, l.mybin, err = mysqlTemplate(); err != nil {
				return nil, err
			}
		}
		if s == "redis" {
			if _, err := exec.LookPath("redis-server"); err != nil {
				return nil, errors.New("this project needs redis: install redis-server")
			}
		}
	}
	return l, nil
}

// postgresTemplate prepares one empty database folder that every history starts from.
func postgresTemplate() (dir, bin string, err error) {
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	if len(found) > 0 {
		bin = filepath.Dir(found[len(found)-1])
	} else if p, e := exec.LookPath("initdb"); e == nil {
		bin = filepath.Dir(p)
	} else {
		return "", "", errors.New("this project needs postgres: install the postgresql package")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", "", err
	}
	v, _ := exec.Command(filepath.Join(bin, "postgres"), "--version").Output()
	name := "pg"
	if f := strings.Fields(string(v)); len(f) > 2 {
		name = "pg-" + f[2]
	}
	dir = filepath.Join(cache, "pays-once", name)
	if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
		return dir, bin, nil
	}
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	run := func(in string, name string, args ...string) error {
		c := exec.Command(filepath.Join(bin, name), args...)
		c.Dir, c.Env, c.Stdin = "/", []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}, strings.NewReader(in)
		asUser(c)
		out, err := c.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w\n%s", name, err, out)
		}
		return nil
	}
	if err := run("", "initdb", "-D", dir, "-U", "app", "--auth=trust", "-E", "UTF8", "--no-sync"); err != nil {
		return "", "", err
	}
	if err := run("create database app;\n", "postgres", "--single", "-D", dir, "postgres"); err != nil {
		return "", "", err
	}
	return dir, bin, os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600)
}

// mysqlTemplate does the same for MySQL, with MariaDB's server.
func mysqlTemplate() (dir, bin string, err error) {
	for _, n := range []string{"mariadbd", "/usr/sbin/mariadbd", "mysqld", "/usr/sbin/mysqld"} {
		if p, e := exec.LookPath(n); e == nil {
			bin = p
			break
		}
	}
	install, e := exec.LookPath("mariadb-install-db")
	if bin == "" || e != nil {
		return "", "", errors.New("this project needs mysql: install the mariadb-server package")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", "", err
	}
	dir = filepath.Join(cache, "pays-once", "mysql")
	if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
		return dir, bin, nil
	}
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	c := exec.Command(install, "--no-defaults", "--datadir="+dir, "--auth-root-authentication-method=normal", "--skip-test-db")
	c.Dir = "/"
	asUser(c)
	if out, err := c.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("mysql: %w\n%s", err, out)
	}
	c = exec.Command(bin, "--no-defaults", "--datadir="+dir, "--bootstrap", "--innodb-buffer-pool-size=32M")
	c.Dir = "/"
	c.Stdin = strings.NewReader("create database app character set utf8mb4;\nflush privileges;\ncreate user 'app'@'%' identified by 'app';\ngrant all privileges on *.* to 'app'@'%';\ncreate user 'app'@'localhost' identified by 'app';\ngrant all privileges on *.* to 'app'@'localhost';\n")
	asUser(c)
	if out, err := c.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("mysql: %w\n%s", err, out)
	}
	return dir, bin, os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600)
}

func inNamespaces(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		Pdeathsig:   syscall.SIGKILL,
	}
}

// Run plays one history.
func (l *Lab) Run(p Plan, record bool) *Outcome {
	l.slots <- struct{}{}
	defer func() { <-l.slots }()
	// One history at a time is always allowed, so that a small run is not starved by large ones.
	if l.running.Add(1) > 1 {
		defer machineSlot()()
	}
	defer l.running.Add(-1)
	in, _ := json.Marshal(Job{Dir: l.Dir, Config: l.Config, Plan: p, Record: record, CA: l.ca, Bundles: l.bundles, Postgres: l.pg, PGBin: l.bin, MySQL: l.my, MyBin: l.mybin})
	c := exec.Command("/proc/self/exe", "__sandbox")
	var out, errs bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(in), &out, &errs
	inNamespaces(c)
	timer := time.AfterFunc(6*time.Minute, func() {
		if c.Process != nil {
			_ = c.Process.Kill()
		}
	})
	err := func() error { runtime.LockOSThread(); defer runtime.UnlockOSThread(); return c.Run() }()
	timer.Stop()
	l.mu.Lock()
	l.Count++
	n := l.Count
	l.mu.Unlock()
	if l.Progress != nil {
		l.Progress(n)
	}
	var o Outcome
	if e := json.Unmarshal(out.Bytes(), &o); e != nil {
		o.Error = strings.TrimSpace(fmt.Sprintf("the sandbox did not finish: %v %s", err, clip(errs.String(), 800)))
		if errors.Is(err, syscall.EPERM) || strings.Contains(o.Error, "operation not permitted") {
			o.Error += "\nThis system does not allow unprivileged user namespaces. On Ubuntu: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0"
		}
	}
	return &o
}

// RunAll plays many histories at once and keeps their order.
func (l *Lab) RunAll(plans []Plan) []*Outcome {
	out := make([]*Outcome, len(plans))
	var wg sync.WaitGroup
	for i := range plans {
		wg.Add(1)
		go func() { defer wg.Done(); out[i] = l.Run(plans[i], false) }()
	}
	wg.Wait()
	return out
}
