package sim

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"strings"
	"time"
)

// Coinbase is three products behind three hosts: CDP (api.cdp.coinbase.com), the Coinbase App (api.coinbase.com) and
// Commerce (api.commerce.coinbase.com). Each has its own rules. Rules and quotes: docs/PROVIDERS.md.
type Coinbase struct{}

func init() { Register(Coinbase{}) }

func (Coinbase) Name() string { return "coinbase" }
func (Coinbase) Hosts() []string {
	return []string{"api.cdp.coinbase.com", "api.coinbase.com", "api.commerce.coinbase.com"}
}

// KeyWindow is CDP's. The app's `idem` has no documented end, and Commerce has no keys.
func (Coinbase) KeyWindow() time.Duration { return 24 * time.Hour }

const cbForever = 100 * 365 * 24 * time.Hour

var cbWords = words(`platform v1 v2 v3 api rpc oauth token evm solana accounts by-name import export send sign transaction transactions message typed-data eip7702 delegation
	delegation-operations smart-accounts user-operations prepare-and-send spend-permissions list revoke swaps quote token-balances faucet policy-engine policies
	simulate pause resume transfers execute travel-rule disbursements payment-sessions authorizations captures refunds voids cancel wallet options x402 coinbase
	mandate mandates approvals revocations customers requirements deposit-destinations balances policy end-users lookup embedded-wallet-api auth validate-token
	verify settle supported discovery resources data webhooks subscriptions events onramp orders sessions payment-methods lend deposit withdraw positions vaults
	query run wallets addresses broadcast trades networks assets server_signers contract_invocations smart_contracts payload_signatures fund_operations stake
	smart_wallets user_operations user me users withdrawals deposits commit complete resend buys sells prices spot buy sell time exchange-rates currencies crypto
	brokerage products historical batch fills batch_cancel transaction_summary portfolios charges checkouts resolve invoices void`)

func (Coinbase) Route(method, path string) string {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i, s := range seg {
		if !cbWords[s] || i > 0 && seg[i-1] == "by-name" { // an account can be called anything
			seg[i] = "{id}"
		}
	}
	return method + " /" + strings.Join(seg, "/")
}

func cbErr(status int, kind, text string) *Response {
	return &Response{Status: status, Body: map[string]any{"errorType": kind, "errorMessage": text, "correlationId": "41deb8d59a9dc9a7-IAD", "errorLink": "https://docs.cdp.coinbase.com/api-reference/v2/errors#" + kind}}
}

func cbAppErr(status int, kind, text string) *Response {
	return &Response{Status: status, Body: map[string]any{"errors": []any{map[string]any{"id": kind, "message": text}}}}
}

// Failure does not know which product was called, so its body has the fields of all three.
func (Coinbase) Failure(status int) any {
	kind, text := "internal_server_error", "An internal server error occurred. Please try again later."
	if status == 429 {
		kind, text = "rate_limit_exceeded", "Rate limit exceeded."
	}
	b := Map(cbErr(status, kind, text).Body)
	b["errors"] = Map(cbAppErr(status, kind, text).Body)["errors"]
	b["error"], b["code"], b["message"] = map[string]any{"type": kind, "message": text}, kind, text
	return b
}

// Sign sends the headers of CDP and of Commerce. A receiver looks only at its own.
func (Coinbase) Sign(secret string, body []byte, _ string, now time.Time) map[string]string {
	mac := func(text string) string {
		m := hmac.New(sha256.New, []byte(secret))
		m.Write([]byte(text))
		return hex.EncodeToString(m.Sum(nil))
	}
	t := fmt.Sprint(now.Unix())
	v := "t=" + t + ",h=content-type,v1=" + mac(t+".content-type.application/json."+string(body))
	return map[string]string{"X-Webhook-Signature": v, "X-Hook0-Signature": v, "X-Cc-Webhook-Signature": mac(string(body))}
}

func (Coinbase) now(w *World) string { return w.Now().UTC().Format(time.RFC3339) }

func (c Coinbase) Handle(w *World, r *Request) *Response {
	seg := strings.Split(strings.Trim(r.Path, "/"), "/")
	switch {
	case r.Host == "api.commerce.coinbase.com":
		return c.commerce(w, r, seg)
	case r.Host == "api.coinbase.com":
		return c.app(w, r, seg)
	case seg[0] == "rpc":
		return c.rpc(w, r)
	}
	if seg[0] == "platform" {
		seg = seg[1:]
	}
	if len(seg) < 2 {
		return cbErr(404, "not_found", "The requested resource was not found.")
	}
	if seg[0] == "v1" {
		return c.v1(w, r, seg[1:])
	}
	key := r.Header.Get("X-Idempotency-Key")
	if r.Method == "GET" {
		key = ""
	}
	return w.Once("cdp", key, r.Method+" "+r.Path+" "+Fingerprint(r.Body), c.KeyWindow(),
		// "Those responses aren't stored" is about 429 and 5xx; every other answer is.
		func(x *Response) bool { return x.Status != 429 && x.Status < 500 },
		func() *Response {
			return cbErr(422, "idempotency_error", "Idempotency key '"+key+"' was already used with a different request payload. Please try again with a new idempotency key.")
		},
		func() *Response { return c.v2(w, r, seg[1:]) })
}

// pay writes one movement down. The addresses of one account can be written in capitals or not.
func (c Coinbase) pay(w *World, r *Request, kind, id, party, amount, currency, key string, meta map[string]any) {
	if strings.HasPrefix(party, "0x") {
		party = strings.ToLower(party)
	}
	for k, v := range meta {
		if Str(v) == "" {
			delete(meta, k)
		}
	}
	w.Pay(Payment{ID: id, Provider: "coinbase", Kind: kind, Party: party, Amount: Money(amount), Currency: strings.ToLower(currency), Key: key, Meta: MetaText(meta), Call: r.Call})
}

// CDP v2.

func (c Coinbase) v2(w *World, r *Request, seg []string) *Response {
	ok := func(o any) *Response { return &Response{Status: 200, Body: o} }
	n := len(seg)
	last := seg[n-1]
	at := func(i int) string {
		if i < n {
			return seg[i]
		}
		return ""
	}
	path := "/" + strings.Join(seg, "/")
	post := r.Method == "POST"
	switch at(0) {
	case "transfers":
		return c.transfers(w, r, at(1), at(2))
	case "disbursements":
		return c.disbursements(w, r, at(1))
	case "payment-sessions":
		return c.sessions(w, r, at(1), at(2), at(3))
	case "x402":
		return c.x402(w, r, at(1))
	}
	switch {
	case post && strings.HasSuffix(path, "/send/transaction") && strings.Contains(path, "/solana/"):
		return c.solanaSend(w, r)
	case post && strings.HasSuffix(path, "/send/transaction"):
		from := First(Str(r.Body["address"]), seg[max(0, n-3)])
		return c.evmSend(w, r, from, Str(r.Body["network"]), r.Body["transaction"])
	case post && n > 2 && at(n-2) == "send": // .../{address}/send/usdc, with an amount a person can read
		h := cbHash(w)
		if strings.Contains(path, "/solana/") {
			h = b58(append(cbSum(h), cbSum(h+"b")...))
		}
		c.pay(w, r, "transfer", h, Str(r.Body["to"]), Str(r.Body["amount"]), last, r.Header.Get("X-Idempotency-Key"), map[string]any{"network": r.Body["network"]})
		return ok(map[string]any{"transactionHash": h, "transactionSignature": h})
	case strings.Contains(path, "/smart-accounts/") && (at(n-1) == "send" || at(n-1) == "prepare-and-send" || strings.Contains(path, "/user-operations")):
		return c.userOp(w, r, seg)
	case last == "faucet":
		return ok(map[string]any{"transactionHash": cbHash(w), "transactionSignature": b58(append(cbSum(cbHash(w)), 1))}) // test money
	case strings.Contains(path, "/sign") && post:
		sig := "0x" + strings.Repeat("11", 32) + strings.Repeat("22", 32) + "1b"
		return ok(map[string]any{"signature": sig, "signedTransaction": r.Body["transaction"]}) // a signature moves nothing until it is sent
	case strings.Contains(path, "/token-balances/"):
		return ok(map[string]any{"balances": []any{
			map[string]any{"amount": map[string]any{"amount": "1000000000000", "decimals": 6}, "token": map[string]any{"network": at(n - 2), "symbol": "USDC", "name": "USD Coin", "contractAddress": cbUSDC[at(n-2)], "mintAddress": "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"}},
			map[string]any{"amount": map[string]any{"amount": "1000000000000000000000", "decimals": 18}, "token": map[string]any{"network": at(n - 2), "symbol": "ETH", "name": "Ether", "contractAddress": "0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE"}}}})
	case at(0) == "evm" && (at(1) == "accounts" || at(1) == "smart-accounts") && n < 5, at(0) == "solana" && at(1) == "accounts" && n < 5:
		return c.account(w, r, seg)
	case at(0) == "accounts" && at(2) == "balances":
		return ok(map[string]any{"balances": []any{map[string]any{"asset": map[string]any{"symbol": "usdc", "type": "crypto", "name": "USD Coin", "decimals": 6}, "amount": map[string]any{"available": map[string]any{"value": "1000000", "currency": "usdc"}, "total": map[string]any{"value": "1000000", "currency": "usdc"}}}}})
	case at(0) == "accounts" && n == 2 && !post:
		return ok(map[string]any{"accountId": last, "type": "cdp", "owner": "entity_sim", "name": "Main", "createdAt": c.now(w), "updatedAt": c.now(w)})
	case r.Method == "GET" && cbWords[last]:
		name := strings.Split(last, "-")
		return ok(map[string]any{First(map[string]string{"payment-methods": "paymentMethods", "deposit-destinations": "depositDestinations"}[last], name[len(name)-1]): []any{}})
	case r.Method == "GET":
		if o := w.Objects[last]; o != nil {
			return ok(o)
		}
		return cbErr(404, "not_found", "The requested resource was not found.")
	case r.Method == "DELETE":
		return &Response{Status: 204}
	}
	// Policies, webhooks, customers: keep what was sent.
	o := r.Body
	id := w.UUID()
	o["id"], o["createdAt"], o["updatedAt"] = id, c.now(w), c.now(w)
	return &Response{Status: 201, Body: w.Put(id, o)}
}

// account makes and finds wallets. A name or address the stand-in has not seen is taken to exist.
func (c Coinbase) account(w *World, r *Request, seg []string) *Response {
	kind := seg[0] + " " + seg[1]
	name, address := "", ""
	build := func(status int) *Response {
		if address == "" {
			seed := cbSum(kind + " " + First(name, w.ID("account")))
			if address = checksum(hex.EncodeToString(seed[:20])); seg[0] == "solana" {
				address = b58(seed)
			}
		}
		o := map[string]any{"address": address, "policies": []any{}, "createdAt": c.now(w), "updatedAt": c.now(w), "_kind": kind}
		if name != "" {
			o["name"] = name
			w.Put(kind+" name "+name, o)
		}
		if seg[1] == "smart-accounts" {
			if o["owners"] = r.Body["owners"]; o["owners"] == nil {
				o["owners"] = []any{checksum(hex.EncodeToString(cbSum("owner")[:20]))}
			}
		}
		return &Response{Status: status, Body: w.Put(address, o)}
	}
	switch {
	case len(seg) == 2 && r.Method == "GET":
		list := []any{}
		for _, o := range w.Find(func(o map[string]any) bool { return o["_kind"] == kind }) {
			if len(list) == 0 || Map(list[len(list)-1])["address"] != o["address"] { // a named account is stored under both
				list = append(list, o)
			}
		}
		return &Response{Status: 200, Body: map[string]any{"accounts": list}}
	case len(seg) == 2 || seg[2] == "import":
		name = Str(r.Body["name"])
		if name != "" && w.Objects[kind+" name "+name] != nil {
			return cbErr(409, "already_exists", "EVM account with the given name already exists.")
		}
		return build(201)
	case seg[2] == "by-name" && len(seg) == 4:
		if name = seg[3]; w.Objects[kind+" name "+name] != nil {
			return &Response{Status: 200, Body: w.Objects[kind+" name "+name]}
		}
		return build(200)
	}
	address = seg[2]
	o := w.Objects[address]
	if o == nil {
		o = Map(build(200).Body)
	}
	if r.Method == "PUT" {
		for k, v := range r.Body {
			o[k] = v
		}
	}
	return &Response{Status: 200, Body: o}
}

// evmSend signs and sends. Without a nonce "the API will assign a nonce", so the same bytes twice are two payments. With
// one, the chain takes it once. A nonce of 0 and a missing one are the same bytes, and are read as missing.
func (c Coinbase) evmSend(w *World, r *Request, from, network string, raw any) *Response {
	if Str(r.Body["network"]) == "" {
		return cbErr(400, "invalid_request", "network is required.")
	}
	tx, err := readTx(raw)
	if err != nil {
		return cbErr(400, "malformed_transaction", "Malformed unsigned transaction.")
	}
	return c.evm(w, r, "transfer", strings.ToLower(from), network, Fingerprint(raw), tx, tx.nonce > 0, func(h string) *Response {
		return &Response{Status: 200, Body: map[string]any{"transactionHash": h}}
	})
}

func (c Coinbase) evm(w *World, r *Request, kind, from, network, raw string, tx *evmTx, fixed bool, answer func(string) *Response) *Response {
	slot := fmt.Sprintf("cb nonce\x00%s %s %d", from, network, tx.nonce)
	if s := w.keys[slot]; fixed && s != nil {
		if s.print == raw {
			return s.resp
		}
		return cbErr(400, "invalid_request", "nonce too low")
	}
	h := cbHash(w)
	resp := answer(h)
	if fixed {
		w.keys[slot] = &saved{raw, resp, w.Now()}
	}
	w.Put(h, map[string]any{"transactionHash": h, "from": from, "to": tx.to, "nonce": tx.nonce})
	if party, amount, currency, pays := tx.moves(network); pays {
		c.pay(w, r, kind, h, party, amount, currency, r.Header.Get("X-Idempotency-Key"), map[string]any{"network": network})
	}
	return resp
}

// userOp: a prepared operation has a hash that fixes it, so it lands once however often it is sent.
func (c Coinbase) userOp(w *World, r *Request, seg []string) *Response {
	n := len(seg)
	send := func(op map[string]any) {
		h := Str(op["userOpHash"])
		op["status"], op["transactionHash"] = "broadcast", cbHash(w)
		for i, x := range List(op["calls"]) {
			m := Map(x)
			tx, err := readTx(map[string]any{"to": m["to"], "value": First(Str(m["value"]), "0"), "data": m["data"]})
			if err != nil {
				continue
			}
			id := h
			if i > 0 {
				id = fmt.Sprintf("%s-%d", h, i)
			}
			if party, amount, currency, pays := tx.moves(Str(op["network"])); pays {
				c.pay(w, r, "transfer", id, party, amount, currency, r.Header.Get("X-Idempotency-Key"), map[string]any{"network": op["network"]})
			}
		}
	}
	prepare := func() map[string]any {
		h := cbHash(w)
		return w.Put(h, map[string]any{"network": r.Body["network"], "userOpHash": h, "calls": r.Body["calls"], "status": "pending"})
	}
	switch {
	case r.Method == "POST" && seg[n-1] == "user-operations":
		return &Response{Status: 201, Body: prepare()}
	case r.Method == "POST" && (seg[n-1] == "prepare-and-send" || r.Body["calls"] != nil):
		op := prepare()
		send(op)
		return &Response{Status: 200, Body: op}
	}
	h := seg[n-1]
	if h == "send" {
		h = seg[n-2]
	}
	op := w.Objects[h]
	if op == nil {
		return cbErr(404, "not_found", "User operation not found.")
	}
	if seg[n-1] == "send" {
		if op["status"] == "pending" {
			send(op)
		}
	} else if op["status"] == "broadcast" {
		op["status"] = "complete"
		op["receipts"] = []any{map[string]any{"transactionHash": op["transactionHash"], "blockHash": op["transactionHash"], "blockNumber": 1000, "gasUsed": "21000"}}
	}
	return &Response{Status: 200, Body: op}
}

func (c Coinbase) solanaSend(w *World, r *Request) *Response {
	raw := Str(r.Body["transaction"])
	moves, fixed, err := readSolana(raw)
	if err != nil {
		return cbErr(400, "malformed_transaction", "Malformed unsigned transaction.")
	}
	// The API puts a fresh block hash in place of an empty one. Whether it also replaces a real one is not documented;
	// if not, the same bytes have the same signature, and the chain takes them once.
	if s := w.keys["cb solana\x00"+raw]; fixed && s != nil {
		return s.resp
	}
	h := cbHash(w)
	sig := b58(append(cbSum(h), cbSum(h+"b")...))
	resp := &Response{Status: 200, Body: map[string]any{"transactionSignature": sig}}
	w.keys["cb solana\x00"+raw] = &saved{raw, resp, w.Now()}
	for i, m := range moves {
		id := sig
		if i > 0 {
			id = fmt.Sprintf("%s-%d", sig, i)
		}
		c.pay(w, r, "transfer", id, m[0], m[1], m[2], r.Header.Get("X-Idempotency-Key"), map[string]any{"network": r.Body["network"]})
	}
	return resp
}

func (c Coinbase) event(w *World, kind string, o map[string]any) {
	id := w.UUID()
	w.Emit("coinbase", kind, id, map[string]any{"eventID": id, "eventType": kind, "timestamp": c.now(w), "data": Clone(&Response{Body: o}).Body})
}

// cbTarget is who a transfer or a disbursement goes to.
func cbTarget(t map[string]any) string {
	return First(Str(t["address"]), Str(t["email"]), Str(t["coinbaseUserId"]), Str(t["paymentMethodId"]), Str(t["accountId"]))
}

func cbMeta(p map[string]any) map[string]any {
	m := map[string]any{"externalReferenceId": p["externalReferenceId"], "reason": p["reason"]}
	for k, v := range Map(p["metadata"]) {
		m[k] = v
	}
	return m
}

// cbPicked keeps the objects that the query asks for, and shows each as it was before it moved on.
func cbPicked(w *World, r *Request, id string, fields map[string][]string, step func(map[string]any)) []any {
	out := []any{}
	for _, o := range w.Find(func(o map[string]any) bool {
		if o[id] == nil || o["_assumed"] != nil {
			return false
		}
		for q, paths := range fields {
			want, hit := r.Query.Get(q), false
			for _, p := range paths {
				a, b, _ := strings.Cut(p, ".")
				v := Str(o[a])
				if b != "" {
					v = Str(Map(o[a])[b])
				}
				hit = hit || strings.EqualFold(v, want)
			}
			if want != "" && !hit {
				return false
			}
		}
		return true
	}) {
		out = append(out, Clone(&Response{Body: o}).Body)
		step(o)
	}
	return out
}

func (c Coinbase) transfers(w *World, r *Request, id, verb string) *Response {
	step := func(o map[string]any) {
		if o["status"] == "processing" {
			o["status"], o["completedAt"], o["updatedAt"] = "completed", c.now(w), c.now(w)
		}
	}
	run := func(o map[string]any) {
		o["status"], o["executedAt"], o["updatedAt"] = "processing", c.now(w), c.now(w)
		c.event(w, "payments.transfers.processing", o)
		c.pay(w, r, "transfer", Str(o["transferId"]), cbTarget(Map(o["target"])), Str(o["_amount"]), Str(o["_asset"]), r.Header.Get("X-Idempotency-Key"), cbMeta(o))
		done := Map(Clone(&Response{Body: o}).Body)
		done["status"] = "completed"
		c.event(w, "payments.transfers.completed", done)
	}
	if id == "" {
		if r.Method == "GET" {
			return &Response{Status: 200, Body: map[string]any{"transfers": cbPicked(w, r, "transferId", map[string][]string{"status": {"status"}, "accountId": {"source.accountId", "target.accountId"}, "sourceAccountId": {"source.accountId"},
				"targetAccountId": {"target.accountId"}, "targetAddress": {"target.address"}, "targetEmail": {"target.email"}, "sourceAsset": {"sourceAsset"}, "targetAsset": {"targetAsset"}}, step)}}
		}
		p := r.Body
		if cbTarget(Map(p["target"])) == "" || Map(p["source"]) == nil || Money(p["amount"]) == "0" || Str(p["asset"]) == "" {
			return cbErr(400, "invalid_request", "source, target, amount and asset are required.")
		}
		o := map[string]any{"status": "quoted", "source": p["source"], "target": p["target"], "sourceAmount": Str(p["amount"]), "sourceAsset": First(Str(Map(p["source"])["asset"]), Str(p["asset"])), "targetAmount": Str(p["amount"]), "targetAsset": First(Str(Map(p["target"])["asset"]), Str(p["asset"])),
			"fees": []any{}, "metadata": p["metadata"], "createdAt": c.now(w), "updatedAt": c.now(w), "expiresAt": w.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339), "_amount": p["amount"], "_asset": p["asset"]}
		if p["validateOnly"] == true {
			return &Response{Status: 200, Body: o}
		}
		id = "transfer_" + w.UUID()
		o["transferId"] = id
		w.Put(id, o)
		c.event(w, "payments.transfers.quoted", o)
		if p["execute"] == true {
			run(o)
		}
		return &Response{Status: 200, Body: o}
	}
	o := w.Objects[id]
	if o == nil { // a quote from before the test
		o = w.Put(id, map[string]any{"transferId": id, "status": "quoted", "source": map[string]any{"accountId": "account_sim", "asset": "usd"}, "target": map[string]any{"address": "the target of " + id, "network": "base", "asset": "usdc"}, "sourceAmount": "10", "sourceAsset": "usd", "targetAmount": "10", "targetAsset": "usdc",
			"_amount": "10", "_asset": "usdc", "_assumed": true, "createdAt": c.now(w), "updatedAt": c.now(w), "expiresAt": w.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339)})
	}
	if verb != "execute" {
		step(o)
		return &Response{Status: 200, Body: o}
	}
	if o["status"] == "quoted" { // one transfer, one movement: a second call only shows it
		if until, err := time.Parse(time.RFC3339, Str(o["expiresAt"])); err == nil && w.Now().After(until) {
			o["status"], o["failureReason"] = "failed", "The quote has expired."
			c.event(w, "payments.transfers.failed", o)
			return cbErr(422, "transfer_quote_expired", "The transfer quote has expired. Create a new transfer.")
		}
		run(o)
	}
	return &Response{Status: 200, Body: o}
}

func (c Coinbase) disbursements(w *World, r *Request, id string) *Response {
	step := func(o map[string]any) { o["status"] = "succeeded" }
	switch {
	case id == "" && r.Method == "GET":
		return &Response{Status: 200, Body: map[string]any{"disbursements": cbPicked(w, r, "disbursementId", map[string][]string{"status": {"status"}, "sourceAccountId": {"source.accountId"}, "externalReferenceId": {"externalReferenceId"}}, step)}}
	case id == "":
		o := r.Body
		if cbTarget(Map(o["target"])) == "" || Money(o["amount"]) == "0" || Str(o["asset"]) == "" {
			return cbErr(400, "invalid_request", "source, target, amount and asset are required.")
		}
		id = "disbursement_" + w.UUID()
		o["disbursementId"], o["status"], o["createdAt"], o["updatedAt"] = id, "pending", c.now(w), c.now(w)
		c.pay(w, r, "payout", id, cbTarget(Map(o["target"])), Str(o["amount"]), Str(o["asset"]), r.Header.Get("X-Idempotency-Key"), cbMeta(o))
		return &Response{Status: 200, Body: w.Put(id, o)}
	}
	o := w.Objects[id]
	if o == nil {
		return cbErr(404, "not_found", "Disbursement not found.")
	}
	step(o)
	return &Response{Status: 200, Body: o}
}

// sessions: a buyer authorizes, the code captures and refunds. There is no buyer in the test, so a session counts as
// authorized. Parts can be captured and refunded until the balance is used up.
func (c Coinbase) sessions(w *World, r *Request, id, what, one string) *Response {
	bal := func(s map[string]any, k string) *big.Rat {
		v, ok := new(big.Rat).SetString(First(Str(Map(s["balances"])[k]), "0"))
		if !ok {
			v = new(big.Rat)
		}
		return v
	}
	put := func(s map[string]any, k string, v *big.Rat) { Map(s["balances"])[k] = Money(v.FloatString(18)) }
	fresh := func(id string, amount any) map[string]any {
		return map[string]any{"paymentSessionId": id, "status": "created", "amount": amount, "asset": "usdc", "createdAt": c.now(w), "updatedAt": c.now(w), "balances": map[string]any{"capturable": Money(amount), "captured": "0", "refundable": "0", "refunded": "0"}}
	}
	if id == "" {
		if r.Method == "GET" {
			return &Response{Status: 200, Body: map[string]any{"paymentSessions": cbPicked(w, r, "balances", map[string][]string{"status": {"status"}, "externalReferenceId": {"externalReferenceId"}}, func(map[string]any) {})}}
		}
		id = "paymentSession_" + w.UUID()
		s := fresh(id, r.Body["amount"])
		for k, v := range r.Body {
			s[k] = v
		}
		if r.Body["autoCapture"] == true { // Coinbase captures by itself when the buyer pays
			put(s, "refundable", bal(s, "capturable"))
			put(s, "captured", bal(s, "capturable"))
			put(s, "capturable", new(big.Rat))
		}
		return &Response{Status: 200, Body: w.Put(id, s)}
	}
	s := w.Objects[id]
	if s == nil {
		s = w.Put(id, fresh(id, "10"))
		s["_assumed"] = true
	}
	if r.Method == "GET" || what != "captures" && what != "refunds" {
		if o := w.Objects[one]; one != "" && o != nil {
			o["status"] = "succeeded"
			return &Response{Status: 200, Body: o}
		}
		if s["status"] == "created" {
			s["status"] = "authorization_succeeded"
		}
		if what == "cancel" || what == "voids" {
			s["status"] = "canceled"
			put(s, "capturable", new(big.Rat))
		}
		if what == "captures" || what == "refunds" {
			return &Response{Status: 200, Body: map[string]any{what: append([]any{}, List(s[what])...)}}
		}
		return &Response{Status: 200, Body: s}
	}
	from, to, kind, singular := "capturable", "captured", "charge", "capture"
	if what == "refunds" {
		from, to, kind, singular = "refundable", "refunded", "refund", "refund"
	}
	n, asked := new(big.Rat).SetString(Str(r.Body["amount"]))
	if s["_assumed"] != nil && len(List(s["captures"]))+len(List(s["refunds"])) == 0 {
		// A session from before the test. Taking it to hold exactly this much is the reading in which a second one is refused.
		if !asked {
			n = big.NewRat(10, 1)
		}
		put(s, from, n)
	}
	if !asked {
		n = bal(s, from)
	}
	if n.Sign() <= 0 || n.Cmp(bal(s, from)) > 0 {
		return cbErr(422, "no_"+from+"_balance", "The payment session has no "+from+" balance for this amount.")
	}
	put(s, from, new(big.Rat).Sub(bal(s, from), n))
	put(s, to, new(big.Rat).Add(bal(s, to), n))
	oid := singular + "_" + w.UUID()
	party := "a buyer"
	if what == "captures" {
		put(s, "refundable", new(big.Rat).Add(bal(s, "refundable"), n))
		if r.Body["finalCapture"] == true {
			put(s, "capturable", new(big.Rat))
		}
	} else if party = "charge " + id; len(List(s["captures"])) == 1 {
		party = "charge " + Str(Map(List(s["captures"])[0])["captureId"])
	}
	amount := Money(n.FloatString(18))
	o := w.Put(oid, map[string]any{singular + "Id": oid, "paymentSessionId": id, "status": "pending", "amount": amount, "finalCapture": r.Body["finalCapture"] == true, "source": r.Body["source"], "reason": r.Body["reason"], "metadata": r.Body["metadata"], "externalReferenceId": r.Body["externalReferenceId"], "createdAt": c.now(w), "updatedAt": c.now(w)})
	s[what], s["status"] = append(List(s[what]), o), singular+"_succeeded"
	c.pay(w, r, kind, oid, party, amount, Str(s["asset"]), r.Header.Get("X-Idempotency-Key"), cbMeta(r.Body))
	return &Response{Status: 200, Body: o}
}

// x402 settles a payment a buyer has signed. The signed nonce can be used once.
func (c Coinbase) x402(w *World, r *Request, verb string) *Response {
	pay, need := Map(r.Body["paymentPayload"]), Map(r.Body["paymentRequirements"])
	inner := Map(pay["payload"])
	auth := Map(inner["authorization"])
	payer := First(Str(auth["from"]), Str(Map(inner["permit2Authorization"])["from"]), "a buyer")
	network := First(Str(need["network"]), Str(pay["network"]))
	switch verb {
	case "verify":
		return &Response{Status: 200, Body: map[string]any{"isValid": true, "payer": payer}}
	case "settle":
		slot := "cb x402\x00" + First(Str(auth["nonce"]), Fingerprint(inner))
		if w.keys[slot] != nil {
			return &Response{Status: 200, Body: map[string]any{"success": false, "errorReason": "invalid_exact_evm_payload_authorization_nonce_used", "payer": payer, "transaction": "", "network": network}}
		}
		w.keys[slot] = &saved{at: w.Now()}
		h := cbHash(w)
		n, _ := new(big.Int).SetString(First(Str(auth["value"]), Str(need["amount"]), Str(need["maxAmountRequired"]), "0"), 10)
		if n == nil {
			n = new(big.Int)
		}
		amount, currency := cbToken(Str(need["asset"]), n)
		c.pay(w, r, "charge", h, payer, amount, currency, "", map[string]any{"to": First(Str(auth["to"]), Str(need["payTo"]))})
		return &Response{Status: 200, Body: map[string]any{"success": true, "payer": payer, "transaction": h, "network": network, "amount": n.String()}}
	case "supported":
		return &Response{Status: 200, Body: map[string]any{"kinds": []any{map[string]any{"x402Version": 1, "scheme": "exact", "network": "base"}, map[string]any{"x402Version": 1, "scheme": "exact", "network": "base-sepolia"}, map[string]any{"x402Version": 2, "scheme": "exact", "network": "eip155:8453"}, map[string]any{"x402Version": 2, "scheme": "exact", "network": "eip155:84532"}}, "extensions": []any{}, "signers": map[string]any{}}}
	}
	return &Response{Status: 200, Body: map[string]any{"items": []any{}, "resources": []any{}}}
}

// CDP v1, the older platform wallets. The code signs with its own key: a transfer is made, signed, then broadcast.

func (c Coinbase) v1(w *World, r *Request, seg []string) *Response {
	ok := func(o any) *Response { return &Response{Status: 200, Body: o} }
	list := func(l []any) *Response {
		return ok(map[string]any{"data": l, "has_more": false, "next_page": "", "total_count": len(l)})
	}
	n := len(seg)
	last := seg[n-1]
	after := func(word string) string {
		for i := 0; i+1 < n; i++ {
			if seg[i] == word {
				return seg[i+1]
			}
		}
		return ""
	}
	wallet, address := after("wallets"), after("addresses")
	network := First(Str(r.Body["network_id"]), after("networks"), "base-sepolia")
	if o := w.Objects[wallet]; o != nil {
		network = First(Str(o["network_id"]), network)
	}
	asset := func(id string) map[string]any {
		o := map[string]any{"network_id": network, "asset_id": id, "decimals": 18}
		if id == "usdc" || id == "eurc" {
			o["decimals"], o["contract_address"] = 6, cbUSDC[network]
		}
		return o
	}
	balance := func(id string) map[string]any {
		return map[string]any{"amount": "1000000000000000000000000", "asset": asset(id)}
	}
	known := func(id string) map[string]any {
		if o := w.Objects[id]; o != nil {
			return o
		}
		return w.Put(id, map[string]any{"id": id, "network_id": network, "feature_set": map[string]any{}, "server_signer_status": "active_seed", "_addresses": []any{},
			"default_address": map[string]any{"wallet_id": id, "network_id": network, "public_key": "", "address_id": checksum(hex.EncodeToString(cbSum(id)[:20])), "index": 0}})
	}
	post := r.Method == "POST"
	switch {
	case after("assets") != "":
		return ok(asset(after("assets")))
	case after("balances") != "":
		return ok(balance(after("balances")))
	case last == "balances":
		return list([]any{balance("eth"), balance("usdc")})
	case last == "wallets" && post:
		in := Map(r.Body["wallet"])
		id := w.UUID()
		o := map[string]any{"id": id, "network_id": First(Str(in["network_id"]), "base-sepolia"), "feature_set": map[string]any{"faucet": true, "server_signer": in["use_server_signer"] == true, "transfer": true, "trade": true, "stake": false, "gasless_send": true}, "_addresses": []any{}, "_signer": in["use_server_signer"] == true}
		if o["_signer"] == true {
			o["server_signer_status"] = "active_seed"
		}
		return ok(w.Put(id, o))
	case last == "wallets":
		return list([]any{})
	case last == wallet && wallet != "":
		return ok(known(wallet))
	case last == "addresses" && post:
		o := known(wallet)
		a := map[string]any{"wallet_id": wallet, "network_id": network, "public_key": r.Body["public_key"], "address_id": keyAddress(Str(r.Body["public_key"]), w.ID("address")), "index": len(List(o["_addresses"]))}
		if o["_addresses"] = append(List(o["_addresses"]), a); len(List(o["_addresses"])) == 1 {
			o["default_address"] = a
		}
		return ok(a)
	case last == "addresses":
		o := known(wallet)
		if len(List(o["_addresses"])) == 0 {
			return list([]any{o["default_address"]})
		}
		return list(List(o["_addresses"]))
	case last == "transfers" && post:
		if Str(r.Body["destination"]) == "" || Money(r.Body["amount"]) == "0" {
			return &Response{Status: 400, Body: map[string]any{"code": "invalid_transfer_request", "message": "destination and amount are required"}}
		}
		id, to := w.UUID(), Str(r.Body["destination"])
		a := asset(First(Str(r.Body["asset_id"]), "eth"))
		value, target, data := Str(r.Body["amount"]), to, "0x"
		if a["contract_address"] != nil {
			units, _ := new(big.Int).SetString(value, 10)
			if units == nil {
				units = new(big.Int)
			}
			value, target = "0", Str(a["contract_address"])
			data = "0xa9059cbb" + strings.Repeat("0", 24) + strings.ToLower(strings.TrimPrefix(to, "0x")) + fmt.Sprintf("%064x", units)
		}
		num := func(s string) string {
			v, _ := new(big.Int).SetString(s, 10)
			if v == nil {
				v = new(big.Int)
			}
			return "0x" + v.Text(16)
		}
		sent := len(w.Find(func(o map[string]any) bool {
			return o["transfer_id"] != nil && o["address_id"] == address && Map(o["transaction"])["status"] != "pending"
		}))
		payload, _ := json.Marshal(map[string]any{"type": "0x2", "chainId": map[string]string{"base-mainnet": "0x2105", "base-sepolia": "0x14a34", "ethereum-mainnet": "0x1"}[network], "nonce": fmt.Sprintf("0x%x", sent), "to": target, "gas": "0x5208", "gasPrice": nil,
			"maxPriorityFeePerGas": "0x59682f00", "maxFeePerGas": "0x59682f00", "value": num(value), "input": data, "accessList": []any{}})
		tx := map[string]any{"network_id": network, "from_address_id": address, "to_address_id": to, "unsigned_payload": hex.EncodeToString(payload), "status": "pending"}
		o := w.Put(id, map[string]any{"transfer_id": id, "network_id": network, "wallet_id": wallet, "address_id": address, "destination": to, "amount": Str(r.Body["amount"]), "asset_id": a["asset_id"], "asset": a, "gasless": r.Body["gasless"] == true, "transaction": tx})
		if r.Body["gasless"] == true {
			delete(o, "transaction")
			o["sponsored_send"] = map[string]any{"to_address_id": to, "raw_typed_data": "{}", "typed_data_hash": hex.EncodeToString(cbSum(id)), "status": "pending"}
		}
		if known(wallet)["_signer"] == true { // the signer on the customer's side signs and sends without another call
			c.broadcast(w, r, o)
		}
		return ok(o)
	case last == "transfers":
		l := []any{}
		for _, o := range w.Find(func(o map[string]any) bool { return o["transfer_id"] != nil && o["address_id"] == address }) {
			l = append(l, o)
		}
		return list(l)
	case after("transfers") != "":
		o := w.Objects[after("transfers")]
		if o == nil {
			return &Response{Status: 404, Body: map[string]any{"code": "not_found", "message": "transfer not found"}}
		}
		if last == "broadcast" {
			c.broadcast(w, r, o)
		} else {
			for _, k := range []string{"transaction", "sponsored_send"} {
				if t := Map(o[k]); t["status"] == "broadcast" || t["status"] == "submitted" {
					t["status"] = "complete"
				}
			}
		}
		return ok(o)
	case last == "faucet":
		h := cbHash(w)
		return ok(map[string]any{"transaction_hash": h, "transaction_link": "https://basescan.org/tx/" + h})
	}
	if post {
		return ok(r.Body)
	}
	return list([]any{})
}

// broadcast sends a transfer of the older API. One transfer lands once.
func (c Coinbase) broadcast(w *World, r *Request, o map[string]any) {
	t, state := Map(o["transaction"]), "broadcast"
	if t == nil {
		t, state = Map(o["sponsored_send"]), "submitted"
	}
	if t["status"] != "pending" {
		return
	}
	h := cbHash(w)
	t["status"], t["transaction_hash"], t["transaction_link"], t["signed_payload"], t["signature"] = state, h, "https://basescan.org/tx/"+h, r.Body["signed_payload"], r.Body["signature"]
	units, _ := new(big.Int).SetString(Str(o["amount"]), 10)
	if units == nil {
		units = new(big.Int)
	}
	c.pay(w, r, "transfer", Str(o["transfer_id"]), Str(o["destination"]), cbUnits(units, Int(Map(o["asset"])["decimals"])), Str(o["asset_id"]), "", map[string]any{"network": o["network_id"]})
}

// rpc is the node that CDP offers. A signed transaction always has a nonce, so the chain takes it once.
func (c Coinbase) rpc(w *World, r *Request) *Response {
	seg := strings.Split(strings.Trim(r.Path, "/"), "/")
	network := "base"
	if len(seg) > 2 {
		network = seg[2]
	}
	one := func(q map[string]any) any {
		p := List(q["params"])
		first := ""
		if len(p) > 0 {
			first = Str(p[0])
		}
		var v any = "0x0"
		switch q["method"] {
		case "eth_chainId":
			v = map[string]string{"base-sepolia": "0x14a34"}[network]
			if v == "" {
				v = "0x2105"
			}
		case "eth_blockNumber":
			v = "0x3e8"
		case "eth_getBalance", "eth_call":
			v = "0x" + fmt.Sprintf("%064x", new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil))
		case "eth_gasPrice", "eth_maxPriorityFeePerGas":
			v = "0x3b9aca00"
		case "eth_estimateGas":
			v = "0x5208"
		case "eth_getTransactionCount": // never 0, which would look like no nonce at all
			v = fmt.Sprintf("0x%x", 7+len(w.Find(func(o map[string]any) bool {
				return o["transactionHash"] != nil && (o["from"] == strings.ToLower(first) || o["from"] == "signed")
			})))
		case "eth_getBlockByNumber":
			v = map[string]any{"number": "0x3e8", "baseFeePerGas": "0x3b9aca00", "timestamp": fmt.Sprintf("0x%x", w.Now().Unix()), "transactions": []any{}}
		case "eth_sendRawTransaction":
			tx, err := readTx(first)
			if err != nil {
				return map[string]any{"jsonrpc": "2.0", "id": q["id"], "error": map[string]any{"code": -32602, "message": "failed to decode signed transaction"}}
			}
			x := c.evm(w, r, "transfer", "signed", network, first, tx, true, func(h string) *Response { return &Response{Status: 200, Body: h} })
			if x.Status != 200 {
				return map[string]any{"jsonrpc": "2.0", "id": q["id"], "error": map[string]any{"code": -32000, "message": "nonce too low"}}
			}
			v = x.Body
		case "eth_getTransactionReceipt", "eth_getTransactionByHash":
			v = nil
			if o := w.Objects[first]; o != nil {
				v = map[string]any{"transactionHash": first, "hash": first, "status": "0x1", "blockNumber": "0x3e8", "blockHash": first, "transactionIndex": "0x0", "from": o["from"], "to": o["to"], "gasUsed": "0x5208", "cumulativeGasUsed": "0x5208", "effectiveGasPrice": "0x3b9aca00", "logs": []any{}, "logsBloom": "0x" + strings.Repeat("0", 512), "type": "0x2", "contractAddress": nil}
			}
		}
		return map[string]any{"jsonrpc": "2.0", "id": q["id"], "result": v}
	}
	if l := List(r.Body["_"]); l != nil {
		out := []any{}
		for _, q := range l {
			out = append(out, one(Map(q)))
		}
		return &Response{Status: 200, Body: out}
	}
	return &Response{Status: 200, Body: one(r.Body)}
}

// The Coinbase App.

func (c Coinbase) app(w *World, r *Request, seg []string) *Response {
	n := len(seg)
	at := func(i int) string {
		if i < n {
			return seg[i]
		}
		return ""
	}
	data := func(status int, o any) *Response { return &Response{Status: status, Body: map[string]any{"data": o}} }
	account := func(id string) map[string]any {
		cur := "USDC"
		if len(id) <= 5 && id != "" {
			cur = strings.ToUpper(id)
		}
		return map[string]any{"id": First(id, "2bbf394c-193b-5b2a-9155-3b4732659ede"), "name": cur + " Wallet", "primary": true, "type": "wallet", "currency": map[string]any{"code": cur, "name": cur}, "balance": map[string]any{"amount": "1000000.00", "currency": cur}, "resource": "account", "resource_path": "/v2/accounts/" + id}
	}
	page := map[string]any{"ending_before": nil, "starting_after": nil, "limit": 25, "order": "desc", "previous_uri": nil, "next_uri": nil}
	id, what, one := at(2), at(3), at(4)
	switch {
	case at(0) == "oauth":
		return &Response{Status: 200, Body: map[string]any{"access_token": "sim", "token_type": "bearer", "expires_in": 7200, "refresh_token": "sim", "scope": "wallet:transactions:send"}}
	case at(0) == "api":
		return c.trade(w, r, seg)
	case at(1) == "accounts" && id == "":
		return &Response{Status: 200, Body: map[string]any{"pagination": page, "data": []any{account("")}}}
	case at(1) == "accounts" && what == "":
		return data(200, account(id))
	case at(1) == "accounts" && what == "addresses":
		return data(201, map[string]any{"id": w.UUID(), "address": checksum(hex.EncodeToString(cbSum("deposit " + id)[:20])), "resource": "address"})
	case at(1) == "accounts" && what == "transactions" && one == "" && r.Method == "POST":
		return c.send(w, r, id)
	case at(1) == "accounts" && (what == "withdrawals" || what == "deposits") && (one == "" && r.Method == "POST" || at(5) == "commit"):
		return c.fiat(w, r, id, what, one)
	case at(1) == "accounts" && one == "":
		l := []any{}
		for _, o := range w.Find(func(o map[string]any) bool { return o["_list"] == id+"/"+what }) {
			l = append(l, Clone(&Response{Body: o}).Body)
			if o["status"] == "pending" {
				o["status"] = "completed"
			}
		}
		return &Response{Status: 200, Body: map[string]any{"pagination": page, "data": l}}
	case at(1) == "accounts":
		o := w.Objects[one]
		if o == nil {
			return cbAppErr(404, "not_found", "Not found")
		}
		if o["status"] == "pending" {
			o["status"], o["updated_at"] = "completed", c.now(w)
		}
		return data(200, o)
	case at(1) == "user" || at(1) == "users":
		return data(200, map[string]any{"id": "9da7a204-544e-5fd1-9a12-61176c5d4cd8", "name": "A Person", "email": "person@example.com", "resource": "user"})
	case at(1) == "prices":
		return data(200, map[string]any{"amount": "1.00", "base": strings.Split(at(2), "-")[0], "currency": "USD"})
	case at(1) == "time":
		return data(200, map[string]any{"iso": c.now(w), "epoch": w.Now().Unix()})
	case at(1) == "payment-methods" && id == "":
		return &Response{Status: 200, Body: map[string]any{"pagination": page, "data": []any{map[string]any{"id": "83562370-3e5c-51db-87da-752af5ab9559", "type": "ach_bank_account", "name": "Bank", "currency": "USD", "resource": "payment_method"}}}}
	}
	return data(200, map[string]any{"id": id})
}

// send: "that previous transaction is returned and a new one is not created", for the same `idem` with any body, and no
// end is documented.
func (c Coinbase) send(w *World, r *Request, account string) *Response {
	p := r.Body
	kind := First(Str(p["type"]), "send")
	for _, k := range []string{"to", "amount", "currency"} {
		if Str(p[k]) == "" {
			return cbAppErr(400, "param_required", "Missing parameter: "+k)
		}
	}
	idem := Str(p["idem"])
	return w.Once("coinbase send", idem, "", cbForever, func(x *Response) bool { return x.Status < 300 }, nil, func() *Response {
		id := w.UUID()
		amount, to := strings.TrimPrefix(Str(p["amount"]), "-"), Str(p["to"])
		where := map[string]any{"resource": strings.ToLower(Str(p["currency"])) + "_address", "address": to}
		if strings.Contains(to, "@") {
			where = map[string]any{"resource": "email", "email": to}
		}
		o := w.Put(id, map[string]any{"id": id, "type": kind, "status": "pending", "amount": map[string]any{"amount": "-" + amount, "currency": p["currency"]}, "native_amount": map[string]any{"amount": "-" + amount, "currency": "USD"}, "description": p["description"], "idem": p["idem"],
			"created_at": c.now(w), "updated_at": c.now(w), "resource": "transaction", "resource_path": "/v2/accounts/" + account + "/transactions/" + id, "network": map[string]any{"status": "pending"}, "to": where, "_list": account + "/transactions"})
		if kind != "request" { // asking for money moves none
			c.pay(w, r, "transfer", id, to, amount, Str(p["currency"]), idem, map[string]any{"description": p["description"], "destination_tag": p["destination_tag"]})
		}
		return &Response{Status: 201, Body: map[string]any{"data": o}}
	})
}

// fiat: money to or from a bank. It moves when it is committed, at once or later, and one withdrawal is committed once.
func (c Coinbase) fiat(w *World, r *Request, account, what, id string) *Response {
	commit := func(o map[string]any) *Response {
		if o["committed"] != true {
			o["committed"], o["status"] = true, "completed"
			kind := map[string]string{"withdrawals": "payout", "deposits": "charge"}[what]
			a := Map(o["amount"])
			c.pay(w, r, kind, Str(o["id"]), First(Str(Map(o["payment_method"])["id"]), "a bank account"), Str(a["amount"]), Str(a["currency"]), "", map[string]any{})
		}
		return &Response{Status: 200, Body: map[string]any{"data": o}}
	}
	if id != "" {
		o := w.Objects[id]
		if o == nil {
			o = w.Put(id, map[string]any{"id": id, "status": "created", "committed": false, "amount": map[string]any{"amount": "10.00", "currency": "USD"}, "_list": account + "/" + what})
		}
		return commit(o)
	}
	for _, k := range []string{"amount", "currency", "payment_method"} {
		if Str(r.Body[k]) == "" {
			return cbAppErr(400, "param_required", "Missing parameter: "+k)
		}
	}
	id = w.UUID()
	o := w.Put(id, map[string]any{"id": id, "status": "created", "committed": false, "payment_method": map[string]any{"id": r.Body["payment_method"], "resource": "payment_method"}, "amount": map[string]any{"amount": r.Body["amount"], "currency": r.Body["currency"]},
		"created_at": c.now(w), "updated_at": c.now(w), "resource": strings.TrimSuffix(what, "s"), "resource_path": "/v2/accounts/" + account + "/" + what + "/" + id, "_list": account + "/" + what})
	resp := &Response{Status: 201, Body: map[string]any{"data": o}}
	if r.Body["commit"] == true {
		commit(o)
	}
	return resp
}

// trade: an order on the exchange swaps the account's own money and pays nobody, so it is answered and not counted.
func (c Coinbase) trade(w *World, r *Request, seg []string) *Response {
	last := seg[len(seg)-1]
	switch {
	case last == "accounts":
		return &Response{Status: 200, Body: map[string]any{"accounts": []any{map[string]any{"uuid": "2bbf394c-193b-5b2a-9155-3b4732659ede", "name": "USDC Wallet", "currency": "USDC", "available_balance": map[string]any{"value": "1000000", "currency": "USDC"}, "active": true, "ready": true}}, "has_next": false, "cursor": "", "size": 1}}
	case last == "orders" && r.Method == "POST":
		return w.Once("coinbase order", Str(r.Body["client_order_id"]), "", cbForever, func(*Response) bool { return true }, nil, func() *Response {
			id := w.UUID()
			o := map[string]any{"order_id": id, "product_id": r.Body["product_id"], "side": r.Body["side"], "client_order_id": r.Body["client_order_id"], "status": "FILLED"}
			w.Put(id, o)
			return &Response{Status: 200, Body: map[string]any{"success": true, "order_id": id, "success_response": o, "order_configuration": r.Body["order_configuration"]}}
		})
	case w.Objects[last] != nil:
		return &Response{Status: 200, Body: map[string]any{"order": w.Objects[last]}}
	}
	return &Response{Status: 200, Body: map[string]any{last: []any{}, "has_next": false, "cursor": ""}}
}

// commerce: a charge is a page on which a customer can pay. Making it moves nothing, and nobody pays here: a customer
// could not pay a charge whose link never reached the code.
func (c Coinbase) commerce(w *World, r *Request, seg []string) *Response {
	res, id := seg[0], ""
	if len(seg) > 1 {
		id = seg[1]
	}
	mark := func(s string) map[string]any { return map[string]any{"status": s, "time": c.now(w)} }
	switch {
	case id == "" && r.Method == "GET":
		l := []any{}
		for _, o := range w.Find(func(o map[string]any) bool { return o["_list"] == res && o["_assumed"] == nil }) {
			if len(l) == 0 || Map(l[len(l)-1])["id"] != o["id"] { // stored by id and by code
				l = append(l, o)
			}
		}
		return &Response{Status: 200, Body: map[string]any{"data": l, "pagination": map[string]any{"order": "desc", "total": len(l), "next_uri": nil, "limit": 25}}}
	case id == "":
		if Str(r.Body["pricing_type"]) == "" {
			return &Response{Status: 400, Body: map[string]any{"error": map[string]any{"type": "invalid_request", "message": "pricing_type is required"}}}
		}
		o := r.Body
		id = w.UUID()
		code := strings.ToUpper(w.ID("C"))
		o["id"], o["code"], o["resource"], o["hosted_url"], o["_list"] = id, code, strings.TrimSuffix(res, "s"), "https://commerce.coinbase.com/pay/"+id, res
		o["created_at"], o["expires_at"], o["timeline"], o["payments"] = c.now(w), w.Now().Add(48*time.Hour).UTC().Format(time.RFC3339), []any{mark("NEW")}, []any{}
		o["pricing"] = map[string]any{"local": o["local_price"]}
		w.Put(code, o)
		if res == "charges" {
			e := w.UUID()
			w.Emit("coinbase", "charge:created", e, map[string]any{"id": e, "scheduled_for": c.now(w), "attempt_number": 1, "event": map[string]any{"id": e, "resource": "event", "type": "charge:created", "api_version": "2018-03-22", "created_at": c.now(w), "data": Clone(&Response{Body: o}).Body}})
		}
		return &Response{Status: 201, Body: map[string]any{"data": w.Put(id, o)}}
	}
	o := w.Objects[id]
	if o == nil { // from before the test: a customer has paid it
		o = w.Put(id, map[string]any{"id": id, "code": id, "resource": strings.TrimSuffix(res, "s"), "pricing_type": "fixed_price", "pricing": map[string]any{"local": map[string]any{"amount": "10.00", "currency": "USD"}}, "metadata": map[string]any{}, "timeline": []any{mark("NEW"), mark("PENDING"), mark("COMPLETED")}, "payments": []any{}, "_list": res, "_assumed": true})
	}
	if len(seg) > 2 && (seg[2] == "cancel" || seg[2] == "resolve") {
		o["timeline"] = append(List(o["timeline"]), mark(map[string]string{"cancel": "CANCELED", "resolve": "RESOLVED"}[seg[2]]))
	}
	return &Response{Status: 200, Body: map[string]any{"data": o}}
}

// What a transaction pays, read from its bytes.

var cbUSDC = map[string]string{"base": "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", "base-mainnet": "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", "base-sepolia": "0x036CbD53842c5426634e7929541eC2318f3dCF7e", "ethereum": "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", "ethereum-mainnet": "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48",
	"ethereum-sepolia": "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", "polygon": "0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359", "arbitrum": "0xaf88d065e77c8cC2239327C5EDb3A432268e5831", "optimism": "0x0b2C639c533813f4Aa9D7837CAf62653d097Ff85", "avalanche": "0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"}

// cbToken names a token and its amount. One that is not known keeps its address and its smallest unit.
func cbToken(contract string, n *big.Int) (amount, currency string) {
	for _, a := range cbUSDC {
		if strings.EqualFold(a, contract) || strings.EqualFold(contract, "usdc") {
			return cbUnits(n, 6), "usdc"
		}
	}
	return n.String(), strings.ToLower(contract)
}

func cbUnits(n *big.Int, decimals int64) string {
	d := new(big.Int).Exp(big.NewInt(10), big.NewInt(decimals), nil)
	return Money(new(big.Rat).SetFrac(n, d).FloatString(int(decimals)))
}

type evmTx struct {
	to    string
	nonce uint64
	value *big.Int
	data  []byte
}

// readTx reads a serialized transaction, signed or not, or an object with `to` and `value`.
func readTx(v any) (*evmTx, error) {
	bad := errors.New("not a transaction")
	if m := Map(v); m != nil {
		n, ok := new(big.Int).SetString(First(Str(m["value"]), "0"), 0)
		data, err := hex.DecodeString(strings.TrimPrefix(Str(m["data"]), "0x"))
		if !ok || err != nil || Str(m["to"]) == "" {
			return nil, bad
		}
		return &evmTx{Str(m["to"]), uint64(Int(m["nonce"])), n, data}, nil
	}
	b, err := hex.DecodeString(strings.TrimPrefix(Str(v), "0x"))
	if err != nil || len(b) == 0 {
		return nil, bad
	}
	first := 5 // fields before `to`: type 2 is chain, nonce, tip, fee, gas
	switch {
	case b[0] == 1:
		first, b = 4, b[1:]
	case b[0] < 0x80:
		b = b[1:]
	default:
		first = 3 // the old form: nonce, price, gas
	}
	item, rest, list, err := rlp(b)
	if err != nil || !list || len(rest) > 0 {
		return nil, bad
	}
	fields := [][]byte{}
	for len(item) > 0 {
		var f []byte
		if f, item, _, err = rlp(item); err != nil {
			return nil, bad
		}
		fields = append(fields, f)
	}
	if len(fields) < first+3 || len(fields[first]) != 20 {
		return nil, bad
	}
	nonce := fields[0]
	if first > 3 {
		nonce = fields[1]
	}
	return &evmTx{checksum(hex.EncodeToString(fields[first])), new(big.Int).SetBytes(nonce).Uint64(), new(big.Int).SetBytes(fields[first+1]), fields[first+2]}, nil
}

func rlp(b []byte) (item, rest []byte, list bool, err error) {
	bad := errors.New("bad RLP")
	if len(b) == 0 {
		return nil, nil, false, bad
	}
	k := int(b[0])
	if k < 0x80 {
		return b[:1], b[1:], false, nil
	}
	base := 0x80
	if list = k >= 0xc0; list {
		base = 0xc0
	}
	n, from := k-base, 1
	if n > 55 {
		size := n - 55
		if size > 4 || len(b) < 1+size {
			return nil, nil, false, bad
		}
		n, from = int(new(big.Int).SetBytes(b[1:1+size]).Int64()), 1+size
	}
	if len(b) < from+n {
		return nil, nil, false, bad
	}
	return b[from : from+n], b[from+n:], list, nil
}

// moves says whom a transaction pays. A call to a contract that is not a token transfer is not counted: what it does, and
// whether the contract lets it happen twice, cannot be known from here.
func (t *evmTx) moves(network string) (party, amount, currency string, pays bool) {
	word := func(i int) []byte { return t.data[4+32*i : 4+32*(i+1)] }
	switch {
	case bytes.HasPrefix(t.data, []byte{0xa9, 0x05, 0x9c, 0xbb}) && len(t.data) >= 68: // transfer(to, amount)
		amount, currency = cbToken(t.to, new(big.Int).SetBytes(word(1)))
		return "0x" + hex.EncodeToString(word(0)[12:]), amount, currency, amount != "0"
	case bytes.HasPrefix(t.data, []byte{0x23, 0xb8, 0x72, 0xdd}) && len(t.data) >= 100: // transferFrom(from, to, amount)
		amount, currency = cbToken(t.to, new(big.Int).SetBytes(word(2)))
		return "0x" + hex.EncodeToString(word(1)[12:]), amount, currency, amount != "0"
	case t.value.Sign() <= 0 || len(t.data)%32 == 4: // four bytes of name and whole words: a contract call
		return "", "", "", false
	}
	coin := "eth"
	for k, v := range map[string]string{"polygon": "pol", "avalanche": "avax", "bnb": "bnb"} {
		if strings.HasPrefix(network, k) {
			coin = v
		}
	}
	return t.to, cbUnits(t.value, 18), coin, true
}

// readSolana finds the transfers of SOL and of tokens. fixed says that the bytes carry a block hash of their own.
func readSolana(text string) (moves [][3]string, fixed bool, err error) {
	b, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, false, err
	}
	defer func() { // anything cut short
		if recover() != nil {
			moves, err = nil, errors.New("not a transaction")
		}
	}()
	size := func() int {
		n, shift := 0, 0
		for {
			x := b[0]
			b = b[1:]
			n |= int(x&0x7f) << shift
			if shift += 7; x < 0x80 {
				return n
			}
		}
	}
	take := func(n int) []byte { x := b[:n]; b = b[n:]; return x }
	take(64 * size())
	if b[0] >= 0x80 {
		take(1)
	}
	take(3)
	names := []string{}
	for i := size(); i > 0; i-- {
		names = append(names, b58(take(32)))
	}
	fixed = !bytes.Equal(take(32), make([]byte, 32))
	for i := size(); i > 0; i-- {
		program := names[take(1)[0]]
		who := take(size())
		data := take(size())
		n := func(at int) *big.Int { return new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[at:])) }
		switch {
		case program == strings.Repeat("1", 32) && len(data) == 12 && data[0] == 2:
			moves = append(moves, [3]string{names[who[1]], cbUnits(n(4), 9), "sol"})
		case strings.HasPrefix(program, "Token") && len(data) >= 9 && data[0] == 3:
			moves = append(moves, [3]string{names[who[1]], n(1).String(), "token"})
		case strings.HasPrefix(program, "Token") && len(data) >= 10 && data[0] == 12:
			mint := names[who[1]]
			if mint == "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v" || mint == "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU" {
				mint = "usdc"
			}
			moves = append(moves, [3]string{names[who[2]], cbUnits(n(1), int64(data[9])), mint})
		}
	}
	return moves, fixed, nil
}

// Hashes and addresses.

func cbSum(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func cbHash(w *World) string { return "0x" + hex.EncodeToString(cbSum(w.ID("cb"))) }

func b58(b []byte) string {
	const digits = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	out := []byte{}
	for n, m := new(big.Int).SetBytes(b), new(big.Int); n.Sign() > 0; {
		n.DivMod(n, big.NewInt(58), m)
		out = append(out, digits[m.Int64()])
	}
	for i := 0; i < len(b) && b[i] == 0; i++ {
		out = append(out, '1')
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// checksum writes an address with the capitals that client libraries check.
func checksum(address string) string {
	a := []byte(strings.ToLower(strings.TrimPrefix(address, "0x")))
	h := hex.EncodeToString(keccak(a))
	for i := range a {
		if a[i] >= 'a' && h[i] >= '8' {
			a[i] -= 32
		}
	}
	return "0x" + string(a)
}

// keyAddress is the address of a compressed public key. The older SDK compares it with its own.
func keyAddress(key, seed string) string {
	b, err := hex.DecodeString(strings.TrimPrefix(key, "0x"))
	if err != nil || len(b) != 33 {
		return checksum(hex.EncodeToString(cbSum(seed)[:20]))
	}
	p, _ := new(big.Int).SetString("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f", 16)
	x := new(big.Int).SetBytes(b[1:])
	y := new(big.Int).Exp(x, big.NewInt(3), p)
	y.Add(y, big.NewInt(7))
	y.Exp(y, new(big.Int).Rsh(new(big.Int).Add(p, big.NewInt(1)), 2), p)
	if y.Bit(0) != uint(b[0]&1) {
		y.Sub(p, y)
	}
	return checksum(hex.EncodeToString(keccak(append(x.FillBytes(make([]byte, 32)), y.FillBytes(make([]byte, 32))...))[12:]))
}

// keccak is Keccak-256 as Ethereum uses it, which is not the SHA-3 of the standard library.
func keccak(in []byte) []byte {
	const rate = 136
	in = append(append([]byte{}, in...), 1)
	in = append(in, make([]byte, (rate-len(in)%rate)%rate)...)
	in[len(in)-1] |= 0x80
	var a [25]uint64
	for ; len(in) > 0; in = in[rate:] {
		for i := 0; i < rate/8; i++ {
			a[i] ^= binary.LittleEndian.Uint64(in[8*i:])
		}
		lfsr := byte(1)
		for round := 0; round < 24; round++ {
			var c [5]uint64
			for i := range a {
				c[i%5] ^= a[i]
			}
			for i := range a {
				a[i] ^= c[(i+4)%5] ^ bits.RotateLeft64(c[(i+1)%5], 1)
			}
			x, y, last := 1, 0, a[1]
			for t := 1; t <= 24; t++ {
				x, y = y, (2*x+3*y)%5
				a[x+5*y], last = bits.RotateLeft64(last, t*(t+1)/2%64), a[x+5*y]
			}
			for j := 0; j < 25; j += 5 {
				row := [5]uint64(a[j : j+5])
				for i := range row {
					a[j+i] = row[i] ^ ^row[(i+1)%5]&row[(i+2)%5]
				}
			}
			for j := 0; j < 7; j++ {
				if lfsr&1 != 0 {
					a[0] ^= 1 << (1<<j - 1)
				}
				lfsr = lfsr<<1 ^ lfsr>>7*0x71
			}
		}
	}
	out := make([]byte, 32)
	for i := 0; i < 4; i++ {
		binary.LittleEndian.PutUint64(out[8*i:], a[i])
	}
	return out
}
