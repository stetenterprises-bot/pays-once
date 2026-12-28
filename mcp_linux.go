package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stetenterprises-bot/pays-once/sim"
)

// MCP servers: start one inside the sandbox, ask for its tools, and call every tool that sounds as if it moves money.

var moneyWord = regexp.MustCompile(`(?i)pay|refund|transfer|charge|send|capture|confirm|transact|disburs|withdraw|purchase|settle|reverse|\btip|donat|\bbuy|checkout|invoice|subscri|credit|execute|trade|order|spend|fund|swap|topup|top_up`)
var strongWord = regexp.MustCompile(`(?i)pay(?:out|_?invoice|ment)?s?$|refund|transfer|charge|capture|confirm|send_?(?:money|payment|payout)|withdraw|disburse|cash_?out|^pay`)
var notMoney = regexp.MustCompile(`(?i)(^|[_.:/ -])(list|get|retrieve|search|fetch|find|read|show|describe|check|validate|verify|preview|estimate|simulate|cancel|void|delete|remove|update|status|lookup|count|export|help|docs?|quote|decode|parse|history|details|void|draft|generate|explain)([_.:/ -]|$|[A-Z])|^(list|get|retrieve|search|fetch|show|check|cancel|void|delete|update|verify|validate)[A-Z]`)

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
}

type toolList struct {
	Total int       `json:"total"`
	Tools []mcpTool `json:"tools"`
	Error string    `json:"error,omitempty"`
}

// inside is where this program lies inside the sandbox, whose own path may be hidden there.
const inside = "/mnt/pays-once"

const packMark = "<<pays-once:"

// pack sends a value through the log of a history.
func pack(v any) string {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_ = json.NewEncoder(z).Encode(v)
	_ = z.Close()
	return packMark + base64.StdEncoding.EncodeToString(b.Bytes()) + ">>\n"
}

func unpack(log string, v any) bool {
	_, s, ok := strings.Cut(log, packMark)
	s, _, end := strings.Cut(s, ">>")
	if !ok || !end {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return false
	}
	z, err := gzip.NewReader(bytes.NewReader(b))
	return err == nil && json.NewDecoder(z).Decode(v) == nil
}

// mcpListMain runs inside the sandbox: __mcplist COMMAND.
func mcpListMain(command string) {
	out := toolList{Tools: []mcpTool{}}
	defer func() { fmt.Print("\n" + pack(out)) }()
	c := exec.Command("sh", "-c", command)
	c.Stderr = os.Stderr
	in, err := c.StdinPipe()
	if err != nil {
		out.Error = err.Error()
		return
	}
	so, err := c.StdoutPipe()
	if err == nil {
		err = c.Start()
	}
	if err != nil {
		out.Error = err.Error()
		return
	}
	defer func() { _ = c.Process.Kill() }()
	lines := make(chan map[string]any, 100)
	noise := []string{}
	go func() {
		defer close(lines)
		r := bufio.NewReaderSize(so, 1<<20)
		for {
			l, err := r.ReadString('\n')
			var v map[string]any
			if json.Unmarshal([]byte(l), &v) == nil && v["jsonrpc"] != nil {
				lines <- v
			} else if t := strings.TrimSpace(l); t != "" && len(noise) < 10 {
				noise = append(noise, clip(t, 300))
				fmt.Fprintln(os.Stderr, clip(t, 300))
			}
			if err != nil {
				return
			}
		}
	}()
	deadline := time.After(45 * time.Second)
	call := func(id int, method string, params any) (map[string]any, bool) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		_, _ = in.Write(append(b, '\n'))
		for {
			select {
			case v, ok := <-lines:
				if !ok {
					out.Error = "the server ended before it answered"
					return nil, false
				}
				if sim.Str(v["id"]) == fmt.Sprint(id) && v["method"] == nil {
					if v["error"] != nil {
						out.Error = "the server answers " + method + " with an error: " + clip(sim.Fingerprint(v["error"]), 300)
						return nil, false
					}
					return sim.Map(v["result"]), true
				}
			case <-deadline:
				out.Error = "no answer to " + method + " over standard input and output"
				return nil, false
			}
		}
	}
	if _, ok := call(1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "pays-once", "version": version}}); !ok {
		return
	}
	_, _ = io.WriteString(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	cursor := ""
	for page := 2; page < 12; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		r, ok := call(page, "tools/list", params)
		if !ok {
			return
		}
		for _, t := range sim.List(r["tools"]) {
			b, _ := json.Marshal(t)
			var x mcpTool
			if json.Unmarshal(b, &x) == nil {
				out.Total++
				x.Description = clip(x.Description, 600)
				if !readOnly(x) {
					out.Tools = append(out.Tools, x)
				}
			}
		}
		if cursor = sim.Str(r["nextCursor"]); cursor == "" {
			return
		}
	}
}

func readOnly(t mcpTool) bool {
	var a struct {
		ReadOnlyHint bool `json:"readOnlyHint"`
	}
	_ = json.Unmarshal(t.Annotations, &a)
	return a.ReadOnlyHint || notMoney.MatchString(t.Name)
}

// servers lists commands that may start the MCP server.
func (p *project) servers() []string {
	out := []string{}
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	speaks := regexp.MustCompile(`StdioServerTransport|FastMCP\(|stdio_server|mcp\.run|server\.run|ServeStdio|StdioTransport|tools/list|\.start\(`)
	if p.pkg != nil && !(p.lang("python") && p.langs[0] == "python") {
		for _, b := range p.binaries() {
			add(p.node(b))
		}
		for _, k := range []string{"start:stdio", "mcp", "start", "server"} {
			if f := find1(startsFile, p.pkg.Scripts[k]); f != "" {
				add(p.node(f))
			}
		}
		if p.pkg.Main != "" {
			add(p.node(p.pkg.Main))
		}
		for _, s := range p.src {
			if !s.test && regexp.MustCompile(`\.[mc]?[jt]s$`).MatchString(s.name) && regexp.MustCompile(`new StdioServerTransport|tools/list`).MatchString(s.text) && len(out) < 7 {
				add(p.node(s.name))
			}
		}
	}
	if p.lang("python") {
		for _, e := range p.scripts() {
			add(pyScript(e))
		}
		for _, s := range p.src {
			if s.test || !strings.HasSuffix(s.name, ".py") || !speaks.MatchString(s.text) || len(out) > 6 {
				continue
			}
			mod := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(s.name, "src/"), ".py"), "/", ".")
			switch {
			case strings.HasSuffix(mod, ".__main__"):
				add(".venv/bin/python -m " + strings.TrimSuffix(mod, ".__main__"))
			case strings.Contains(s.text, "__main__") && strings.Contains(mod, "."):
				add(".venv/bin/python -m " + mod)
			case strings.Contains(s.text, "__main__"):
				add(".venv/bin/python " + quote(s.name))
			default:
				if v := find1(`(?m)^(\w+)\s*=\s*FastMCP\(`, s.text); v != "" {
					add(fmt.Sprintf(`.venv/bin/python -c "from %s import %s as m; m.run()"`, mod, v))
				}
			}
		}
	}
	if p.has("go.mod") {
		for _, m := range p.goMains() {
			add(".pays-once/bin/" + path.Base(m))
		}
	}
	if p.has("Cargo.toml") {
		add("target/debug/" + find1(`(?m)^name\s*=\s*"([^"]+)"`, p.text("Cargo.toml")))
	}
	return out
}

// tools starts the server and returns the tools that may move money.
func (p *project) tools() (command string, env map[string]string, list *toolList) {
	var last *attempt
	for _, base := range p.servers() {
		// A bare start first. If the server only prints its usage, the usual words for "speak over standard input" are tried.
		for _, extra := range []string{"", " stdio", " --tools=all", " serve", " mcp", " start", " --stdio", " --transport stdio"} {
			if time.Now().After(p.until) {
				return "", nil, nil
			}
			c := p.pyEnv(p.config(Trigger{Command: inside + " __mcplist " + quote(base+extra), Repeat: "never"}))
			k := &candidate{c: c, what: "the MCP server " + base, own: 20}
			var got toolList
			var o *Outcome
			for i := 0; i < 4; i++ {
				got = toolList{}
				if o = p.once(c); unpack(o.Log, &got) && got.Error == "" && got.Total > 0 {
					if len(got.Tools) == 0 {
						p.notes = append(p.notes, fmt.Sprintf("The MCP server has %d tools and none of them sounds as if it moves money.", got.Total))
					}
					return base + extra, c.Env, &got
				}
				if !p.repair(k, o) {
					break
				}
			}
			o.Log, _, _ = strings.Cut(o.Log, packMark)
			if got.Error != "" {
				o.Log += got.Error
			}
			if o.Attempts = nil; last == nil {
				last = &attempt{cand: k, out: o}
			}
			if !regexp.MustCompile(`(?i)usage|help|unknown command|subcommand|--tools|transport|options:|http://|listening`).MatchString(o.Log) {
				break
			}
		}
	}
	if p.last == nil {
		p.last = last
	}
	return "", nil, nil
}

func (p *project) toolCandidates() []*candidate {
	command, env, list := p.tools()
	if list == nil {
		return nil
	}
	out := []*candidate{}
	picked := slices.DeleteFunc(slices.Clone(list.Tools), func(t mcpTool) bool {
		return !moneyWord.MatchString(t.Name) && !(regexp.MustCompile(`(?i)\b(refund|transfer|payout|send|charge)s?\b`).MatchString(t.Description) && !regexp.MustCompile(`(?i)link|customer|product|price|webhook`).MatchString(t.Name))
	})
	slices.SortStableFunc(picked, func(a, b mcpTool) int { return strong(b.Name) - strong(a.Name) })
	if len(picked) > 24 {
		p.notes = append(p.notes, fmt.Sprintf("Only the 24 most likely of %d money tools were tried.", len(picked)))
		picked = picked[:24]
	}
	p.say("the MCP server has %d tools; %d may move money", list.Total, len(picked))
	for _, t := range picked {
		seen := map[string]bool{}
		for style := range 3 {
			args, _ := fromSchema("", t.InputSchema, p.purposeOfTool(t), style, 0).(map[string]any)
			if args == nil {
				args = map[string]any{}
			}
			b, _ := json.Marshal(args)
			if seen[string(b)] {
				continue
			}
			seen[string(b)] = true
			c := p.pyEnv(p.config(Trigger{MCP: &MCPTrigger{Command: command, Tool: t.Name, Arguments: args}}))
			for k, v := range env {
				c.Env[k] = v
			}
			note := "The arguments of " + t.Name + " are made up from its schema: " + clip(string(b), 400) + "."
			for k := range args {
				if idemName.MatchString(bare(k)) {
					note += " It offers an idempotency key (" + k + "), and the same one is sent every time."
				}
			}
			out = append(out, &candidate{c: c, what: "the tool " + t.Name, label: slug(t.Name), assumed: []string{note}, own: 29 - style})
		}
	}
	return out
}

func (p *project) purposeOfTool(t mcpTool) purpose {
	u := purposeOf(t.Name, p.provider)
	for _, x := range p.providers { // a server for several providers often says which one a tool is for
		if strings.Contains(strings.ToLower(t.Name+" "+t.Description), x) {
			u.provider = x
			break
		}
	}
	return u
}

func strong(name string) int {
	if strongWord.MatchString(name) {
		return 1
	}
	return 0
}
