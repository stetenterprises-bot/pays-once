package sim

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Stripe, API v1. Rules and quotes: docs/PROVIDERS.md. API v2 (/v2/...) is not stood in for: it answers 404.
//
// Every object carries the fields the official SDKs read. Fields that start with "_" are the stand-in's own notes and never leave it.
type Stripe struct{}

func init() { Register(Stripe{}) }

func (Stripe) Name() string { return "stripe" }
func (Stripe) Hosts() []string {
	return []string{"api.stripe.com", "files.stripe.com", "connect.stripe.com"}
}
func (Stripe) KeyWindow() time.Duration { return 24 * time.Hour }

// stripeSpaces are resources whose name has two parts: /v1/checkout/sessions.
var stripeSpaces = set("apps billing billing_portal checkout climate entitlements financial_connections forwarding identity issuing radar reporting tax terminal treasury")

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields(words) {
		m[s] = true
	}
	return m
}

func (Stripe) Route(method, path string) string {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	first := 2
	if len(seg) > 1 && stripeSpaces[seg[1]] {
		first = 3
	}
	for i, s := range seg {
		if i >= first && (i-first)%2 == 0 && s != "search" && s != "upcoming" && s != "create_preview" {
			seg[i] = "{id}"
		}
	}
	return method + " /" + strings.Join(seg, "/")
}

func stripeErr(status int, kind, code, msg string) *Response {
	e := map[string]any{"type": kind, "message": msg}
	if code != "" {
		e["code"], e["doc_url"] = code, "https://stripe.com/docs/error-codes/"+strings.ReplaceAll(code, "_", "-")
	}
	return &Response{Status: status, Body: map[string]any{"error": e}}
}

func bad(code, msg string) *Response { return stripeErr(400, "invalid_request_error", code, msg) }

func good(o any) *Response { return &Response{Status: 200, Body: o} }

func (Stripe) Failure(status int) any {
	if status == 429 {
		return stripeErr(429, "invalid_request_error", "rate_limit", "Request rate limit exceeded.").Body
	}
	return stripeErr(status, "api_error", "", "An unknown error occurred.").Body
}

func (Stripe) Sign(secret string, body []byte, _ string, now time.Time) map[string]string {
	t := now.Unix()
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d.%s", t, body)
	return map[string]string{"Stripe-Signature": fmt.Sprintf("t=%d,v1=%s", t, hex.EncodeToString(m.Sum(nil)))}
}

// stripeUnsaved are the answers that come before "endpoint execution begins": parameters that fail validation, and ids that do not exist.
// Every other answer is saved under the key, a decline (402) and a refusal such as charge_already_refunded included.
var stripeUnsaved = set("parameter_missing parameter_invalid_integer resource_missing amount_too_small amount_too_large")

func (s Stripe) Handle(w *World, r *Request) *Response {
	run := func() *Response { return s.finish(w, r, s.act(w, r)) }
	if r.Method != "POST" { // "Don't send idempotency keys in GET and DELETE requests because it has no effect."
		return run()
	}
	key := r.Header.Get("Idempotency-Key")
	scope := "stripe " + r.Header.Get("Stripe-Account")
	at, seen := w.SeenKey(scope, key)
	replay := key != "" && seen && w.Now().Sub(at) < s.KeyWindow()
	// Stripe answers 409 idempotency_key_in_use while the first request with a key is still running. Here a request is finished before the
	// next one starts, so with a slow answer ("hold") the second request gets the saved answer instead. Neither pays, and the SDKs send a 409
	// again with the same key. Code that meets the 409 with a new key would pay twice at Stripe: that one bug is missed, never invented.
	resp := w.Once(scope, key, r.Path+" "+Fingerprint(r.Body), s.KeyWindow(),
		func(x *Response) bool {
			return x.Status < 400 || x.Status == 402 || x.Status == 400 && !stripeUnsaved[Str(Map(Map(x.Body)["error"])["code"])]
		},
		func() *Response {
			replay = false
			return stripeErr(400, "idempotency_error", "", "Keys for idempotent requests can only be used with the same parameters they were first used with. Try using a key other than '"+key+"' if you meant to execute a different request.")
		}, run)
	if key != "" {
		resp = Clone(resp)
		resp.Header["Idempotency-Key"] = key
		if replay {
			resp.Header["Idempotent-Replayed"] = "true"
		}
	}
	return resp
}

// finish applies "expand" to a copy of the answer and takes the stand-in's own notes out.
func (s Stripe) finish(w *World, r *Request, resp *Response) *Response {
	resp = Clone(resp)
	paths := []string{}
	for k, v := range r.Query {
		if strings.HasPrefix(k, "expand") {
			paths = append(paths, v...)
		}
	}
	if m := Map(r.Body["expand"]); m != nil {
		for _, v := range m {
			paths = append(paths, Str(v))
		}
	}
	sort.Strings(paths) // "a" before "a.b"
	for _, p := range paths {
		s.expand(w, resp.Body, strings.Split(p, "."))
	}
	return &Response{resp.Status, resp.Header, tidy(resp.Body)}
}

func (s Stripe) expand(w *World, v any, path []string) {
	for _, x := range List(v) {
		s.expand(w, x, path)
	}
	m := Map(v)
	if m == nil || len(path) == 0 {
		return
	}
	k := path[0]
	if m["object"] == "charge" && k == "refunds" {
		l := []any{}
		for _, o := range find(w, func(o map[string]any) bool { return o["object"] == "refund" && o["charge"] == m["id"] }) {
			l = append(l, copyOf(o))
		}
		m[k] = stripeList("/v1/charges/"+Str(m["id"])+"/refunds", l)
	}
	if m[k] == nil && m["_"+k] != nil { // for example the line_items of a Checkout Session, which are left out unless asked for
		m[k] = m["_"+k]
	}
	if id, ok := m[k].(string); ok {
		o := w.Objects[id]
		for res, prefix := range stripePrefix {
			if o == nil && strings.HasPrefix(id, prefix) {
				o = s.known(w, res, id)
			}
		}
		if o != nil {
			m[k] = copyOf(o)
		}
	}
	s.expand(w, m[k], path[1:])
}

// find is World.Find with every object once: an object given with "seed" is stored under two names.
func find(w *World, match func(map[string]any) bool) []map[string]any {
	had := map[string]bool{}
	return w.Find(func(o map[string]any) bool {
		if !match(o) || had[Str(o["id"])] {
			return false
		}
		had[Str(o["id"])] = true
		return true
	})
}

func copyOf(m map[string]any) map[string]any { return Map(Clone(&Response{Body: m}).Body) }

func tidy(v any) any {
	for _, x := range List(v) {
		tidy(x)
	}
	for k, x := range Map(v) {
		if strings.HasPrefix(k, "_") {
			delete(Map(v), k)
		} else if k != "metadata" {
			tidy(x)
		}
	}
	return v
}

var stripePrefix = map[string]string{"customers": "cus_", "payment_intents": "pi_", "payment_methods": "pm_", "charges": "ch_", "refunds": "re_", "transfers": "tr_", "payouts": "po_",
	"accounts": "acct_", "invoices": "in_", "invoiceitems": "ii_", "subscriptions": "sub_", "subscription_items": "si_", "products": "prod_", "prices": "price_", "setup_intents": "seti_", "checkout/sessions": "cs_test_",
	"events": "evt_", "topups": "tu_", "tokens": "tok_", "balance_transactions": "txn_", "reversals": "trr_", "webhook_endpoints": "we_", "external_accounts": "ba_", "sources": "card_"}

var stripeTypes = map[string]string{"invoiceitems": "invoiceitem", "external_accounts": "bank_account", "sources": "card", "reversals": "transfer_reversal"}

func stripeType(res string) string {
	return First(stripeTypes[res], strings.TrimSuffix(strings.ReplaceAll(res, "/", "."), "s"))
}

// stripeShapes are the fields an object always has, null until something sets them. The SDKs read them and the lists are filtered by them.
// $id, $now, $day (tomorrow), $two (in two days) and $month (in 30 days) are filled in.
var stripeShapes = map[string]string{
	"customers": `"address":null,"balance":0,"currency":null,"default_source":null,"delinquent":false,"description":null,"email":null,"invoice_settings":{"default_payment_method":null},"name":null,"phone":null,"shipping":null`,
	// Nobody can walk through Stripe's onboarding inside the test, so every account counts as onboarded.
	"accounts": `"business_type":null,"capabilities":{"card_payments":"active","transfers":"active"},"charges_enabled":true,"country":"US","default_currency":"usd","details_submitted":true,"email":null,"payouts_enabled":true,"type":"express",
		"requirements":{"currently_due":[],"disabled_reason":null,"eventually_due":[],"past_due":[],"pending_verification":[]}`,
	// A large balance: an empty one would hide a second payout behind balance_insufficient.
	"balance":                 `"available":[{"amount":100000000,"currency":"usd","source_types":{"card":100000000}},{"amount":100000000,"currency":"eur"},{"amount":100000000,"currency":"gbp"}],"instant_available":[{"amount":100000000,"currency":"usd"}],"pending":[]`,
	"account_links":           `"expires_at":$day,"url":"https://connect.stripe.com/setup/$id"`,
	"billing_portal/sessions": `"url":"https://billing.stripe.com/p/session/$id"`,
	"payment_methods":         `"billing_details":{},"card":{"brand":"visa","exp_month":12,"exp_year":2030,"fingerprint":"sim","last4":"4242"},"customer":null,"type":"card"`,
	"sources":                 `"brand":"Visa","customer":null,"exp_month":12,"exp_year":2030,"last4":"4242"`,
	"external_accounts":       `"account_holder_name":null,"bank_name":null,"country":"US","currency":"usd","last4":"6789","status":"new"`,
	"tokens":                  `"type":"card","used":false`,
	"prices":                  `"active":true,"billing_scheme":"per_unit","currency":"usd","lookup_key":null,"nickname":null,"product":"prod_1","recurring":null,"type":"one_time","unit_amount":1000`,
	"products":                `"active":true,"default_price":null,"description":null,"images":[]`,
	"payment_intents": `"amount_capturable":0,"amount_received":0,"application_fee_amount":null,"canceled_at":null,"cancellation_reason":null,"capture_method":"automatic_async","client_secret":"$id_secret_sim","confirmation_method":"automatic","currency":"usd","customer":null,"description":null,
		"invoice":null,"last_payment_error":null,"latest_charge":null,"next_action":null,"on_behalf_of":null,"payment_method":null,"payment_method_options":{},"payment_method_types":["card"],"processing":null,"receipt_email":null,"setup_future_usage":null,"shipping":null,"source":null,"statement_descriptor":null,"transfer_data":null,"transfer_group":null`,
	"setup_intents": `"client_secret":"$id_secret_sim","customer":null,"description":null,"last_setup_error":null,"next_action":null,"payment_method":null,"payment_method_types":["card"],"status":"requires_payment_method","usage":"off_session"`,
	"charges": `"amount_refunded":0,"application_fee_amount":null,"balance_transaction":null,"billing_details":{},"captured":true,"currency":"usd","customer":null,"description":null,"disputed":false,"failure_code":null,"failure_message":null,"invoice":null,"on_behalf_of":null,"paid":true,"payment_intent":null,"payment_method":null,
		"payment_method_details":{"card":{"brand":"visa","exp_month":12,"exp_year":2030,"last4":"4242"},"type":"card"},"receipt_email":null,"receipt_url":null,"refunded":false,"shipping":null,"source":null,"status":"succeeded","transfer_data":null,"transfer_group":null`,
	"refunds":   `"balance_transaction":null,"charge":null,"payment_intent":null,"reason":null,"status":"succeeded"`,
	"transfers": `"amount_reversed":0,"balance_transaction":null,"description":null,"destination_payment":"py_$id","reversals":{"object":"list","data":[],"has_more":false,"url":"/v1/transfers/$id/reversals"},"reversed":false,"source_transaction":null,"source_type":"card","transfer_group":null`,
	"payouts":   `"arrival_date":$two,"automatic":false,"balance_transaction":null,"description":null,"destination":"ba_1Default","failure_code":null,"failure_message":null,"method":"standard","source_type":"card","statement_descriptor":null,"status":"pending","type":"bank_account"`,
	"topups":    `"balance_transaction":null,"description":null,"expected_availability_date":$two,"failure_code":null,"failure_message":null,"source":null,"statement_descriptor":null,"status":"pending","transfer_group":null`,
	"checkout/sessions": `"cancel_url":null,"client_reference_id":null,"currency":null,"customer":null,"customer_details":null,"customer_email":null,"expires_at":$day,"invoice":null,"mode":"payment","payment_intent":null,"payment_method_types":["card"],"payment_status":"unpaid","setup_intent":null,"status":"open","subscription":null,"success_url":null,
		"total_details":{"amount_discount":0,"amount_shipping":0,"amount_tax":0},"url":"https://checkout.stripe.com/c/pay/$id"`,
	"invoices": `"amount_due":0,"amount_paid":0,"amount_remaining":0,"attempt_count":0,"attempted":false,"auto_advance":false,"billing_reason":"manual","charge":null,"collection_method":"charge_automatically","confirmation_secret":null,"currency":"usd","customer":null,"customer_email":null,"default_payment_method":null,"default_source":null,"description":null,"due_date":null,
		"hosted_invoice_url":null,"lines":{"object":"list","data":[],"has_more":false,"url":"/v1/invoices/$id/lines"},"number":null,"paid":false,"payment_intent":null,"payments":{"object":"list","data":[],"has_more":false,"url":"/v1/invoice_payments"},"period_end":$now,"period_start":$now,"status":"draft","status_transitions":{"finalized_at":null,"paid_at":null},"subscription":null,"subtotal":0,"total":0`,
	"invoiceitems": `"currency":"usd","customer":null,"date":$now,"description":null,"invoice":null,"period":{"end":$now,"start":$now},"quantity":1,"subscription":null`,
	"subscriptions": `"billing_cycle_anchor":$now,"cancel_at":null,"cancel_at_period_end":false,"canceled_at":null,"collection_method":"charge_automatically","currency":"usd","current_period_end":$month,"current_period_start":$now,"customer":null,"days_until_due":null,"default_payment_method":null,"default_source":null,"description":null,"ended_at":null,
		"items":{"object":"list","data":[],"has_more":false,"url":"/v1/subscription_items?subscription=$id"},"latest_invoice":null,"pause_collection":null,"pending_setup_intent":null,"schedule":null,"start_date":$now,"status":"active","trial_end":null,"trial_start":null`,
}

// stripeNumbers arrive as form text and are answered as numbers.
var stripeNumbers = set("amount amount_to_capture application_fee_amount unit_amount quantity trial_period_days trial_end days_until_due due_date cancel_at expires_at interval_count billing_cycle_anchor backdate_start_date")

var digits = regexp.MustCompile(`^-?\d+$`)

// typed turns form text into the JSON the API answers with: numbers, true and false, and lists for a[0], a[1].
func typed(v any) any {
	m := Map(v)
	if m == nil {
		return v
	}
	if len(m) > 0 {
		l := make([]any, len(m))
		for k, x := range m {
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= len(l) {
				l = nil
				break
			}
			l[i] = typed(x)
		}
		if l != nil {
			return l
		}
	}
	out := map[string]any{}
	for k, x := range m {
		switch t, _ := x.(string); {
		case k == "metadata": // its values are always text
			out[k] = x
		case stripeNumbers[k] && digits.MatchString(t):
			out[k] = Int(x)
		case t == "true" || t == "false":
			out[k] = t == "true"
		default:
			out[k] = typed(x)
		}
	}
	return out
}

func stripeList(url string, items []any) map[string]any {
	return map[string]any{"object": "list", "data": items, "has_more": false, "total_count": len(items), "url": url}
}

func (s Stripe) event(w *World, kind string, o map[string]any) {
	id := w.ID("evt_")
	e := map[string]any{"id": id, "object": "event", "api_version": "2026-11-17", "created": w.Now().Unix(), "type": kind, "livemode": false,
		"pending_webhooks": 1, "request": map[string]any{"id": nil, "idempotency_key": nil}, "data": map[string]any{"object": tidy(copyOf(o))}}
	w.Put(id, e)
	w.Emit("stripe", kind, id, e)
}

// fill gives an object of this kind the fields it always has.
func (s Stripe) fill(w *World, res string, o map[string]any) map[string]any {
	now := w.Now().Unix()
	at := func(days int64) string { return strconv.FormatInt(now+days*86400, 10) }
	text := `"object":"` + stripeType(res) + `","created":$now,"livemode":false,"metadata":{},"_filled":true`
	if more := stripeShapes[res]; more != "" {
		text += "," + more
	}
	var shape map[string]any
	if err := json.Unmarshal([]byte("{"+strings.NewReplacer("$id", Str(o["id"]), "$now", at(0), "$day", at(1), "$two", at(2), "$month", at(30)).Replace(text)+"}"), &shape); err != nil {
		panic("the shape of " + res + ": " + err.Error())
	}
	for k, v := range shape {
		if o[k] == nil {
			o[k] = v
		}
	}
	return o
}

// known returns an object the code names. One the stand-in has not seen is taken to exist at the provider.
func (s Stripe) known(w *World, res, id string) map[string]any {
	if o := w.Objects[id]; o != nil {
		if o["_filled"] == nil { // given with "seed": it holds what the project wrote, and no more
			s.fill(w, res, o)
		}
		return o
	}
	o := map[string]any{"id": id, "_assumed": true}
	switch res {
	case "customers":
		o["email"], o["name"], o["currency"], o["default_source"] = "person@example.com", "A Person", "usd", "card_1Default"
		o["invoice_settings"] = map[string]any{"default_payment_method": "pm_card_visa"}
	case "payment_intents":
		// Paid by one charge of its own, so that a refund by intent and a refund by charge meet at the same charge.
		o["status"], o["payment_method"] = "succeeded", "pm_card_visa"
		w.Put(id, s.fill(w, res, o))
		s.chargeOf(w, o)
	case "checkout/sessions": // named by a webhook, as a rule: the customer has paid
		o["status"], o["payment_status"], o["currency"], o["amount_total"], o["amount_subtotal"], o["url"] = "complete", "paid", "usd", 1000, 1000, nil
		o["payment_intent"], o["customer_details"], o["_line_items"] = "pi_"+strings.TrimPrefix(strings.TrimPrefix(id, "cs_"), "test_"), map[string]any{"email": "person@example.com", "name": "A Person"}, stripeList("/v1/checkout/sessions/"+id+"/line_items", []any{})
	case "invoices":
		o["status"], o["currency"], o["customer"], o["amount_due"], o["amount_remaining"], o["total"], o["subtotal"] = "open", "usd", "cus_1Default", 1000, 1000, 1000, 1000
	case "subscriptions":
		o["customer"] = "cus_1Default"
		o["items"] = stripeList("", []any{s.fill(w, "subscription_items", map[string]any{"id": "si_1Default", "price": s.known(w, "prices", "price_1"), "quantity": 1, "subscription": id})})
	}
	return w.Put(id, s.fill(w, res, o))
}

// chargeOf returns the charge that paid an intent, nil when none did.
func (s Stripe) chargeOf(w *World, pi map[string]any) map[string]any {
	if pi["latest_charge"] == nil {
		if pi["status"] != "succeeded" {
			return nil
		}
		pi["latest_charge"] = "ch_" + strings.TrimPrefix(Str(pi["id"]), "pi_")
	}
	c := s.known(w, "charges", Str(pi["latest_charge"]))
	if c["_assumed"] == true && c["payment_intent"] == nil {
		c["payment_intent"], c["amount"], c["currency"], c["customer"] = pi["id"], pi["amount"], pi["currency"], pi["customer"]
	}
	return c
}

func (s Stripe) create(w *World, res string, p map[string]any) map[string]any {
	prefix := stripePrefix[res]
	if prefix == "" {
		prefix = strings.ReplaceAll(strings.TrimSuffix(res, "s"), "/", "_") + "_"
	}
	o := map[string]any{}
	for k, v := range p {
		if k != "expand" && v != "" {
			o[k] = v
		}
	}
	if m := Map(o["metadata"]); m != nil {
		o["metadata"] = copyOf(m)
	}
	if o["id"] == nil {
		o["id"] = w.ID(prefix)
	}
	return w.Put(Str(o["id"]), s.fill(w, res, o))
}

// merge is an update: metadata and invoice_settings are changed key by key, and an empty value removes.
func merge(o, p map[string]any) {
	for k, v := range p {
		old, inner := Map(o[k]), Map(v)
		switch {
		case k == "expand":
		case inner != nil && old != nil && (k == "metadata" || k == "invoice_settings"):
			merge(old, inner)
			for a, b := range inner {
				if b == "" && k == "metadata" {
					delete(old, a)
				}
			}
		case v == "" && k == "metadata":
			o[k] = map[string]any{}
		case v == "":
			o[k] = nil
		default:
			o[k] = v
		}
	}
}

func (s Stripe) txn(w *World, kind, source string, amount int64, currency any) string {
	return Str(s.create(w, "balance_transactions", map[string]any{"type": kind, "source": source, "amount": amount, "net": amount, "fee": 0, "fee_details": []any{}, "currency": currency, "status": "available", "available_on": w.Now().Unix(), "reporting_category": kind})["id"])
}

func (s Stripe) act(w *World, r *Request) *Response {
	seg := strings.Split(strings.Trim(r.Path, "/"), "/")
	if len(seg) < 2 || seg[0] != "v1" {
		return stripeErr(404, "invalid_request_error", "", "Unrecognized request URL ("+r.Method+": "+r.Path+").")
	}
	seg = seg[1:]
	if stripeSpaces[seg[0]] && len(seg) > 1 {
		seg = append([]string{seg[0] + "/" + seg[1]}, seg[2:]...)
	}
	res, id, verb, sub := seg[0], "", "", ""
	for i, x := range []*string{&id, &verb, &sub} {
		if len(seg) > i+1 {
			*x = seg[i+1]
		}
	}
	p := Map(typed(r.Body))
	if p == nil {
		p = map[string]any{}
	}
	if res == "balance" {
		return good(s.fill(w, res, map[string]any{}))
	}
	if res == "account" && id == "" {
		res, id = "accounts", "acct_1Platform"
	}
	if r.Method == "GET" {
		return s.read(w, r, res, id, verb, sub)
	}
	if r.Method == "DELETE" {
		return s.remove(w, res, id, verb, sub)
	}

	switch res {
	case "payment_intents":
		return s.intent(w, r, p, id, verb)
	case "charges":
		return s.direct(w, r, p, id, verb)
	case "refunds":
		if id == "" {
			return s.refund(w, r, p)
		}
		if verb == "cancel" { // "Cancels a refund with a status of requires_action." The refunds here never wait for anybody.
			return bad("", "Refund "+id+" can't be canceled because it has a status of "+Str(s.known(w, res, id)["status"])+".")
		}
	case "transfers":
		return s.transfer(w, r, p, id, verb)
	case "payouts", "topups":
		return s.payout(w, r, p, res, id, verb)
	case "checkout/sessions":
		return s.checkout(w, p, id, verb)
	case "invoices":
		return s.invoice(w, r, p, id, verb)
	case "invoiceitems":
		if id == "" {
			return s.item(w, r, p)
		}
	case "subscriptions":
		return s.subscription(w, r, p, id, verb)
	case "payment_methods":
		if verb == "attach" || verb == "detach" {
			o := s.known(w, res, id)
			if verb == "detach" { // "Once detached, there's no way to use that payment method again."
				o["customer"], o["_gone"] = nil, !strings.HasPrefix(id, "pm_card_")
			} else if o["_gone"] == true {
				return bad("", stripeOneUse)
			} else {
				o["customer"] = p["customer"]
				delete(o, "_assumed") // from now on the lists show it
			}
			return good(o)
		}
	case "customers":
		if verb == "" || verb == "sources" && sub == "" {
			return s.customer(w, p, id, verb)
		}
	}
	if id == "" && (res == "payment_methods" || res == "tokens") {
		card := Fingerprint(p["card"]) // the number does not come back
		delete(p, "card")
		o := s.create(w, res, p)
		o["_card"] = card
		return good(o)
	}
	sure := verb == "confirm" || p["confirm"] == true
	if res == "setup_intents" {
		delete(p, "confirm")
	}
	// Everything else: keep what was sent.
	if id == "" && !sure {
		if own := Str(p["id"]); own != "" && w.Objects[own] != nil {
			return bad("resource_already_exists", stripeType(res)+" already exists.")
		}
		return good(s.create(w, res, p))
	}
	switch {
	case sub != "":
		res, id = verb, sub
	case strings.HasSuffix(verb, "s"): // something that belongs to it: POST /v1/accounts/:id/external_accounts
		p[strings.TrimSuffix(res, "s")] = id
		delete(p, "external_account")
		return good(s.create(w, verb, p))
	case id == "":
		id = Str(s.create(w, res, p)["id"])
	}
	o := s.known(w, res, id)
	merge(o, p)
	if verb == "cancel" {
		o["status"] = "canceled"
	} else if pm := Str(o["payment_method"]); sure && pm != "" { // a SetupIntent saves a card for later; no money moves
		o["status"] = "succeeded"
		s.known(w, "payment_methods", pm)["customer"] = o["customer"]
		s.event(w, "setup_intent.succeeded", o)
	}
	return good(o)
}

func (s Stripe) remove(w *World, res, id, verb, sub string) *Response {
	if sub != "" {
		res, id = verb, sub
	}
	o := s.known(w, res, id)
	switch res {
	case "subscriptions":
		return s.cancel(w, o)
	case "invoices":
		if o["status"] != "draft" {
			return bad("", "You can only delete draft invoices.")
		}
		w.Void(Str(o["_auto"]))
	}
	o["deleted"] = true
	return good(map[string]any{"id": id, "object": stripeType(res), "deleted": true})
}

// paid writes a payment into the ledger.
func (s Stripe) paid(w *World, r *Request, kind, party string, o map[string]any) {
	w.Pay(Payment{ID: Str(o["id"]), Provider: "stripe", Kind: kind, Party: party, Amount: Str(o["amount"]), Currency: Str(o["currency"]), Key: r.Header.Get("Idempotency-Key"), Meta: s.meta(o), Call: r.Call})
}

func (s Stripe) meta(p map[string]any) string {
	m := map[string]any{}
	for _, from := range []string{"_ref", "metadata"} {
		for k, v := range Map(p[from]) {
			m[k] = v
		}
	}
	for _, k := range []string{"description", "transfer_group", "statement_descriptor"} {
		if v := Str(p[k]); v != "" {
			m[k] = v
		}
	}
	return MetaText(m)
}

// ---- cards ----

// stripeCards are Stripe's test cards that do not simply pay (https://docs.stripe.com/testing): a part of the name or the number, the error code, the decline code.
var stripeCards = []struct{ card, code, reason string }{
	{"insufficientfunds|4000000000009995", "card_declined", "insufficient_funds"}, {"lostcard|4000000000009987", "card_declined", "lost_card"}, {"stolencard|4000000000009979", "card_declined", "stolen_card"},
	{"fraudulent|radarblock|4100000000000019", "card_declined", "fraudulent"}, {"velocitylimit|4000000000006975", "card_declined", "card_velocity_exceeded"},
	{"expiredcard|4000000000000069", "expired_card", ""}, {"incorrectcvc|4000000000000127", "incorrect_cvc", ""}, {"processingerror|4000000000000119", "processing_error", ""},
	{"chargedeclined|chargecustomerfail|_declined|4000000000000002|4000000000000341", "card_declined", "generic_decline"},
	{"securerequired|secure2required|authenticationrequired|4000002500003155|4000002760003184|4000000000003220", "authentication_required", "authentication_required"},
}

func isCard(parts, name string) bool {
	return slices.ContainsFunc(strings.Split(parts, "|"), func(p string) bool { return strings.Contains(name, p) })
}

// stripeTestToken are the test tokens anybody can use again and again. Any other token is good for one use.
var stripeTestToken = regexp.MustCompile(`^tok_(visa|mastercard|amex|discover|diners|jcb|unionpay|cartes|us_|us$|charge|bypass|risk|avs|cvc|create|three|refund|pending|high|adaptive|authentication|radar|[a-z]{2}(_|$))`)

const stripeOneUse = "The provided PaymentMethod was previously used with a PaymentIntent without Customer attachment, shared with a connected account without Customer attachment, or was detached from a Customer. It may not be used again. To use a PaymentMethod multiple times, you must attach it to a Customer first."

// card is the text of the card behind a payment: its id, and what it was made from. "" when there is none.
func (s Stripe) card(w *World, p map[string]any) string {
	name := func(v any) string {
		if id, ok := v.(string); ok && id != "" {
			return id + " " + Str(w.Objects[id]["_card"])
		}
		if Map(v) != nil {
			return Fingerprint(v)
		}
		return ""
	}
	for _, k := range []string{"payment_method", "payment_method_data", "confirmation_token", "source", "default_payment_method", "default_source"} {
		if n := name(p[k]); n != "" {
			return n
		}
	}
	if id := Str(p["customer"]); id != "" {
		c := s.known(w, "customers", id)
		return First(name(Map(c["invoice_settings"])["default_payment_method"]), name(c["default_source"]))
	}
	return ""
}

// token uses a token up. It is a guard of its own: a second charge with the same token is refused whatever the key.
func (s Stripe) token(w *World, id string) *Response {
	if !strings.HasPrefix(id, "tok_") || stripeTestToken.MatchString(id) {
		return nil
	}
	t := s.known(w, "tokens", id)
	if t["used"] == true {
		return bad("token_already_used", "You cannot use a Stripe token more than once: "+id+".")
	}
	t["used"] = true
	return nil
}

// customer makes or changes a customer. A token sent as "source" becomes a card of the customer.
func (s Stripe) customer(w *World, p map[string]any, id, verb string) *Response {
	src, pm := Str(p["source"]), Str(p["payment_method"])
	delete(p, "source")
	delete(p, "payment_method")
	if no := s.token(w, src); no != nil {
		return no
	}
	var o map[string]any
	if id == "" {
		o = s.create(w, "customers", p)
	} else {
		o = s.known(w, "customers", id)
		merge(o, p)
	}
	if pm != "" {
		s.known(w, "payment_methods", pm)["customer"] = o["id"]
	}
	if src != "" {
		card := s.create(w, "sources", map[string]any{"customer": o["id"], "_card": src + " " + Str(w.Objects[src]["_card"])})
		if verb == "" || o["default_source"] == nil {
			o["default_source"] = card["id"]
		}
		if verb != "" {
			return good(card)
		}
	}
	return good(o)
}

var stripeLeast = map[string]int64{"usd": 50, "aed": 200, "aud": 50, "brl": 50, "cad": 50, "chf": 50, "czk": 1500, "dkk": 250, "eur": 50, "gbp": 30, "hkd": 400, "huf": 17500, "inr": 50, "jpy": 50, "mxn": 1000, "myr": 200, "nok": 300, "nzd": 50, "pln": 200, "ron": 200, "sek": 300, "sgd": 50, "thb": 1000}

func amounts(p map[string]any) *Response {
	n := Int(p["amount"])
	switch {
	case p["amount"] == nil:
		return bad("parameter_missing", "Missing required param: amount.")
	case p["currency"] == nil:
		return bad("parameter_missing", "Missing required param: currency.")
	case n <= 0:
		return bad("parameter_invalid_integer", "This value must be greater than or equal to 1.")
	case n < stripeLeast[strings.ToLower(Str(p["currency"]))]:
		return bad("amount_too_small", "The amount must be greater than or equal to the minimum charge amount allowed for your account and the currency set.")
	case n > 999999999999:
		return bad("amount_too_large", "Amount must be no more than 999999999999.")
	}
	return nil
}

// attempt charges a card. It answers with the charge, or with Stripe's refusal; a decline leaves a failed charge behind.
func (s Stripe) attempt(w *World, r *Request, p map[string]any, captured bool) (map[string]any, *Response) {
	src, pm := Str(p["source"]), Str(p["payment_method"])
	if no := s.token(w, src); no != nil {
		return nil, no
	}
	if pm != "" && !strings.HasPrefix(pm, "pm_card_") {
		// A PaymentMethod that belongs to no customer pays once. One the stand-in has not seen belongs to the customer the code names with it.
		o := s.known(w, "payment_methods", pm)
		if o["_assumed"] == true && o["customer"] == nil && o["_gone"] == nil && Str(p["customer"]) != "" {
			o["customer"] = p["customer"]
		}
		if o["_gone"] == true {
			return nil, bad("", stripeOneUse)
		}
	}
	c := s.create(w, "charges", map[string]any{"amount": Int(p["amount"]), "currency": First(Str(p["currency"]), "usd"), "customer": p["customer"], "payment_method": p["payment_method"], "source": p["source"], "description": p["description"], "metadata": p["metadata"], "transfer_group": p["transfer_group"], "transfer_data": p["transfer_data"], "invoice": p["invoice"]})
	c["captured"], c["amount_captured"], c["_ref"] = captured, 0, p["_ref"]
	name := strings.ToLower(s.card(w, p))
	for _, k := range stripeCards {
		if !isCard(k.card, name) || strings.Contains(name, "setupforoffsession") {
			continue
		}
		c["status"], c["paid"], c["captured"], c["failure_code"], c["failure_message"] = "failed", false, false, k.code, "Your card was declined."
		e := stripeErr(402, "card_error", k.code, "Your card was declined.")
		m := Map(Map(e.Body)["error"])
		m["charge"] = c["id"]
		if k.reason != "" {
			m["decline_code"] = k.reason
		}
		s.event(w, "charge.failed", c)
		return nil, e
	}
	if o := w.Objects[pm]; o != nil && o["customer"] == nil && !strings.HasPrefix(pm, "pm_card_") {
		if p["setup_future_usage"] != nil && p["customer"] != nil {
			o["customer"] = p["customer"]
		} else {
			o["_gone"] = true
		}
	}
	if captured {
		s.moneyIn(w, r, c)
	}
	return c, nil
}

func (s Stripe) moneyIn(w *World, r *Request, c map[string]any) {
	who := First(Str(c["customer"]), Str(c["payment_method"]), Str(c["source"]), "a card")
	c["captured"], c["amount_captured"], c["balance_transaction"] = true, c["amount"], s.txn(w, "charge", Str(c["id"]), Int(c["amount"]), c["currency"])
	s.paid(w, r, "charge", who, c)
	s.event(w, "charge.succeeded", c)
}

// direct is the old Charges API.
func (s Stripe) direct(w *World, r *Request, p map[string]any, id, verb string) *Response {
	if id == "" {
		if no := amounts(p); no != nil {
			return no
		}
		if s.card(w, p) == "" {
			if p["customer"] != nil {
				return stripeErr(402, "card_error", "missing", "Cannot charge a customer that has no active card")
			}
			return bad("parameter_missing", "Must provide source or customer.")
		}
		c, no := s.attempt(w, r, p, p["capture"] != false)
		if no != nil {
			return no
		}
		return good(c)
	}
	c := s.known(w, "charges", id)
	switch verb {
	case "capture":
		if c["captured"] == true {
			return bad("charge_already_captured", "Charge "+id+" has already been captured.")
		}
		if c["refunded"] == true {
			return bad("charge_already_refunded", "Charge "+id+" has already been refunded.")
		}
		if a := Int(p["amount"]); a > 0 {
			if a > Int(c["amount"]) {
				return bad("amount_too_large", "Amount to capture is greater than the amount of the charge.")
			}
			c["amount"] = a
		}
		s.moneyIn(w, r, c)
	case "refund", "refunds":
		p["charge"] = id
		return s.refund(w, r, p)
	default:
		merge(c, p)
	}
	return good(c)
}

func (s Stripe) refund(w *World, r *Request, p map[string]any) *Response {
	id, res := Str(p["charge"]), "charges"
	if id == "" {
		id, res = Str(p["payment_intent"]), "payment_intents"
	}
	if id == "" {
		return bad("parameter_missing", "One of the following params should be provided for this request: payment_intent or charge.")
	}
	o := s.known(w, res, id)
	if res == "payment_intents" {
		c := s.chargeOf(w, o)
		if c == nil || o["status"] == "requires_capture" {
			return bad("", "This PaymentIntent ("+id+") does not have a successful charge to refund.")
		}
		o = c
	}
	amount := Int(p["amount"])
	if p["amount"] != nil && amount <= 0 {
		return bad("parameter_invalid_integer", "This value must be greater than or equal to 1.")
	}
	if o["amount"] == nil {
		// A charge made before the test. Taking it to be exactly this large is the reading in which a second refund is refused.
		o["amount"] = amount
		if amount == 0 {
			o["amount"] = int64(1000)
		}
	}
	left := Int(o["amount"]) - Int(o["amount_refunded"])
	if amount == 0 {
		amount = left
	}
	if o["status"] == "failed" {
		return bad("", "Charge "+Str(o["id"])+" was not successful and cannot be refunded.")
	}
	if left <= 0 {
		return bad("charge_already_refunded", "Charge "+Str(o["id"])+" has already been refunded.")
	}
	if amount > left {
		return bad("", fmt.Sprintf("Refund amount (%d) is greater than unrefunded amount on charge (%d)", amount, left))
	}
	o["amount_refunded"] = Int(o["amount_refunded"]) + amount
	o["refunded"] = Int(o["amount_refunded"]) == Int(o["amount"])
	re := s.create(w, "refunds", p)
	re["amount"], re["currency"], re["status"], re["charge"], re["payment_intent"] = amount, o["currency"], "succeeded", o["id"], o["payment_intent"]
	if o["captured"] == false {
		return good(re) // it only lets a hold go: nothing was taken, so nothing is given back
	}
	re["balance_transaction"] = s.txn(w, "refund", Str(re["id"]), -amount, o["currency"])
	s.paid(w, r, "refund", "charge "+Str(o["id"]), re)
	s.event(w, "refund.created", re)
	s.event(w, "charge.refunded", o)
	return good(re)
}

// confirm charges the card of an intent. "how" holds what was said to this call only.
func (s Stripe) confirm(w *World, r *Request, pi, how map[string]any) *Response {
	if pi["payment_method"] == nil && pi["payment_method_data"] == nil && pi["source"] == nil && how["confirmation_token"] == nil && pi["customer"] != nil {
		pi["source"] = s.known(w, "customers", Str(pi["customer"]))["default_source"] // "customer.default_source attaches as this PaymentIntent's payment instrument"
	}
	name := s.card(w, map[string]any{"payment_method": pi["payment_method"], "payment_method_data": pi["payment_method_data"], "source": pi["source"], "confirmation_token": how["confirmation_token"]})
	if name == "" {
		pi["status"] = "requires_payment_method"
		return bad("payment_intent_unexpected_state", "You cannot confirm this PaymentIntent because it's missing a payment method.")
	}
	if isCard(stripeCards[len(stripeCards)-1].card, strings.ToLower(name)) && how["off_session"] != true && how["error_on_requires_action"] != true {
		pi["status"], pi["next_action"] = "requires_action", map[string]any{"type": "use_stripe_sdk", "use_stripe_sdk": map[string]any{}}
		s.event(w, "payment_intent.requires_action", pi)
		return good(pi)
	}
	hold := pi["capture_method"] == "manual"
	in := w.Objects[Str(pi["invoice"])]
	if in != nil && in["_auto"] != nil { // already on its way to be charged, see collect
		s.settle(w, in, s.known(w, "charges", Str(in["_auto"])))
		return good(pi)
	}
	c, no := s.attempt(w, r, pi, !hold)
	if no != nil {
		if no.Status == 402 {
			e := Map(Map(no.Body)["error"])
			pi["status"], pi["latest_charge"], pi["last_payment_error"] = "requires_payment_method", e["charge"], copyOf(e)
			s.known(w, "charges", Str(e["charge"]))["payment_intent"] = pi["id"]
			e["payment_intent"] = pi
			s.event(w, "payment_intent.payment_failed", pi)
		}
		return no
	}
	c["payment_intent"], pi["latest_charge"], pi["last_payment_error"], pi["next_action"] = pi["id"], c["id"], nil, nil
	if hold {
		pi["status"], pi["amount_capturable"] = "requires_capture", pi["amount"]
		s.event(w, "payment_intent.amount_capturable_updated", pi)
		return good(pi)
	}
	pi["status"], pi["amount_received"] = "succeeded", pi["amount"]
	s.event(w, "payment_intent.succeeded", pi)
	if in != nil {
		s.settle(w, in, c)
	}
	return good(pi)
}

func (s Stripe) intent(w *World, r *Request, p map[string]any, id, verb string) *Response {
	how := map[string]any{}
	for _, k := range []string{"confirm", "off_session", "error_on_requires_action", "confirmation_token", "return_url"} { // told to the call, not kept
		how[k] = p[k]
		delete(p, k)
	}
	if id == "" {
		if no := amounts(p); no != nil {
			return no
		}
		pi := s.create(w, "payment_intents", p)
		pi["status"] = "requires_payment_method"
		if pi["payment_method"] != nil || pi["payment_method_data"] != nil {
			pi["status"] = "requires_confirmation"
		}
		s.event(w, "payment_intent.created", pi)
		if how["confirm"] == true {
			return s.confirm(w, r, pi, how)
		}
		return good(pi)
	}
	pi := s.known(w, "payment_intents", id)
	state := Str(pi["status"])
	wrong := func(do string) *Response {
		e := bad("payment_intent_unexpected_state", "This PaymentIntent could not be "+do+" because it has a status of "+state+".")
		Map(Map(e.Body)["error"])["payment_intent"] = pi
		return e
	}
	switch verb {
	case "confirm":
		if state == "succeeded" || state == "requires_capture" || state == "canceled" {
			return wrong("confirmed")
		}
		merge(pi, p)
		return s.confirm(w, r, pi, how)
	case "capture":
		if state != "requires_capture" {
			return wrong("captured")
		}
		c := s.known(w, "charges", Str(pi["latest_charge"]))
		if a := Int(p["amount_to_capture"]); a > Int(pi["amount_capturable"]) {
			return bad("amount_too_large", "The amount to capture is greater than the amount you can capture on this PaymentIntent.")
		} else if a > 0 {
			c["amount"] = a // the rest of the hold is let go
		}
		delete(p, "amount_to_capture")
		merge(pi, p)
		pi["amount_received"], pi["status"], pi["amount_capturable"] = c["amount"], "succeeded", 0
		s.moneyIn(w, r, c)
		s.event(w, "payment_intent.succeeded", pi)
		return good(pi)
	case "cancel":
		if state == "succeeded" || state == "canceled" {
			return wrong("canceled")
		}
		pi["status"], pi["amount_capturable"], pi["canceled_at"], pi["cancellation_reason"] = "canceled", 0, w.Now().Unix(), p["cancellation_reason"]
		s.event(w, "payment_intent.canceled", pi)
		return good(pi)
	}
	if p["amount"] != nil && (state == "succeeded" || state == "canceled") {
		return wrong("updated")
	}
	merge(pi, p)
	if state == "requires_payment_method" && pi["payment_method"] != nil {
		pi["status"] = "requires_confirmation"
	}
	return good(pi)
}

// ---- money out ----

func (s Stripe) transfer(w *World, r *Request, p map[string]any, id, verb string) *Response {
	if id == "" {
		to := Str(p["destination"])
		if to == "" {
			return bad("parameter_missing", "Missing required param: destination.")
		}
		if Int(p["amount"]) <= 0 {
			return bad("parameter_invalid_integer", "This value must be greater than or equal to 1.")
		}
		if !strings.HasPrefix(to, "acct_") || w.Objects[to]["deleted"] == true { // "The ID of a connected Stripe account."
			return bad("resource_missing", "No such destination: '"+to+"'")
		}
		if from := Str(p["source_transaction"]); from != "" {
			// Transfers out of one charge cannot be larger than the charge. A charge made before the test has no known amount: one transfer
			// to each account is taken to use up that account's part, the reading in which a second one is refused.
			c, sum := s.known(w, "charges", from), Int(p["amount"])
			for _, t := range find(w, func(o map[string]any) bool { return o["object"] == "transfer" && o["source_transaction"] == from }) {
				if left := Int(t["amount"]) - Int(t["amount_reversed"]); c["amount"] != nil || t["destination"] == to && left > 0 {
					sum += left
				}
			}
			if c["amount"] != nil && sum > Int(c["amount"]) || c["amount"] == nil && sum > Int(p["amount"]) {
				return bad("", "Transfers using this transaction as a source must not exceed the source amount.")
			}
		}
		o := s.create(w, "transfers", p)
		o["balance_transaction"] = s.txn(w, "transfer", Str(o["id"]), -Int(p["amount"]), p["currency"])
		s.paid(w, r, "transfer", to, o)
		s.event(w, "transfer.created", o)
		return good(o)
	}
	t := s.known(w, "transfers", id)
	if verb != "reversals" {
		merge(t, p)
		return good(t)
	}
	left := Int(t["amount"]) - Int(t["amount_reversed"])
	amount := left
	if p["amount"] != nil {
		amount = Int(p["amount"])
	}
	if t["amount"] != nil && (amount <= 0 || amount > left) {
		return bad("", "Transfer "+id+" is already fully reversed, or the amount is greater than what is left.")
	}
	t["amount_reversed"] = amount + Int(t["amount_reversed"])
	if t["reversed"] = Int(t["amount_reversed"]) == Int(t["amount"]); t["reversed"] == true {
		w.Void(id)
	}
	rev := s.create(w, "reversals", map[string]any{"amount": amount, "transfer": id, "currency": t["currency"], "metadata": p["metadata"]})
	Map(t["reversals"])["data"] = append([]any{rev}, List(Map(t["reversals"])["data"])...)
	s.event(w, "transfer.reversed", t)
	return good(rev)
}

// payout covers payouts to the account's own bank or card (its external accounts), and top-ups, which pull money the other way.
func (s Stripe) payout(w *World, r *Request, p map[string]any, res, id, verb string) *Response {
	kind := stripeType(res)
	if id == "" {
		amount := Int(p["amount"])
		if amount <= 0 {
			return bad("parameter_missing", "Missing required param: amount.")
		}
		o := s.create(w, res, p)
		if kind == "payout" {
			amount = -amount
		}
		o["balance_transaction"] = s.txn(w, kind, Str(o["id"]), amount, p["currency"])
		s.paid(w, r, kind, First(r.Header.Get("Stripe-Account"), "platform")+"/"+First(Str(p["destination"]), Str(p["source"]), "default"), o)
		s.event(w, kind+".created", o)
		return good(o)
	}
	o := s.known(w, res, id)
	s.arrive(w, o)
	switch verb {
	case "cancel", "reverse":
		if verb == "cancel" && o["status"] != "pending" || o["status"] == "canceled" {
			return bad("", "You can't "+verb+" this "+kind+": its status is "+Str(o["status"])+".")
		}
		o["status"] = "canceled"
		w.Void(id)
		s.event(w, kind+".canceled", o)
	default:
		merge(o, p)
	}
	return good(o)
}

// arrive moves a payout on when its day has come.
func (s Stripe) arrive(w *World, o map[string]any) {
	if o["object"] == "payout" && o["status"] == "pending" && w.Now().Unix() >= Int(o["arrival_date"]) {
		o["status"] = "paid"
	}
}

// ---- checkout, invoices, subscriptions ----

// checkout: a session moves no money until a customer pays on Stripe's page, and there is no customer in the test.
func (s Stripe) checkout(w *World, p map[string]any, id, verb string) *Response {
	if id != "" {
		o := s.known(w, "checkout/sessions", id)
		if verb != "expire" {
			merge(o, p)
			return good(o)
		}
		if o["status"] != "open" {
			return bad("", "Only Checkout Sessions with a status in [\"open\"] can be expired. This Checkout Session has a status of `"+Str(o["status"])+"`.")
		}
		o["status"], o["url"] = "expired", nil
		s.event(w, "checkout.session.expired", o)
		return good(o)
	}
	items := List(p["line_items"])
	delete(p, "line_items")
	o := s.create(w, "checkout/sessions", p)
	total, lines := int64(0), []any{}
	for _, x := range items {
		it := s.plan(w, Map(x))
		total += Int(it["amount_total"])
		it["id"], it["object"], o["currency"] = w.ID("li_"), "item", it["currency"]
		lines = append(lines, it)
	}
	o["amount_total"], o["amount_subtotal"] = total, total
	o["_line_items"] = stripeList("/v1/checkout/sessions/"+Str(o["id"])+"/line_items", lines)
	return good(o)
}

// plan reads one thing that is sold: a price, named or described, and how many.
func (s Stripe) plan(w *World, p map[string]any) map[string]any {
	price := Map(p["price_data"])
	if price != nil {
		price = s.create(w, "prices", price)
	} else {
		price = s.known(w, "prices", First(Str(p["price"]), Str(p["plan"]), Str(Map(p["pricing"])["price"]), "price_1"))
	}
	n := int64(1)
	if p["quantity"] != nil {
		n = Int(p["quantity"])
	}
	each := price["unit_amount"]
	if p["unit_amount"] != nil {
		each = p["unit_amount"]
	}
	return map[string]any{"price": copyOf(price), "quantity": n, "amount_total": n * Int(each), "currency": First(Str(p["currency"]), Str(price["currency"]))}
}

func (s Stripe) item(w *World, r *Request, p map[string]any) *Response {
	in := map[string]any(nil)
	if id := Str(p["invoice"]); id != "" {
		if in = s.known(w, "invoices", id); in["status"] != "draft" {
			return bad("invoice_not_editable", "This invoice is no longer editable")
		}
	}
	if p["amount"] == nil {
		it := s.plan(w, p)
		p["amount"], p["currency"] = it["amount_total"], it["currency"]
	}
	o := s.create(w, "invoiceitems", p)
	if in != nil {
		s.total(w, r, in)
	}
	return good(o)
}

// owes sets what an invoice asks for.
func owes(in map[string]any, sum int64) {
	in["amount_due"], in["amount_remaining"], in["total"], in["subtotal"] = sum, sum, sum, sum
}

// total adds up a draft invoice.
func (s Stripe) total(w *World, r *Request, in map[string]any) {
	if in["status"] == "draft" {
		sum, lines := int64(0), []any{}
		for _, o := range find(w, func(o map[string]any) bool {
			return o["object"] == "invoiceitem" && o["invoice"] == in["id"] && o["deleted"] == nil
		}) {
			sum += Int(o["amount"])
			in["currency"] = o["currency"]
			line := copyOf(o)
			line["id"], line["object"] = "il_"+strings.TrimPrefix(Str(o["id"]), "ii_"), "line_item"
			lines = append([]any{line}, lines...)
		}
		in["lines"] = stripeList("/v1/invoices/"+Str(in["id"])+"/lines", lines)
		owes(in, sum)
	}
	s.collect(w, r, in)
}

// collect does what auto_advance does. Stripe finalizes such an invoice after about an hour and charges the saved card by itself, so two of them
// are two charges even if the code never calls "pay". The test does not wait that hour: the charge counts from the moment the invoice has an
// amount, follows the amount, and is taken back when the invoice is deleted, voided or no longer advances. "pay" uses this charge and makes no second one.
func (s Stripe) collect(w *World, r *Request, in map[string]any) {
	id := Str(in["_auto"])
	on := in["auto_advance"] == true && in["collection_method"] != "send_invoice" && (in["status"] == "draft" || in["status"] == "open") && Int(in["amount_due"]) > 0 && s.card(w, in) != ""
	if !on {
		w.Void(id)
		delete(in, "_auto")
		return
	}
	if p := w.Payment(id); p != nil {
		p.Amount = Str(in["amount_due"])
		s.known(w, "charges", id)["amount"] = in["amount_due"]
		return
	}
	if c, no := s.attempt(w, r, s.bill(in), true); no == nil {
		in["_auto"] = c["id"]
	}
}

// bill is what a card is asked for when an invoice is paid.
func (s Stripe) bill(in map[string]any) map[string]any {
	b := map[string]any{"amount": in["amount_due"], "payment_method": in["default_payment_method"], "invoice": in["id"]}
	for _, k := range []string{"currency", "customer", "metadata", "description", "_ref"} {
		b[k] = in[k]
	}
	return b
}

func (s Stripe) finalize(w *World, in map[string]any) {
	in["status"], in["number"], in["hosted_invoice_url"] = "open", "SIM-"+Str(in["id"]), "https://invoice.stripe.com/i/"+Str(in["id"])
	Map(in["status_transitions"])["finalized_at"] = w.Now().Unix()
	if Int(in["amount_due"]) > 0 {
		pi := s.create(w, "payment_intents", s.bill(in))
		pi["status"] = "requires_payment_method"
		if s.card(w, in) != "" {
			pi["status"] = "requires_confirmation"
		}
		in["payment_intent"], in["confirmation_secret"] = pi["id"], map[string]any{"client_secret": pi["client_secret"], "type": "payment_intent"}
		in["payments"] = stripeList("/v1/invoice_payments", []any{map[string]any{"id": w.ID("inpay_"), "object": "invoice_payment", "amount_requested": in["amount_due"], "invoice": in["id"], "status": "open", "payment": map[string]any{"type": "payment_intent", "payment_intent": pi["id"]}}})
	}
	s.event(w, "invoice.finalized", in)
}

// settle marks an invoice paid, with the intent and the subscription behind it. c is nil when no money moved.
func (s Stripe) settle(w *World, in, c map[string]any) {
	in["status"], in["paid"], in["attempted"], in["amount_paid"], in["amount_remaining"] = "paid", true, true, in["amount_due"], 0
	Map(in["status_transitions"])["paid_at"] = w.Now().Unix()
	if c != nil {
		in["charge"] = c["id"]
		if pi := w.Objects[Str(in["payment_intent"])]; pi != nil {
			pi["status"], pi["latest_charge"], pi["amount_received"], c["payment_intent"] = "succeeded", c["id"], pi["amount"], pi["id"]
		}
	}
	if sub := w.Objects[Str(in["subscription"])]; sub != nil && sub["status"] == "incomplete" {
		sub["status"] = "active"
	}
	s.event(w, "invoice.paid", in)
	s.event(w, "invoice.payment_succeeded", in)
}

func (s Stripe) pay(w *World, r *Request, in, p map[string]any) *Response {
	auto := w.Objects[Str(in["_auto"])]
	if p["paid_out_of_band"] == true {
		w.Void(Str(in["_auto"]))
		auto = nil
	}
	if auto != nil || p["paid_out_of_band"] == true || Int(in["amount_due"]) <= 0 {
		s.settle(w, in, auto)
		return good(in)
	}
	b := s.bill(in)
	merge(b, map[string]any{"payment_method": First(Str(p["payment_method"]), Str(b["payment_method"])), "source": Str(p["source"])})
	if s.card(w, b) == "" {
		return bad("resource_missing", "Cannot charge customer "+Str(in["customer"])+": there is no default payment method on the invoice, its subscription or its customer.")
	}
	c, no := s.attempt(w, r, b, true)
	in["attempted"], in["attempt_count"] = true, Int(in["attempt_count"])+1
	if no != nil {
		s.event(w, "invoice.payment_failed", in)
		return no
	}
	s.settle(w, in, c)
	return good(in)
}

func (s Stripe) invoice(w *World, r *Request, p map[string]any, id, verb string) *Response {
	if id == "" {
		o := s.create(w, "invoices", p)
		// Pending items are left out unless asked for. Before 2022-08-01 they were taken in unless told otherwise.
		how, version := Str(p["pending_invoice_items_behavior"]), r.Header.Get("Stripe-Version")
		if how == "include" || how == "" && version != "" && version < "2022-08-01" {
			for _, i := range find(w, func(m map[string]any) bool {
				return m["object"] == "invoiceitem" && m["customer"] == o["customer"] && m["invoice"] == nil && m["deleted"] == nil
			}) {
				i["invoice"] = o["id"]
			}
		}
		s.total(w, r, o)
		s.event(w, "invoice.created", o)
		return good(o)
	}
	o := s.known(w, "invoices", id)
	state := Str(o["status"])
	switch verb {
	case "finalize", "send":
		if state == "draft" {
			merge(o, p)
			s.finalize(w, o)
			s.collect(w, r, o)
		} else if verb == "finalize" {
			return bad("invoice_not_editable", "This invoice is already finalized, you can't re-finalize a non-draft invoice.")
		}
	case "pay":
		if state == "paid" || state == "void" {
			return bad("", "Invoice is already "+state)
		}
		if state == "draft" {
			s.finalize(w, o)
		}
		return s.pay(w, r, o, p)
	case "void", "mark_uncollectible":
		if state != "open" && state != "uncollectible" {
			return bad("", "You can't do this with an invoice that has a status of "+state+".")
		}
		o["status"] = "uncollectible"
		if verb == "void" {
			o["status"] = "void"
			if pi := w.Objects[Str(o["payment_intent"])]; pi != nil {
				pi["status"] = "canceled"
			}
		}
		s.collect(w, r, o)
	default:
		merge(o, p)
		s.collect(w, r, o)
	}
	return good(o)
}

func (s Stripe) subscription(w *World, r *Request, p map[string]any, id, verb string) *Response {
	if id != "" {
		o := s.known(w, "subscriptions", id)
		if verb == "cancel" {
			return s.cancel(w, o)
		}
		if o["status"] == "canceled" {
			return bad("", "A canceled subscription can only update its cancellation_details and metadata.")
		}
		delete(p, "items") // a changed plan is billed with the next invoice; what "always_invoice" charges at once is not counted
		if p["trial_end"] == "now" && o["status"] == "trialing" {
			o["status"], p["trial_end"] = "active", w.Now().Unix()
		}
		merge(o, p)
		if t := w.Payment(id); t != nil {
			t.Void = o["cancel_at_period_end"] == true
		}
		s.event(w, "customer.subscription.updated", o)
		return good(o)
	}
	if Str(p["customer"]) == "" {
		return bad("parameter_missing", "Missing required param: customer.")
	}
	items := List(p["items"])
	if len(items) == 0 {
		return bad("parameter_missing", "Missing required param: items.")
	}
	delete(p, "items")
	trial := Int(p["trial_period_days"]) > 0 || p["trial_end"] != nil && p["trial_end"] != "now"
	automatic := p["collection_method"] != "send_invoice"
	carded := s.card(w, p) != ""
	if automatic && !carded && !trial && p["payment_behavior"] != "default_incomplete" {
		return bad("resource_missing", "This customer has no attached payment source or default payment method. Please consider adding a default payment method.")
	}
	o := s.create(w, "subscriptions", p)
	sum, data, names := int64(0), []any{}, []string{}
	for _, x := range items {
		it := s.plan(w, Map(x))
		sum += Int(it["amount_total"])
		names = append(names, Str(Map(it["price"])["id"]))
		o["currency"], it["subscription"], it["current_period_start"], it["current_period_end"] = it["currency"], o["id"], o["current_period_start"], o["current_period_end"]
		data = append(data, s.create(w, "subscription_items", it))
	}
	Map(o["items"])["data"] = data
	in := s.create(w, "invoices", map[string]any{"customer": o["customer"], "subscription": o["id"], "currency": o["currency"], "billing_reason": "subscription_create", "collection_method": o["collection_method"],
		"default_payment_method": First(Str(p["default_payment_method"]), Str(p["default_source"])), "description": "Subscription creation"})
	o["latest_invoice"], in["_ref"] = in["id"], p["metadata"] // so that the charge in the ledger carries the code's reference
	if trial {
		end := Int(p["trial_end"])
		if d := Int(p["trial_period_days"]); d > 0 {
			end = w.Now().Add(time.Duration(d) * 24 * time.Hour).Unix()
		}
		o["status"], o["trial_start"], o["trial_end"], o["current_period_end"] = "trialing", w.Now().Unix(), end, end
		s.finalize(w, in)
		s.settle(w, in, nil)
		// Nothing is charged today, but Stripe charges the saved card by itself when the trial ends. A second trial for the same customer and price
		// is a second charge to come, so a trial counts as one standing payment of kind "subscription", at its first price.
		// This cannot raise a false alarm: code that means to start two shows two in the clean run; a trial that is canceled, or is to end with its
		// period, is taken back; one without a card counts for nothing, because Stripe has nothing to charge.
		// A subscription without a trial needs no such entry: its first invoice is charged now, and two of them are two charges in the ledger.
		if automatic && carded && sum > 0 && o["cancel_at_period_end"] != true && (o["cancel_at"] == nil || Int(o["cancel_at"]) > end) {
			sort.Strings(names)
			o["amount"] = sum
			s.paid(w, r, "subscription", Str(o["customer"])+" for "+strings.Join(names, " + "), o)
			delete(o, "amount")
		}
	} else {
		owes(in, sum)
		s.finalize(w, in)
		if automatic || sum == 0 { // otherwise the customer is sent a bill
			o["status"] = "incomplete"
		}
		if sum == 0 || automatic && p["payment_behavior"] != "default_incomplete" {
			if no := s.pay(w, r, in, nil); no.Status != 200 && p["payment_behavior"] == "error_if_incomplete" {
				o["deleted"] = true
				return no
			}
		}
	}
	s.event(w, "customer.subscription.created", o)
	return good(o)
}

func (s Stripe) cancel(w *World, o map[string]any) *Response {
	if o["status"] == "canceled" {
		return stripeErr(404, "invalid_request_error", "resource_missing", "No such subscription: '"+Str(o["id"])+"'")
	}
	o["status"], o["canceled_at"], o["ended_at"] = "canceled", w.Now().Unix(), w.Now().Unix()
	if p := w.Payment(Str(o["id"])); p != nil && w.Now().Unix() < Int(o["trial_end"]) {
		p.Void = true
	}
	s.event(w, "customer.subscription.deleted", o)
	return good(o)
}

// ---- reading ----

func (s Stripe) read(w *World, r *Request, res, id, verb, sub string) *Response {
	switch {
	case id == "search" && !stripeClause.MatchString(r.Query.Get("query")):
		return bad("parameter_missing", "Missing or invalid param: query.")
	case id == "search":
		return s.page(w, r, s.search(w, stripeType(res), r.Query.Get("query")))
	case id == "":
		return s.page(w, r, find(w, func(o map[string]any) bool {
			return o["object"] == stripeType(res) && o["_assumed"] == nil && o["deleted"] == nil && matches(o, r.Query)
		}))
	case sub != "":
		return good(s.known(w, verb, sub))
	case verb != "":
		o := s.known(w, res, id)
		for _, k := range []string{verb, "_" + verb} {
			if l := Map(o[k]); l != nil && l["object"] == "list" && verb != "external_accounts" {
				items := []map[string]any{}
				for _, x := range List(l["data"]) {
					items = append(items, Map(x))
				}
				return s.page(w, r, items)
			}
		}
		one := strings.TrimSuffix(res, "s")
		return s.page(w, r, find(w, func(o map[string]any) bool {
			return Str(o[one]) == id && o["object"] == stripeType(verb) && o["deleted"] == nil
		}))
	}
	if (res == "payouts" || res == "transfers" || res == "refunds" || res == "topups") && w.Objects[id] == nil {
		return stripeErr(404, "invalid_request_error", "resource_missing", "No such "+stripeType(res)+": '"+id+"'")
	}
	o := s.known(w, res, id)
	s.arrive(w, o)
	if o["deleted"] == true {
		return good(map[string]any{"id": id, "object": o["object"], "deleted": true})
	}
	return good(o)
}

// compare is one condition of a list filter or a search.
func compare(have any, op, want string) bool {
	switch op {
	case ">", "gt":
		return Int(have) > Int(want)
	case ">=", "gte":
		return Int(have) >= Int(want)
	case "<", "lt":
		return Int(have) < Int(want)
	case "<=", "lte":
		return Int(have) <= Int(want)
	case "~":
		return strings.Contains(strings.ToLower(Str(have)), strings.ToLower(want))
	}
	return strings.EqualFold(Str(have), want)
}

// matches applies the filters of a list. A filter on a field the stand-in does not keep is ignored, never "nothing found":
// code that looks for its earlier payment and is told there is none would pay again.
func matches(o map[string]any, q url.Values) bool {
	sub := o["object"] == "subscription"
	if sub && !q.Has("status") && o["status"] == "canceled" {
		return false // "If no value is supplied, all subscriptions that have not been canceled are returned."
	}
	for k, v := range q {
		field, op, many := strings.Cut(strings.TrimSuffix(k, "]"), "[")
		if many && !digits.MatchString(op) && op != "" {
			many = false
		} else if many { // lookup_keys[]=a&lookup_keys[]=b
			field, op = strings.TrimSuffix(field, "s"), ""
			for i := 0; q.Has(field + "s[" + strconv.Itoa(i) + "]"); i++ {
				v = append(v, q.Get(field+"s["+strconv.Itoa(i)+"]"))
			}
		}
		have, kept := o[field]
		ok := !kept || Map(have) != nil
		for _, want := range v {
			ok = ok || compare(have, op, want)
		}
		switch {
		case sub && field == "status" && v[0] == "all":
			ok = true
		case sub && field == "status" && v[0] == "ended":
			ok = have == "canceled"
		case sub && field == "price":
			ok = strings.Contains(Fingerprint(o["items"]), `"id":"`+v[0]+`"`)
		}
		if !ok {
			return false
		}
	}
	return true
}

// slice cuts one page out of a list that is newest first, and says whether there is more. Bridge pages the same way.
func slice(items []map[string]any, q url.Values) (data []any, more bool) {
	at := func(id string) int {
		return slices.IndexFunc(items, func(o map[string]any) bool { return Str(o["id"]) == id })
	}
	limit := min(int(Int(q.Get("limit"))), 100)
	if limit < 1 {
		limit = 10
	}
	from := 0
	if id := First(q.Get("starting_after"), q.Get("page")); id != "" {
		from = at(id) + 1
	}
	to := min(from+limit, len(items))
	more = to < len(items)
	if id := q.Get("ending_before"); id != "" {
		to = max(at(id), 0)
		from = max(to-limit, 0)
		more = from > 0
	}
	data = []any{}
	for _, o := range items[from:to] {
		data = append(data, o)
	}
	return data, more
}

func (s Stripe) page(w *World, r *Request, items []map[string]any) *Response {
	for _, o := range items {
		s.arrive(w, o)
	}
	data, more := slice(items, r.Query)
	out := map[string]any{"object": "list", "data": data, "has_more": more, "url": r.Path}
	if strings.HasSuffix(r.Path, "/search") {
		out["object"], out["next_page"] = "search_result", nil
		if more {
			out["next_page"] = Map(data[len(data)-1])["id"]
		}
	}
	return good(out)
}

var stripeClause = regexp.MustCompile(`(-?)([A-Za-z_][\w.]*)(?:\[\s*["']((?:\\.|[^"'\\])*)["']\s*\])?\s*(:|~|>=|<=|>|<|=)\s*("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s"']+)`)
var stripeOr = regexp.MustCompile(`(?i)\bor\b`)
var escaped = regexp.MustCompile(`\\(.)`)

// search reads Stripe's query language (https://docs.stripe.com/search): clauses joined by AND (or a space) or by OR, "-" for not, null for "has none".
// The real index lags by up to a minute. This one does not, so code that finds its payment here may still miss it at Stripe.
func (s Stripe) search(w *World, kind, query string) []map[string]any {
	or := stripeOr.MatchString(stripeClause.ReplaceAllString(query, ""))
	return find(w, func(o map[string]any) bool {
		if o["object"] != kind || o["_assumed"] != nil || o["deleted"] != nil {
			return false
		}
		for _, c := range stripeClause.FindAllStringSubmatch(query, -1) {
			not, field, want := c[1] == "-", c[2], c[5]
			var have any = o
			kept := true
			for _, f := range strings.Split(field, ".") {
				have, kept = Map(have)[f]
			}
			if field == "metadata" {
				have, kept = Map(o["metadata"])[c[3]], true
			}
			ok := false
			if strings.EqualFold(want, "null") {
				ok = Str(have) == ""
			} else {
				if want[0] == '"' || want[0] == '\'' {
					want = escaped.ReplaceAllString(want[1:len(want)-1], "$1")
				}
				ok = compare(have, c[4], want)
			}
			if ok = ok != not || !kept; ok == or { // OR ends at the first that holds, AND at the first that does not
				return or
			}
		}
		return !or
	})
}
