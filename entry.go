package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/stetenterprises-bot/pays-once/sim"
)

// Where a project begins: what must be installed, the commands it offers and the routes it serves.

func find1(re, s string) string {
	if m := regexp.MustCompile(re).FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func quote(s string) string {
	if regexp.MustCompile(`^[\w./:@=,+-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// dependencies lists the setup commands. None of them runs an install script of a dependency.
func (p *project) dependencies() {
	add := func(cmd, note string) {
		p.setup = append(p.setup, cmd)
		if note != "" {
			p.did = append(p.did, note)
		}
	}
	if p.pkg != nil && len(p.pkg.Dependencies)+len(p.pkg.DevDependencies) > 0 {
		run, day := "npm", ""
		if p.before != "" {
			day = " --before=" + p.before
		}
		switch {
		case p.has("pnpm-lock.yaml"):
			add("pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile", "")
			run = "pnpm"
		case p.has("bun.lock") || p.has("bun.lockb"):
			add("bun install --ignore-scripts", "")
			run = "bun"
		case p.has("yarn.lock") && strings.Contains(p.text("yarn.lock"), "__metadata"):
			add("yarn install --immutable --mode=skip-build", "")
			run = "yarn"
		case p.has("yarn.lock"):
			add("yarn install --frozen-lockfile --ignore-scripts --non-interactive", "")
			run = "yarn"
		case p.has("package-lock.json") || p.has("npm-shrinkwrap.json"):
			add("npm ci --ignore-scripts --no-audit --no-fund", "")
		case p.published():
			add("npm install --ignore-scripts --no-audit --no-fund --omit=dev"+day, "")
		default:
			add("npm install --ignore-scripts --no-audit --no-fund"+day, "")
		}
		p.did = append(p.did, fmt.Sprintf("the npm dependencies were installed (%d direct ones), without running any install script.", len(p.pkg.Dependencies)))
		native := []string{}
		for _, d := range []string{"better-sqlite3", "sqlite3", "bcrypt"} {
			if p.pkg.Dependencies[d] != "" && regexp.MustCompile(`['"]`+d+`['"]`).MatchString(p.code()) {
				native = append(native, d)
			}
		}
		if len(native) > 0 {
			add("npm rebuild "+strings.Join(native, " "), "the install script of "+strings.Join(native, ", ")+" was run, because it does not work without it.")
		}
		if p.deps["@prisma/client"] {
			add("npm rebuild prisma @prisma/engines @prisma/client", "Prisma's own install script was run, because it does not work without it.")
			add("npx --no-install prisma generate", "")
		}
		if b := p.pkg.Scripts["build"]; b != "" && !p.published() && len(p.missingTargets()) > 0 && !strings.Contains(b, "next build") {
			add(run+" run build", "the project was built with its own build script.")
		}
	}
	if p.pkg != nil && !p.deps["tsx"] && !p.published() && p.typescript() {
		add("npm install --ignore-scripts --no-audit --no-fund --prefix .pays-once tsx", "tsx was installed into the folder .pays-once to run TypeScript.")
	}
	if p.lang("python") && (p.pkg == nil || p.langs[0] == "python") {
		pip := "python3 -m venv .venv && .venv/bin/pip install -q --disable-pip-version-check --only-binary :all:"
		if p.before != "" {
			pip += " --uploaded-prior-to " + p.before
		}
		reqs := p.pyRequirements()
		if p.has("requirements.txt") {
			add(pip+" -r requirements.txt", "the Python dependencies were installed into .venv, ready-built ones only, so that no setup script runs.")
		} else if len(reqs) > 0 {
			for i, r := range reqs {
				reqs[i] = quote(r)
			}
			add(pip+" "+strings.Join(reqs, " "), fmt.Sprintf("%d Python dependencies were installed into .venv, ready-built ones only, so that no setup script runs.", len(reqs)))
		} else {
			add("python3 -m venv .venv", "")
		}
	}
	if p.has("composer.json") {
		add("composer install --no-scripts --no-plugins --no-interaction --quiet --ignore-platform-reqs", "the Composer dependencies were installed without scripts and plugins.")
	}
	if p.has("Gemfile") {
		add("bundle config set --local path vendor/bundle && bundle install --quiet", "the gems were installed into vendor/bundle.")
	}
	if p.has("go.mod") {
		for _, m := range p.goMains() {
			add("CGO_ENABLED=0 go build -o .pays-once/bin/"+path.Base(strings.TrimSuffix(m, "/"))+" ./"+m, "")
		}
		p.did = append(p.did, "the Go program was built from source.")
	}
	if p.has("Cargo.toml") {
		add("cargo fetch", "")
		add("cargo build --offline", "the Rust program was built from source.")
	}
}

// published says that this folder is a package from a registry, not a repository.
func (p *project) published() bool { return p.has(fetchedMark) }

func (p *project) typescript() bool {
	for _, s := range p.src {
		if !s.test && regexp.MustCompile(`\.[mc]?tsx?$`).MatchString(s.name) {
			return true
		}
	}
	return false
}

func (p *project) goMains() []string {
	out := []string{}
	for _, s := range p.src {
		if strings.HasSuffix(s.name, ".go") && !s.test && regexp.MustCompile(`(?m)^package main\b`).MatchString(s.text) && strings.Contains(s.text, "func main()") {
			d := path.Dir(s.name)
			if d == "." {
				d = ""
			}
			if !slices.Contains(out, d) && len(out) < 4 {
				out = append(out, d)
			}
		}
	}
	for i, d := range out {
		if d == "" {
			out[i] = "."
		}
	}
	return out
}

var pyName = `[A-Za-z0-9][\w.-]*(?:\[[\w, -]+\])?\s*(?:[<>=!~]=?[^;'"\n)]*)?`

func (p *project) pyRequirements() []string {
	out := []string{}
	for _, s := range p.src {
		if filepath.Base(s.name) == "METADATA" && strings.Contains(s.name, ".dist-info/") {
			for _, m := range regexp.MustCompile(`(?m)^Requires-Dist: ([^\n]+)`).FindAllStringSubmatch(s.text, -1) {
				if !strings.Contains(m[1], "extra ==") {
					out = append(out, strings.TrimSpace(m[1]))
				}
			}
			return out
		}
	}
	if t := p.text("pyproject.toml"); t != "" {
		if list := find1(`(?ms)^dependencies\s*=\s*\[(.*?)^?\s*\]\s*$`, t); list != "" {
			for _, m := range regexp.MustCompile(`"([^"]+)"|'([^']+)'`).FindAllStringSubmatch(list, -1) {
				out = append(out, m[1]+m[2])
			}
		}
		if list := find1(`(?s)\[tool\.poetry\.dependencies\](.*?)(?:\n\[|$)`, t); list != "" {
			for _, m := range regexp.MustCompile(`(?m)^([\w.-]+)\s*=\s*(?:"([^"]*)"|\{[^}]*version\s*=\s*"([^"]*)")`).FindAllStringSubmatch(list, -1) {
				v := m[2] + m[3]
				if strings.HasPrefix(v, "^") || strings.HasPrefix(v, "~") {
					v = ">=" + v[1:]
				} else if v != "" && v[0] >= '0' && v[0] <= '9' {
					v = "==" + v
				}
				if m[1] != "python" {
					out = append(out, m[1]+strings.TrimPrefix(v, "*"))
				}
			}
		}
	}
	for _, f := range []string{"setup.py", "setup.cfg"} { // read, never run
		if list := find1(`(?s)install_requires\s*=\s*\[?(.*?)(?:\]|\n\S)`, p.text(f)); list != "" && len(out) == 0 {
			for _, m := range regexp.MustCompile(`(?m)["']?(`+pyName+`)["']?,?\s*$`).FindAllStringSubmatch(list, -1) {
				out = append(out, strings.TrimSpace(m[1]))
			}
		}
	}
	return out
}

// binaries are the commands a package.json offers.
func (p *project) binaries() []string {
	out := []string{}
	if p.pkg == nil {
		return out
	}
	var one string
	many := map[string]string{}
	if json.Unmarshal(p.pkg.Bin, &one) == nil && one != "" {
		out = append(out, one)
	} else if json.Unmarshal(p.pkg.Bin, &many) == nil {
		for _, k := range sorted(many) {
			if !slices.Contains(out, many[k]) {
				out = append(out, many[k])
			}
		}
	}
	return out
}

func (p *project) missingTargets() []string {
	out := []string{}
	for _, f := range append(p.binaries(), p.pkg.Main, p.pkg.Module, find1(startsFile, p.pkg.Scripts["start:prod"]), find1(startsFile, p.pkg.Scripts["start"])) {
		if f != "" && !p.has(f) && !p.has(f+".js") && !p.has(f+"/index.js") {
			out = append(out, f)
		}
	}
	return out
}

// node is the command that runs a JavaScript or TypeScript file. A built file that is missing is run from its source.
func (p *project) node(file string) string {
	file = strings.TrimPrefix(file, "./")
	if !p.has(file) {
		base := strings.TrimSuffix(regexp.MustCompile(`^(dist|build|lib|out)/(src/)?`).ReplaceAllString(file, ""), path.Ext(file))
		for _, c := range []string{file + ".js", file + "/index.js", "src/" + base + ".ts", base + ".ts", "src/" + base + ".mts", "src/" + base + ".tsx"} {
			if p.has(c) {
				file = c
				break
			}
		}
	}
	if regexp.MustCompile(`\.[mc]?tsx?$`).MatchString(file) {
		if p.has("bun.lock") || p.has("bun.lockb") {
			return "bun " + quote(file)
		}
		if p.has("node_modules/tsx/dist/cli.mjs") {
			return "node node_modules/tsx/dist/cli.mjs " + quote(file)
		}
		return "node .pays-once/node_modules/tsx/dist/cli.mjs " + quote(file)
	}
	return "node " + quote(file)
}

func (p *project) pyEnv(c *Config) *Config {
	if p.lang("python") {
		c.Env["PYTHONPATH"] = "."
		if p.has("src") {
			c.Env["PYTHONPATH"] = "src:."
		}
	}
	return c
}

type entryPoint struct{ name, target string }

// scripts are the commands that a Python package installs.
func (p *project) scripts() []entryPoint {
	out := []entryPoint{}
	for _, s := range p.src {
		t := ""
		switch filepath.Base(s.name) {
		case "entry_points.txt":
			t = find1(`(?s)\[console_scripts\](.*?)(?:\n\[|$)`, s.text)
		case "pyproject.toml":
			t = find1(`(?s)\[(?:project|tool\.poetry)\.scripts\](.*?)(?:\n\[|$)`, s.text)
		}
		for _, m := range regexp.MustCompile(`(?m)^\s*"?([\w.-]+)"?\s*=\s*"?([\w.]+:[\w.]+)"?`).FindAllStringSubmatch(t, -1) {
			out = append(out, entryPoint{m[1], m[2]})
		}
	}
	return out
}

func pyScript(e entryPoint) string {
	mod, fn, _ := strings.Cut(e.target, ":")
	return fmt.Sprintf(`.venv/bin/python -c "import sys; from %s import %s as f; sys.argv[0] = '%s'; sys.exit(f())"`, mod, strings.Split(fn, ".")[0], e.name)
}

// arguments guesses what a command line program wants to be told, from its own text.
func arguments(text string, p purpose) string {
	out := []string{}
	add := func(flag, name string) {
		v, _ := guess(name, "", "", p)
		if flag != "" {
			out = append(out, flag)
		}
		out = append(out, quote(sim.Str(v)))
	}
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:requiredOption\(\s*['"][^'"]*--([\w-]+)|add_argument\([^)]*["']--([\w-]+)["'][^)]*required=True|click\.option\([^)]*["']--([\w-]+)["'][^)]*required=True)`).FindAllStringSubmatch(text, -1) {
		if n := m[1] + m[2] + m[3]; !seen[n] {
			seen[n] = true
			add("--"+n, n)
		}
	}
	for _, m := range regexp.MustCompile(`(?:add_argument\(\s*["'](\w+)["']|click\.argument\(\s*["'](\w+)["'])`).FindAllStringSubmatch(text, -1) {
		add("", m[1]+m[2])
	}
	if len(out) == 0 {
		names := map[string]string{}
		for _, m := range regexp.MustCompile(`(\w+)\s*=\s*[^\n;]{0,30}?(?:process\.argv|sys\.argv|\$argv|ARGV|os\.Args)\[(\d)\]`).FindAllStringSubmatch(text, -1) {
			names[m[2]] = m[1]
		}
		if m := regexp.MustCompile(`\[\s*,\s*,\s*([\w\s,]+)\]\s*=\s*process\.argv|\[([\w\s,]+)\]\s*=\s*process\.argv\.slice\(2\)`).FindStringSubmatch(text); m != nil {
			for i, n := range strings.Split(m[1]+m[2], ",") {
				names[fmt.Sprint(i)] = strings.TrimSpace(n)
			}
		}
		for _, k := range sorted(names) {
			add("", names[k])
		}
	}
	return strings.Join(out, " ")
}

func (p *project) commandCandidates() []*candidate {
	out := []*candidate{}
	seen := map[string]bool{}
	keyFlag := find1(`(--(?:idempotency-?key|request-id))\b`, p.code())
	var add func(cmd, what, repeat string, own int)
	add = func(cmd, what, repeat string, own int) {
		if cmd = strings.TrimSpace(cmd); keyFlag != "" && !strings.Contains(cmd, keyFlag) && !seen[cmd] {
			add(cmd+" "+keyFlag+" order-42", what, repeat, own) // a careful caller uses the key that the command offers
			own--                                               // without it only if this command does not know the flag
		}
		if seen[cmd] || len(out) > 24 {
			return
		}
		seen[cmd] = true
		c := p.pyEnv(p.config(Trigger{Command: cmd, Repeat: repeat}))
		out = append(out, &candidate{c: c, what: what, label: slug(strings.TrimSuffix(what, ", as the README shows it")), own: own/10*10 + 5, rank: 40 - own})
	}
	paying := map[string]bool{}
	for _, s := range p.sites {
		paying[s.file] = true
	}
	if t := p.text("Procfile"); t != "" {
		for _, m := range regexp.MustCompile(`(?m)^(\w+):\s*(.+)$`).FindAllStringSubmatch(t, -1) {
			if m[1] != "web" && m[1] != "release" {
				add(p.pyCommand(m[2]), "the Procfile command "+m[1], "always", 35)
			}
		}
	}
	// The commands that the documents show are better than any guess.
	starts := map[string]string{}
	if p.pkg != nil {
		many, one := map[string]string{}, ""
		if json.Unmarshal(p.pkg.Bin, &many) != nil && json.Unmarshal(p.pkg.Bin, &one) == nil && one != "" {
			many[path.Base(p.pkg.Name)] = one
		}
		for n, f := range many {
			starts[n] = p.node(f)
		}
	}
	for _, e := range p.scripts() {
		starts[e.name] = pyScript(e)
	}
	for _, n := range sorted(starts) {
		for _, s := range p.src {
			if !strings.HasSuffix(s.name, ".md") {
				continue
			}
			for _, m := range regexp.MustCompile(`(?m)^\s*(?:\$ )?(?:npx (?:-y )?|uvx )?`+regexp.QuoteMeta(n)+`((?:[ \t]+[^\n]*?)(?:\\\n[^\n]*?)*)$`).FindAllStringSubmatch(s.text, 80) {
				line := strings.Join(strings.Fields(strings.ReplaceAll(m[1], "\\\n", " ")), " ")
				line, _, _ = strings.Cut(line, " # ")
				words := regexp.MustCompile(`^[\w -]*`).FindString(line)
				if !moneyWord.MatchString(words) || notMoney.MatchString(words) || strings.ContainsAny(line, "|;&`$") {
					continue
				}
				u := purposeOf(words, p.provider)
				flag := ""
				args := []string{}
				for _, a := range regexp.MustCompile(`"[^"]*"|'[^']*'|\S+`).FindAllString(line, -1) {
					hole := strings.HasPrefix(a, "<") || strings.Contains(a, "...") || strings.HasPrefix(a, "[")
					if strings.HasPrefix(a, "-") {
						flag = a
					} else if hole {
						name := strings.Trim(a, "<>[].")
						v, ok := guess(name, "", "", u)
						if !ok || name == "" || strings.HasPrefix(a, "0x") {
							v, _ = guess(strings.TrimLeft(flag, "-"), "", "", u)
						}
						a = quote(sim.Str(v))
					}
					args = append(args, a)
				}
				add(starts[n]+" "+strings.Join(args, " "), "the command "+n+" "+strings.TrimSpace(strings.SplitN(words, " -", 2)[0])+", as the README shows it", "caller", 36)
			}
		}
	}
	if p.pkg != nil {
		for _, k := range sorted(p.pkg.Scripts) {
			if regexp.MustCompile(`(?i)pay|refund|transfer|charge|cron|job|worker|run|settle|disburse`).MatchString(k) && !regexp.MustCompile(`(?i)test|lint|build|deploy|watch|typecheck|storybook`).MatchString(k) {
				repeat := "caller"
				if regexp.MustCompile(`(?i)cron|job|worker`).MatchString(k) {
					repeat = "always"
				}
				add("npm run --silent "+k, "the script "+k+" in package.json", repeat, 34)
			}
		}
		for _, b := range p.binaries() {
			t := p.text(strings.TrimPrefix(b, "./"))
			for _, m := range regexp.MustCompile(`\.command\(\s*['"]([^'"]+)['"]`).FindAllStringSubmatch(p.code(), 60) {
				f := strings.Fields(m[1])
				if len(f) == 0 || !moneyWord.MatchString(f[0]) || notMoney.MatchString(f[0]) {
					continue
				}
				args := []string{f[0]}
				for _, a := range f[1:] {
					v, _ := guess(strings.Trim(a, "<>[].|"), "", "", purposeOf(f[0], p.provider))
					args = append(args, quote(sim.Str(v)))
				}
				add(p.node(b)+" "+strings.Join(args, " "), "the command "+path.Base(b)+" "+f[0], "caller", 33)
			}
			if !p.mcp {
				add(p.node(b)+" "+arguments(t, purposeOf(b, p.provider)), "the command "+b, "caller", 32)
			}
		}
	}
	for _, e := range p.scripts() {
		if !p.mcp {
			add(pyScript(e)+" "+arguments(p.module(strings.Split(e.target, ":")[0]), purposeOf(e.name, p.provider)), "the command "+e.name, "caller", 32)
		}
	}
	for _, s := range p.src {
		if s.test || !paying[s.name] {
			continue
		}
		args := arguments(s.text, purposeOf(s.name, p.provider))
		ext := path.Ext(s.name)
		switch {
		case regexp.MustCompile(`^\.[mc]?[jt]s$`).MatchString(ext) && !regexp.MustCompile(`(?m)^export |module\.exports|\.listen\(|exports\.\w+ =`).MatchString(s.text):
			add(p.node(s.name)+" "+args, "the program "+s.name, "caller", 31)
		case ext == ".py" && strings.Contains(s.text, "__main__") && !strings.Contains(s.text, ".run("):
			add(".venv/bin/python "+quote(s.name)+" "+args, "the program "+s.name, "caller", 31)
		case ext == ".php" && !regexp.MustCompile(`(?m)^(final |abstract )?class |^namespace `).MatchString(s.text):
			add("php "+quote(s.name)+" "+args, "the program "+s.name, "caller", 31)
		case ext == ".rb" && !regexp.MustCompile(`(?m)^\s*(class|module) `).MatchString(s.text):
			run := "ruby "
			if p.has("Gemfile") {
				run = "bundle exec ruby "
			}
			add(run+quote(s.name)+" "+args, "the program "+s.name, "caller", 31)
		}
	}
	if p.has("go.mod") && !p.mcp {
		for _, m := range p.goMains() {
			add(".pays-once/bin/"+path.Base(m)+" "+arguments(p.code(), purposeOf(m, p.provider)), "the Go program "+m, "caller", 31)
		}
	}
	return out
}

// module is the source of a Python module.
func (p *project) module(name string) string {
	f := strings.ReplaceAll(name, ".", "/")
	for _, s := range p.src {
		if strings.HasSuffix(s.name, f+".py") || strings.HasSuffix(s.name, f+"/__init__.py") {
			return s.text
		}
	}
	return ""
}

func slug(s string) string {
	return strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(s, "the "), "tool ")), "-"), "-")
}

type route struct {
	method, path, file, text string
	pays                     bool
}

var (
	jsRoute   = regexp.MustCompile("\\b(\\w*(?:app|router|server|route|api|fastify|express|webhook)\\w*|r|hono)\\.(post|put|patch|get|all)\\(\\s*['\"`]([^'\"`\\s]*)['\"`]")
	nestRoute = regexp.MustCompile(`@(Post|Put|Patch|Get)\(\s*(?:['"]([^'"]*)['"])?\s*\)`)
	pyRoute   = regexp.MustCompile(`@\w+\.(post|put|patch|get|route)\(\s*["']([^"']+)["']([^)]*)\)`)
	goRoute   = regexp.MustCompile(`\.(HandleFunc|Handle|POST|PUT|Post|Put)\(\s*"(?:(POST|PUT|GET) )?(/[^"]*)"`)
	bodyReads = []*regexp.Regexp{
		regexp.MustCompile(`(?:req|request|ctx\.request|c\.req|event)\.body\??\.(\w+)`), regexp.MustCompile(`\b(?:body|payload|input|data)\??\.(\w+)`),
		regexp.MustCompile(`(?:request\.(?:json|form|get_json\([^)]*\)|data|POST)|data|body|payload)(?:\.get\(|\[)\s*["'](\w+)["']`),
		regexp.MustCompile(`json:"(\w+)`),
	}
	bodyTaken = regexp.MustCompile(`(?:const|let|var)\s*\{([^}]+)\}\s*(?::[^=]+)?=\s*(?:await\s+)?\(?(?:await\s+)?(?:req|request|ctx\.request|c\.req|event)\.(?:body|json\()`)
	notField  = regexp.MustCompile(`^(json|text|parse|get|map|length|then|push|toString|data|object|id|type|forEach|filter|items|keys|status|get_json|dict|model_dump|decode|encode|append)$`)
)

// called adds the functions that a handler calls, two levels deep, so that its amounts and fields are seen.
func (p *project) called(text string, depth int) string {
	out := text
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`\b([a-zA-Z_]\w{3,})(?:\(|\s*\)\s*;?\s*(?:\n|$))`).FindAllStringSubmatch(text, 80) {
		n := m[1]
		if seen[n] || depth == 0 {
			continue
		}
		seen[n] = true
		def := regexp.MustCompile(`(?m)(?:function\s+` + n + `\s*\(|(?:const|let|async|static|public|private)\s+` + n + `\s*[=(]|def\s+` + n + `\s*\(|func\s+(?:\([^)]*\)\s*)?` + n + `\(|^\s+` + n + `\s*\([^)\n]*\)[^;\n]*\{|\b` + n + `\s*[:=]\s*(?:async\b|function\b|\())`)
		for _, s := range p.src {
			if s.test || !strings.Contains(s.text, n) {
				continue
			}
			if at := def.FindStringIndex(s.text); at != nil {
				out += "\n" + p.called(s.text[at[0]:min(len(s.text), at[0]+2500)], depth-1)
				break
			}
		}
	}
	return out
}

func (p *project) routes() []route {
	out := []route{}
	prefix := map[string]string{} // file -> where it is mounted
	mount := regexp.MustCompile(`\.use\(\s*['"](/[^'"]*)['"]\s*,[^;\n]*?(?:require\(['"]([^'"]+)['"]\)|\b(\w+)(?:\(\))?\s*\))`)
	for _, s := range p.src {
		if s.test {
			continue
		}
		for _, m := range mount.FindAllStringSubmatch(s.text, -1) {
			target := m[2]
			if target == "" {
				target = find1(`(?:import\s+(?:\{[^}]*\b)?`+m[3]+`\b[^'"]*from\s*|\b`+m[3]+`\s*=\s*require\()['"]([^'"]+)['"]`, s.text)
			}
			if target != "" {
				prefix[strings.TrimSuffix(path.Join(path.Dir(s.name), target), path.Ext(target))] = m[1]
			}
		}
	}
	for _, s := range p.src {
		if s.test {
			continue
		}
		at := prefix[strings.TrimSuffix(s.name, path.Ext(s.name))]
		if at == "" {
			at = prefix[strings.TrimSuffix(strings.TrimSuffix(s.name, path.Ext(s.name)), "/index")]
		}
		add := func(re *regexp.Regexp, method, where func([]string) string) {
			all := re.FindAllStringSubmatchIndex(s.text, -1)
			for i, x := range all {
				end := min(len(s.text), x[0]+6000)
				if i+1 < len(all) {
					end = min(end, all[i+1][0])
				}
				m := re.FindStringSubmatch(s.text[x[0]:x[1]])
				text := p.called(s.text[x[0]:end], 2)
				r := route{strings.ToUpper(method(m)), "/" + strings.TrimLeft(at+"/"+strings.TrimLeft(where(m), "/"), "/"), s.name, text, p.pay.MatchString(text)}
				if len(r.path) > 1 {
					r.path = strings.TrimSuffix(r.path, "/")
				}
				if r.method != "GET" || r.pays {
					out = append(out, r)
				}
			}
		}
		switch path.Ext(s.name) {
		case ".js", ".mjs", ".cjs", ".ts", ".mts":
			if m := regexp.MustCompile(`@Controller\(\s*(?:['"]([^'"]*)['"])?`).FindStringSubmatch(s.text); m != nil { // Nest
				at = "/" + strings.Trim(m[1], "/")
				add(nestRoute, func(m []string) string { return m[1] }, func(m []string) string { return m[2] })
				break
			}
			add(jsRoute, func(m []string) string { return strings.Replace(m[2], "all", "post", 1) }, func(m []string) string { return m[3] })
		case ".py":
			add(pyRoute, func(m []string) string {
				if m[1] == "route" {
					if strings.Contains(strings.ToUpper(m[3]), "POST") {
						return "POST"
					}
					return "GET"
				}
				return m[1]
			}, func(m []string) string { return m[2] })
		case ".go":
			add(goRoute, func(m []string) string { return sim.First(m[2], "POST") }, func(m []string) string { return m[3] })
		}
	}
	return out
}

const startsFile = `^(?:node|nodemon|tsx|ts-node|bun)\s+(?:run\s+|watch\s+)?(?:--?[\w=./:-]+\s+)*([\w./-]+)$`

// server finds the command that starts the server and the port it listens on.
func (p *project) server(file string) (start, port string) {
	text := p.code()
	port = find1(`(?:listen\(\s*|port\s*[:=]\s*|PORT\s*(?:\|\||\?\?)\s*['"]?|PORT["'],\s*["']?|["']:)(\d{4,5})`, text)
	if port == "" {
		port = "3000"
	}
	if p.pkg != nil {
		if s := cmp.Or(p.pkg.Scripts["start:prod"], p.pkg.Scripts["start"]); s != "" && !strings.Contains(s, "next") {
			if f := find1(startsFile, s); f != "" {
				return p.node(f), port
			}
			return "npm run --silent start", port
		}
		for _, s := range p.src {
			if !s.test && strings.Contains(s.text, ".listen(") {
				return p.node(s.name), port
			}
		}
		if p.pkg.Main != "" {
			return p.node(p.pkg.Main), port
		}
	}
	for _, s := range p.src {
		if s.test || !strings.HasSuffix(s.name, ".py") {
			continue
		}
		mod := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(s.name, "src/"), ".py"), "/", ".")
		if v := find1(`(?m)^(\w+)\s*(?::\s*FastAPI\s*)?=\s*(?:FastAPI|Starlette)\(`, s.text); v != "" {
			return ".venv/bin/python -m uvicorn " + mod + ":" + v + " --port 8000", "8000"
		}
		if v := find1(`(?m)^(\w+)\s*=\s*Flask\(`, s.text); v != "" {
			return ".venv/bin/python -m flask --app " + mod + ":" + v + " run --port 5000", "5000"
		}
	}
	if p.has("go.mod") {
		if m := p.goMains(); len(m) > 0 {
			return ".pays-once/bin/" + path.Base(m[0]), port
		}
	}
	return "", port
}

func (p *project) httpCandidates() []*candidate {
	list := p.routes()
	if len(list) == 0 {
		return nil
	}
	out := []*candidate{}
	for _, r := range list {
		if len(out) >= 16 {
			break
		}
		hook := regexp.MustCompile(`(?i)webhook|/hooks?(/|$)|stripe/events?`).MatchString(r.path)
		if !r.pays && !hook && !moneyWord.MatchString(r.path) {
			continue
		}
		start, port := p.server(r.file)
		if start == "" {
			continue
		}
		u := purposeOf(r.path+" "+find1(`(?i)(refund|transfer|payout|capture)s?\.(?:create|capture)`, r.text), p.provider)
		where := regexp.MustCompile(`:(\w+)\??|\{(\w+)(?::\w+)?\}|<(?:\w+:)?(\w+)>`).ReplaceAllStringFunc(r.path, func(s string) string {
			if strings.Contains(s, "int:") {
				return "42"
			}
			n := strings.Trim(s, ":{}<>?")
			if i := strings.LastIndex(n, ":"); i >= 0 {
				n = n[i+1:]
			}
			v, _ := guess(n, "", "", u)
			return sim.Str(v)
		})
		url := "http://127.0.0.1:" + port + where
		base := func(t Trigger) *Config {
			c := p.pyEnv(p.config(t))
			c.Start, c.Ready, c.Services = start, "tcp:"+port, slices.Clone(p.services)
			if slices.Contains(p.env, "PORT") {
				c.Env["PORT"] = port
			}
			if len(p.services) > 0 {
				c.Prepare = p.migrate
			}
			return c
		}
		own := 40
		if r.pays {
			own = 50
		}
		if hook {
			for _, e := range p.events(r) {
				out = append(out, &candidate{c: base(Trigger{Webhook: &HookTrigger{Provider: p.provider, URL: url, Secret: "whsec_test", Event: e}}), own: own + 1, label: slug("webhook " + sim.Str(e["type"])),
					what: fmt.Sprintf("the webhook %s with the event %s", r.path, e["type"]), assumed: []string{"The webhook event is made up. Compare it with a real one from your dashboard."}})
			}
			continue
		}
		body := p.body(r, u)
		b, _ := json.Marshal(body)
		h := map[string]string{}
		if n := find1(`(?i)(?:headers?(?:\.get\(|\[|\()\s*['"]|header\(['"]|\.get\(['"])((?:x-)?idempotency-key)['"]`, r.text); n != "" {
			h[n] = "order-42"
		}
		t := Trigger{HTTP: &HTTPTrigger{Method: r.method, URL: url, Body: b}}
		note := "The request body is made up from the fields the code reads: " + string(b) + "."
		if len(h) > 0 {
			t.HTTP.Headers = h
			note += " The caller sends the same Idempotency-Key when it repeats the request, because your code reads one."
		}
		out = append(out, &candidate{c: base(t), own: own, label: slug(r.method + " " + r.path), what: "the request " + r.method + " " + r.path, assumed: []string{note}})
	}
	return out
}

func (p *project) body(r route, u purpose) map[string]any {
	out := map[string]any{}
	add := func(n, kind string) {
		if n = strings.TrimSpace(n); n != "" && !notField.MatchString(n) && len(out) < 24 && regexp.MustCompile(`^\w+$`).MatchString(n) {
			v, known := guess(n, kind, "", u)
			if x := find1(`\b`+n+`["'\])]*\s*(?:===?|!==?)\s*['"]([^'"]{1,40})['"]`, r.text); x != "" && !moneyName.MatchString(bare(n)) {
				v = x // the code compares it with something: send that
			} else if x := p.example(n); !known && x != nil {
				v = x
			}
			out[n] = v
		}
	}
	for _, m := range regexp.MustCompile(`\b(\w+)\s*(?::\s*\w+)?\s*=\s*(?:await\s+)?(?:req|request|ctx\.request|c\.req)\.(?:body\b[^.\w]|json\(\)|get_json\()`).FindAllStringSubmatch(r.text, -1) {
		for _, f := range regexp.MustCompile(`\b`+m[1]+`(?:\??\.(\w+)\b|(?:\.get\(|\[)\s*["'](\w+)["'])`).FindAllStringSubmatch(r.text, -1) {
			add(f[1]+f[2], "")
		}
	}
	for _, m := range bodyTaken.FindAllStringSubmatch(r.text, -1) {
		for _, f := range strings.Split(m[1], ",") {
			f, _, _ = strings.Cut(strings.TrimSpace(f), "=")
			f, _, _ = strings.Cut(f, ":")
			add(f, "")
		}
	}
	for _, re := range bodyReads {
		for _, m := range re.FindAllStringSubmatch(r.text, -1) {
			add(m[1], "")
		}
	}
	// FastAPI: the type of a parameter is a class with fields.
	for _, m := range regexp.MustCompile(`\w+\s*:\s*([A-Z]\w+)`).FindAllStringSubmatch(clip(r.text, 1500), -1) {
		if fields := find1(`(?s)class `+m[1]+`\([^)]*(?:BaseModel|SQLModel)[^)]*\):\s*\n((?:(?:    |\t)[^\n]*\n|\s*\n)+)`, p.code()+"\n"); fields != "" {
			for _, f := range regexp.MustCompile(`(?m)^\s+(\w+)\s*:\s*([^=\n]+)`).FindAllStringSubmatch(fields, -1) {
				add(f[1], f[2])
			}
		}
	}
	return out
}

// events makes a provider event for each kind that the handler knows.
func (p *project) events(r route) []map[string]any {
	kinds := []string{}
	for _, m := range regexp.MustCompile(`['"]((?:checkout\.session|payment_intent|charge|invoice|customer\.subscription|payout|transfer|setup_intent|account|PAYMENT\.\w+|CHECKOUT\.\w+)\.[\w.]+)['"]`).FindAllStringSubmatch(r.text, -1) {
		if !slices.Contains(kinds, m[1]) && len(kinds) < 6 {
			kinds = append(kinds, m[1])
		}
	}
	meta := map[string]any{}
	for _, m := range regexp.MustCompile(`metadata(?:\??\.(\w+)|(?:\.get\(|\[)['"](\w+)['"])`).FindAllStringSubmatch(r.text, -1) {
		if n := m[1] + m[2]; !notField.MatchString(n) {
			v, _ := guess(n, "", "", purpose{p.provider, "transfer"})
			meta[n] = sim.Str(v)
		}
	}
	out := []map[string]any{}
	for _, k := range kinds {
		o := map[string]any{"id": "pi_1Order", "object": "payment_intent", "amount": 5000, "amount_received": 5000, "currency": "usd", "status": "succeeded", "customer": "cus_1Buyer", "latest_charge": "ch_1Order", "metadata": meta}
		switch {
		case strings.HasPrefix(k, "checkout.session"):
			o = map[string]any{"id": "cs_test_1", "object": "checkout.session", "amount_total": 5000, "amount_subtotal": 5000, "currency": "usd", "customer": "cus_1Buyer", "payment_intent": "pi_1Order", "payment_status": "paid", "status": "complete", "mode": "payment", "customer_details": map[string]any{"email": "buyer@example.com", "name": "Ada Buyer"}, "metadata": meta}
		case strings.HasPrefix(k, "charge"):
			o = map[string]any{"id": "ch_1Order", "object": "charge", "amount": 5000, "currency": "usd", "status": "succeeded", "paid": true, "captured": true, "customer": "cus_1Buyer", "payment_intent": "pi_1Order", "metadata": meta}
		case strings.HasPrefix(k, "invoice"):
			o = map[string]any{"id": "in_1Order", "object": "invoice", "amount_paid": 5000, "amount_due": 5000, "total": 5000, "currency": "usd", "status": "paid", "paid": true, "customer": "cus_1Buyer", "subscription": "sub_1Order", "charge": "ch_1Order", "payment_intent": "pi_1Order", "metadata": meta}
		case strings.HasPrefix(k, "customer.subscription"):
			o = map[string]any{"id": "sub_1Order", "object": "subscription", "status": "active", "customer": "cus_1Buyer", "metadata": meta, "items": map[string]any{"object": "list", "data": []any{map[string]any{"id": "si_1", "price": map[string]any{"id": "price_1", "unit_amount": 1000}, "quantity": 1}}}}
		}
		out = append(out, map[string]any{"type": k, "data": map[string]any{"object": o}})
	}
	return out
}
