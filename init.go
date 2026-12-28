package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stetenterprises-bot/pays-once/sim"
)

// init looks at a project, writes down several ways to make it pay, tries them one after the other inside the sandbox
// and keeps those that do. It never guesses a verdict: when nothing pays, it says what is missing.

type source struct {
	name, text string
	test       bool // a test, an example or a document: good for hints, not an entry point
}

type packageJSON struct {
	Name            string            `json:"name"`
	Main            string            `json:"main"`
	Module          string            `json:"module"`
	Type            string            `json:"type"`
	Bin             json.RawMessage   `json:"bin"`
	Exports         any               `json:"exports"`
	Types           string            `json:"types"`
	Scripts         map[string]string `json:"scripts"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
	Workspaces      any               `json:"workspaces"`
}

type project struct {
	dir, name string
	src       []source
	pkg       *packageJSON
	langs     []string
	deps      map[string]bool
	provider  string   // the stand-in this code talks to most
	providers []string // all of them
	others    []string // payment companies without a stand-in
	sites     []site   // lines that ask for money
	env       []string // variables the code reads
	services  []string
	migrate   string
	mcp       bool
	pay       *regexp.Regexp
	setup     []string
	did       []string // what the setup installs, for the report
	before    string   // install dependencies as they were on this day
	notes     []string
	harmless  string // why nothing here moves money

	typed   string // see types()
	classes map[string]bool
	lab     *Lab
	mu      sync.Mutex
	learned map[string]string // environment that failed runs asked for
	last    *attempt          // the most telling failure
	tries   int
	until   time.Time
	say     func(string, ...any)
}

// candidate is one way to make the project pay.
type candidate struct {
	c       *Config
	what    string   // "the tool create_refund", for people
	label   string   // a short name for files
	assumed []string // what a person should check
	own     int      // how much of the project's own logic it runs; more is better
	rank    int      // among ways to call the same thing: 0 is tried first
	shown   bool     // the documents show this call
	files   map[string]string
}

type attempt struct {
	cand *candidate
	out  *Outcome
	paid int
}

var deadDirs = map[string]bool{"node_modules": true, ".git": true, "vendor": true, ".venv": true, "venv": true, "target": true, "__pycache__": true, ".next": true, "coverage": true, "tmp": true, ".pays-once": true, "site-packages": true, ".yarn": true}
var testPath = regexp.MustCompile(`(?i)(^|/)(tests?|__tests__|specs?|e2e|examples?|docs?|fixtures|mocks?|benchmarks?|stories|testdata)/|[._-](test|spec|stories)\.\w+$|(^|/)(test_|conftest)[^/]*\.py$|_test\.go$|\.d\.[mc]?ts$|\.md$`)
var alsoRead = regexp.MustCompile(`(?i)(\.md|\.prisma|\.sql|\.toml|\.ya?ml|\.env\.(example|sample|template|dist)|\.example|requirements[^/]*\.txt|Procfile|Gemfile|\.php|\.d\.[mc]?ts|entry_points\.txt|METADATA)$`)

var otherCompanies = regexp.MustCompile(`(?i)api\.(mollie|razorpay|paystack|flutterwave|gocardless|wise|transferwise|adyen|checkout|mercadopago|xendit|paymongo|omise|midtrans|airwallex|circle|dodopayments|lemonsqueezy|paddle|payoneer|dwolla|plaid|monnify|cashfree|chargebee|recurly|asaas|pagar|tilled|moderntreasury|column|increase|unit)\.\w+|connect\.squareup(sandbox)?\.com|api\.braintreegateway\.com`)

func payPattern() *regexp.Regexp {
	parts := []string{`create_?(refund|transfer|payout|charge|payment)|send_?(payout|payment|money)|(PaymentIntent|Charge|Refund|Transfer|Payout)s?\.(create|confirm|capture)`}
	for _, m := range payCalls {
		for _, re := range m {
			parts = append(parts, re.String())
		}
	}
	sort.Strings(parts)
	return regexp.MustCompile("(?:" + strings.Join(parts, ")|(?:") + ")")
}

func readProject(dir string) (*project, error) {
	p := &project{dir: dir, name: filepath.Base(dir), deps: map[string]bool{}, learned: map[string]string{}, pay: payPattern(), say: func(string, ...any) {}}
	size := 0
	err := filepath.WalkDir(dir, func(at string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if deadDirs[d.Name()] && at != dir {
				return filepath.SkipDir
			}
			return nil
		}
		name := filepath.ToSlash(must(filepath.Rel(dir, at)))
		base := filepath.Base(name)
		if strings.HasPrefix(base, "pays-once.") || !(codeFile.MatchString(name) || alsoRead.MatchString(name)) || strings.HasSuffix(base, ".min.js") || len(p.src) > 6000 || size > 60<<20 {
			return nil
		}
		st, err := d.Info()
		if err != nil || !st.Mode().IsRegular() || st.Size() > 4<<20 {
			return nil
		}
		b, err := os.ReadFile(at)
		if err != nil {
			return nil
		}
		size += len(b)
		p.src = append(p.src, source{name, string(b), testPath.MatchString(name) || !codeFile.MatchString(name)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	p.read()
	return p, nil
}

func (p *project) has(name string) bool {
	_, err := os.Stat(filepath.Join(p.dir, name))
	return err == nil
}

func (p *project) text(name string) string {
	b, _ := os.ReadFile(filepath.Join(p.dir, name))
	return string(b)
}

var envReads = []*regexp.Regexp{
	regexp.MustCompile(`process\.env\??\.([A-Z][A-Z0-9_]{2,})`), regexp.MustCompile(`process\.env\[['"]([A-Z][A-Z0-9_]{2,})['"]\]`), regexp.MustCompile(`(?:os\.environ(?:\.get)?[\[(]|os\.getenv\(|os\.Getenv\(|os\.LookupEnv\(|getenv\(|ENV\[|ENV\.fetch\(|[^\w]env\(|env::var\()\s*['"]([A-Z][A-Z0-9_]{2,})['"]`),
	regexp.MustCompile(`(?:Bun\.env|import\.meta\.env|\benv)\.([A-Z][A-Z0-9_]{3,})`), regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]{3,})\s*:\s*z\.`),
}
var envLine = regexp.MustCompile(`(?m)^\s*(?:export\s+)?([A-Z][A-Z0-9_]{2,})=(.*)$`)

func (p *project) read() {
	if b, err := os.ReadFile(filepath.Join(p.dir, "package.json")); err == nil {
		var j packageJSON
		if json.Unmarshal(b, &j) == nil {
			p.pkg = &j
			if j.Name != "" {
				p.name = j.Name
			}
			for _, m := range []map[string]string{j.Dependencies, j.DevDependencies} {
				for k := range m {
					p.deps[k] = true
				}
			}
		}
	}
	langs, reads, hosts, others := map[string]int{}, map[string]bool{}, map[string]int{}, map[string]bool{}
	for _, s := range p.src {
		ext := filepath.Ext(s.name)
		lang := map[string]string{".js": "node", ".mjs": "node", ".cjs": "node", ".ts": "node", ".mts": "node", ".cts": "node", ".tsx": "node", ".jsx": "node", ".py": "python", ".go": "go", ".php": "php", ".rb": "ruby", ".rs": "rust"}[ext]
		if !s.test {
			langs[lang]++
			for _, re := range envReads {
				for _, m := range re.FindAllStringSubmatch(s.text, -1) {
					reads[m[1]] = true
				}
			}
			for name, m := range payCalls {
				for _, re := range m {
					hosts[name] += len(re.FindAllStringIndex(s.text, 200)) * map[bool]int{true: 20, false: 1}[name == "stripe"]
				}
			}
			for i, l := range strings.Split(s.text, "\n") {
				if t := strings.TrimSpace(l); len(p.sites) < 400 && len(l) < 2000 && p.pay.MatchString(l) && !strings.HasPrefix(t, "//") && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "*") {
					p.sites = append(p.sites, site{s.name, i + 1, t})
				}
			}
			for _, m := range otherCompanies.FindAllStringSubmatch(s.text, 20) {
				others[strings.ToLower(sim.First(m[1], "square"))] = true
			}
			for _, sp := range sim.All {
				for _, h := range sp.Hosts() {
					if strings.Contains(s.text, h) {
						hosts[sp.Name()] += 200
					}
				}
			}
		}
		if strings.Contains(filepath.Base(s.name), ".env") {
			for _, m := range envLine.FindAllStringSubmatch(s.text, -1) {
				reads[m[1]] = true
			}
		}
	}
	delete(langs, "")
	p.langs = sorted(langs)
	sort.SliceStable(p.langs, func(i, j int) bool { return langs[p.langs[i]] > langs[p.langs[j]] })
	if p.pkg == nil {
		p.langs = slices.DeleteFunc(p.langs, func(l string) bool { return l == "node" && len(langs) > 1 })
	}
	p.env, p.others = sorted(reads), sorted(others)
	all := p.everything()
	for name, re := range map[string]string{"stripe": `(?i)\bstripe\b`, "paypal": `(?i)paypal`, "coinbase": `(?i)coinbase|cdp-sdk`, "bridge": `bridge\.xyz`} {
		if sim.Named(name) != nil && hosts[name] > 0 && regexp.MustCompile(re).MatchString(all) {
			p.providers = append(p.providers, name)
		}
	}
	sort.SliceStable(p.providers, func(i, j int) bool {
		a, b := p.providers[i], p.providers[j]
		return hosts[a] > hosts[b] || hosts[a] == hosts[b] && a < b
	})
	if len(p.providers) > 0 {
		p.provider = p.providers[0]
	}
	if p.provider == "" { // the payment code may lie in a dependency
		for _, x := range standins() {
			if strings.Contains(strings.ToLower(p.name+" "+strings.Join(sorted(p.deps), " ")+" "+p.text("requirements.txt")), x) {
				p.provider = x
			}
		}
	}
	manifest := ""
	for _, s := range p.src {
		if b := filepath.Base(s.name); strings.Contains(b, "requirements") || b == "pyproject.toml" || b == "METADATA" || b == "Gemfile" || strings.HasSuffix(b, ".prisma") || strings.HasPrefix(b, "docker-compose") || strings.HasPrefix(b, "compose.") {
			manifest += strings.ToLower(s.text) + "\n"
		}
	}
	manifest += strings.ToLower(p.text("go.mod") + p.text("composer.json"))
	dep := func(names ...string) bool {
		for _, n := range names {
			if p.deps[n] {
				return true
			}
		}
		return false
	}
	code := regexp.MustCompile(`from ['"]?@modelcontextprotocol|require\(['"]@modelcontextprotocol|from mcp[. ]|import mcp\b|from fastmcp|FastMCP\(|mark3labs/mcp-go|modelcontextprotocol/go-sdk|"method":\s*"tools/list"|['"]tools/list['"]`)
	p.mcp = dep("@modelcontextprotocol/sdk", "@modelcontextprotocol/server", "fastmcp") || code.MatchString(p.code())
	if dep("pg", "postgres", "@neondatabase/serverless", "pg-boss", "@prisma/adapter-pg") || regexp.MustCompile(`psycopg|asyncpg|provider\s*=\s*"postgres|image:\s*['"]?postgres|jackc/pgx|lib/pq|gem ['"]pg['"]`).MatchString(manifest) {
		p.services = append(p.services, "postgres")
	} else if dep("mysql", "mysql2") || regexp.MustCompile(`pymysql|mysqlclient|provider\s*=\s*"mysql|image:\s*['"]?(mysql|mariadb)|go-sql-driver/mysql|ext-pdo_mysql|gem ['"]mysql2`).MatchString(manifest) {
		p.services = append(p.services, "mysql")
	}
	if dep("ioredis", "redis", "bullmq", "bull", "bee-queue") || regexp.MustCompile(`(?m)^\s*['"]?(redis|celery|rq|dramatiq)\b|go-redis|image:\s*['"]?redis|gem ['"](redis|sidekiq)`).MatchString(manifest) {
		p.services = append(p.services, "redis")
	}
	p.migrate = p.migration()
}

// code is the project's own code in one text; everything adds its documents.
func (p *project) code() string {
	b := strings.Builder{}
	for _, s := range p.src {
		if !s.test {
			b.WriteString(s.text + "\n")
		}
	}
	return b.String()
}

func (p *project) everything() string {
	b := strings.Builder{}
	for _, s := range p.src {
		b.WriteString(s.text + "\n")
	}
	return b.String()
}

func (p *project) lang(l string) bool { return slices.Contains(p.langs, l) }

func (p *project) migration() string {
	if p.pkg != nil {
		for _, k := range []string{"db:migrate", "migrate", "migrate:deploy", "db:push", "migrations", "db:setup"} {
			if p.pkg.Scripts[k] != "" {
				return "npm run --silent " + k
			}
		}
	}
	for _, x := range [][2]string{{"alembic.ini", "alembic upgrade head"}, {"manage.py", "python manage.py migrate --noinput"}, {"artisan", "php artisan migrate --force"}, {"bin/rails", "bundle exec rails db:migrate"}} {
		if p.has(x[0]) {
			return p.pyCommand(x[1])
		}
	}
	for _, s := range []string{"schema.sql", "db/schema.sql", "sql/schema.sql", "database/schema.sql", "init.sql"} {
		if p.has(s) && slices.Contains(p.services, "postgres") {
			return `psql "$DATABASE_URL" -q -v ON_ERROR_STOP=1 -f ` + s
		}
	}
	return ""
}

// pyCommand makes a command use the project's own virtual environment.
func (p *project) pyCommand(c string) string {
	bin, rest, _ := strings.Cut(c, " ")
	if !p.lang("python") || strings.Contains(bin, "/") || slices.Contains([]string{"php", "bundle", "npm", "node"}, bin) {
		return c
	}
	if strings.HasPrefix(bin, "python") {
		bin = "python"
	}
	return strings.TrimSpace(".venv/bin/" + bin + " " + rest)
}

// baseEnv is what a first try needs: the payment provider's keys. Other variables are added when a run asks for them,
// because a made-up value can also switch a feature on.
func (p *project) baseEnv() map[string]string {
	e := map[string]string{}
	for _, n := range p.env {
		u := strings.ToUpper(n)
		for _, sp := range []string{"STRIPE", "PAYPAL", "COINBASE", "CDP", "BRIDGE"} {
			if v := fakeEnv(n); strings.Contains(u, sp) && v != "" {
				e[n] = v
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, v := range p.learned {
		e[k] = v
	}
	return e
}

func (p *project) config(t Trigger) *Config {
	c := &Config{Name: p.name, Setup: p.setup, Trigger: t, Env: p.baseEnv()}
	for _, x := range p.providers {
		if s := seeds(x); s != "" {
			_ = json.Unmarshal([]byte(s), &c.Seed)
		}
	}
	return c
}

func sorted[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// with is the same lab for another configuration.
func (l *Lab) with(c *Config) (*Lab, error) {
	x := &Lab{Dir: l.Dir, Config: c, ca: l.ca, bundles: l.bundles, slots: l.slots, pg: l.pg, bin: l.bin, my: l.my, mybin: l.mybin}
	var err error
	if slices.Contains(c.Services, "postgres") && x.pg == "" {
		x.pg, x.bin, err = postgresTemplate()
	}
	if err == nil && slices.Contains(c.Services, "mysql") && x.my == "" {
		x.my, x.mybin, err = mysqlTemplate()
	}
	if err == nil && slices.Contains(c.Services, "redis") {
		_, err = exec.LookPath("redis-server")
	}
	return x, err
}

func (p *project) once(c *Config) *Outcome {
	if err := c.check(p.dir); err != nil {
		return &Outcome{Error: err.Error()}
	}
	l, err := p.lab.with(c)
	if err != nil {
		return &Outcome{Error: err.Error()}
	}
	p.mu.Lock()
	p.tries++
	p.mu.Unlock()
	return l.Run(Plan{}, true)
}

// try plays one clean history of a candidate and repairs the configuration as long as the output says what is missing.
func (p *project) try(k *candidate) *attempt {
	k.write(p.dir)
	var a *attempt
	for i := 0; i < 5 && time.Now().Before(p.until); i++ {
		o := p.once(k.c)
		a = &attempt{k, o, 0}
		if n := normOf(o).Total; o.Error == "" && n > 0 {
			// A clean run that pays and still answers with an error would be repeated by its caller: that is a wrong
			// setup, and a test built on it would accuse the code of something it does not do.
			if len(o.Attempts) == 1 && o.Attempts[0].OK {
				a.paid = n
				return a
			}
			a.cand.what = strings.TrimSuffix(a.cand.what, " (it paid, but answered with an error)") + " (it paid, but answered with an error)"
		}
		if !p.repair(k, o) {
			break
		}
	}
	for name := range k.files {
		_ = os.Remove(filepath.Join(p.dir, name))
	}
	if a != nil {
		p.mu.Lock()
		if p.last == nil || telling(a) > telling(p.last) {
			p.last = a
		}
		p.mu.Unlock()
	}
	return a
}

// telling ranks failures: one that reached the provider says more than one that did not start.
func telling(a *attempt) int {
	n := a.cand.own
	switch {
	case len(a.out.Calls) > 0:
		n += 1000
	case len(a.out.Unknown) > 0:
		n += 500
	case a.out.Error == "":
		n += 200
	}
	return n
}

var (
	envName    = regexp.MustCompile(`\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b`)
	refusedAt  = regexp.MustCompile(`(?i)(?:127\.0\.0\.1|localhost|::1)[^\n]{0,40}?\b(5432|3306|6379)\b`)
	noTable    = regexp.MustCompile(`(?i)relation "?[\w.]+"? does not exist|no such table|table '?[\w.]+'? doesn't exist`)
	looksUnset = regexp.MustCompile(`(?i)missing|required|not set|undefined|must be|provide|please set|not configured|not found|unset|KeyError|expected|invalid|needs?\b|environment|empty|without`)
)

func (p *project) repair(k *candidate, o *Outcome) bool {
	text := o.Log + "\n" + o.Error
	for _, a := range o.Attempts {
		text += "\n" + a.Answer
	}
	changed := false
	known := map[string]bool{}
	for _, n := range p.env {
		known[n] = true
	}
	if looksUnset.MatchString(text) {
		for _, n := range envName.FindAllString(text, -1) {
			if v := fakeEnv(n); k.c.Env[n] == "" && v != "" && (known[n] || strings.Contains(text, "process.env."+n) || regexp.MustCompile(`KEY|SECRET|TOKEN|_ID$|URL|WEBHOOK|ACCOUNT`).MatchString(n)) && !strings.HasPrefix(n, "ERR_") {
				k.c.Env[n] = v
				p.mu.Lock()
				p.learned[n] = v
				p.mu.Unlock()
				changed = true
			}
		}
	}
	for _, m := range refusedAt.FindAllStringSubmatch(text, -1) {
		s := map[string]string{"5432": "postgres", "3306": "mysql", "6379": "redis"}[m[1]]
		if !slices.Contains(k.c.Services, s) {
			k.c.Services = append(k.c.Services, s)
			changed = true
		}
	}
	if noTable.MatchString(text) && k.c.Prepare == "" && p.migrate != "" {
		k.c.Prepare, changed = p.migrate, true
	}
	return changed
}

// find tries candidates, the ones with the most of the project's own logic first, and keeps what pays.
func (p *project) find(list []*candidate) []*attempt {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.own/10 != b.own/10 {
			return a.own > b.own
		}
		return a.rank < b.rank || a.rank == b.rank && a.own > b.own
	})
	for i := 0; i < len(list); {
		good := []*attempt{}
		seen := map[string]bool{}
		// Every target of the best kind is tried, each with its best arguments first.
		for kind := list[i].own / 10; i < len(list) && list[i].own/10 == kind; {
			j := i
			for j < len(list) && list[j].own/10 == kind && list[j].rank == list[i].rank {
				j++
			}
			got := make([]*attempt, j-i)
			var wg sync.WaitGroup
			for n := i; n < j; n++ {
				if !seen[list[n].label] {
					wg.Add(1)
					go func() { defer wg.Done(); got[n-i] = p.try(list[n]) }()
				}
			}
			wg.Wait()
			for _, a := range got {
				if a == nil || a.paid == 0 {
					continue
				}
				if !seen[a.cand.label] {
					seen[a.cand.label] = true
					good = append(good, a)
				}
			}
			i = j
		}
		if slices.ContainsFunc(good, func(a *attempt) bool { return a.cand.shown }) { // then the other functions are inner parts
			good = slices.DeleteFunc(good, func(a *attempt) bool { return !a.cand.shown })
		}
		if len(good) > 0 {
			for _, a := range good { // another try may have used and removed the same file
				a.cand.write(p.dir)
			}
			return good
		}
	}
	return nil
}

func (k *candidate) write(dir string) {
	for name, text := range k.files {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644)
	}
}

// plan installs what is needed, then looks for ways to pay. install runs one setup command.
func (p *project) plan(workers int, limit time.Duration, install func(string) error) ([]*attempt, error) {
	p.until = time.Now().Add(limit)
	if len(p.sites) == 0 && len(p.providers) == 0 && !(p.mcp && p.provider != "") {
		return nil, nil
	}
	p.dependencies()
	for _, s := range p.setup {
		p.say("setup: %s", s)
		if err := install(s); err != nil {
			p.notes = append(p.notes, "This setup command failed: "+s+": "+lastLines(err.Error(), 6))
			if !strings.Contains(s, "run ") { // a failed build may still leave source that runs
				return nil, nil
			}
		}
	}
	p.until = time.Now().Add(max(limit, time.Minute)) // a slow installation must not eat up the search
	var err error
	if p.lab, err = newLab(p.dir, &Config{}, workers); err != nil {
		return nil, err
	}
	steps := []func() []*candidate{p.httpCandidates, p.commandCandidates, p.driverCandidates}
	if p.mcp {
		steps = append([]func() []*candidate{p.toolCandidates}, steps...)
	}
	for _, step := range steps {
		if time.Now().After(p.until) {
			p.notes = append(p.notes, fmt.Sprintf("The search stopped after %s.", limit))
			break
		}
		list := step()
		if len(list) == 0 {
			continue
		}
		p.say("%d ways to try: %s", len(list), clip(strings.Join(names(list), ", "), 300))
		if good := p.find(list); len(good) > 0 {
			return good, nil
		}
	}
	return nil, nil
}

// manifests are the files that make a folder a project of its own.
var manifests = map[string]bool{"package.json": true, "requirements.txt": true, "pyproject.toml": true, "setup.py": true, "go.mod": true, "composer.json": true, "Gemfile": true, "Cargo.toml": true, "Pipfile": true}

// folders are the project itself and then, for a repository with several parts, the parts that ask for money.
func (p *project) folders() []string {
	out, score := []string{}, map[string]int{}
	_ = filepath.WalkDir(p.dir, func(at string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel := filepath.ToSlash(must(filepath.Rel(p.dir, at)))
		if d.IsDir() {
			if deadDirs[d.Name()] && at != p.dir || strings.Count(rel, "/") > 4 {
				return filepath.SkipDir
			}
			return nil
		}
		f := filepath.ToSlash(filepath.Dir(rel))
		if !manifests[d.Name()] || f == "." || score[f] > 0 {
			return nil
		}
		for _, s := range p.sites {
			if strings.HasPrefix(s.file, f+"/") {
				score[f]++
			}
		}
		if score[f] > 0 && !strings.Contains(f, "client") {
			out = append(out, f)
		}
		return nil
	})
	prefer := func(f string) int { // of the same sample in ten languages, the ones that need the least
		switch {
		case strings.Contains(f, "node"):
			return 2
		case strings.Contains(f, "python"):
			return 1
		}
		return 0
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if prefer(a) != prefer(b) {
			return prefer(a) > prefer(b)
		}
		return score[a] > score[b]
	})
	if len(out) > 4 {
		out = out[:4]
	}
	for m := range manifests {
		if p.has(m) || len(out) == 0 {
			return append([]string{"."}, out...)
		}
	}
	return append(out, ".")
}

// search looks for a way to pay in the project and then in its parts. It returns the part that it chose, or the first one.
// written is the day the code was published, for a project that no longer works with the newest dependencies.
func search(dir, name string, workers int, limit time.Duration, say func(string, ...any), written func() string, install func(dir, cmd string) error) (*project, []*attempt, error) {
	first, err := readProject(dir)
	if err != nil {
		return nil, nil, err
	}
	end := time.Now().Add(limit)
	var best *project
	for i, f := range first.folders() {
		p := first
		if f != "." {
			if p, err = readProject(filepath.Join(dir, f)); err != nil {
				return nil, nil, err
			}
		}
		if p.say = say; f != "." {
			say("Looking into the folder %s", f)
		}
		if name != "" {
			p.name = name
			if f != "." {
				p.name += " " + f
			}
		}
		p.introduce()
		good, err := p.plan(workers, time.Until(end)/time.Duration(max(1, 3-i)), func(s string) error { return install(p.dir, s) })
		if day := ""; err == nil && len(good) == 0 && p.outdated() {
			if day = written(); day != "" {
				say("It does not work with today's dependencies. Trying those of %s", day)
				for _, x := range []string{"node_modules", ".venv", "package-lock.json"} {
					_ = os.RemoveAll(filepath.Join(p.dir, x))
				}
				old, e := readProject(p.dir)
				if e != nil {
					return nil, nil, e
				}
				old.name, old.say, old.before = p.name, say, day
				if good, err = old.plan(workers, time.Until(end)/2, func(s string) error { return install(p.dir, s) }); len(good) > 0 {
					old.notes = append(old.notes, "It does not start with today's versions of its dependencies, so those of "+day+", when it was published, were installed.")
				}
				p = old
			}
		}
		if err != nil || len(good) > 0 {
			return p, good, err
		}
		if best == nil || best.last == nil && p.last != nil || best.last != nil && p.last != nil && telling(p.last) > telling(best.last) {
			best = p
		}
		if time.Until(end) < 10*time.Second {
			break
		}
	}
	return best, nil, nil
}

var brokenDeps = regexp.MustCompile(`(?i)AttributeError|ImportError|cannot import name|is not a function|is not a constructor|does not provide an export|ERR_REQUIRE_ESM|ERR_PACKAGE_PATH_NOT_EXPORTED|unexpected keyword argument`)

// outdated says that the best try ended the way old code does when its dependencies have moved on.
func (p *project) outdated() bool {
	return p.before == "" && p.last != nil && brokenDeps.MatchString(p.last.out.Log)
}

func names(list []*candidate) []string {
	out := []string{}
	for _, k := range list {
		if !slices.Contains(out, k.what) {
			out = append(out, k.what)
		}
	}
	return out
}

// blocked says why there is no verdict and what to do next.
func (p *project) blocked() (reason, next string) {
	prompt := "Run `pays-once init --prompt`, give the text to your coding agent, and let it write pays-once.json."
	switch {
	case len(p.src) == 0:
		return "There is no source code here that this tool can read.", "Point it at the folder that has the payment code."
	case p.last == nil && len(p.providers) == 0 && len(p.others) > 0:
		return fmt.Sprintf("The payment calls go to %s. There is no stand-in for that yet.", strings.Join(p.others, ", ")), "The test knows " + strings.Join(standins(), ", ") + `. Another provider can be described under "stand_ins" in pays-once.json, from its own documentation. ` + prompt
	case p.last == nil && len(p.sites) == 0 && len(p.providers) == 0 && regexp.MustCompile(`(?i)checkout\.sessions?\.create|payment_?links?\.create|checkout/sessions`).MatchString(p.code()):
		return "This project only opens the provider's own payment page. The customer pays there, and the code itself never asks for money.", "There is nothing here that a crash could pay twice. If the code gives refunds or pays sellers somewhere else, test that part."
	case p.last == nil && len(p.sites) == 0 && len(p.providers) == 0:
		return "No call to a payment provider was found in the code.", "If the payment is made by another service or a private package, test that one. Stand-ins exist for " + strings.Join(standins(), ", ") + "; others can be described in pays-once.json."
	}
	for _, n := range p.notes {
		if strings.HasPrefix(n, "This setup command failed") {
			return n, "Fix the setup, then run the same command again. " + prompt
		}
	}
	where := ""
	if len(p.sites) > 0 {
		where = fmt.Sprintf(" Payment code was found, for example at %s:%d.", p.sites[0].file, p.sites[0].line)
	}
	a := p.last
	if p.harmless != "" && (a == nil || len(a.out.Calls) == 0) {
		return p.harmless, "There is nothing here that a crash could pay twice. If a tool with another kind of name does move money, name it in pays-once.json. " + prompt
	}
	if a == nil {
		return "Nothing was found that can be started and leads to a payment." + where, prompt
	}
	said := lastLines(strings.TrimSpace(a.out.Log), 4)
	if m := regexp.MustCompile(`(?m)^(?:.*[^\w])?(?:\w*Error|error|\w*Exception|panic)\b[^\n]{0,40}?: .*$`).FindAllString(a.out.Log, -1); len(m) > 0 {
		said = strings.TrimSpace(m[len(m)-1])
	}
	if n := len(a.out.Attempts); n > 0 && a.out.Attempts[n-1].Answer != "" {
		said = clip(a.out.Attempts[n-1].Answer, 400)
	}
	if a.out.Error != "" {
		said = a.out.Error + ". " + said
	}
	reason = fmt.Sprintf("%d runs were made and none of them made a payment.%s The closest was %s.", p.tries, where, a.cand.what)
	if len(a.out.Calls) > 0 {
		reason += " It reached the provider with: " + strings.Join(callNames(a.out), ", ") + "."
	}
	if len(a.out.Unknown) > 0 {
		reason += " It also called " + strings.Join(a.out.Unknown, ", ") + ", which has no stand-in."
	}
	if said = strings.Join(strings.Fields(said), " "); said != "" {
		reason += " It said: " + clip(said, 600)
	}
	switch n := len(a.out.Attempts); {
	case len(a.out.Calls)+len(a.out.Unknown) == 0 && a.cand.c.Trigger.MCP != nil && n > 0 && a.out.Attempts[n-1].OK:
		next = "The tools answer without calling a payment provider, so this server does not seem to move money. If one of them does, put its real arguments into pays-once.json. " + prompt
	case len(a.out.Calls) > 0 && (a.cand.c.Trigger.MCP != nil || n > 0 && a.out.Attempts[n-1].OK):
		next = "It seems to prepare payments that a person confirms on the provider's page, and then there is nothing to pay twice here. If something here does move money, put its real arguments into pays-once.json. " + prompt
	case strings.Contains(said, "Cannot find module") || strings.Contains(said, "No module named"):
		next = "A dependency is missing. Add it to the project, then run this again. " + prompt
	default:
		next = "It most likely needs data that only you know: rows in the database, a logged-in user, or the real arguments. " + prompt
	}
	return reason, next
}

func standins() []string {
	out := []string{}
	for _, s := range sim.All {
		out = append(out, s.Name())
	}
	return out
}

var repeatWords = map[string]string{
	"always": "This is asked for more than once even after success, as a webhook, a queue or a cron job does.",
	"caller": "The caller asks again only when it got no answer or an error. If a queue, a webhook or a cron job asks, set \"repeat\" to \"always\".",
	"never":  "Nobody asks again.",
}

// save writes the configurations: the first is pays-once.json, the others stand beside it.
func (p *project) save(good []*attempt) ([]string, error) {
	files := []string{}
	for i, a := range good {
		name := configName
		if i > 0 {
			name = "pays-once." + a.cand.label + ".json"
		}
		c := *a.cand.c
		if c.SettleMS == 800 {
			c.SettleMS = 0
		}
		c.Name = p.name
		if len(good) > 1 {
			c.Name += " (" + a.cand.label + ")"
		}
		c.Seed = p.usedSeeds(&c)
		if err := writeJSON(filepath.Join(p.dir, name), &c); err != nil {
			return nil, err
		}
		files = append(files, name)
	}
	return files, nil
}

// usedSeeds keeps only the made-up provider objects that the trigger names.
func (p *project) usedSeeds(c *Config) map[string][]json.RawMessage {
	t, _ := json.Marshal(c.Trigger)
	text := string(t)
	for _, s := range regexp.MustCompile(`pays-once\.driver\.[\w.-]+`).FindAllString(c.Trigger.Command, -1) {
		text += p.text(s)
	}
	if strings.Contains(text, "pi_1Held") {
		text += "ch_1Held"
	}
	out := map[string][]json.RawMessage{}
	for name, list := range c.Seed {
		for _, raw := range list {
			var o struct{ ID string }
			if json.Unmarshal(raw, &o) == nil && strings.Contains(text, o.ID) {
				out[name] = append(out[name], raw)
			}
		}
	}
	return out
}

func (p *project) explain(good []*attempt) string {
	b := strings.Builder{}
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	for i, a := range good {
		w("%d. %s. When nothing goes wrong it makes: %s.", i+1, upper(a.cand.what), strings.Join(groupsOf(normOf(a.out)), "; "))
	}
	seen := map[string]bool{}
	for _, a := range good {
		for _, s := range append(slices.Clone(a.cand.assumed), repeatWords[a.cand.c.Trigger.Repeat]) {
			if s != "" && !seen[s] {
				seen[s] = true
				w("Assumed: %s", s)
			}
		}
		if len(a.out.Unknown) > 0 && !seen["unknown"] {
			seen["unknown"] = true
			w("Note: it also calls %s, which has no stand-in and answers 200 {}.", strings.Join(a.out.Unknown, ", "))
		}
	}
	e := maps.Clone(good[0].cand.c.Env)
	delete(e, "PYTHONPATH")
	if len(e) > 0 {
		w("Assumed: made-up values for %s.", strings.Join(sorted(e), ", "))
	}
	for _, n := range append(slices.Clone(p.did), p.notes...) {
		w("Note: %s", n)
	}
	return b.String()
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func initCommand(args []string) int {
	fl := flag.NewFlagSet("init", flag.ExitOnError)
	prompt := fl.Bool("prompt", false, "print the text that lets a coding agent write pays-once.json")
	ai := fl.Bool("ai", false, "let Claude write pays-once.json (needs ANTHROPIC_API_KEY)")
	turns := fl.Int("turns", 40, "with --ai: the most turns")
	workers := fl.Int("workers", 0, "tries at the same time")
	minutes := fl.Int("minutes", 5, "how long to search")
	noSetup := fl.Bool("no-setup", false, "do not install anything")
	force := fl.Bool("force", false, "replace an existing pays-once.json")
	_ = fl.Parse(args)
	if *prompt {
		fmt.Print(agentGuide)
		return 0
	}
	dir, err := folder(fl.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if _, err := os.Stat(filepath.Join(dir, configName)); err == nil && !*force && !*ai {
		fmt.Fprintf(os.Stderr, "%s already exists. Check it with: pays-once try %s\nTo write a new one: pays-once init --force %s\n", configName, dir, dir)
		return 2
	}
	t0 := time.Now()
	say := func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, "%6.1fs  %s\n", time.Since(t0).Seconds(), fmt.Sprintf(f, a...))
	}
	if *ai {
		return aiInit(dir, *turns, say)
	}
	p, good, err := search(dir, "", *workers, time.Duration(*minutes)*time.Minute, say, func() string { return "" }, func(at, s string) error {
		if *noSetup {
			return nil
		}
		return setup(at, &Config{Setup: []string{s}})
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if len(good) == 0 {
		why, next := p.blocked()
		fmt.Printf("\nNo %s was written. %s\nNext: %s\n", configName, why, next)
		return 2
	}
	files, err := p.save(good)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	fmt.Printf("\nWrote %s\n%s\nNext: pays-once run %s\n", strings.Join(files, ", "), p.explain(good), p.dir)
	if len(files) > 1 {
		fmt.Printf("To test all %d: pays-once check %s\n", len(files), p.dir)
	}
	return 0
}

func (p *project) introduce() {
	kind := strings.Join(p.langs, ", ")
	if p.mcp {
		kind += ", an MCP server"
	}
	p.say("%s: %s; payment provider: %s; %d lines that ask for money", p.name, sim.First(kind, "no code"), sim.First(strings.Join(p.providers, ", "), "none found"), len(p.sites))
}
