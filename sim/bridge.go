package sim

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Bridge, API v0. Rules and quotes: docs/PROVIDERS.md.
type Bridge struct{}

func init() { Register(Bridge{}) }

func (Bridge) Name() string             { return "bridge" }
func (Bridge) Hosts() []string          { return []string{"api.bridge.xyz", "api.sandbox.bridge.xyz"} }
func (Bridge) KeyWindow() time.Duration { return 24 * time.Hour }

// bridgeWords stand in a path where an id could stand.
var bridgeWords = set("tos_links static_templates pending total_balances whoami drains history configurations fees fee_external_account cards countries occupation_codes")

func (Bridge) Route(method, path string) string {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i, s := range seg {
		if i > 0 && (i%2 == 0 && !bridgeWords[s] || strings.ContainsAny(s, "0123456789")) {
			seg[i] = "{id}"
		}
	}
	return method + " /" + strings.Join(seg, "/")
}

func bridgeErr(status int, code, msg, field string) *Response {
	e := map[string]any{"code": code, "message": msg}
	if field != "" {
		e["source"] = map[string]any{"location": "body", "key": field}
	}
	return &Response{Status: status, Body: e}
}

func (Bridge) Failure(status int) any {
	if status == 429 {
		return map[string]any{"error": "Request Rate Limited", "message": "Too many requests have been made by this account, please lower your request rate and try again."}
	}
	return map[string]any{"errors": []any{map[string]any{"code": "unexpected", "message": "An expected error occurred, you may try again later"}}} // "expected" is Bridge's own word
}

// bridgeKey signs the webhooks. It is made from a fixed text, so that every run has the same one and no key lies in the repository. It
// protects nothing: anybody can make it again. The project checks signatures with its public half, BridgePublicKey.
var bridgeKey = sync.OnceValue(func() *rsa.PrivateKey {
	one, e := big.NewInt(1), big.NewInt(65537)
	prime := func(name string, next int64) *big.Int { // next is how far the next prime lies: looking for it takes most of a second
		b := []byte{}
		for i := 0; len(b) < 128; i++ {
			h := sha256.Sum256([]byte(fmt.Sprintf("pays-once stand-in for Bridge, prime %s, part %d", name, i)))
			b = append(b, h[:]...)
		}
		n := new(big.Int).SetBytes(b)
		n.SetBit(n.SetBit(n.SetBit(n, 1023, 1), 1022, 1), 0, 1)
		return n.Add(n, big.NewInt(next))
	}
	p, q := prime("p", 658), prime("q", 1498)
	phi := new(big.Int).Mul(new(big.Int).Sub(p, one), new(big.Int).Sub(q, one))
	k := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: new(big.Int).Mul(p, q), E: 65537}, D: new(big.Int).ModInverse(e, phi), Primes: []*big.Int{p, q}}
	k.Precompute()
	return k
})

// BridgePublicKey is the public_key of the webhook endpoint, in PEM form.
func BridgePublicKey() string {
	der, _ := x509.MarshalPKIXPublicKey(&bridgeKey().PublicKey)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// Sign has no use for the secret: Bridge signs with a key pair of its own. Its text is hashed twice.
func (Bridge) Sign(_ string, body []byte, _ string, now time.Time) map[string]string {
	t := now.UnixMilli()
	first := sha256.Sum256([]byte(fmt.Sprintf("%d.%s", t, body)))
	second := sha256.Sum256(first[:])
	sig, _ := rsa.SignPKCS1v15(nil, bridgeKey(), crypto.SHA256, second[:])
	return map[string]string{"X-Webhook-Signature": fmt.Sprintf("t=%d,v0=%s", t, base64.StdEncoding.EncodeToString(sig))}
}

func (b Bridge) Handle(w *World, r *Request) *Response {
	if r.Header.Get("Api-Key") == "" {
		return &Response{Status: 401, Body: map[string]any{"code": "required", "location": "header", "name": "Api-Key", "message": "Missing Api-Key header"}}
	}
	run := func() *Response {
		x := Clone(b.act(w, r))
		tidy(x.Body)
		return x
	}
	if r.Method != "POST" {
		return run()
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return &Response{Status: 400, Body: map[string]any{"code": "required", "location": "header", "name": "Idempotency-Key", "message": "Missing Idempotency-Key header"}}
	}
	scope := "bridge " + r.Host // one set of keys for all endpoints; sandbox and production apart
	if at, seen := w.SeenKey(scope, key); seen && w.Now().Sub(at) >= b.KeyWindow() {
		// "After the 24-hour window expires, reusing the same Idempotency-Key will result in a 422": an old key never pays again.
		return bridgeErr(422, "unprocessable_entity", "The Idempotency-Key was used more than 24 hours ago.", "")
	}
	// Only a success is kept. After any failure the same key is judged again, and one object at most comes out of it. A second request that comes
	// while the first is still being answered gets the first one's answer (what Bridge does then is not documented).
	return w.Once(scope, key, r.Path+" "+Fingerprint(r.Body), b.KeyWindow(),
		func(x *Response) bool { return x.Status < 300 },
		func() *Response {
			return bridgeErr(400, "not_truly_idempotent", "Same idempotency key was used with a different request body", "")
		}, run)
}

func (b Bridge) stamp(w *World) string { return w.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// put stores a new object. Bridge's objects do not say what they are, so the stand-in notes it.
func (b Bridge) put(w *World, kind string, o map[string]any) map[string]any {
	if o["id"] == nil {
		o["id"] = w.UUID()
	}
	o["_kind"], o["created_at"], o["updated_at"] = kind, b.stamp(w), b.stamp(w)
	return w.Put(Str(o["id"]), o)
}

func (b Bridge) event(w *World, category, change string, o map[string]any, from string) {
	w.seq["bridge event"]++
	id, diff := w.ID("wh_"), map[string]any{}
	if from != "" {
		diff["state"] = []any{from, o["state"]}
	}
	seen := copyOf(o)
	tidy(seen)
	e := map[string]any{"api_version": "v0", "event_id": id, "event_sequence": w.seq["bridge event"], "event_developer_id": "dev_sim", "event_category": category, "event_type": category + "." + change,
		"event_object_id": o["id"], "event_object_status": First(Str(o["state"]), Str(o["status"])), "event_object": seen, "event_object_changes": diff, "event_created_at": b.stamp(w)}
	stored := copyOf(e)
	stored["id"], stored["_kind"] = id, "webhook_events"
	w.Put(id, stored)
	w.Emit("bridge", Str(e["event_type"]), id, e)
}

// address makes a deposit address of the right form for a chain.
func (b Bridge) address(w *World, chain string) string {
	h := sha256.Sum256([]byte(w.ID("bridge address ")))
	const base58 = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	text := func(from string, n int) string {
		out := make([]byte, n)
		for i := range out {
			out[i] = from[(int(h[i%32])+i*7)%len(from)]
		}
		return string(out)
	}
	switch chain {
	case "solana":
		return text(base58, 44)
	case "tron":
		return "T" + text(base58, 33)
	case "stellar":
		return "G" + text("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", 55)
	case "bitcoin":
		return "bc1q" + text("023456789acdefghjklmnpqrstuvwxyz", 38)
	}
	return "0x" + hex.EncodeToString(h[:20])
}

// known returns an object the code names. A customer, a wallet or an account the stand-in has not seen is taken to exist at Bridge.
func (b Bridge) known(w *World, kind, id, customer string) map[string]any {
	if o := w.Objects[id]; o != nil {
		return o
	}
	o := b.fill(w, kind, map[string]any{"id": id}, customer)
	o["_assumed"] = true
	return b.put(w, kind, o)
}

func (b Bridge) fill(w *World, kind string, o map[string]any, customer string) map[string]any {
	more := map[string]any{}
	if customer != "" {
		more["customer_id"] = customer
	}
	switch kind {
	case "customers": // nobody can go through the identity check inside the test, so every customer has passed it
		more = map[string]any{"first_name": "A", "last_name": "Person", "email": "person@example.com", "type": "individual", "status": "active", "has_accepted_terms_of_service": true, "rejection_reasons": []any{}, "requirements_due": []any{}, "future_requirements_due": []any{},
			"capabilities": map[string]any{"payin_crypto": "active", "payout_crypto": "active", "payin_fiat": "active", "payout_fiat": "active"}, "endorsements": []any{map[string]any{"name": "base", "status": "approved"}, map[string]any{"name": "sepa", "status": "approved"}}}
	case "kyc_links":
		more = map[string]any{"kyc_link": "https://bridge.withpersona.com/verify?sim=1", "tos_link": "https://compliance.bridge.xyz/accept-terms-of-service?sim=1", "kyc_status": "approved", "tos_status": "approved"}
	case "external_accounts":
		more["currency"], more["account_type"], more["account_owner_name"], more["bank_name"], more["active"], more["beneficiary_address_valid"] = "usd", "us", "A Person", "Test Bank", true, true
		last := "6789"
		if n := Str(Map(o["account"])["account_number"]); len(n) > 4 { // the number itself does not come back
			last = n[len(n)-4:]
			delete(Map(o["account"]), "account_number")
		}
		more["last_4"], more["account"] = last, map[string]any{"last_4": last, "routing_number": "121000248", "checking_or_savings": "checking"}
	case "wallets":
		chain := First(Str(o["chain"]), "base")
		more["chain"], more["address"] = chain, b.address(w, chain)
		// Every wallet is rich: an empty one would hide a second payment behind a refusal.
		bal := []any{}
		for _, c := range []string{"usdc", "usdb", "usdt", "ousd"} {
			bal = append(bal, map[string]any{"balance": "1000000.00", "currency": c, "chain": chain, "contract_address": "sim"})
		}
		more["balances"] = bal
	case "prefunded_accounts":
		more = map[string]any{"name": "my_account", "currency": "usd", "available_balance": "1000000.00"}
	case "webhooks":
		more = map[string]any{"status": "disabled", "public_key": BridgePublicKey(), "event_categories": []any{"transfer"}}
	}
	for k, v := range more {
		if o[k] == nil {
			o[k] = v
		}
	}
	return o
}

func (b Bridge) act(w *World, r *Request) *Response {
	seg := strings.Split(strings.Trim(r.Path, "/"), "/")
	missing := bridgeErr(404, "resource_not_found", "Requested resource was not found", "")
	if len(seg) < 2 || seg[0] != "v0" {
		return missing
	}
	seg = seg[1:]
	p := r.Body
	customer := ""
	if seg[0] == "customers" && len(seg) > 2 {
		customer = seg[1]
		b.known(w, "customers", customer, "")
		seg = seg[2:]
	}
	kind, id, verb := seg[0], "", ""
	if len(seg) > 1 {
		id = seg[1]
	}
	if len(seg) > 2 {
		verb = seg[len(seg)-1]
	}
	made := func(o any) *Response { return &Response{Status: 201, Body: o} }

	switch {
	case kind == "transfers":
		return b.transfers(w, r, customer, id, verb)
	case kind == "exchange_rates":
		return good(map[string]any{"midmarket_rate": "1.0", "buy_rate": "1.0", "sell_rate": "1.0", "updated_at": b.stamp(w)})
	case kind == "customers" && id == "tos_links":
		return made(map[string]any{"data": map[string]any{"url": "https://compliance.bridge.xyz/accept-terms-of-service?sim=1"}})
	case kind == "kyc_link" || kind == "tos_acceptance_link":
		return good(map[string]any{"url": "https://bridge.withpersona.com/verify?sim=1"})
	case kind == "simulate_kyc_approval":
		return good(map[string]any{"success": true, "customer_id": customer, "kyc_status": "approved", "message": "Simulated KYC approval processed. Customer endorsements will be evaluated."})
	case kind == "wallets" && id == "total_balances":
		return good([]any{map[string]any{"balance": "1000000.00", "currency": "usdc", "chain": "base", "contract_address": "sim"}})
	case kind == "prefunded_accounts" && id == "" && len(b.of(w, kind, "")) == 0:
		b.known(w, kind, "5e700000-0000-4000-9000-000000000001", "")["_assumed"] = nil // the developer has one
	case kind == "liquidation_addresses" && id == "drains":
		return b.list(b.of(w, "drains", ""), r.Query)
	case kind == "liquidation_addresses" && verb == "drains":
		return b.list(b.pick(w, "drains", "liquidation_address_id", id), r.Query)
	case kind == "liquidation_addresses" && verb == "simulate_deposit": // sandbox only
		d := b.drain(w, r, b.known(w, kind, id, customer), Str(p["amount"]))
		return good(map[string]any{"success": true, "drain_id": d["id"]})
	case kind == "wallets" && verb == "history":
		return b.list(b.pick(w, "wallet_events", "bridge_wallet_id", id), r.Query)
	case kind == "card_accounts" && verb == "withdrawals" && r.Method == "POST":
		amount := Str(p["amount"])
		if n, ok := new(big.Rat).SetString(amount); !ok || n.Sign() <= 0 {
			return bridgeErr(400, "invalid_parameters", "Not a valid float string", "amount")
		}
		o := b.copy(p)
		o["card_account_id"], o["customer_id"] = id, customer
		b.put(w, "withdrawals", o)
		w.Pay(Payment{ID: Str(o["id"]), Provider: "bridge", Kind: "payout", Party: b.party(Map(p["destination"])), Amount: Money(amount), Currency: First(Str(p["currency"]), "usdc"), Key: r.Header.Get("Idempotency-Key"), Meta: Str(p["client_note"]), Call: r.Call})
		b.event(w, "card_withdrawal", "created", o, "")
		return made(o)
	}

	if id == "" {
		if r.Method == "GET" {
			items := b.of(w, kind, customer)
			if email := r.Query.Get("email"); email != "" && kind == "customers" {
				keep := []map[string]any{}
				for _, o := range items {
					if strings.EqualFold(Str(o["email"]), email) {
						keep = append(keep, o)
					}
				}
				items = keep
			}
			return b.list(items, r.Query)
		}
		if kind == "liquidation_addresses" {
			if Str(p["chain"]) == "" || Str(p["currency"]) == "" {
				return bridgeErr(400, "invalid_parameters", "Malformed or invalid field values", "chain")
			}
			// "We do not allow creating duplicate liquidation addresses for the same customer."
			for _, o := range b.of(w, kind, customer) {
				same := true
				for _, k := range []string{"chain", "currency", "external_account_id", "prefunded_account_id", "bridge_wallet_id", "destination_address", "destination_payment_rail", "destination_currency"} {
					same = same && Str(o[k]) == Str(p[k])
				}
				if same {
					return bridgeErr(400, "invalid_parameters", "A liquidation address with the same source and destination already exists for this customer", "")
				}
			}
		}
		o := b.fill(w, kind, b.copy(p), customer)
		switch kind {
		case "liquidation_addresses":
			o["address"], o["state"] = b.address(w, Str(p["chain"])), "active"
		case "virtual_accounts", "static_memos":
			o["status"] = "activated"
			o["source_deposit_instructions"] = b.bank(w, First(Str(Map(p["source"])["currency"]), "usd"), "")
		}
		b.put(w, kind, o)
		if kind == "virtual_accounts" || kind == "static_memos" || kind == "kyc_links" {
			return good(o)
		}
		return made(o)
	}
	if kind == "webhook_events" || kind == "drains" {
		return missing
	}
	o := b.known(w, kind, id, customer)
	switch {
	case r.Method == "DELETE":
		o["_gone"], o["active"] = true, false
	case r.Method == "PUT" || r.Method == "PATCH":
		for k, v := range p {
			o[k] = v
		}
		o["updated_at"] = b.stamp(w)
	case verb == "deactivate" || verb == "reactivate":
		o["active"], o["status"] = verb == "reactivate", map[string]string{"deactivate": "deactivated", "reactivate": "activated"}[verb]
	case verb == "history" || verb == "events" || verb == "logs":
		return b.list(nil, r.Query)
	}
	if o["_gone"] == true && r.Method == "GET" {
		return missing
	}
	return good(o)
}

func (b Bridge) copy(p map[string]any) map[string]any {
	if o := copyOf(p); o != nil {
		return o
	}
	return map[string]any{}
}

func (b Bridge) pick(w *World, kind, field, id string) []map[string]any {
	return find(w, func(o map[string]any) bool { return o["_kind"] == kind && (id == "" || Str(o[field]) == id) })
}

// of lists what was made during the test, newest first.
func (b Bridge) of(w *World, kind, customer string) []map[string]any {
	field := "customer_id"
	if kind == "transfers" {
		field = "on_behalf_of"
	}
	out := []map[string]any{}
	for _, o := range b.pick(w, kind, field, customer) {
		if o["_assumed"] == nil && o["_gone"] == nil {
			out = append(out, o)
		}
	}
	return out
}

func (b Bridge) list(items []map[string]any, q url.Values) *Response {
	ms := func(o map[string]any) int64 {
		t, _ := time.Parse(time.RFC3339, Str(o["updated_at"]))
		return t.UnixMilli()
	}
	keep := []map[string]any{}
	for _, o := range items {
		hash := q.Get("tx_hash")
		if s := q.Get("state"); s != "" && s != Str(o["state"]) || q.Get("template_id") != "" && q.Get("template_id") != Str(o["template_id"]) || q.Get("drain_id") != "" && q.Get("drain_id") != Str(o["id"]) ||
			q.Get("updated_after_ms") != "" && ms(o) < Int(q.Get("updated_after_ms")) || q.Get("updated_before_ms") != "" && ms(o) > Int(q.Get("updated_before_ms")) ||
			hash != "" && hash != Str(Map(o["receipt"])["destination_tx_hash"]) && hash != Str(o["deposit_tx_hash"]) && hash != Str(o["destination_tx_hash"]) {
			continue
		}
		keep = append(keep, o)
	}
	data, _ := slice(keep, q)
	return good(map[string]any{"count": len(data), "data": data})
}

func (b Bridge) party(to map[string]any) string {
	return First(Str(to["external_account_id"]), Str(to["bridge_wallet_id"]), strings.ToLower(First(Str(to["to_address"]), Str(to["address"]))), "unknown")
}

var bridgeChains = set("arbitrum avalanche_c_chain base bitcoin celo ethereum optimism plasma polygon solana stellar tempo tron")

func (b Bridge) bank(w *World, currency, amount string) map[string]any {
	m := map[string]any{"payment_rails": []any{"ach_push", "wire"}, "currency": currency, "bank_name": "Lead Bank", "bank_address": "1801 Main St., Kansas City, MO 64108", "bank_routing_number": "101019644", "bank_account_number": "215268129123", "bank_beneficiary_name": "Bridge Ventures Inc", "bank_beneficiary_address": "1 Test Street"}
	if amount != "" {
		delete(m, "payment_rails")
		m["amount"], m["deposit_message"] = amount, w.ID("BRG")
	}
	return m
}

func (b Bridge) transfers(w *World, r *Request, customer, id, verb string) *Response {
	switch {
	case r.Method == "GET" && id == "pending":
		return b.list(nil, r.Query)
	case r.Method == "GET" && (id == "" || id == "static_templates"):
		out := []map[string]any{}
		for _, o := range b.of(w, "transfers", customer) {
			if (Map(o["features"])["static_template"] == true) == (id != "") {
				out = append(out, o)
			}
		}
		return b.list(out, r.Query)
	case id == "":
		return b.send(w, r)
	}
	o := w.Objects[id]
	if o == nil {
		return bridgeErr(404, "resource_not_found", "Requested resource was not found", "")
	}
	stuck := bridgeErr(409, "resource_state_conflict", "Requested action is not allowed in the transfer's current state", "")
	switch {
	case r.Method == "GET":
		return good(o)
	case verb == "execute": // only for a stuck trade, and none is stuck here
		return stuck
	case r.Method == "DELETE":
		if o["state"] != "awaiting_funds" {
			return stuck
		}
		b.move(w, o, "canceled")
		return good(o)
	case r.Method == "PUT":
		if o["state"] != "awaiting_funds" {
			return stuck
		}
		for k, v := range r.Body {
			o[k] = v
		}
		if in := Map(o["source_deposit_instructions"]); in != nil && r.Body["amount"] != nil {
			in["amount"] = r.Body["amount"]
		}
		o["updated_at"] = b.stamp(w)
		b.event(w, "transfer", "updated", o, "")
		return &Response{Status: 201, Body: o}
	}
	return stuck
}

func (b Bridge) move(w *World, o map[string]any, state string) {
	from := Str(o["state"])
	o["state"], o["updated_at"] = state, b.stamp(w)
	kind := "transfer"
	if o["_kind"] == "drains" {
		kind = "liquidation_address.drain"
	}
	b.event(w, kind, "updated.status_transitioned", o, from)
}

func (b Bridge) send(w *World, r *Request) *Response {
	p := r.Body
	from, to, features := Map(p["source"]), Map(p["destination"]), Map(p["features"])
	wrong := func(field, msg string) *Response { return bridgeErr(400, "invalid_parameters", msg, field) }
	template, flexible := features["static_template"] == true, features["flexible_amount"] == true
	amount := First(Str(p["amount"]), Str(to["amount"]), Str(from["amount"]))
	pulls := from["payment_rail"] == "bridge_wallet" || from["payment_rail"] == "prefunded" || Str(from["bridge_wallet_id"]) != "" || Str(from["prefunded_account_id"]) != ""
	n, isNumber := new(big.Rat).SetString(amount)
	switch {
	case Str(p["on_behalf_of"]) == "":
		return wrong("on_behalf_of", "must be set")
	case from == nil || Str(from["payment_rail"]) == "" || Str(from["currency"]) == "":
		return wrong("source.payment_rail", "must be set")
	case to == nil || Str(to["payment_rail"]) == "" || Str(to["currency"]) == "":
		return wrong("destination.payment_rail", "must be set")
	case b.party(to) == "unknown":
		return wrong("destination.external_account_id", "must be set for this payment rail")
	case amount == "" && (pulls || !flexible && !template):
		return wrong("amount", "must be set")
	case amount != "" && (!isNumber || n.Sign() <= 0):
		return wrong("amount", "Not a valid float string")
	}
	if a := w.Objects[Str(to["external_account_id"])]; a != nil && a["active"] == false {
		return bridgeErr(400, "deactivated_external_account", "Destination external account has been deactivated", "destination.external_account_id")
	}
	if p["dry_run"] == true {
		return good(map[string]any{"state": "valid", "notes": []any{}})
	}
	b.known(w, "customers", Str(p["on_behalf_of"]), "")
	o := b.copy(p)
	delete(o, "dry_run")
	delete(o, "initiation") // "Bridge does not include `initiation` in Create Transfer, Get Transfer, or List Transfers responses."
	delete(o, "id")
	if amount != "" {
		o["amount"] = amount
		fee := new(big.Rat)
		if f, ok := new(big.Rat).SetString(Str(p["developer_fee"])); ok {
			fee = f
		} else if f, ok := new(big.Rat).SetString(Str(p["developer_fee_percent"])); ok {
			fee.Mul(n, f).Quo(fee, big.NewRat(100, 1))
		}
		left := Money(new(big.Rat).Sub(n, fee).FloatString(6))
		o["developer_fee"] = First(Str(p["developer_fee"]), Money(fee.FloatString(6)))
		o["receipt"] = map[string]any{"initial_amount": amount, "developer_fee": o["developer_fee"], "exchange_fee": "0.0", "subtotal_amount": left, "gas_fee": "0.0", "final_amount": left}
	}
	o["currency"] = "usd"
	if _, sent := p["client_reference_id"]; !sent {
		o["client_reference_id"] = nil
	}
	b.put(w, "transfers", o)

	if !pulls || template {
		// Money from outside: "Bridge is waiting to receive funds from the customer". This is no payment until somebody deposits, see deposit.
		o["state"] = "awaiting_funds"
		rail, cur := Str(from["payment_rail"]), Str(from["currency"])
		in := b.bank(w, cur, First(amount, "any"))
		if bridgeChains[rail] {
			in = map[string]any{"amount": amount, "currency": cur, "from_address": from["from_address"], "to_address": b.address(w, rail)}
			if rail == "stellar" || rail == "tron" {
				in["blockchain_memo"] = Str(100000 + w.seq["bridge address "])
			}
		}
		in["payment_rail"] = rail
		if amount == "" {
			delete(in, "amount")
		}
		o["source_deposit_instructions"] = in
		b.event(w, "transfer", "created", o, "")
		return &Response{Status: 201, Body: o}
	}

	// "Bridge will pull funds directly from it": the money moves now. The answer shows the first state, and after it the transfer is done at once,
	// so that a project that polls or waits for webhooks sees the end of it. States only go forward, as at Bridge.
	o["state"] = "funds_received"
	b.event(w, "transfer", "created", o, "")
	answer := copyOf(o)
	b.pay(w, r, o, amount)
	if id := Str(from["bridge_wallet_id"]); id != "" {
		b.put(w, "wallet_events", map[string]any{"bridge_wallet_id": id, "amount": amount, "available_balance": "1000000.00", "currency": from["currency"], "type": "withdrawal", "source": map[string]any{"currency": from["currency"], "payment_rail": "bridge_wallet"}, "destination": to,
			"payment_route": map[string]any{"type": "transfer", "customer_id": p["on_behalf_of"], "transfer_id": o["id"]}})
	}
	b.deposit(w, r, strings.ToLower(Str(to["to_address"])), amount, Str(to["currency"]))
	return &Response{Status: 201, Body: answer}
}

// pay is money leaving for the destination of a transfer or a drain.
func (b Bridge) pay(w *World, r *Request, o map[string]any, amount string) {
	to, kind := Map(o["destination"]), "transfer"
	if o["_kind"] == "drains" {
		kind = "payout"
	}
	w.Pay(Payment{ID: Str(o["id"]), Provider: "bridge", Kind: kind, Party: b.party(to), Amount: Money(amount), Currency: Str(to["currency"]), Key: r.Header.Get("Idempotency-Key"), Meta: Str(o["client_reference_id"]), Call: r.Call})
	b.move(w, o, "payment_submitted")
	hash := sha256.Sum256([]byte(Str(o["id"])))
	switch rail := Str(to["payment_rail"]); {
	case bridgeChains[rail]:
		o["destination_tx_hash"] = "0x" + hex.EncodeToString(hash[:])
		Map(o["receipt"])["destination_tx_hash"] = o["destination_tx_hash"]
	case strings.HasPrefix(rail, "ach"):
		to["trace_number"] = "0910000" + Str(o["id"])[28:]
	case rail == "wire":
		to["imad"] = "SIM" + Str(o["id"])[24:]
	}
	b.move(w, o, "payment_processed")
}

// deposit is the only way money comes in from outside: the code itself sends it, from a Bridge wallet, to a deposit address Bridge gave out.
// A transfer takes one deposit of its exact amount; a liquidation address makes a drain of every deposit. What a drain sends is not followed further.
func (b Bridge) deposit(w *World, r *Request, address, amount, currency string) {
	if address == "" {
		return
	}
	for _, o := range b.of(w, "transfers", "") {
		in := Map(o["source_deposit_instructions"])
		if o["state"] == "awaiting_funds" && strings.ToLower(Str(in["to_address"])) == address && Money(in["amount"]) == Money(amount) && Str(in["currency"]) == currency && Map(o["features"])["static_template"] != true {
			b.move(w, o, "funds_received")
			b.pay(w, r, o, Str(o["amount"]))
			return
		}
	}
	for _, a := range b.of(w, "liquidation_addresses", "") {
		if strings.ToLower(Str(a["address"])) == address && Str(a["currency"]) == currency {
			b.drain(w, r, a, amount)
			return
		}
	}
}

func (b Bridge) drain(w *World, r *Request, a map[string]any, amount string) map[string]any {
	to := map[string]any{"payment_rail": First(Str(a["destination_payment_rail"]), "ach"), "currency": First(Str(a["destination_currency"]), "usd")}
	for k, from := range map[string]string{"external_account_id": "external_account_id", "bridge_wallet_id": "bridge_wallet_id", "to_address": "destination_address"} {
		if a[from] != nil {
			to[k] = a[from]
		}
	}
	d := b.put(w, "drains", map[string]any{"amount": amount, "currency": a["currency"], "customer_id": a["customer_id"], "liquidation_address_id": a["id"], "state": "funds_received", "destination": to,
		"receipt": map[string]any{"initial_amount": amount, "developer_fee": "0.0", "subtotal_amount": amount, "outgoing_amount": amount}})
	hash := sha256.Sum256([]byte("deposit " + Str(d["id"])))
	d["deposit_tx_hash"] = "0x" + hex.EncodeToString(hash[:])
	b.event(w, "liquidation_address.drain", "created", d, "")
	b.pay(w, r, d, amount)
	return d
}
