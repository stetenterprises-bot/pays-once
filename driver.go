package main

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Libraries have no program of their own. A small generated file, the driver, calls one function the way a caller would.

//go:embed probe/probe.mjs
var probeJS string

//go:embed probe/probe.py
var probePy string

type probed struct {
	I       int      `json:"i"`
	Path    string   `json:"path"`
	Class   bool     `json:"cls"`
	Text    string   `json:"text"` // JavaScript: the parameters as written
	Params  []param  `json:"params"`
	Src     string   `json:"src"`
	Doc     string   `json:"doc"`
	Methods []string `json:"methods"`
}

type param struct {
	Name       string         `json:"name"`
	Schema     map[string]any `json:"schema"`
	Required   bool           `json:"required"`
	Positional bool           `json:"positional"`
	typ        string         // TypeScript: the declared type
}

type probeJob struct {
	File string `json:"file"`
	Make string `json:"make,omitempty"`
	note string
}

// code is a value written as source text instead of as data.
type code string

func (p *project) driverCandidates() []*candidate {
	out := []*candidate{}
	if p.pkg != nil && (p.lang("node") || len(p.langs) == 0) {
		out = append(out, p.drivers("js", p.jsModules())...)
	}
	if p.lang("python") && len(out) == 0 {
		out = append(out, p.drivers("py", p.pyModules())...)
	}
	return out
}

// jsModules are the files whose functions are worth a look: what the package offers, then the files that ask for money.
func (p *project) jsModules() []string {
	out := []string{}
	add := func(f string) {
		if f = strings.TrimPrefix(f, "./"); f != "" && regexp.MustCompile(`\.[mc]?[jt]sx?$`).MatchString(f) && !strings.HasSuffix(f, ".d.ts") && p.has(f) && !slices.Contains(out, "./"+f) && len(out) < 12 {
			out = append(out, "./"+f)
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			add(x)
		case map[string]any:
			for _, k := range []string{".", "import", "node", "default", "require"} {
				if x[k] != nil {
					walk(x[k])
				}
			}
			for _, k := range sorted(x) {
				if strings.HasPrefix(k, "./") && !strings.Contains(k, "*") {
					walk(x[k])
				}
			}
		}
	}
	walk(p.pkg.Exports)
	add(p.pkg.Module)
	add(p.pkg.Main)
	if len(out) == 0 {
		add("index.js")
	}
	files := map[string]int{}
	for _, s := range p.sites {
		files[s.file]++
	}
	n := len(out)
	for _, f := range sorted(files) {
		if t := p.text(f); n == 0 && regexp.MustCompile(`(?m)^\s*export |module\.exports|exports\.`).MatchString(t) && !strings.Contains(t, ".listen(") {
			add(f)
		}
	}
	return out
}

func (p *project) pyModules() []string {
	out := []string{}
	for _, s := range p.sites {
		if !strings.HasSuffix(s.file, ".py") || regexp.MustCompile(`(^|/)(setup|conftest|manage)\.py$`).MatchString(s.file) {
			continue
		}
		m := strings.TrimSuffix(strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(s.file, "src/"), ".py"), "/", "."), ".__init__")
		if !slices.Contains(out, m) && !strings.Contains(m, "-") && len(out) < 12 {
			out = append(out, m)
		}
	}
	return out
}

func (p *project) probe(lang string, jobs []probeJob) ([]probed, string) {
	b, _ := json.Marshal(jobs)
	name, text := "pays-once.probe.mjs", probeJS
	cmd := "node " + name
	if lang == "py" {
		name, text = "pays_once_probe.py", probePy
		cmd = ".venv/bin/python " + name
	} else if slices.ContainsFunc(jobs, func(j probeJob) bool { return regexp.MustCompile(`\.[mc]?tsx?$`).MatchString(j.File) }) {
		cmd = strings.TrimSuffix(p.node("x.ts"), "x.ts") + name
	}
	at := filepath.Join(p.dir, name)
	if os.WriteFile(at, []byte(text), 0o644) != nil {
		return nil, ""
	}
	defer os.Remove(at)
	var got struct {
		Found  []probed `json:"found"`
		Errors []string `json:"errors"`
	}
	c := p.pyEnv(p.config(Trigger{Command: cmd + " " + quote(string(b)), Repeat: "never"}))
	k := &candidate{c: c, what: "loading the project's modules", own: 5}
	for i := 0; i < 4 && time.Now().Before(p.until); i++ {
		o := p.once(c)
		ok := unpack(o.Log, &got)
		o.Log, _, _ = strings.Cut(o.Log, packMark)
		o.Log += strings.Join(got.Errors, "\n")
		o.Attempts = nil
		if ok && len(got.Found) > 0 && len(got.Errors) == 0 {
			break
		}
		if p.last == nil {
			p.last = &attempt{cand: k, out: o}
		}
		if !p.repair(k, o) {
			break
		}
		got.Found, got.Errors = nil, nil
	}
	return got.Found, strings.Join(got.Errors, "; ")
}

var factory = regexp.MustCompile(`(?i)^(create|make|init|initialize|new|build|get|setup|define|use)?\w*(client|service|provider|sdk|gateway|adapter|kit|processor|payments?|stripe|paypal|manager|api)$`)

func (p *project) drivers(lang string, modules []string) []*candidate {
	if len(modules) == 0 {
		return nil
	}
	jobs := []probeJob{}
	for _, m := range modules {
		jobs = append(jobs, probeJob{File: m})
	}
	found, _ := p.probe(lang, jobs)
	p.classes = map[string]bool{}
	for _, f := range found {
		p.classes[f.Path] = f.Class
	}
	out := p.calls(lang, jobs, found)
	// Classes and factories: build one and look at what it can do.
	makes := []probeJob{}
	seen := map[string]bool{}
	slices.SortStableFunc(found, func(a, b probed) int { return p.foreign(a.Path) - p.foreign(b.Path) })
	for _, f := range found {
		if seen[f.Path] || len(makes) > 14 || p.foreign(f.Path) == 2 || regexp.MustCompile(`(?i)error|exception|config$|webhook|schema`).MatchString(f.Path) {
			continue
		}
		last := f.Path[strings.LastIndex(f.Path, ".")+1:]
		pays := p.pay.MatchString(f.Src) || slices.ContainsFunc(f.Methods, func(m string) bool { return strongWord.MatchString(m) || moneyWord.MatchString(m) })
		if !(f.Class && (pays || factory.MatchString(last)) || !f.Class && factory.MatchString(last) && strings.Contains(f.Src, "return") && !strongWord.MatchString(last)) {
			continue
		}
		seen[f.Path] = true
		args := p.args(lang, f, true, 1, "", jobs[f.I].File)
		new := ""
		if f.Class && lang == "js" {
			new = "new "
		}
		for _, a := range append(p.shown(lang, last, true), args) {
			for _, m := range regexp.MustCompile(`(?:process\.env\.|environ\[['"]|(?:get|getenv)\(['"])([A-Z]\w+)`).FindAllStringSubmatch(a, -1) {
				if v := fakeEnv(m[1]); v != "" {
					p.learned[m[1]] = v
				}
			}
			makes = append(makes, probeJob{File: jobs[f.I].File, Make: new + "m." + f.Path + "(" + a + ")", note: f.Path})
		}
	}
	if len(makes) > 0 {
		more, _ := p.probe(lang, makes)
		out = append(out, p.calls(lang, makes, more)...)
	}
	// The functions that ask for money themselves come first.
	slices.SortStableFunc(out, func(a, b *candidate) int { return b.own - a.own })
	labels := map[string]bool{}
	kept := []*candidate{}
	for _, k := range out {
		if labels[k.label] = true; len(labels) <= 10 {
			kept = append(kept, k)
		}
	}
	return kept
}

var private = regexp.MustCompile(`\b(private|protected)\s`)

// types is the text of all TypeScript declarations.
func (p *project) types() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.typed == "" {
		p.typed = " "
		for _, s := range p.src {
			if regexp.MustCompile(`\.[mc]?ts$`).MatchString(s.name) {
				p.typed += s.text + "\n"
			}
		}
	}
	return p.typed
}

func (p *project) calls(lang string, jobs []probeJob, found []probed) []*candidate {
	out := []*candidate{}
	have := map[string]bool{}
	for _, f := range found {
		last := f.Path[strings.LastIndex(f.Path, ".")+1:]
		pays := p.pay.MatchString(f.Src)
		name := f.Path
		if j := jobs[f.I]; j.note != "" {
			name = j.note + "." + f.Path
		}
		if f.Class || have[name] || p.foreign(name) == 2 || notMoney.MatchString(last) || !(pays || strongWord.MatchString(last) || moneyWord.MatchString(f.Path) && regexp.MustCompile(`(?i)create|send|execute|process|make|submit|run`).MatchString(last)) || regexp.MustCompile(`(?i:webhook|format|error|link|session|customer|parse|validate)|^is[A-Z]`).MatchString(last) {
			continue
		}
		have[name] = true
		if private.MatchString(p.types()) && regexp.MustCompile(`\b(?:private|protected)\s+(?:async\s+)?`+regexp.QuoteMeta(last)+`\b`).MatchString(p.types()) {
			continue // not for callers
		}
		own := 12
		if pays {
			own = 14
		}
		if strongWord.MatchString(last) {
			own += 2
		}
		seen := map[string]bool{}
		tries := p.shown(lang, last, false)
		full := p.args(lang, f, false, 0, jobs[f.I].note, jobs[f.I].File)
		if keyed := regexp.MustCompile(`(?i)idempot|request_?id`); keyed.MatchString(full) {
			// An example that leaves out the key which the function offers would be unfair to the code.
			tries = slices.DeleteFunc(tries, func(a string) bool { return !keyed.MatchString(a) })
		}
		from := len(tries)
		tries = append(tries, full, p.args(lang, f, false, 1, jobs[f.I].note, jobs[f.I].File))
		for i, args := range tries {
			if seen[args] {
				continue
			}
			seen[args] = true
			label := slug(regexp.MustCompile(`([a-z])([A-Z])`).ReplaceAllString(name, "$1-$2"))
			file, text, cmd := p.driver(lang, jobs[f.I], f.Path, args, label)
			c := p.pyEnv(p.config(Trigger{Command: cmd}))
			made := "The arguments are made up from the names and types; check them."
			best := own
			if i < from {
				made = "The arguments are an example from the project's own documents."
				best += 3
			}
			note := fmt.Sprintf("%s is a generated driver. It calls %s(%s). %s", file, name, clip(args, 300), made)
			if regexp.MustCompile(`(?i)idempot|request_?id`).MatchString(args) {
				note += " It sends an idempotency key, and the same one is sent every time."
			}
			out = append(out, &candidate{c: c, what: "the function " + name, label: label, own: best, rank: i, shown: i < from, files: map[string]string{file: text}, assumed: []string{note}})
		}
	}
	return out
}

func (p *project) driver(lang string, j probeJob, fn, args, label string) (file, text, cmd string) {
	on := "m." + fn
	made := ""
	if lang == "js" {
		if j.Make != "" {
			made, on = "const target = await "+strings.TrimPrefix(j.Make, "await ")+";\n", "target."+fn
		}
		imports := "import * as m from '" + j.File + "';\n"
		if strings.Contains(made+args, "new Stripe(") {
			imports += "import Stripe from 'stripe';\n"
		}
		file = "pays-once.driver." + label + ".mjs"
		text = "// Generated by `pays-once init`. It calls one function of this project, as a caller would. Check the arguments.\n" + imports + made +
			"const result = await " + on + "(" + args + ");\n" +
			"console.log(JSON.stringify(result) ?? 'done');\n" +
			"// A caller treats these answers as \"it did not work\".\n" +
			"process.exit(result?.success === false || result?.ok === false || result?.error || /^(fail|error)/i.test(result?.status) ? 1 : 0);\n"
		cmd = "node " + file
		if regexp.MustCompile(`\.[mc]?tsx?$`).MatchString(j.File) {
			cmd = strings.TrimSuffix(p.node("x.ts"), "x.ts") + file
		}
		return
	}
	if j.Make != "" {
		made, on = "    target = "+j.Make+"\n", "target."+fn
	}
	label = strings.ReplaceAll(label, "-", "_")
	file = "pays-once.driver." + label + ".py"
	sdk := ""
	if strings.Contains(p.code(), "import stripe") {
		sdk = "try:\n    import stripe\n    stripe.api_key = stripe.api_key or \"sk_test_x\"\nexcept ImportError:\n    pass\n"
	}
	text = "# Generated by `pays-once init`. It calls one function of this project, as a caller would. Check the arguments.\nimport asyncio, importlib, inspect, sys\nfrom decimal import Decimal as D\n" + sdk +
		"m = importlib.import_module(\"" + j.File + "\")\n\n\nasync def main():\n" + made + "    result = " + on + "(" + args + ")\n" +
		"    return await result if inspect.isawaitable(result) else result\n\n\nresult = asyncio.run(main())\nprint(result)\n" +
		"# A caller treats these answers as \"it did not work\".\nsys.exit(1 if isinstance(result, dict) and (result.get(\"success\") is False or result.get(\"ok\") is False or result.get(\"error\") or str(result.get(\"status\")).lower().startswith((\"fail\", \"error\"))) else 0)\n"
	return file, text, ".venv/bin/python " + file
}

// args writes the arguments of a call. setup is true for a constructor or a factory, which wants keys and settings.
func (p *project) args(lang string, f probed, setup bool, style int, where ...string) string {
	list := f.Params
	if lang == "js" {
		list = p.jsParams(f, append(where, "")[0])
	}
	u := purposeOf(f.Path, p.providerOf(strings.Join(where, " ")+" "+f.Path))
	if p.pay.MatchString(f.Src) && u.verb == "charge" {
		if v := find1(`(?i)(refund|transfer|payout|capture)s?\??\.?(?:create|capture)`, f.Src); v != "" {
			u.verb = strings.ToLower(v)
		}
	}
	out := []string{}
	for i, a := range list {
		v, known := p.value(a, u, setup, style)
		if setup && !known && lang == "js" && a.Schema["type"] != "object" {
			v = code("undefined") // a logger, a clock, a store: not for guessing
			if p.classes[a.typ] {
				v = code("new m." + a.typ + "()")
			}
		}
		if !a.Required && !known {
			if lang == "js" && slices.ContainsFunc(list[i+1:], func(b param) bool { return b.Required }) {
				out = append(out, "undefined")
				continue
			}
			if lang == "js" {
				break
			}
			continue
		}
		s := render(lang, v, a.Schema)
		if lang == "py" && !a.Positional {
			s = a.Name + "=" + s
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func (p *project) value(a param, u purpose, setup bool, style int) (v any, known bool) {
	n := bare(a.Name)
	if sdkClient.MatchString(n) && p.deps["stripe"] {
		return code(`new Stripe("sk_test_x")`), true
	}
	if a.Schema == nil {
		a.Schema = map[string]any{}
	}
	if props, _ := a.Schema["properties"].(map[string]any); len(props) > 0 {
		m, _ := fromSchema(a.Name, a.Schema, u, style, 0).(map[string]any)
		if setup {
			p.settings(props, m, u)
		}
		return m, true
	}
	if setup {
		if s := p.secret(a.Name, u.provider); s != "" {
			return s, true
		}
	}
	kind, _ := a.Schema["type"].(string)
	if _, enum := a.Schema["enum"]; enum || kind == "array" {
		return fromSchema(a.Name, a.Schema, u, style, 0), a.Required
	}
	v, known = guess(a.Name, kind, "", u)
	if !known {
		if x := p.example(a.Name); x != nil {
			return x, a.Required
		}
		if regexp.MustCompile(`^(opts|options|params|config|data|input|args|props|settings|payload|request)$`).MatchString(n) {
			return map[string]any{}, a.Required
		}
	}
	return v, known && (a.Required || !setup && matters(a.Name, map[string]any{a.Name: 1}, nil, u))
}

// settings puts keys into the options of a client, also into the part that is named after the provider.
func (p *project) settings(props, m map[string]any, u purpose) {
	for _, k := range sorted(props) {
		sub, _ := props[k].(map[string]any)
		inner, _ := sub["properties"].(map[string]any)
		n := bare(k)
		switch {
		case sdkClient.MatchString(n) && p.deps["stripe"] && len(inner) == 0:
			m[k] = code(`new Stripe("sk_test_x")`)
		case u.provider != "" && strings.Contains(n, u.provider) && len(inner) > 0:
			x, _ := fromSchema(k, sub, u, 1, 0).(map[string]any)
			p.settings(inner, x, u)
			m[k] = x
		case p.secret(k, u.provider) != "" && len(inner) == 0:
			m[k] = p.secret(k, u.provider)
		case regexp.MustCompile(`url|fetch|logger|timeout|retr`).MatchString(n):
			delete(m, k)
		}
	}
}

// shown returns the arguments with which the documents call a function, as far as they are plain values.
func (p *project) shown(lang, name string, setup bool) []string {
	out := []string{}
	before := `(?:\.|await |=\s*)`
	if setup && lang == "js" {
		before = `(?:new |=\s*|await )`
	}
	re := regexp.MustCompile(before + regexp.QuoteMeta(name) + `\(`)
	for _, s := range p.src {
		if !strings.HasSuffix(s.name, ".md") {
			continue
		}
		for _, at := range re.FindAllStringIndex(s.text, 12) {
			a := balanced(s.text[at[1]-1 : min(len(s.text), at[1]+5000)])
			if a = tidy(lang, a); a != "" && (setup || p.foreign(a) < 2) && !slices.Contains(out, a) && len(out) < 4 {
				out = append(out, a)
			}
		}
	}
	// What the documents show for the provider that has a stand-in comes first.
	slices.SortStableFunc(out, func(a, b string) int {
		has := func(s string) int {
			if strings.Contains(strings.ToLower(s), p.provider) {
				return 0
			}
			return 1
		}
		return has(a) - has(b)
	})
	return out
}

// balanced is the text inside the parentheses that s starts with.
func balanced(s string) string {
	depth := 0
	quote := rune(0)
	for i, c := range s {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case strings.ContainsRune("([{", c):
			depth++
		case strings.ContainsRune(")]}", c):
			if depth--; depth == 0 {
				return s[1:i]
			}
		}
	}
	return ""
}

// tidy removes comments and types, and refuses anything that is not a plain value.
func tidy(lang, a string) string {
	a = regexp.MustCompile(`(?m)(^|[\s,;{(\[])(?://|#)[^\n]*$`).ReplaceAllString(a, "$1")
	a = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(a, "")
	a = regexp.MustCompile(`(process\.env\.\w+)!`).ReplaceAllString(a, "$1")
	a = strings.ReplaceAll(a, " as const", "")
	rest := regexp.MustCompile("'[^'\n]*'|\"[^\"\n]*\"|`[^`$]*`").ReplaceAllString(a, "0")
	rest = regexp.MustCompile(`process\.env\.\w+|process\.env\[0\]|os\.environ(\.get\(0\)|\[0\])|os\.getenv\(0\)`).ReplaceAllString(rest, "0")
	if lang == "js" {
		rest = regexp.MustCompile(`\w+\s*:`).ReplaceAllString(rest, "")
	} else {
		rest = regexp.MustCompile(`\w+\s*=`).ReplaceAllString(rest, "")
	}
	rest = regexp.MustCompile(`\b(true|false|null|undefined|True|False|None|[\d_.]+)\b`).ReplaceAllString(rest, "")
	if regexp.MustCompile(`[A-Za-z$.]`).MatchString(rest) || strings.TrimSpace(a) == "" {
		return ""
	}
	return strings.TrimSpace(regexp.MustCompile(`\s+`).ReplaceAllString(a, " "))
}

var companies = regexp.MustCompile(`(?i)moyasar|paymob|razorpay|paystack|flutterwave|mollie|cashfree|square|adyen|braintree|paddle|hyperpay|pawapay|yellow_?card|daraja|mpesa|esewa|khalti|stcpay|phonepe|paytm|mercado|xendit|midtrans|omise|gocardless|dodo|lemon`)

// foreign says how far a name is from the providers that have a stand-in: 0 names one, 2 names another company.
func (p *project) foreign(name string) int {
	switch {
	case slices.ContainsFunc(standins(), func(x string) bool { return strings.Contains(strings.ToLower(name), x) }):
		return 0
	case companies.MatchString(name):
		return 2
	}
	return 1
}

// providerOf is the provider that a name speaks of: StripeGateway in a library for several.
func (p *project) providerOf(text string) string {
	for _, x := range standins() {
		if strings.Contains(strings.ToLower(text), x) {
			return x
		}
	}
	return p.provider
}

// secret is a made-up key for a constructor argument that wants one.
func (p *project) secret(name, provider string) string {
	n := bare(name)
	if !secretArg.MatchString(n) || strings.Contains(n, "idempot") {
		return ""
	}
	up := strings.ToUpper(regexp.MustCompile(`([a-z])([A-Z])`).ReplaceAllString(name, "${1}_$2"))
	if !strings.Contains(up, strings.ToUpper(provider)) {
		up = strings.ToUpper(provider) + "_" + up
	}
	if strings.Contains(up, "CLIENT_ID") {
		return "test-client-id"
	}
	return fakeEnv(up)
}

// example looks for a literal that the documents or tests give this argument.
func (p *project) example(name string) any {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `["']?\s*[:=]\s*("[^"\n]{1,80}"|'[^'\n]{1,80}'|\d+(?:\.\d+)?)`)
	for _, s := range p.src {
		if s.test && !strings.HasSuffix(s.name, ".d.ts") {
			if m := re.FindStringSubmatch(s.text); m != nil {
				if f, err := strconv.ParseFloat(m[1], 64); err == nil {
					return f
				}
				return m[1][1 : len(m[1])-1]
			}
		}
	}
	return nil
}

func render(lang string, v any, schema map[string]any) string {
	cls, _ := schema["x-class"].(string)
	mod, name, _ := strings.Cut(cls, ":")
	wrap := func(s string) string {
		if cls == "" || lang != "py" {
			return s
		}
		return fmt.Sprintf(`importlib.import_module("%s").%s(%s)`, mod, name, s)
	}
	kind, _ := schema["type"].(string)
	props, _ := schema["properties"].(map[string]any)
	switch x := v.(type) {
	case code:
		return string(x)
	case map[string]any:
		parts := []string{}
		for _, k := range sorted(x) {
			sub, _ := props[k].(map[string]any)
			parts = append(parts, strconv.Quote(k)+": "+render(lang, x[k], sub))
		}
		s := "{" + strings.Join(parts, ", ") + "}"
		if lang == "js" {
			s = "{ " + strings.Join(parts, ", ") + " }"
		}
		if cls != "" && lang == "py" {
			s = "**" + s
		}
		return wrap(s)
	case []any:
		item, _ := schema["items"].(map[string]any)
		parts := []string{}
		for _, y := range x {
			parts = append(parts, render(lang, y, item))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case bool:
		if lang == "py" {
			return map[bool]string{true: "True", false: "False"}[x]
		}
		return strconv.FormatBool(x)
	case float64:
		s := strconv.FormatFloat(x, 'f', -1, 64)
		if kind == "decimal" {
			return `D("` + s + `")`
		}
		return s
	case string:
		b, _ := json.Marshal(x)
		if kind == "decimal" {
			return "D(" + string(b) + ")"
		}
		return wrap(string(b))
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// split cuts a list at its commas, leaving brackets whole.
func split(s, sep string) []string {
	out := []string{}
	depth, from := 0, 0
	for i, c := range s {
		switch {
		case strings.ContainsRune("([{<", c):
			depth++
		case strings.ContainsRune(")]}", c) || c == '>' && i > 0 && s[i-1] != '=':
			depth--
		case depth == 0 && strings.HasPrefix(s[i:], sep):
			out = append(out, s[from:i])
			from = i + len(sep)
		}
	}
	return append(out, s[from:])
}

// jsParams reads the parameters of a JavaScript function: from its text, from what the body reads, and from the types.
func (p *project) jsParams(f probed, owner string) []param {
	out := []param{}
	last := path.Base(strings.ReplaceAll(f.Path, ".", "/"))
	declared := p.declared(last, f.Class, owner)
	for i, t := range split(f.Text, ",") {
		t = strings.TrimSpace(regexp.MustCompile(`/\*.*?\*/`).ReplaceAllString(t, ""))
		if t == "" || strings.HasPrefix(t, "...") {
			continue
		}
		name, def, optional := strings.Cut(t, "=")
		a := param{Name: strings.TrimSpace(name), Required: !optional}
		typ := ""
		if i < len(declared) {
			n, x, _ := strings.Cut(declared[i], ":")
			typ = strings.TrimSpace(x)
			a.Required = a.Required && !strings.Contains(n, "?")
		}
		a.Schema, a.typ = p.fromType(typ, 0), typ
		if props, _ := a.Schema["properties"].(map[string]any); len(props) == 0 {
			fields := map[string]any{}
			req := []any{}
			add := func(n string, must bool) {
				n = strings.TrimSpace(n)
				if !regexp.MustCompile(`^[A-Za-z_]\w*$`).MatchString(n) || fields[n] != nil || regexp.MustCompile(`^(map|length|filter|forEach|push|then|toString|slice|trim|toUpperCase|toLowerCase|replace|split|includes|toFixed|startsWith|endsWith|join|get|post|request|charAt|substring|padStart|keys|has|reduce)$`).MatchString(n) {
					return
				}
				fields[n] = map[string]any{}
				if _, ok := guess(n, "", "", purpose{p.provider, "charge"}); must && ok {
					req = append(req, n)
				}
			}
			inner := a.Name
			if !strings.HasPrefix(a.Name, "{") {
				inner = find1(`(?:const|let|var)\s*(\{[^}]*\})\s*=\s*`+regexp.QuoteMeta(a.Name)+`\b`, f.Src)
				if a.Name != "" && regexp.MustCompile(`^[\w$]+$`).MatchString(a.Name) && (a.Schema["type"] == nil || a.Schema["type"] == "object") {
					for _, m := range regexp.MustCompile(`(?:^|[^\w$.])`+regexp.QuoteMeta(a.Name)+`\??\.(\w+)`).FindAllStringSubmatch(f.Src, -1) {
						add(m[1], true)
					}
				}
			} else {
				a.Name = "params"
			}
			for _, x := range split(strings.Trim(strings.TrimSpace(inner), "{}"), ",") {
				n, _, has := strings.Cut(x, "=")
				n, _, _ = strings.Cut(n, ":")
				add(n, !has)
			}
			if len(fields) > 0 {
				a.Schema = map[string]any{"type": "object", "properties": fields, "required": req}
			}
		}
		_ = def
		out = append(out, a)
	}
	return out
}

// declared finds a function's or constructor's parameters in the project's type declarations.
// owner is the class that has the function, if any.
func (p *project) declared(name string, class bool, owner string) []string {
	re := regexp.MustCompile(`(?s)\b` + regexp.QuoteMeta(name) + `\s*(?:<[^>(]*>)?\s*(?::\s*)?\(((?:[^()]|\([^()]*\))*)\)\s*(?::|=>|\{)`)
	if class {
		re = regexp.MustCompile(`(?s)class\s+` + regexp.QuoteMeta(name) + `\b.*?\bconstructor\s*\(((?:[^()]|\([^()]*\))*)\)`)
	}
	texts := []string{}
	for _, s := range p.src {
		if strings.HasSuffix(s.name, ".ts") || strings.HasSuffix(s.name, ".mts") || strings.HasSuffix(s.name, ".cts") {
			texts = append(texts, s.text)
			if at := regexp.MustCompile(`(?:class|interface)\s+` + regexp.QuoteMeta(cmp.Or(owner, "-")) + `\b`).FindStringIndex(s.text); at != nil {
				texts = append([]string{s.text[at[0]:]}, texts...)
			}
		}
	}
	for _, text := range texts {
		{
			for _, m := range re.FindAllStringSubmatch(text, 6) {
				if strings.Contains(m[1], ":") {
					return split(regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`).ReplaceAllString(m[1], ""), ",")
				}
			}
		}
	}
	return nil
}

// fromType turns a TypeScript type into a schema, as far as names and simple shapes go.
func (p *project) fromType(t string, depth int) map[string]any {
	t = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "|"))
	t = regexp.MustCompile(`^(Readonly|Partial|Required|Awaited)<(.*)>$`).ReplaceAllString(t, "$2")
	switch {
	case t == "" || depth > 4:
		return map[string]any{}
	case t == "string" || t == "number" || t == "boolean":
		return map[string]any{"type": t}
	case t == "bigint":
		return map[string]any{"type": "integer"}
	case strings.HasPrefix(t, "Record<") || t == "object" || strings.HasPrefix(t, "Map<"):
		return map[string]any{"type": "object"}
	case strings.HasSuffix(t, "[]"):
		return map[string]any{"type": "array", "items": p.fromType(strings.TrimSuffix(t, "[]"), depth+1)}
	case strings.HasPrefix(t, "Array<"):
		return map[string]any{"type": "array", "items": p.fromType(strings.TrimSuffix(strings.TrimPrefix(t, "Array<"), ">"), depth+1)}
	case strings.HasPrefix(t, "{"):
		return p.shape(strings.TrimSuffix(strings.TrimPrefix(t, "{"), "}"), depth)
	}
	if parts := split(t, "|"); len(parts) > 1 {
		enum := []any{}
		for _, x := range parts {
			x = strings.TrimSpace(x)
			if len(x) > 1 && (x[0] == '"' || x[0] == '\'') {
				enum = append(enum, strings.Trim(x, `"'`))
			}
		}
		if len(enum) > 0 {
			return map[string]any{"enum": enum}
		}
		for _, x := range parts {
			if x = strings.TrimSpace(x); x != "undefined" && x != "null" && x != "" {
				return p.fromType(x, depth+1)
			}
		}
	}
	if parts := split(t, "&"); len(parts) > 1 {
		props, req := map[string]any{}, []any{}
		for _, x := range parts {
			s := p.fromType(x, depth+1)
			m, _ := s["properties"].(map[string]any)
			for k, v := range m {
				props[k] = v
			}
			r, _ := s["required"].([]any)
			req = append(req, r...)
		}
		return map[string]any{"type": "object", "properties": props, "required": req}
	}
	name := t[strings.LastIndex(t, ".")+1:]
	if !regexp.MustCompile(`^\w+$`).MatchString(name) {
		return map[string]any{}
	}
	re := regexp.MustCompile(`\b(?:interface\s+` + name + `\b([^{=]*)|type\s+` + name + `\s*=\s*)`)
	for _, s := range p.src {
		if !regexp.MustCompile(`\.[mc]?ts$`).MatchString(s.name) {
			continue
		}
		at := re.FindStringSubmatchIndex(s.text)
		if at == nil {
			continue
		}
		rest := s.text[at[1]:min(len(s.text), at[1]+12000)]
		if !strings.Contains(s.text[at[0]:at[1]], "=") {
			body := block(rest)
			out := p.shape(body, depth)
			if at[2] >= 0 {
				if base := find1(`extends\s+(\w+)`, s.text[at[2]:at[3]]); base != "" && base != name {
					b := p.fromType(base, depth+1)
					m, _ := b["properties"].(map[string]any)
					for k, v := range m {
						out["properties"].(map[string]any)[k] = v
					}
					r, _ := b["required"].([]any)
					out["required"] = append(out["required"].([]any), r...)
				}
			}
			return out
		}
		if strings.HasPrefix(rest, "{") {
			return p.shape(block(rest), depth)
		}
		return p.fromType(split(rest, ";")[0], depth+1)
	}
	return map[string]any{}
}

// block is the text inside the first pair of braces.
func block(s string) string {
	from, depth := -1, 0
	for i, c := range s {
		if c == '{' {
			if depth++; from < 0 {
				from = i + 1
			}
		} else if c == '}' {
			if depth--; depth == 0 {
				return s[from:i]
			}
		}
	}
	return ""
}

func (p *project) shape(body string, depth int) map[string]any {
	hints := map[string]string{}
	for _, m := range regexp.MustCompile(`(?s)/\*\*((?:[^*]|\*[^/])*)\*/\s*(?:readonly\s+)?['"]?(\w+)['"]?\??\s*:`).FindAllStringSubmatch(body, -1) {
		hints[m[2]] = strings.TrimSpace(regexp.MustCompile(`(?m)^\s*\* ?`).ReplaceAllString(m[1], ""))
	}
	body = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`).ReplaceAllString(body, "")
	props, req := map[string]any{}, []any{}
	sep := ";"
	if !strings.Contains(body, ";") {
		sep = "\n"
		if strings.Contains(body, ",") {
			sep = ","
		}
	}
	for _, l := range split(body, sep) {
		if m := regexp.MustCompile(`(?s)^\s*(?:readonly\s+)?['"]?(\w+)['"]?(\?)?\s*:\s*(.+)$`).FindStringSubmatch(l); m != nil && len(props) < 60 {
			if strings.Contains(m[3], "=>") {
				continue
			}
			t := p.fromType(m[3], depth+1)
			if hints[m[1]] != "" {
				t["description"] = hints[m[1]]
			}
			props[m[1]] = t
			if m[2] == "" {
				req = append(req, m[1])
			}
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": req}
}
