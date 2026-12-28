package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// check goes from a link to a verdict: fetch, look, install, find a way to pay, test.

// fetchedMark is a file in a fetched package that says where it came from. Its presence also means "not a repository".
const fetchedMark = ".pays-once-package"

type origin struct {
	Kind    string `json:"kind"` // git, npm, pypi, dir
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	URL     string `json:"url,omitempty"`
}

func (o origin) String() string {
	if o.Version != "" {
		return o.Name + " " + o.Version
	}
	return o.Name
}

var (
	npmName  = regexp.MustCompile(`^(@[a-z0-9~-][\w.~-]*/)?[a-z0-9~-][\w.~-]*$`)
	pypiName = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
	ownRepo  = regexp.MustCompile(`^[\w-][\w.-]*/[\w-][\w.-]*$`)
	client   = &http.Client{Timeout: 3 * time.Minute}
)

const mostBytes = 300 << 20

func cacheFolder() (string, error) {
	c, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	c = filepath.Join(c, "pays-once", "projects")
	return c, os.MkdirAll(c, 0o755)
}

// fetch brings the project to this computer and returns its folder. Nothing of it is run.
func fetch(what, sub string, fresh bool) (dir string, from origin, err error) {
	if st, e := os.Stat(what); e == nil && st.IsDir() {
		dir, err = folder([]string{filepath.Join(what, sub)})
		return dir, origin{Kind: "dir", Name: filepath.Base(dir)}, err
	}
	cache, err := cacheFolder()
	if err != nil {
		return "", from, err
	}
	at := func(name string) string {
		return filepath.Join(cache, strings.Trim(regexp.MustCompile(`[^\w.@-]+`).ReplaceAllString(name, "-"), "-."))
	}
	if kind, spec, ok := strings.Cut(what, ":"); ok && (kind == "npm" || kind == "pypi") {
		name, ver := spec, ""
		if i := strings.LastIndex(spec, "@"); i > 0 {
			name, ver = spec[:i], spec[i+1:]
		} else if n, v, found := strings.Cut(spec, "=="); found {
			name, ver = n, v
		}
		if kind == "npm" && !npmName.MatchString(name) || kind == "pypi" && !pypiName.MatchString(name) || ver != "" && !regexp.MustCompile(`^[\w.+-]+$`).MatchString(ver) {
			return "", from, fmt.Errorf("%q is not a package name", spec)
		}
		get := npmPackage
		if kind == "pypi" {
			get = pypiPackage
		}
		link, ver, sum, err := get(name, ver)
		if err != nil {
			return "", from, err
		}
		from = origin{kind, name, ver, link}
		dir = at(kind + "-" + name + "-" + ver)
		if _, err := os.Stat(filepath.Join(dir, fetchedMark)); err != nil || fresh {
			_ = os.RemoveAll(dir)
			b, err := download(link)
			if err != nil {
				return "", from, err
			}
			if err := sum(b); err != nil {
				return "", from, fmt.Errorf("%s: %w", link, err)
			}
			if err := unarchive(link, b, dir); err != nil {
				return "", from, err
			}
			if kind == "npm" {
				asInstalled(filepath.Join(dir, "package.json"))
			}
			if err := writeJSON(filepath.Join(dir, fetchedMark), from); err != nil {
				return "", from, err
			}
		}
		dir, err = folder([]string{filepath.Join(dir, sub)})
		return dir, from, err
	}
	link, ref := what, ""
	if ownRepo.MatchString(strings.SplitN(what, "#", 2)[0]) {
		link = "https://github.com/" + what
	}
	if l, r, ok := strings.Cut(link, "#"); ok {
		link, ref = l, r
	}
	if m := regexp.MustCompile(`^(https://(?:www\.)?github\.com/[\w.-]+/[\w.-]+)/tree/([^/]+)(?:/(.+))?$`).FindStringSubmatch(strings.TrimRight(link, "/")); m != nil {
		link, ref = m[1], m[2]
		if sub == "" {
			sub = m[3]
		}
	}
	if !regexp.MustCompile(`^(https://|ssh://git@|git@[\w.-]+:)[\w.@:/~+-]+$`).MatchString(link) {
		return "", from, fmt.Errorf("%q is not a folder, an https:// or git@ address, owner/repository, npm:package or pypi:package", what)
	}
	if ref != "" && !regexp.MustCompile(`^[\w][\w./-]*$`).MatchString(ref) {
		return "", from, fmt.Errorf("%q is not a branch, a tag or a commit", ref)
	}
	name := strings.TrimSuffix(regexp.MustCompile(`^(https://|ssh://git@|git@)`).ReplaceAllString(link, ""), ".git")
	from = origin{Kind: "git", Name: strings.TrimPrefix(name, "github.com/"), URL: link}
	dir = at(name + "-" + ref)
	git := func(args ...string) (string, error) {
		// No hooks, no filters, no submodules, no strange transports: a clone must not run anything.
		c := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=never", "-c", "core.fsmonitor=false", "-c", "core.symlinks=true"}, args...)...)
		c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1")
		out, err := c.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git: %w: %s", err, lastLines(string(out), 4))
		}
		return strings.TrimSpace(string(out)), nil
	}
	if ref == "" {
		ref = "HEAD"
	}
	head := ""
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil && !fresh {
		have, _ := git("-C", dir, "rev-parse", "HEAD")
		if now, err := git("ls-remote", "--", link, ref); err == nil && have != "" && strings.HasPrefix(now, have) || strings.HasPrefix(have, ref) {
			head = have
		}
	}
	if head == "" {
		_ = os.RemoveAll(dir)
		if _, err = git("init", "-q", dir); err == nil {
			if _, err = git("-C", dir, "fetch", "-q", "--depth", "1", "--no-tags", "--no-recurse-submodules", "--", link, ref); err == nil {
				_, err = git("-C", dir, "checkout", "-q", "--detach", "FETCH_HEAD")
			}
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			return "", from, err
		}
		head, _ = git("-C", dir, "rev-parse", "HEAD")
	}
	from.Version = head[:min(12, len(head))]
	dir, err = folder([]string{filepath.Join(dir, sub)})
	return dir, from, err
}

// asInstalled changes the package.json of a fetched package so that npm installs what its users get: its dependencies and
// the peers it asks for, and not what only its developers need.
func asInstalled(file string) {
	b, err := os.ReadFile(file)
	var j map[string]any
	if err != nil || json.Unmarshal(b, &j) != nil {
		return
	}
	deps, _ := j["dependencies"].(map[string]any)
	if deps == nil {
		deps = map[string]any{}
	}
	peers, _ := j["peerDependencies"].(map[string]any)
	meta, _ := j["peerDependenciesMeta"].(map[string]any)
	for k, v := range peers {
		m, _ := meta[k].(map[string]any)
		if deps[k] == nil && m["optional"] != true {
			deps[k] = v
		}
	}
	j["dependencies"] = deps
	for _, k := range []string{"devDependencies", "peerDependencies", "peerDependenciesMeta", "overrides", "workspaces"} {
		delete(j, k)
	}
	_ = writeJSON(file, j)
}

// day finds out when this version was published, or when the last commit was made.
func (o origin) day(dir string) func() string {
	return func() string {
		at := ""
		switch o.Kind {
		case "npm":
			var j struct{ Time map[string]string }
			_ = getJSON("https://registry.npmjs.org/"+strings.ReplaceAll(o.Name, "/", "%2f"), &j)
			at = j.Time[o.Version]
		case "pypi":
			var j struct {
				URLs []struct {
					At string `json:"upload_time_iso_8601"`
				} `json:"urls"`
			}
			if getJSON("https://pypi.org/pypi/"+o.Name+"/"+o.Version+"/json", &j) == nil && len(j.URLs) > 0 {
				at = j.URLs[0].At
			}
		case "git":
			b, _ := exec.Command("git", "-C", dir, "log", "-1", "--format=%cI").Output()
			at = strings.TrimSpace(string(b))
		}
		t, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return ""
		}
		return t.Add(48 * time.Hour).UTC().Format("2006-01-02")
	}
}

func getJSON(link string, v any) error {
	r, err := client.Get(link)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode == 404 {
		return fmt.Errorf("%s does not exist", link)
	}
	if r.StatusCode != 200 {
		return fmt.Errorf("%s answered %s", link, r.Status)
	}
	return json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(v)
}

func download(link string) ([]byte, error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("%q is not an https address", link)
	}
	r, err := client.Get(link)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("%s answered %s", link, r.Status)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, mostBytes+1))
	if len(b) > mostBytes {
		return nil, errors.New("the package is larger than 300 MB")
	}
	return b, err
}

func npmPackage(name, ver string) (link, version string, sum func([]byte) error, err error) {
	var j struct {
		Version string `json:"version"`
		Dist    struct {
			Tarball   string `json:"tarball"`
			Integrity string `json:"integrity"`
		} `json:"dist"`
	}
	if ver == "" {
		ver = "latest"
	}
	if err = getJSON("https://registry.npmjs.org/"+strings.ReplaceAll(name, "/", "%2f")+"/"+ver, &j); err != nil {
		return
	}
	return j.Dist.Tarball, j.Version, func(b []byte) error {
		want, ok := strings.CutPrefix(strings.Fields(j.Dist.Integrity + " none")[0], "sha512-")
		if h := sha512.Sum512(b); ok && base64.StdEncoding.EncodeToString(h[:]) != want {
			return errors.New("the file does not match the checksum in the registry")
		}
		return nil
	}, nil
}

func pypiPackage(name, ver string) (link, version string, sum func([]byte) error, err error) {
	var j struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
		URLs []struct {
			File    string `json:"filename"`
			Kind    string `json:"packagetype"`
			URL     string `json:"url"`
			Digests struct {
				SHA256 string `json:"sha256"`
			} `json:"digests"`
		} `json:"urls"`
	}
	at := "https://pypi.org/pypi/" + name + "/json"
	if ver != "" {
		at = "https://pypi.org/pypi/" + name + "/" + ver + "/json"
	}
	if err = getJSON(at, &j); err != nil {
		return
	}
	best, score := -1, 0
	for i, u := range j.URLs {
		s := 0
		switch {
		case strings.HasSuffix(u.File, "-none-any.whl"):
			s = 3
		case u.Kind == "bdist_wheel" && strings.Contains(u.File, "linux") && strings.Contains(u.File, "x86_64"):
			s = 2
		case u.Kind == "sdist" && (strings.HasSuffix(u.File, ".tar.gz") || strings.HasSuffix(u.File, ".zip")):
			s = 1
		}
		if s > score {
			best, score = i, s
		}
	}
	if best < 0 {
		return "", "", nil, fmt.Errorf("%s %s has no file that can be read here", name, j.Info.Version)
	}
	u := j.URLs[best]
	return u.URL, j.Info.Version, func(b []byte) error {
		if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != u.Digests.SHA256 {
			return errors.New("the file does not match the checksum in the registry")
		}
		return nil
	}, nil
}

// unarchive writes the files of a package into dir. Links and paths that lead outside are left out.
func unarchive(name string, b []byte, dir string) error {
	total := int64(0)
	put := func(file string, r io.Reader) error {
		file = filepath.Clean(filepath.FromSlash(file))
		if !filepath.IsLocal(file) {
			return nil
		}
		at := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(at, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, io.LimitReader(r, mostBytes))
		if total += n; total > 4*mostBytes {
			err = errors.New("the package is too large when unpacked")
		}
		return errors.Join(err, f.Close())
	}
	if strings.HasSuffix(name, ".whl") || strings.HasSuffix(name, ".zip") {
		z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			return err
		}
		for _, f := range z.File {
			if !f.Mode().IsRegular() {
				continue
			}
			r, err := f.Open()
			if err != nil {
				return err
			}
			err = put(f.Name, r)
			r.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	g, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	for t := tar.NewReader(g); ; {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		_, file, ok := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/") // npm and sdists put everything into one folder
		if !ok {
			continue
		}
		if err := put(file, t); err != nil {
			return err
		}
	}
}

// Checked is the report of check: the worst report at the top level, and every other one under "targets".
type Checked struct {
	*Report
	Source  origin    `json:"source"`
	Folder  string    `json:"folder"`
	Chosen  string    `json:"chosen,omitempty"` // what was tested and what was assumed, in words
	Next    string    `json:"next,omitempty"`
	Targets []*Report `json:"targets,omitempty"`
}

func checkCommand(args []string) int {
	fl := flag.NewFlagSet("check", flag.ExitOnError)
	jsonOut := fl.String("json", "", "write the report as JSON")
	replays := fl.String("replays", "", "write one replay file per finding into this folder")
	workers := fl.Int("workers", 0, "histories at the same time")
	deep := fl.Int("deep", 120, "how many histories with two faults")
	confirm := fl.Int("confirm", 10, "how often a finding must repeat before it is reported")
	minutes := fl.Int("minutes", 15, "the most time for the whole check")
	sub := fl.String("path", "", "the folder inside the repository")
	fresh := fl.Bool("fresh", false, "fetch again")
	again := fl.Bool("init", false, "look for new ways to pay even if there is a pays-once.json")
	ai := fl.Bool("ai", false, "if nothing pays, let Claude write pays-once.json (needs ANTHROPIC_API_KEY)")
	quiet := fl.Bool("quiet", false, "print only the verdict")
	if err := fl.Parse(args); err != nil || fl.NArg() < 1 {
		fmt.Fprint(os.Stderr, "pays-once check [flags] LINK\nLINK is a git address, owner/repository, npm:package, pypi:package or a folder.\n")
		return 2
	}
	what := fl.Arg(0)
	if fl.NArg() > 1 { // flags may also stand behind the link
		_ = fl.Parse(fl.Args()[1:])
	}
	t0 := time.Now()
	end := t0.Add(time.Duration(*minutes) * time.Minute)
	say := func(f string, a ...any) {
		if !*quiet {
			fmt.Fprintf(os.Stderr, "%6.1fs  %s\n", time.Since(t0).Seconds(), fmt.Sprintf(f, a...))
		}
	}
	say("Fetching %s", what)
	dir, from, err := fetch(what, *sub, *fresh)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Could not fetch it: "+err.Error())
		return 2
	}
	out := &Checked{Source: from, Folder: dir}
	install := func(dir, s string) error {
		if from.Kind == "dir" { // your own folder: as in run
			return setup(dir, &Config{Setup: []string{s}})
		}
		return sealed(dir, s, io.Discard)
	}
	files := configs(dir)
	if *again || from.Kind != "dir" && from.Kind != "git" {
		files = nil
	}
	if len(files) == 0 {
		name := ""
		if from.Kind != "dir" {
			name = from.String()
		}
		p, good, err := search(dir, name, *workers, time.Until(end)/2, say, from.day(dir), install)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		dir, out.Folder = p.dir, p.dir
		if len(good) == 0 && *ai && aiInit(dir, 40, say) == 0 {
			files = []string{configName}
		} else if len(good) == 0 {
			why, next := p.blocked()
			out.Next = next
			out.Report = &Report{Tool: "pays-once", Version: version, Project: p.name, Commit: commitOf(dir), Date: time.Now().UTC().Format("2006-01-02"), Verdict: NoVerdict, Reason: why, Findings: []*Finding{}, Coverage: map[string]int{}, Histories: p.tries, Seconds: float64(int(time.Since(t0).Seconds()*10)) / 10, Notes: p.notes}
		} else {
			if files, err = p.save(good); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
			out.Chosen = p.explain(good)
			if !*quiet {
				fmt.Fprintln(os.Stderr, "\n"+indent(out.Chosen, "  ")+"\n")
			}
		}
	} else {
		out.Chosen = "The project's own " + strings.Join(files, ", ") + "."
		say("Using the project's own %s", strings.Join(files, ", "))
		done := map[string]bool{}
		for _, f := range files {
			c, err := readConfigFile(dir, f)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
			for _, s := range c.Setup {
				if !done[s] {
					done[s] = true
					say("setup: %s", s)
					if err := install(dir, s); err != nil {
						fmt.Fprintf(os.Stderr, "setup command failed: %s: %v\n", s, err)
						return 2
					}
				}
			}
		}
	}
	for i, f := range files {
		c, err := readConfigFile(dir, f)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if i > 0 && time.Now().After(end) {
			out.Notes = append(out.Notes, fmt.Sprintf("The time was up after %d of %d. Not tested: %s.", i, len(files), strings.Join(files[i:], ", ")))
			break
		}
		say("Testing %s", c.Name)
		r, err := test(dir, c, Options{Deep: *deep, Confirm: *confirm, Workers: *workers, Say: say})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if len(files) > 1 {
			say("%s: %s", c.Name, r.Verdict)
			out.Targets = append(out.Targets, r)
		}
		if out.Report == nil {
			first := *r
			out.Report = &first
			if len(files) > 1 {
				first.Project = cmp.Or(strings.TrimSuffix(c.Name, regexp.MustCompile(` \([^()]*\)$`).FindString(c.Name)), c.Name)
			}
			continue
		}
		out.add(r)
	}
	out.Seconds = float64(int(time.Since(t0).Seconds()*10)) / 10
	if *jsonOut != "" {
		if err := writeJSON(*jsonOut, out); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	if *replays != "" {
		_ = os.MkdirAll(*replays, 0o755)
		for i, f := range out.Findings {
			_ = writeJSON(filepath.Join(*replays, fmt.Sprintf("%s-%d.replay.json", strings.ToLower(f.Verdict), i+1)), f.Replay)
		}
	}
	fmt.Print(out.Text(*quiet))
	for _, r := range out.Targets {
		fmt.Printf("  %-22s %s\n", r.Verdict, r.Project)
	}
	if out.Next != "" {
		fmt.Printf("Next: %s\n", out.Next)
	}
	if !*quiet {
		fmt.Printf("Folder: %s\n", dir)
	}
	switch out.Verdict {
	case PaysOnce:
		return 0
	case NoVerdict:
		return 2
	}
	return 1
}

// add puts another target's report into the one that is shown first. The worst verdict counts.
func (c *Checked) add(r *Report) {
	bad := func(v string) int {
		return slices.Index([]string{PaysOnce, NoVerdict, LosesPayment, PaysTwiceOnRepeat, PaysTwice}, v)
	}
	if bad(r.Verdict) > bad(c.Verdict) {
		c.Verdict, c.Reason, c.Log = r.Verdict, r.Reason, r.Log
	}
	for _, f := range r.Findings {
		x := *f
		x.Title += " in " + r.Project
		c.Findings = append(c.Findings, &x)
	}
	c.Clean = append(slices.Clone(c.Clean), r.Clean...)
	c.Histories, c.Moments = c.Histories+r.Histories, c.Moments+r.Moments
	all := map[string]int{}
	for _, m := range []map[string]int{c.Coverage, r.Coverage} {
		for k, n := range m {
			all[k] += n
		}
	}
	c.Coverage = all
	for _, n := range r.Notes {
		c.Notes = append(c.Notes, r.Project+": "+n)
	}
	slices.SortStableFunc(c.Findings, func(a, b *Finding) int { return severity(a.Verdict) - severity(b.Verdict) })
}

// configs are the project's own files: pays-once.json first, then pays-once.NAME.json.
func configs(dir string) []string {
	found, _ := filepath.Glob(filepath.Join(dir, "pays-once*.json"))
	out := []string{}
	for _, f := range found {
		if b := filepath.Base(f); b == configName {
			out = append([]string{b}, out...)
		} else if regexp.MustCompile(`^pays-once\.[\w-]+\.json$`).MatchString(b) {
			out = append(out, b)
		}
	}
	return out
}
