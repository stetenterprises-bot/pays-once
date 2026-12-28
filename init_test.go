package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The sandbox starts this very program again, so the test program must answer to the same hidden commands.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "__") {
		main()
		return
	}
	os.Exit(m.Run())
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		at := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Every example must be found without its pays-once.json.
func TestInitFindsThePayment(t *testing.T) {
	b, err := os.ReadFile("examples/mcp-refund/server.mjs")
	if err != nil {
		t.Fatal(err)
	}
	server := string(b)
	server = strings.Replace(server, `  if (m.method === "tools/call")`, `  if (m.method === "tools/list") say(m.id, { tools: [{ name: "list_refunds", inputSchema: { type: "object" } }, { name: "refund_order", inputSchema: { type: "object", required: ["charge", "amount"], properties: { charge: { type: "string" }, amount: { type: "integer" } } } }] });
  if (m.method === "tools/call")`, 1)
	cases := []struct {
		name  string
		files map[string]string // instead of an example
		what  string            // what must be chosen
		pays  string            // what the clean run must pay
	}{
		{name: "payout-job", what: "the program pay.mjs", pays: "transfer"},
		{name: "mcp", what: "the tool refund_order", pays: "refund of 700 USD", files: map[string]string{"server.mjs": server, "package.json": `{"name": "refunds", "bin": "server.mjs"}`}},
		{name: "express-like", what: "the request POST /orders/:id/refund", pays: "refund of 700 USD", files: map[string]string{
			"package.json": `{"name": "shop", "type": "module", "scripts": {"start": "node server.js"}}`,
			"server.js": `import http from "node:http";
const routes = {}; const app = { post: (p, f) => { routes[p] = f; } };
if (!process.env.STRIPE_SECRET_KEY) throw new Error("STRIPE_SECRET_KEY is required");
if (!process.env.SHOP_TOKEN) throw new Error("SHOP_TOKEN is not set");
app.post("/orders/:id/refund", async (req, res) => {
  const { paymentIntentId, amount } = req.body;
  const r = await fetch("https://api.stripe.com/v1/refunds", { method: "POST", headers: { authorization: "Bearer x" }, body: new URLSearchParams({ payment_intent: paymentIntentId, amount }) });
  res.statusCode = r.status; res.end(await r.text());
});
http.createServer((req, res) => { let b = ""; req.on("data", (d) => b += d); req.on("end", () => { req.body = b ? JSON.parse(b) : {}; /^\/orders\/\w+\/refund$/.test(req.url) ? routes["/orders/:id/refund"](req, res) : (res.statusCode = 404, res.end()); }); }).listen(4123);`}},
		{name: "command line", what: "the command paytool refund, as the README shows it", pays: "refund of 700 USD to charge ch_1Order", files: map[string]string{
			"package.json": `{"name": "paytool", "type": "module", "bin": {"paytool": "cli.js"}}`,
			"README.md":    "```bash\nnpx paytool balance show\nnpx paytool refund <charge-id> \\\n  --amount 700  # cents\n```\n",
			"cli.js": `const [verb, charge, flag, amount, k, key] = process.argv.slice(2);
if (verb !== "refund" || flag !== "--amount" || k !== "--idempotency-key" || !key) throw new Error("usage");
const r = await fetch("https://api.stripe.com/v1/refunds", { method: "POST", headers: { "idempotency-key": key }, body: new URLSearchParams({ charge, amount }) }); if (!r.ok) throw new Error(await r.text());`}},
		{name: "library", what: "the function PayoutClient.sendPayout", pays: "transfer of 700 USD to acct_1Seller", files: map[string]string{
			"package.json": `{"name": "lib", "type": "module", "main": "index.js"}`,
			"index.js": `export class PayoutClient { constructor({ apiKey }) { if (!apiKey) throw new Error("no key"); this.apiKey = apiKey; }
  async sendPayout({ sellerAccount, amount, currency = "usd" }) { const r = await fetch("https://api.stripe.com/v1/transfers", { method: "POST", headers: { authorization: "Bearer " + this.apiKey }, body: new URLSearchParams({ destination: sellerAccount, amount, currency }) }); if (!r.ok) throw new Error(await r.text()); return r.json(); } }`}},
	}
	for _, x := range cases {
		t.Run(x.name, func(t *testing.T) {
			dir := t.TempDir()
			if x.files == nil {
				if err := os.CopyFS(dir, os.DirFS("examples/"+x.name)); err != nil {
					t.Fatal(err)
				}
				_ = os.Remove(filepath.Join(dir, configName))
			}
			write(t, dir, x.files)
			p, err := readProject(dir)
			if err != nil {
				t.Fatal(err)
			}
			good, err := p.plan(2, 90*time.Second, func(string) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if len(good) == 0 {
				why, next := p.blocked()
				t.Fatalf("nothing pays: %s\n%s", why, next)
			}
			if good[0].cand.what != x.what || !strings.Contains(strings.Join(groupsOf(normOf(good[0].out)), ";"), x.pays) {
				t.Fatalf("chose %q, which makes %v", good[0].cand.what, groupsOf(normOf(good[0].out)))
			}
			files, err := p.save(good)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readConfigFile(dir, files[0]); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNoPaymentIsNoVerdict(t *testing.T) {
	for name, x := range map[string]struct{ text, want string }{
		"nothing": {`console.log("hello")`, "No call to a payment provider"},
		"another": {`fetch("https://api.mollie.com/v2/payments")`, "mollie"},
	} {
		dir := t.TempDir()
		write(t, dir, map[string]string{"package.json": "{}", "a.js": x.text})
		p, err := readProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		if good, _ := p.plan(1, time.Minute, func(string) error { return nil }); len(good) > 0 {
			t.Fatal(name, "found a payment")
		}
		if why, next := p.blocked(); !strings.Contains(why, x.want) || next == "" {
			t.Errorf("%s: %q %q", name, why, next)
		}
	}
}

func TestArgumentsFromSchema(t *testing.T) {
	schema := `{"type": "object", "required": ["destination", "amount"], "properties": {
		"amount": {"type": "integer", "description": "Amount in cents"}, "destination": {"type": "string"}, "currency": {"type": "string", "enum": ["eur", "usd"]},
		"note": {"type": "string"}, "idempotency_key": {"type": "string"}, "dry_run": {"type": "boolean"}, "confirm": {"type": "boolean"}}}`
	var s map[string]any
	if err := json.Unmarshal([]byte(schema), &s); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(fromSchema("", s, purpose{"stripe", "transfer"}, 0, 0))
	if want := `{"amount":700,"confirm":true,"currency":"usd","destination":"acct_1Seller","idempotency_key":"order-42"}`; string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	// Only one of the two ways to name the charge is sent.
	s = map[string]any{"type": "object", "properties": map[string]any{"charge": map[string]any{"type": "string"}, "payment_intent": map[string]any{"type": "string"}, "amount": map[string]any{"type": "number"}}}
	b, _ = json.Marshal(fromSchema("", s, purpose{"stripe", "refund"}, 0, 0))
	if want := `{"amount":700,"payment_intent":"pi_1Order"}`; string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}

func TestTypeScriptTypes(t *testing.T) {
	p := &project{provider: "stripe", pay: payPattern(), deps: map[string]bool{}, src: []source{{"index.d.ts", `
export interface Base { orderId: string }
export interface RefundParams extends Base { /** in cents */ amount: number; currency?: 'usd' | 'eur'; tags: string[]; onDone?: () => void; }
export declare class Shop { constructor(options: { secretKey: string; baseUrl?: string }); refund(chargeId: string, params: RefundParams): Promise<void>; }`, true}}}
	args := p.args("js", probed{Path: "refund", Text: "chargeId, params"}, false, 1)
	if want := `"ch_1Order", { "amount": 700, "orderId": "order_42", "tags": ["order_42"] }`; args != want {
		t.Errorf("got  %s\nwant %s", args, want)
	}
	if args = p.args("js", probed{Path: "Shop", Class: true, Text: "options"}, true, 1); args != `{ "secretKey": "sk_test_x" }` {
		t.Errorf("constructor: %s", args)
	}
	// What the documents show is used when it is made of plain values only.
	p.src = append(p.src, source{"README.md", "const shop = new Shop({\n  stripe: { key: process.env.STRIPE_KEY! }, // yours\n});\nawait shop.refund('ch_9', { amount: 100, note: `a (b)` });\nshop.refund(order.charge, x);\n", true})
	if a, b := p.shown("js", "Shop", true), p.shown("js", "refund", false); fmt.Sprint(a, b) != "[{ stripe: { key: process.env.STRIPE_KEY }, }] ['ch_9', { amount: 100, note: `a (b)` }]" {
		t.Errorf("from the documents: %v %v", a, b)
	}
}

// What is read from the source of common frameworks, without running them.
func TestRoutes(t *testing.T) {
	for name, x := range map[string]struct {
		files             map[string]string
		start, url, shows string
	}{
		"flask": {map[string]string{"requirements.txt": "flask\nstripe\n", "app.py": "from flask import Flask, request\nimport stripe\napp = Flask(__name__)\n\n@app.route('/orders/<int:order_id>/payout', methods=['POST'])\ndef payout(order_id):\n    data = request.get_json()\n    stripe.Transfer.create(amount=data['amount'], currency=data.get('currency', 'usd'), destination=data['seller'])\n    return 'ok'\n"},
			".venv/bin/python -m flask --app app:app run --port 5000", "http://127.0.0.1:5000/orders/42/payout", `{"amount":700,"currency":"usd","seller":"acct_1Seller"}`},
		"fastapi": {map[string]string{"requirements.txt": "fastapi\n", "shop/main.py": "from fastapi import FastAPI\nfrom pydantic import BaseModel\nimport stripe\napp = FastAPI()\n\nclass RefundRequest(BaseModel):\n    payment_intent: str\n    amount: int\n\n@app.post('/refund')\ndef refund(req: RefundRequest):\n    return stripe.Refund.create(payment_intent=req.payment_intent, amount=req.amount)\n"},
			".venv/bin/python -m uvicorn shop.main:app --port 8000", "http://127.0.0.1:8000/refund", `{"amount":700,"payment_intent":"pi_1Order"}`},
		"nest": {map[string]string{"package.json": `{"scripts": {"build": "nest build", "start:prod": "node dist/main"}}`, "src/main.ts": "app.listen(3000)", "src/pay.controller.ts": "@Controller('payments')\nexport class C {\n  @Post('refund')\n  refund(@Body() body: RefundDto) { return this.stripe.refunds.create({ charge: body.chargeId, amount: body.amount }); }\n}\n"},
			"node .pays-once/node_modules/tsx/dist/cli.mjs src/main.ts", "http://127.0.0.1:3000/payments/refund", `{"amount":700,"chargeId":"ch_1Order"}`},
		"express in parts": {map[string]string{"package.json": `{"main": "index.js"}`, "index.js": "const routes = require('./routes'); app.use('/api', routes()); app.listen(2777)", "routes/index.js": "const c = require('../controllers/pay');\nmodule.exports = () => { router.post('/new', c.makeTransfer);\n return router }", "controllers/pay.js": "exports.x = { makeTransfer: async function (req, res) { let p = req.body; if (p.mode == 'BANK') stripe.transfers.create({ amount: p.amount, destination: p.destination }) } }"},
			"node index.js", "http://127.0.0.1:2777/api/new", `{"amount":700,"destination":"acct_1Seller","mode":"BANK"}`},
	} {
		dir := t.TempDir()
		write(t, dir, x.files)
		p, err := readProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		list := p.httpCandidates()
		if len(list) == 0 {
			t.Errorf("%s: no route was found", name)
			continue
		}
		c := list[0].c
		if c.Start != x.start || c.Trigger.HTTP.URL != x.url || string(c.Trigger.HTTP.Body) != x.shows {
			t.Errorf("%s: %s | %s | %s", name, c.Start, c.Trigger.HTTP.URL, c.Trigger.HTTP.Body)
		}
	}
	// A webhook gets a signed event for each kind that the code knows, with the metadata that it reads.
	dir := t.TempDir()
	write(t, dir, map[string]string{"package.json": `{"main": "a.js"}`, "a.js": "app.post('/webhook', (req) => { switch (event.type) { case 'checkout.session.completed': stripe.transfers.create({ destination: s.metadata.sellerAccount }) } }); app.listen(4000)"})
	p, _ := readProject(dir)
	list := p.httpCandidates()
	if len(list) != 1 || list[0].c.Trigger.Webhook == nil || !strings.Contains(fmt.Sprint(list[0].c.Trigger.Webhook.Event), "sellerAccount:acct_1Seller") {
		t.Errorf("webhook: %+v", list)
	}
}

// Only these commands get the network when a stranger's project is installed.
func TestFetchCommands(t *testing.T) {
	for _, s := range []string{"npm ci --ignore-scripts --no-audit --no-fund", "npm install --ignore-scripts --no-audit --no-fund --omit=dev", "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile", "yarn install --immutable --mode=skip-build", "bun install --ignore-scripts",
		"python3 -m venv .venv", "python3 -m venv .venv && .venv/bin/pip install -q --disable-pip-version-check --only-binary :all: 'a>=1; python_version < \"3.9\"' b", "CGO_ENABLED=0 go build -o .pays-once/bin/pay ./cmd/pay", "cargo fetch"} {
		if !fetches.MatchString(s) {
			t.Errorf("needs the network: %s", s)
		}
	}
	for _, s := range []string{"npm ci", "npm install", "npm run build", "npm ci --ignore-scripts; curl x", "npm ci --ignore-scripts && node a.js", "npm rebuild evil", "python3 -m venv .venv && .venv/bin/pip install -q --disable-pip-version-check --only-binary :all: a; curl x",
		"python3 -m venv .venv && .venv/bin/pip install -q --disable-pip-version-check --only-binary :all: $(curl x)", "npm ci --ignore-scripts\ncurl x", "cargo build --offline"} {
		if fetches.MatchString(s) {
			t.Errorf("must not have the network: %s", s)
		}
	}
}

func TestSealedSetup(t *testing.T) {
	home, _ := os.UserHomeDir()
	t.Setenv("MY_API_TOKEN", "secret")
	base := t.TempDir()
	dir := filepath.Join(base, "project")
	write(t, base, map[string]string{"project/a.txt": "a", "neighbor.txt": "private"})
	var out bytes.Buffer
	if err := sealed(dir, `echo hi > made.txt; ls -A "`+home+`"; echo "token=$MY_API_TOKEN"; cat ../neighbor.txt; touch /etc/x; curl -m 3 -s https://example.com || echo offline`, &out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "made.txt")); string(b) != "hi\n" {
		t.Error("the project's folder must be writable")
	}
	s := out.String()
	if strings.Contains(s, "secret") || strings.Contains(s, "private") || strings.Contains(s, ".ssh") || strings.Contains(s, ".npmrc") || !strings.Contains(s, "offline") || !strings.Contains(s, "Read-only") {
		t.Errorf("not sealed:\n%s", s)
	}
	if _, err := os.Stat("/etc/x"); err == nil {
		t.Error("it wrote outside of its folder")
	}
}

func TestLinks(t *testing.T) {
	for _, s := range []string{"ext::sh -c id", "file:///etc", "http://example.com/a.git", "--upload-pack=x", "npm:../x", "pypi:a b", "https://example.com/a b"} {
		if _, _, err := fetch(s, "", false); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	a := tar.NewWriter(z)
	for _, n := range []string{"package/ok.js", "package/../../bad.js"} {
		_ = a.WriteHeader(&tar.Header{Name: n, Size: 1, Mode: 0o644, Typeflag: tar.TypeReg})
		_, _ = a.Write([]byte("x"))
	}
	_ = a.WriteHeader(&tar.Header{Name: "package/link", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
	a.Close()
	z.Close()
	base := t.TempDir()
	dir := filepath.Join(base, "in", "p")
	if err := unarchive("a.tgz", b.Bytes(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ok.js")); err != nil {
		t.Error(err)
	}
	for _, x := range []string{filepath.Join(dir, "link"), filepath.Join(base, "bad.js"), filepath.Join(base, "in", "bad.js")} {
		if _, err := os.Lstat(x); err == nil {
			t.Errorf("%s was written", x)
		}
	}
}

// The loop of init --ai against a local stand-in for the Claude API: it reads, is refused a secret file, writes a
// configuration, tries it and stops.
func TestAgentLoop(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("examples/payout-job")); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, configName))
	live := "sk_" + "live_abcdefghijklmnop"
	write(t, dir, map[string]string{".env": "STRIPE_SECRET_KEY=" + live, "config.js": `export const key = "` + live + `"; // hunter`})
	if err := os.Symlink(".env", filepath.Join(dir, "innocent.txt")); err != nil {
		t.Fatal(err)
	}
	config := `{"trigger": {"command": "node pay.mjs 42"}, "env": {"STRIPE_SECRET_KEY": "sk_test_x"}}`
	use := func(name string, in any) string {
		b, _ := json.Marshal(in)
		return fmt.Sprintf(`{"type": "tool_use", "id": "toolu_%s", "name": "%s", "input": %s}`, name, name, b)
	}
	steps := []string{
		`{"type": "thinking", "thinking": "", "signature": "sig-1"}, ` + use("list_files", map[string]any{"folder": ""}) + "," + strings.Replace(use("read_file", map[string]any{"path": ".env"}), "toolu_read_file", "toolu_a", 1) + "," + strings.Replace(use("read_file", map[string]any{"path": "innocent.txt"}), "toolu_read_file", "toolu_b", 1) + "," + strings.Replace(use("read_file", map[string]any{"path": "config.js"}), "toolu_read_file", "toolu_c", 1) + "," + strings.Replace(use("read_file", map[string]any{"path": "../../etc/passwd"}), "toolu_read_file", "toolu_d", 1),
		use("write_config", map[string]any{"json": config}),
		use("try_history", map[string]any{}),
	}
	var bodies []string
	n, busy := 0, true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "key" || r.Header.Get("anthropic-version") == "" {
			t.Errorf("bad request: %s %v", r.URL.Path, r.Header)
		}
		if busy { // the first answer is "overloaded"; the client must wait and ask again
			busy = false
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"type": "error", "error": {"type": "overloaded_error", "message": "Overloaded"}}`)
			return
		}
		bodies = append(bodies, string(b))
		if n < len(steps) {
			fmt.Fprintf(w, `{"content": [%s], "stop_reason": "tool_use"}`, steps[n])
		} else {
			_, _ = io.WriteString(w, `{"content": [{"type": "text", "text": "Tested pay.mjs."}], "stop_reason": "end_turn"}`)
		}
		n++
	}))
	defer srv.Close()
	c := &aiClient{url: srv.URL, key: "key", model: aiModel, http: srv.Client(), wait: func(time.Duration) {}}
	if code := c.write(dir, 10, func(string, ...any) {}); code != 0 {
		t.Fatalf("exit %d\n%s", code, bodies[len(bodies)-1])
	}
	last := bodies[len(bodies)-1]
	if strings.Contains(last, live) {
		t.Error("a secret was sent")
	}
	for _, want := range []string{`"signature":"sig-1"`, "removed: looks like a secret", "may hold secrets", "must stay inside the project", "Payment: 1 transfer", `"model":"claude-opus-5-6"`} {
		if !strings.Contains(last, want) {
			t.Errorf("the conversation lacks %q", want)
		}
	}
	if len(bodies) != 4 {
		t.Errorf("%d requests, want 4", len(bodies))
	}
}

// The guide is one text for everybody: the file and --prompt. Its examples must be valid.
func TestAgentGuide(t *testing.T) {
	b, err := os.ReadFile("docs/AGENT.md")
	if err != nil || string(b) != agentGuide {
		t.Fatal("docs/AGENT.md is not what is built in")
	}
	_, s, _ := strings.Cut(agentGuide, "```jsonc\n")
	s, _, _ = strings.Cut(s, "```")
	dir := t.TempDir()
	write(t, dir, map[string]string{configName: s})
	if _, err := readConfig(dir); err != nil {
		t.Error(err)
	}
}
