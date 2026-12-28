package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Installing a stranger's dependencies is the one step that needs the network. It runs with a read-only system, without
// the machine's credentials, and can write only to the project's own folder. Steps that are not on the short list below,
// such as a build script, get no network either.

var fetches = regexp.MustCompile(`^(npm (ci|install) --ignore-scripts[\w .=@\-/]*|npm rebuild( (better-sqlite3|sqlite3|bcrypt|prisma|@prisma/engines|@prisma/client))+|pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile|yarn install --(immutable --mode=skip-build|frozen-lockfile --ignore-scripts --non-interactive)|bun install --ignore-scripts|npx --no-install prisma generate|python3 -m venv \.venv( && \.venv/bin/pip install -q --disable-pip-version-check --only-binary :all:( [^;&|$\x60'<>\s]+| '[^']*')*)?|composer install --no-scripts --no-plugins --no-interaction --quiet --ignore-platform-reqs|bundle config set --local path vendor/bundle && bundle install --quiet|CGO_ENABLED=0 go build -o \.pays-once/bin/[\w.-]+ \./[\w./-]*|cargo fetch)$`)

// sealed runs one setup command of a stranger's project.
func sealed(dir, command string, out io.Writer) error {
	online := fetches.MatchString(command)
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	home := filepath.Join(cache, "pays-once", "homes", slug(dir)) // one per project, so that no project can leave something for the next
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	c := exec.Command("/proc/self/exe", "__seal", dir, home, command)
	inNamespaces(c)
	if online {
		c.SysProcAttr.Cloneflags &^= syscall.CLONE_NEWNET
	}
	user, _ := os.UserHomeDir()
	c.Env = []string{"USER=app", "HOME=" + home, "npm_config_cache=" + home + "/.npm", "npm_config_update_notifier=false", "CI=1", "GOFLAGS=-mod=mod", "GOPATH=" + home + "/go", "GOCACHE=" + home + "/.cache/go", "CARGO_HOME=" + home + "/.cargo", "RUSTUP_HOME=" + user + "/.rustup", "COMPOSER_HOME=" + home + "/.composer", "GIT_TERMINAL_PROMPT=0", "PIP_CONFIG_FILE=/dev/null"}
	pass := regexp.MustCompile(`(?i)^(PATH|LANG|LC_ALL|TERM|NODE_PATH|GEM_HOME|GEM_PATH|JAVA_HOME|GOROOT|GOPROXY|GOSUMDB|(https?|no|all)_proxy|npm_config_(https?_?proxy|noproxy|registry)|YARN_HTTPS?_PROXY|PIP_INDEX_URL|\w*_CA_BUNDLE|\w*SSL_CERT_FILE|NODE_EXTRA_CA_CERTS|PIP_CERT|DENO_CERT)$`)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); pass.MatchString(k) && !strings.Contains(kv, "@") { // an @ in an address may carry a password
			c.Env = append(c.Env, kv)
		}
	}
	var said bytes.Buffer
	c.Stdout, c.Stderr = io.MultiWriter(&said, out), io.MultiWriter(&said, out)
	timer := time.AfterFunc(8*time.Minute, func() {
		if c.Process != nil {
			_ = c.Process.Kill()
		}
	})
	defer timer.Stop()
	err = func() error { runtime.LockOSThread(); defer runtime.UnlockOSThread(); return c.Run() }()
	if err != nil {
		note := ""
		if !online {
			note = " (it ran without the network, because it is the project's own script)"
		}
		return fmt.Errorf("%w%s\n%s", err, note, lastLines(said.String(), 25))
	}
	return nil
}

func setAttr(path string, set, clr uint64, deep bool) error {
	attr := struct{ set, clr, prop, ns uint64 }{set: set, clr: clr}
	p, _ := syscall.BytePtrFromString(path)
	flags := uintptr(0)
	if deep {
		flags = 0x8000 // AT_RECURSIVE
	}
	if _, _, e := syscall.Syscall6(442, ^uintptr(99), uintptr(unsafe.Pointer(p)), flags, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0); e != 0 {
		return e
	}
	return nil
}

// sealMain runs inside the new namespaces: __seal DIR HOME COMMAND.
func sealMain(dir, home, command string) {
	step := func(what string, err error) {
		if err != nil {
			fatal("seal: %s: %v", what, err)
		}
	}
	step("private mounts", syscall.Mount("", "/", "", msRec|msPrivate, ""))
	certs := map[string][]byte{} // read before they are hidden
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasSuffix(v, ".crt") || strings.HasSuffix(v, ".pem") {
			certs[k], _ = os.ReadFile(v)
		}
	}
	step("temporary files", mount("tmpfs", "/mnt", "tmpfs", 0, "mode=755"))
	// Keep the project, its private home and the language tools at hand; everything else a person owns is hidden.
	user := filepath.Dir(os.Getenv("RUSTUP_HOME"))
	keep := []string{dir, home}
	for _, x := range []string{".bun", ".local/bin", ".local/lib", ".local/share/uv", ".local/share/pnpm", ".cargo/bin", ".rustup", ".nvm", ".volta", ".pyenv", ".rbenv", ".asdf", ".sdkman", "go/bin", "sdk"} {
		if st, err := os.Stat(filepath.Join(user, x)); err == nil && st.IsDir() {
			keep = append(keep, filepath.Join(user, x))
		}
	}
	for i, k := range keep {
		at := fmt.Sprint("/mnt/k", i)
		step("temporary files", os.Mkdir(at, 0o755))
		step("keep "+k, mount(k, at, "", msBind|msRec, ""))
	}
	step("read-only system", setAttr("/", 1, 0, true))
	step("temporary files", setAttr("/mnt", 0, 1, false))
	step("project", setAttr("/mnt/k0", 0, 1, true))
	step("home", setAttr("/mnt/k1", 0, 1, true))
	for _, h := range []string{"/home", "/root", user, "/tmp", "/var/tmp", "/srv", "/media", "/run", "/dev/shm"} {
		if st, err := os.Stat(h); err == nil && st.IsDir() && h != "/" && h != "." {
			step("hide "+h, mount("tmpfs", h, "tmpfs", 0, "mode=1777"))
		}
	}
	for i, k := range keep {
		step("keep "+k, os.MkdirAll(k, 0o755))
		step("keep "+k, mount(fmt.Sprint("/mnt/k", i), k, "", msBind|msRec, ""))
	}
	step("processes", mount("proc", "/proc", "proc", 0, ""))
	for k, b := range certs {
		at := "/mnt/" + strings.ToLower(k) + ".pem"
		if len(b) > 0 && os.WriteFile(at, b, 0o644) == nil {
			_ = os.Setenv(k, at)
		}
	}
	if os.Chdir(dir) != nil {
		fatal("seal: no folder %s", dir)
	}
	_ = loopbackUp()
	c := exec.Command("sh", "-c", command)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	err := c.Run()
	var x *exec.ExitError
	if errors.As(err, &x) {
		os.Exit(max(1, x.ExitCode()))
	}
	if err != nil {
		fatal("%v", err)
	}
	os.Exit(0)
}
