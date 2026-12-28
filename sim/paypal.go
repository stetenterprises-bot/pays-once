package sim

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"
)

// PayPal: Orders v2, Payments v2, Payouts v1 and the old Payments v1. Rules and quotes: docs/PROVIDERS.md.
type PayPal struct{}

func init() { Register(PayPal{}) }

// Each API keeps its keys for its own time.
const (
	ppOrders   = 6 * time.Hour
	ppPayouts  = 30 * 24 * time.Hour
	ppPayments = 45 * 24 * time.Hour
)

func (PayPal) Name() string { return "paypal" }
func (PayPal) Hosts() []string {
	return []string{"api-m.paypal.com", "api-m.sandbox.paypal.com", "api.paypal.com", "api.sandbox.paypal.com"}
}

// KeyWindow is the shortest of the three. The clock is moved past it, and a jump past all of them would blame code
// that sends its payout again within PayPal's 30 days, as PayPal tells it to.
func (PayPal) KeyWindow() time.Duration { return ppOrders }

var ppWords = words(`checkout orders authorize capture confirm-payment-source track trackers payments authorizations captures refund refunds
	reauthorize void payouts payouts-item cancel payment execute sale authorization do-void oauth2 token userinfo identity generate-token
	notifications verify-webhook-signature webhooks webhooks-events webhooks-event-types webhooks-lookup simulate-event event-types resend certs
	billing plans subscriptions activate deactivate suspend revise transactions update-pricing-schemes catalogs products vault payment-tokens setup-tokens
	credit-cards billing-plans billing-agreements agreement-execute agreement-tokens agreements bill-balance set-balance re-activate
	invoicing invoices send remind generate-next-invoice-number search-invoices templates reporting balances customer disputes partner-referrals
	partners merchant-integrations payment-experience web-profiles find-eligible-methods order-update-callback callback`)

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

func (PayPal) Route(method, path string) string {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i, s := range seg {
		if i > 0 && !ppWords[s] {
			seg[i] = "{id}"
		}
	}
	return method + " /" + strings.Join(seg, "/")
}

func ppErr(status int, issue, text string) *Response {
	name, msg := "INVALID_REQUEST", "Request is not well-formed, syntactically incorrect, or violates schema."
	switch status {
	case 404:
		name, msg = "RESOURCE_NOT_FOUND", "The specified resource does not exist."
	case 409:
		name, msg = "RESOURCE_CONFLICT", "The server has detected a conflict while processing this request."
	case 422:
		name, msg = "UNPROCESSABLE_ENTITY", "The requested action could not be performed, semantically incorrect, or failed business validation."
	case 429:
		name, msg = "RATE_LIMIT_REACHED", "Too many requests. Blocked due to rate limiting."
	case 500:
		name, msg = "INTERNAL_SERVER_ERROR", "An internal server error has occurred."
	}
	details := []any{}
	if issue != "" {
		details = append(details, map[string]any{"issue": issue, "description": text})
	}
	return &Response{Status: status, Body: map[string]any{"name": name, "message": msg, "debug_id": "90957fca61718", "details": details,
		"links": []any{map[string]any{"href": "https://developer.paypal.com/api/rest/responses/", "rel": "information_link", "method": "GET"}}}}
}

func (PayPal) Failure(status int) any { return ppErr(status, "", "").Body }

// ppKey signs webhooks. Its certificate is served at paypal-cert-url, so code that checks the signature itself can.
var ppKey = sync.OnceValues(func() (*rsa.PrivateKey, string) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, ""
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "messageverificationcerts.paypal.com"}, NotBefore: time.Unix(1700000000, 0), NotAfter: time.Unix(4000000000, 0)}
	der, _ := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	return k, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
})

// Sign takes the webhook id for the secret, because PayPal has no shared one: the id is part of the signed text.
func (PayPal) Sign(secret string, body []byte, id string, now time.Time) map[string]string {
	h := sha256.Sum256([]byte("transmission " + id))
	x := hex.EncodeToString(h[:16])
	transmission := x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:]
	at := now.UTC().Format(time.RFC3339)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", transmission, at, secret, crc32.ChecksumIEEE(body))))
	sig := []byte{}
	if k, _ := ppKey(); k != nil {
		sig, _ = rsa.SignPKCS1v15(nil, k, crypto.SHA256, sum[:])
	}
	return map[string]string{"Paypal-Transmission-Id": transmission, "Paypal-Transmission-Time": at, "Paypal-Transmission-Sig": base64.StdEncoding.EncodeToString(sig),
		"Paypal-Cert-Url": "https://api.paypal.com/v1/notifications/certs/CERT-360caa42-fca2a594-5a29e601", "Paypal-Auth-Algo": "SHA256withRSA", "Paypal-Auth-Version": "v2"}
}

// Amounts are counted in thousandths, the smallest unit of any currency PayPal has.
func ppNum(v any) int64 {
	var f float64
	_, _ = fmt.Sscan(Str(v), &f)
	return int64(math.Round(f * 1000))
}

func ppText(n int64) string {
	if n%10 != 0 {
		return fmt.Sprintf("%d.%03d", n/1000, n%1000)
	}
	return fmt.Sprintf("%d.%02d", n/1000, n%1000/10)
}

func ppMoney(n int64, currency string) map[string]any {
	return map[string]any{"currency_code": currency, "value": ppText(n)}
}

// ppAmount reads any of the three forms: v2 {currency_code, value}, payouts {currency, value}, v1 {currency, total}.
func ppAmount(v any) (n int64, currency string) {
	m := Map(v)
	return ppNum(First(Str(m["value"]), Str(m["total"]))), strings.ToUpper(First(Str(m["currency_code"]), Str(m["currency"])))
}

func (PayPal) id(w *World, kind string) string {
	return strings.ToUpper(w.ID(kind)) // 6 letters and 11 more: 17 characters, as PayPal's ids are. Payouts: 2 and 11.
}

func (PayPal) now(w *World) string { return w.Now().UTC().Format(time.RFC3339) }

func ppLinks(list ...string) []any {
	out := []any{}
	for i := 0; i+2 < len(list); i += 3 {
		out = append(out, map[string]any{"href": "https://api-m.paypal.com" + list[i+2], "rel": list[i], "method": list[i+1]})
	}
	return out
}

func (p PayPal) event(w *World, kind, resource string, o map[string]any) {
	id := p.id(w, "WH-")
	w.Emit("paypal", kind, id, map[string]any{"id": id, "event_version": "1.0", "create_time": p.now(w), "resource_type": resource, "resource_version": "2.0", "event_type": kind,
		"summary": strings.ToLower(strings.ReplaceAll(kind, ".", " ")), "resource": Clone(&Response{Body: o}).Body, "links": ppLinks("self", "GET", "/v1/notifications/webhooks-events/"+id)})
}

// once keeps the object itself and not a copy of the answer: "PayPal provides the current status of a request, not the
// status of the original request." A repeat is 200, whatever its body says. A refusal is not kept.
func (PayPal) once(w *World, r *Request, call, on string, window time.Duration, act func() *Response) *Response {
	key := r.Header.Get("PayPal-Request-Id")
	full := "paypal " + call + "\x00" + key
	if s := w.keys[full]; key != "" && s != nil && w.Now().Sub(s.at) < window {
		if s.print != on {
			return ppErr(400, "DUPLICATE_REQUEST_ID", "The value of PayPal-Request-Id header has already been used.")
		}
		status := 200
		if s.resp.Status == 204 {
			status = 204
		}
		return &Response{Status: status, Body: s.resp.Body}
	}
	resp := act()
	if key != "" && resp.Status < 300 {
		w.keys[full] = &saved{on, resp, w.Now()}
	}
	return resp
}

// used says whether this invoice id was paid before. PayPal refuses the second payment for one invoice.
func (PayPal) used(w *World, kind, invoice string) bool {
	return invoice != "" && w.keys["paypal "+kind+"\x00"+invoice] != nil
}

func (PayPal) use(w *World, kind, invoice string) {
	if invoice != "" {
		w.keys["paypal "+kind+"\x00"+invoice] = &saved{at: w.Now()}
	}
}

func (p PayPal) Handle(w *World, r *Request) *Response {
	seg := strings.Split(strings.Trim(r.Path, "/"), "/")
	at := func(i int) string {
		if i < len(seg) {
			return seg[i]
		}
		return ""
	}
	id, verb := at(3), at(4)
	ok := func(o any) *Response { return &Response{Status: 200, Body: o} }
	switch at(0) + "/" + at(1) + "/" + at(2) {
	case "v1/oauth2/token":
		return ok(map[string]any{"scope": "https://uri.paypal.com/services/payments/payment https://uri.paypal.com/payments/payouts openid", "access_token": "A21AAsim", "token_type": "Bearer", "app_id": "APP-80W284485P519543T", "expires_in": 32400, "nonce": p.now(w)})
	case "v1/identity/generate-token":
		return ok(map[string]any{"client_token": "client-token-sim", "expires_in": 3600})
	case "v1/notifications/verify-webhook-signature":
		return ok(map[string]any{"verification_status": "SUCCESS"})
	case "v1/notifications/certs":
		_, cert := ppKey()
		return &Response{Status: 200, Header: map[string]string{"Content-Type": "application/x-pem-file"}, Body: cert}
	case "v2/checkout/orders":
		return p.orders(w, r, id, verb)
	case "v2/payments/authorizations":
		return p.authorizations(w, r, id, verb)
	case "v2/payments/captures":
		if verb == "refund" && r.Method == "POST" {
			n, cur := ppAmount(r.Body["amount"])
			return p.once(w, r, "refund", id, ppPayments, func() *Response { return p.refund(w, r, id, n, cur) })
		}
		return ok(p.captured(w, id))
	case "v2/payments/refunds":
		return p.find(w, id)
	case "v1/payments/payouts":
		return p.payouts(w, r, id)
	case "v1/payments/payouts-item":
		return p.item(w, r, id, verb)
	case "v1/payments/payment", "v1/payments/sale", "v1/payments/capture", "v1/payments/authorization", "v1/payments/refund":
		return p.old(w, r, at(2), id, verb)
	case "v1/billing/subscriptions":
		return p.subscriptions(w, r, id, verb)
	case "v1/reporting/transactions":
		return p.report(w)
	}
	return p.rest(w, r, seg)
}

func (PayPal) find(w *World, id string) *Response {
	if o := w.Objects[id]; o != nil {
		return &Response{Status: 200, Body: o}
	}
	return ppErr(404, "INVALID_RESOURCE_ID", "Specified resource ID does not exist. Please check the resource ID and try again.")
}

// rest keeps what was sent, for the parts of the API that move no money: plans, products, vault, webhooks, invoices.
func (p PayPal) rest(w *World, r *Request, seg []string) *Response {
	last := seg[len(seg)-1]
	switch {
	case len(seg) < 3:
		return ppErr(404, "", "")
	case r.Method == "POST" && ppWords[last] && len(seg) == 3:
		return p.once(w, r, r.Path, "", ppPayouts, func() *Response {
			o := r.Body
			o["id"], o["create_time"] = p.id(w, "5RE900"), p.now(w)
			if o["status"] == nil {
				o["status"] = "ACTIVE"
			}
			o["links"] = ppLinks("self", "GET", r.Path+"/"+Str(o["id"]))
			return &Response{Status: 201, Body: w.Put(Str(o["id"]), o)}
		})
	case r.Method == "GET" && ppWords[last]:
		return &Response{Status: 200, Body: map[string]any{strings.ReplaceAll(last, "-", "_"): []any{}, "total_items": 0, "total_pages": 0, "links": []any{}}}
	case r.Method == "GET":
		return p.find(w, last)
	}
	return &Response{Status: 204}
}

// Orders.

// ppPayer names who is charged. It must be the same for two orders of one purchase, so it never holds an order's id.
func ppPayer(o map[string]any) string {
	src := Map(o["payment_source"])
	card, wallet, token := Map(src["card"]), Map(src["paypal"]), Map(src["token"])
	return First(Str(card["vault_id"]), Str(card["single_use_token"]), Str(wallet["vault_id"]), Str(wallet["billing_agreement_id"]), Str(token["id"]), Str(wallet["email_address"]), Str(Map(o["payer"])["email_address"]), "a buyer")
}

// ppAtOnce says whether an order can be paid as it is made, without the buyer.
func ppAtOnce(o map[string]any) bool {
	src := Map(o["payment_source"])
	card, wallet, token := Map(src["card"]), Map(src["paypal"]), Map(src["token"])
	return First(Str(card["number"]), Str(card["vault_id"]), Str(card["single_use_token"]), Str(wallet["vault_id"]), Str(wallet["billing_agreement_id"]), Str(token["id"])) != ""
}

func (p PayPal) order(w *World, id string) map[string]any {
	if o := w.Objects[id]; o != nil {
		return o
	}
	// An order made before the test, which the buyer has approved.
	return w.Put(id, map[string]any{"id": id, "status": "APPROVED", "_payer": "a buyer", "_assumed": true, "create_time": p.now(w), "links": p.orderLinks(id),
		"purchase_units": []any{map[string]any{"reference_id": "default", "amount": ppMoney(10000, "USD")}}})
}

func (PayPal) orderLinks(id string) []any {
	path := "/v2/checkout/orders/" + id
	l := ppLinks("self", "GET", path, "approve", "GET", "", "update", "PATCH", path, "capture", "POST", path+"/capture")
	Map(l[1])["href"] = "https://www.paypal.com/checkoutnow?token=" + id
	return l
}

func (p PayPal) orders(w *World, r *Request, id, verb string) *Response {
	if id == "" {
		if r.Method != "POST" {
			return ppErr(404, "", "")
		}
		return p.once(w, r, "create order", "", ppOrders, func() *Response { return p.newOrder(w, r) })
	}
	o := p.order(w, id)
	switch {
	case r.Method == "GET":
		// There is no buyer in the test, so an order is approved by the time the code looks. No webhook says so: it could
		// name an order whose link never reached the code, and that one no buyer can pay.
		if o["status"] == "CREATED" || o["status"] == "PAYER_ACTION_REQUIRED" {
			o["status"] = "APPROVED"
			o["payer"] = map[string]any{"payer_id": "QYR5Z8XDVJNXQ", "email_address": "buyer@example.com", "name": map[string]any{"given_name": "A", "surname": "Buyer"}}
		}
	case r.Method == "PATCH":
		p.patch(o, r)
		return &Response{Status: 204}
	case verb == "capture":
		return p.once(w, r, "capture order", id, ppOrders, func() *Response { return p.payOrder(w, r, o, "CAPTURE") })
	case verb == "authorize":
		return p.once(w, r, "authorize order", id, ppOrders, func() *Response { return p.payOrder(w, r, o, "AUTHORIZE") })
	}
	return &Response{Status: 200, Body: o}
}

// patch understands the two paths that change what is paid; others are accepted.
func (PayPal) patch(o map[string]any, r *Request) {
	for _, x := range List(r.Body["_"]) {
		op := Map(x)
		field := Str(op["path"])
		field = field[strings.LastIndexByte(field, '/')+1:]
		if units := List(o["purchase_units"]); len(units) == 1 && (field == "amount" || field == "invoice_id" || field == "custom_id" || field == "description") {
			Map(units[0])[field] = op["value"]
		}
	}
}

func (p PayPal) newOrder(w *World, r *Request) *Response {
	o := r.Body
	units := List(o["purchase_units"])
	if len(units) == 0 {
		return ppErr(400, "MISSING_REQUIRED_PARAMETER", "A required field / parameter is missing. (/purchase_units)")
	}
	for _, u := range units {
		if n, cur := ppAmount(Map(u)["amount"]); n <= 0 || cur == "" {
			return ppErr(422, "CANNOT_BE_ZERO_OR_NEGATIVE", "Must be greater than zero. (/purchase_units/@reference_id=='default'/amount/value)")
		}
		if Str(Map(u)["reference_id"]) == "" {
			Map(u)["reference_id"] = "default"
		}
	}
	now := ppAtOnce(o)
	if now && r.Header.Get("PayPal-Request-Id") == "" {
		// "It is mandatory for all single-step create order calls": without the header PayPal takes no money.
		return ppErr(400, "PAYPAL_REQUEST_ID_REQUIRED", "A PayPal-Request-Id is required if you are trying to process payment for an Order.")
	}
	id := p.id(w, "5OR900")
	o["id"], o["status"], o["create_time"], o["links"], o["_payer"] = id, "CREATED", p.now(w), p.orderLinks(id), ppPayer(o)
	o["intent"] = First(strings.ToUpper(Str(o["intent"])), "CAPTURE")
	if o["payment_source"] != nil && !now {
		o["status"] = "PAYER_ACTION_REQUIRED"
		Map(List(o["links"])[1])["rel"] = "payer-action"
	}
	if now {
		if resp := p.payOrder(w, r, o, Str(o["intent"])); resp.Status >= 400 {
			return resp
		}
	}
	return &Response{Status: 201, Body: w.Put(id, o)}
}

// payOrder captures or authorizes. An order is paid once, whatever the key.
func (p PayPal) payOrder(w *World, r *Request, o map[string]any, how string) *Response {
	switch {
	case o["status"] == "COMPLETED" && o["_how"] == "AUTHORIZE":
		return ppErr(422, "ORDER_ALREADY_AUTHORIZED", "Order already authorized. If 'intent=AUTHORIZE' only one authorization per order is allowed.")
	case o["status"] == "COMPLETED":
		return ppErr(422, "ORDER_ALREADY_CAPTURED", "Order already captured. If 'intent=CAPTURE' only one capture per order is allowed.")
	case o["intent"] != nil && o["intent"] != how:
		return ppErr(422, "ACTION_DOES_NOT_MATCH_INTENT", "Order was created with an intent to '"+Str(o["intent"])+"'. Please use v2/checkout/orders/order_id/"+strings.ToLower(Str(o["intent"]))+" to complete the action or alternately create an order with the matching intent.")
	}
	units := List(o["purchase_units"])
	if how == "CAPTURE" {
		for _, u := range units {
			if p.used(w, "invoice", Str(Map(u)["invoice_id"])) {
				return ppErr(422, "DUPLICATE_INVOICE_ID", "Duplicate Invoice ID detected. To avoid a potential duplicate transaction your account setting requires that Invoice Id be unique for each transaction.")
			}
		}
	}
	for _, x := range units {
		u := Map(x)
		n, cur := ppAmount(u["amount"])
		if how == "CAPTURE" {
			c := p.capture(w, r, Str(o["_payer"]), u, n, cur, true)
			c["supplementary_data"] = map[string]any{"related_ids": map[string]any{"order_id": o["id"]}}
			u["payments"] = map[string]any{"captures": []any{c}}
			p.event(w, "PAYMENT.CAPTURE.COMPLETED", "capture", c)
			continue
		}
		id := p.id(w, "5AU900")
		a := w.Put(id, map[string]any{"id": id, "status": "CREATED", "amount": ppMoney(n, cur), "invoice_id": u["invoice_id"], "custom_id": u["custom_id"], "_payer": o["_payer"], "_unit": u["reference_id"], "create_time": p.now(w), "update_time": p.now(w),
			"expiration_time": w.Now().Add(29 * 24 * time.Hour).UTC().Format(time.RFC3339), "links": ppLinks("self", "GET", "/v2/payments/authorizations/"+id, "capture", "POST", "/v2/payments/authorizations/"+id+"/capture", "void", "POST", "/v2/payments/authorizations/"+id+"/void")})
		u["payments"] = map[string]any{"authorizations": []any{a}}
		p.event(w, "PAYMENT.AUTHORIZATION.CREATED", "authorization", a)
	}
	o["status"], o["_how"], o["update_time"] = "COMPLETED", how, p.now(w)
	if o["payer"] == nil {
		o["payer"] = map[string]any{"payer_id": "QYR5Z8XDVJNXQ", "email_address": "buyer@example.com"}
	}
	if how == "CAPTURE" {
		p.event(w, "CHECKOUT.ORDER.COMPLETED", "checkout-order", o)
	}
	return &Response{Status: 201, Body: o}
}

// Captures, authorizations and refunds.

// capture makes a capture object and the payment.
func (p PayPal) capture(w *World, r *Request, payer string, from map[string]any, n int64, cur string, final bool) map[string]any {
	id := p.id(w, "5CA900")
	meta := map[string]any{}
	for _, k := range []string{"custom_id", "invoice_id", "description", "reference_id", "custom", "invoice_number"} {
		if v := Str(from[k]); v != "" && v != "default" {
			meta[k] = v
		}
	}
	fee := ppMoney(0, cur)
	c := w.Put(id, map[string]any{"id": id, "status": "COMPLETED", "amount": ppMoney(n, cur), "final_capture": final, "invoice_id": from["invoice_id"], "custom_id": from["custom_id"],
		"seller_protection":           map[string]any{"status": "ELIGIBLE", "dispute_categories": []any{"ITEM_NOT_RECEIVED", "UNAUTHORIZED_TRANSACTION"}},
		"seller_receivable_breakdown": map[string]any{"gross_amount": ppMoney(n, cur), "paypal_fee": fee, "net_amount": ppMoney(n, cur)},
		"create_time":                 p.now(w), "update_time": p.now(w), "links": ppLinks("self", "GET", "/v2/payments/captures/"+id, "refund", "POST", "/v2/payments/captures/"+id+"/refund")})
	p.use(w, "invoice", First(Str(from["invoice_id"]), Str(from["invoice_number"])))
	w.Pay(Payment{ID: id, Provider: "paypal", Kind: "charge", Party: payer, Amount: Money(ppText(n)), Currency: cur, Key: r.Header.Get("PayPal-Request-Id"), Meta: MetaText(meta), Call: r.Call})
	return c
}

func (p PayPal) captured(w *World, id string) map[string]any {
	if o := w.Objects[id]; o != nil {
		return o
	}
	return w.Put(id, map[string]any{"id": id, "status": "COMPLETED", "amount": ppMoney(10000, "USD"), "final_capture": true, "_assumed": true, "create_time": p.now(w), "update_time": p.now(w),
		"links": ppLinks("self", "GET", "/v2/payments/captures/"+id, "refund", "POST", "/v2/payments/captures/"+id+"/refund")})
}

// refund gives money back. n is 0 for all that is left.
func (p PayPal) refund(w *World, r *Request, id string, n int64, cur string) *Response {
	c := p.captured(w, id)
	total, money := ppAmount(c["amount"])
	done := ppNum(c["_refunded"])
	if c["_assumed"] != nil && done == 0 && n > 0 {
		// A capture made before the test. Taking it to be exactly this large is the reading in which a second refund is refused.
		total, money = n, First(cur, money)
		c["amount"] = ppMoney(total, money)
	}
	invoice := Str(r.Body["invoice_id"])
	switch {
	case done >= total:
		return ppErr(422, "CAPTURE_FULLY_REFUNDED", "The capture has already been fully refunded.")
	case p.used(w, "refund invoice", invoice):
		return ppErr(422, "DUPLICATE_REFUND", "Refund was already issued for this transaction and invoice_id.")
	case n > total-done:
		return ppErr(422, "REFUND_AMOUNT_EXCEEDED", "The refund amount must be less than or equal to the capture amount that has not yet been refunded.")
	case n < 0 || cur != "" && cur != money:
		return ppErr(422, "REFUND_CAPTURE_CURRENCY_MISMATCH", "Refund must be in the same currency as the capture.")
	case n == 0:
		n = total - done
	}
	p.use(w, "refund invoice", invoice)
	c["_refunded"], c["status"], c["update_time"] = ppText(done+n), "PARTIALLY_REFUNDED", p.now(w)
	if done+n == total {
		c["status"] = "REFUNDED"
	}
	meta := map[string]any{}
	for _, k := range []string{"invoice_id", "custom_id", "note_to_payer", "description", "invoice_number"} {
		if v := Str(r.Body[k]); v != "" {
			meta[k] = v
		}
	}
	rid := p.id(w, "5RF900")
	re := w.Put(rid, map[string]any{"id": rid, "status": "COMPLETED", "amount": ppMoney(n, money), "invoice_id": r.Body["invoice_id"], "custom_id": r.Body["custom_id"], "note_to_payer": r.Body["note_to_payer"],
		"seller_payable_breakdown": map[string]any{"gross_amount": ppMoney(n, money), "paypal_fee": ppMoney(0, money), "net_amount": ppMoney(n, money), "total_refunded_amount": ppMoney(done+n, money)},
		"create_time":              p.now(w), "update_time": p.now(w), "links": ppLinks("self", "GET", "/v2/payments/refunds/"+rid, "up", "GET", "/v2/payments/captures/"+id)})
	w.Pay(Payment{ID: rid, Provider: "paypal", Kind: "refund", Party: "charge " + id, Amount: Money(ppText(n)), Currency: money, Key: r.Header.Get("PayPal-Request-Id"), Meta: MetaText(meta), Call: r.Call})
	if c["parent_payment"] != nil {
		p.event(w, "PAYMENT.SALE.REFUNDED", "refund", re)
	} else {
		p.event(w, "PAYMENT.CAPTURE.REFUNDED", "refund", re)
	}
	return &Response{Status: 201, Body: re}
}

func (p PayPal) authorization(w *World, id string) map[string]any {
	if o := w.Objects[id]; o != nil {
		return o
	}
	return w.Put(id, map[string]any{"id": id, "status": "CREATED", "amount": ppMoney(10000, "USD"), "_payer": "a buyer", "_assumed": true, "create_time": p.now(w), "update_time": p.now(w), "links": ppLinks("self", "GET", "/v2/payments/authorizations/"+id)})
}

func (p PayPal) authorizations(w *World, r *Request, id, verb string) *Response {
	a := p.authorization(w, id)
	switch verb {
	case "capture":
		n, cur := ppAmount(r.Body["amount"])
		return p.once(w, r, "capture authorization", id, ppPayments, func() *Response {
			c, bad := p.take(w, r, a, n, cur, r.Body["final_capture"] == true)
			if bad != nil {
				return bad
			}
			return &Response{Status: 201, Body: c}
		})
	case "void":
		return p.once(w, r, "void", id, ppPayments, func() *Response {
			switch a["status"] {
			case "CAPTURED", "PARTIALLY_CAPTURED":
				return ppErr(422, "PREVIOUSLY_CAPTURED", "Authorization has been previously captured and hence cannot be voided.")
			case "VOIDED":
				return ppErr(422, "PREVIOUSLY_VOIDED", "Authorization has been previously voided and hence cannot be voided again.")
			}
			a["status"] = "VOIDED"
			p.event(w, "PAYMENT.AUTHORIZATION.VOIDED", "authorization", a)
			if strings.Contains(r.Header.Get("Prefer"), "representation") {
				return &Response{Status: 200, Body: a}
			}
			return &Response{Status: 204}
		})
	case "reauthorize":
		return &Response{Status: 201, Body: a}
	}
	return &Response{Status: 200, Body: a}
}

// take captures from an authorization. PayPal allows several captures up to a limit. How far the limit is above the
// amount depends on the account, so more than the amount is let through only as a single capture.
func (p PayPal) take(w *World, r *Request, a map[string]any, n int64, cur string, final bool) (map[string]any, *Response) {
	total, money := ppAmount(a["amount"])
	done := ppNum(a["_captured"])
	if a["_assumed"] != nil && done == 0 && n > 0 {
		total, money = n, First(cur, money)
		a["amount"] = ppMoney(total, money)
	}
	if n == 0 {
		n = total - done
	}
	from := map[string]any{"invoice_id": a["invoice_id"], "custom_id": a["custom_id"], "reference_id": a["_unit"]}
	for _, k := range []string{"invoice_id", "invoice_number"} {
		if Str(r.Body[k]) != "" {
			from["invoice_id"] = r.Body[k]
		}
	}
	limit := total
	if done == 0 {
		limit = min(total*115/100, total+75000)
	}
	switch {
	case a["status"] == "VOIDED":
		return nil, ppErr(422, "AUTHORIZATION_VOIDED", "A voided authorization cannot be captured or reauthorized.")
	case a["status"] == "CAPTURED":
		return nil, ppErr(422, "AUTHORIZATION_ALREADY_CAPTURED", "Authorization has already been captured. If 'final_capture' is set to 'true', additional captures are not possible against the authorization.")
	case done+n > limit || n <= 0:
		return nil, ppErr(422, "MAX_CAPTURE_AMOUNT_EXCEEDED", "Capture amount exceeds allowable limit.")
	case p.used(w, "invoice", Str(from["invoice_id"])):
		return nil, ppErr(422, "DUPLICATE_INVOICE_ID", "Payment for this invoice was already captured.")
	}
	a["_captured"], a["status"], a["update_time"] = ppText(done+n), "PARTIALLY_CAPTURED", p.now(w)
	if final || done+n >= total {
		a["status"] = "CAPTURED"
	}
	c := p.capture(w, r, Str(a["_payer"]), from, n, money, final)
	p.event(w, "PAYMENT.CAPTURE.COMPLETED", "capture", c)
	return c, nil
}

// Payouts.

func (p PayPal) payouts(w *World, r *Request, id string) *Response {
	if id != "" || r.Method != "POST" {
		o := w.Objects[id]
		if o == nil || o["_items"] == nil {
			return p.find(w, "")
		}
		return &Response{Status: 200, Body: p.batch(w, o)}
	}
	return p.once(w, r, "payout", "", ppPayouts, func() *Response {
		head, items := Map(r.Body["sender_batch_header"]), List(r.Body["items"])
		if head == nil || len(items) == 0 {
			return ppErr(400, "MISSING_REQUIRED_PARAMETER", "sender_batch_header and items are required.")
		}
		for _, x := range items {
			if n, cur := ppAmount(Map(x)["amount"]); n <= 0 || cur == "" || Str(Map(x)["receiver"]) == "" {
				return ppErr(400, "INVALID_PARAMETER_VALUE", "Each item needs a receiver and an amount with a value and a currency.")
			}
		}
		// The second key. It works for 30 days, whoever sends it and whatever the header says.
		own := Str(head["sender_batch_id"])
		if s := w.keys["paypal batch\x00"+own]; own != "" && s != nil && w.Now().Sub(s.at) < ppPayouts {
			e := ppErr(400, "", "")
			b := Map(e.Body)
			b["name"], b["message"] = "USER_BUSINESS_ERROR", "User business error."
			b["details"] = []any{map[string]any{"field": "SENDER_BATCH_ID", "location": "body", "issue": "Batch with given sender_batch_id already exists", "value": own}}
			b["links"] = ppLinks("self", "GET", "/v1/payments/payouts/"+s.print)
			return e
		}
		id := p.id(w, "5B")
		if own != "" {
			w.keys["paypal batch\x00"+own] = &saved{print: id, at: w.Now()}
		}
		o := w.Put(id, map[string]any{"batch_header": map[string]any{"payout_batch_id": id, "batch_status": "PENDING", "sender_batch_header": head}, "links": ppLinks("self", "GET", "/v1/payments/payouts/"+id)})
		list := []any{}
		for _, x := range items {
			list = append(list, p.newItem(w, r, id, head, Map(x)))
		}
		o["_items"] = list
		done := Clone(&Response{Body: p.batch(w, o)}).Body
		p.event(w, "PAYMENT.PAYOUTSBATCH.SUCCESS", "payouts", Map(done))
		if r.Query.Get("sync_mode") == "true" {
			return &Response{Status: 201, Body: p.batch(w, o)}
		}
		Map(o["batch_header"])["batch_status"] = "PENDING"
		return &Response{Status: 201, Body: map[string]any{"batch_header": o["batch_header"], "links": o["links"]}}
	})
}

func (p PayPal) newItem(w *World, r *Request, batch string, head, x map[string]any) map[string]any {
	id := p.id(w, "5I")
	if x["recipient_type"] == nil {
		x["recipient_type"] = First(Str(head["recipient_type"]), "EMAIL")
	}
	n, cur := ppAmount(x["amount"])
	o := w.Put(id, map[string]any{"payout_item_id": id, "transaction_id": p.id(w, "5TX900"), "activity_id": p.id(w, "5AC900"), "transaction_status": "SUCCESS", "payout_item_fee": map[string]any{"currency": cur, "value": "0.00"},
		"payout_batch_id": batch, "sender_batch_id": head["sender_batch_id"], "payout_item": x, "time_processed": p.now(w), "links": ppLinks("self", "GET", "/v1/payments/payouts-item/"+id, "batch", "GET", "/v1/payments/payouts/"+batch)})
	kind := "PAYMENT.PAYOUTS-ITEM.SUCCEEDED"
	if strings.Contains(Str(x["receiver"]), "unclaimed") { // a receiver without an account, for code that cancels
		o["transaction_status"], kind = "UNCLAIMED", "PAYMENT.PAYOUTS-ITEM.UNCLAIMED"
		o["errors"] = map[string]any{"name": "RECEIVER_UNREGISTERED", "message": "Receiver is unregistered"}
	}
	meta := map[string]any{}
	for k, v := range map[string]any{"sender_item_id": x["sender_item_id"], "note": x["note"], "sender_batch_id": head["sender_batch_id"]} {
		if Str(v) != "" {
			meta[k] = v
		}
	}
	w.Pay(Payment{ID: id, Provider: "paypal", Kind: "payout", Party: Str(x["receiver"]), Amount: Money(ppText(n)), Currency: cur, Key: First(r.Header.Get("PayPal-Request-Id"), Str(head["sender_batch_id"])), Meta: MetaText(meta), Call: r.Call})
	p.event(w, kind, "payouts_item", o)
	return o
}

// batch is a payout as a later look shows it: processed.
func (p PayPal) batch(w *World, o map[string]any) map[string]any {
	h, items := Map(o["batch_header"]), List(o["_items"])
	var total int64
	cur := "USD"
	for _, x := range items {
		n, c := ppAmount(Map(Map(x)["payout_item"])["amount"])
		total, cur = total+n, c
	}
	h["batch_status"] = "SUCCESS"
	if h["time_created"] == nil {
		h["time_created"], h["time_completed"], h["funding_source"] = p.now(w), p.now(w), "BALANCE"
	}
	h["amount"], h["fees"] = map[string]any{"currency": cur, "value": ppText(total)}, map[string]any{"currency": cur, "value": "0.00"}
	return map[string]any{"total_items": len(items), "total_pages": 1, "batch_header": h, "items": items, "links": o["links"]}
}

func (p PayPal) item(w *World, r *Request, id, verb string) *Response {
	o := w.Objects[id]
	if verb != "cancel" {
		return p.find(w, id)
	}
	if o == nil {
		o = w.Put(id, map[string]any{"payout_item_id": id, "payout_batch_id": "5BASSUMED0001", "transaction_status": "UNCLAIMED", "payout_item": map[string]any{"receiver": "unclaimed@example.com", "amount": map[string]any{"currency": "USD", "value": "10.00"}}})
	}
	switch o["transaction_status"] {
	case "UNCLAIMED":
	case "RETURNED":
		return ppErr(400, "ITEM_ALREADY_CANCELLED", "Payout item has already been cancelled.")
	default:
		return ppErr(400, "ITEM_INCORRECT_STATUS", "Payout item cannot be cancelled. Only an item with status UNCLAIMED can be.")
	}
	o["transaction_status"] = "RETURNED"
	w.Void(id)
	p.event(w, "PAYMENT.PAYOUTS-ITEM.CANCELED", "payouts_item", o)
	return &Response{Status: 200, Body: o}
}

// Payments v1, which old packages still send: payment, sale, authorization, capture, refund.

func (p PayPal) old(w *World, r *Request, res, id, verb string) *Response {
	total := func(m any) map[string]any {
		n, cur := ppAmount(m)
		return map[string]any{"total": ppText(n), "currency": cur}
	}
	n, cur := ppAmount(r.Body["amount"])
	switch {
	case res == "payment" && id == "" && r.Method == "POST":
		return p.once(w, r, "create payment", "", ppPayments, func() *Response { return p.newPayment(w, r) })
	case res == "payment" && id == "":
		return &Response{Status: 200, Body: map[string]any{"payments": []any{}, "count": 0}}
	case res == "payment":
		o := w.Objects[id]
		if o == nil {
			t := List(r.Body["transactions"])
			if len(t) == 0 {
				t = []any{map[string]any{"amount": map[string]any{"total": "10.00", "currency": "USD"}}}
			}
			o = w.Put(id, map[string]any{"id": id, "intent": "sale", "state": "created", "payer": map[string]any{"payment_method": "paypal"}, "transactions": t, "create_time": p.now(w)})
		}
		if verb != "execute" {
			return &Response{Status: 200, Body: o}
		}
		return p.once(w, r, "execute payment", id, ppPayments, func() *Response {
			if o["state"] != "created" {
				e := ppErr(400, "", "")
				Map(e.Body)["name"], Map(e.Body)["message"] = "PAYMENT_ALREADY_DONE", "Payment has been done already for this cart."
				return e
			}
			return p.payOld(w, r, o)
		})
	case verb == "refund":
		return p.once(w, r, "refund", id, ppPayments, func() *Response {
			resp := p.refund(w, r, id, n, cur)
			if resp.Status >= 400 {
				if issue := Str(Map(List(Map(resp.Body)["details"])[0])["issue"]); issue == "CAPTURE_FULLY_REFUNDED" {
					resp = ppErr(400, "", "")
					Map(resp.Body)["name"], Map(resp.Body)["message"] = "TRANSACTION_ALREADY_REFUNDED", "This transaction has already been refunded."
				}
				return resp
			}
			re := Map(resp.Body)
			re["state"], re["sale_id"], re["amount"] = "completed", id, total(re["amount"])
			return resp
		})
	case res == "authorization" && verb == "capture":
		return p.once(w, r, "capture authorization", id, ppPayments, func() *Response {
			c, bad := p.take(w, r, p.authorization(w, id), n, cur, r.Body["is_final_capture"] == true)
			if bad != nil {
				return bad
			}
			c["state"] = "completed"
			c["amount"] = total(c["amount"])
			return &Response{Status: 200, Body: c}
		})
	case res == "authorization":
		a := p.authorization(w, id)
		if verb == "void" {
			if a["status"] == "CAPTURED" || a["status"] == "PARTIALLY_CAPTURED" {
				return ppErr(400, "AUTHORIZATION_ALREADY_COMPLETED", "This authorization has already been completed.")
			}
			a["status"], a["state"] = "VOIDED", "voided"
		}
		return &Response{Status: 200, Body: a}
	case res == "refund":
		return p.find(w, id)
	}
	c := p.captured(w, id)
	c["state"], c["amount"] = First(map[string]string{"REFUNDED": "refunded", "PARTIALLY_REFUNDED": "partially_refunded"}[Str(c["status"])], "completed"), total(c["amount"])
	return &Response{Status: 200, Body: c}
}

func (p PayPal) newPayment(w *World, r *Request) *Response {
	o := r.Body
	if len(List(o["transactions"])) == 0 {
		return ppErr(400, "MISSING_REQUIRED_PARAMETER", "transactions: required field is missing")
	}
	for _, t := range List(o["transactions"]) {
		if n, _ := ppAmount(Map(t)["amount"]); n <= 0 {
			return ppErr(400, "INVALID_PARAMETER_VALUE", "transactions.amount: must be greater than zero")
		}
	}
	id := "PAYID-" + p.id(w, "5PY900")
	o["id"], o["state"], o["create_time"] = id, "created", p.now(w)
	o["links"] = ppLinks("self", "GET", "/v1/payments/payment/"+id, "approval_url", "REDIRECT", "", "execute", "POST", "/v1/payments/payment/"+id+"/execute")
	Map(List(o["links"])[1])["href"] = "https://www.paypal.com/cgi-bin/webscr?cmd=_express-checkout&token=EC-" + id[6:]
	w.Put(id, o)
	// A card or a billing agreement is charged at once. A PayPal wallet needs the buyer, and then execute.
	if payer := Map(o["payer"]); Str(payer["payment_method"]) == "credit_card" || len(List(payer["funding_instruments"])) > 0 {
		if resp := p.payOld(w, r, o); resp.Status >= 400 {
			return resp
		}
	}
	return &Response{Status: 201, Body: o}
}

func (p PayPal) payOld(w *World, r *Request, o map[string]any) *Response {
	who := "a buyer"
	for _, f := range List(Map(o["payer"])["funding_instruments"]) {
		who = First(Str(Map(Map(f)["credit_card_token"])["credit_card_id"]), Str(Map(Map(f)["billing"])["billing_agreement_id"]), who)
	}
	for _, t := range List(o["transactions"]) {
		if p.used(w, "invoice", Str(Map(t)["invoice_number"])) {
			e := ppErr(400, "", "")
			Map(e.Body)["name"], Map(e.Body)["message"] = "DUPLICATE_TRANSACTION", "Duplicate invoice Id detected."
			return e
		}
	}
	for _, x := range List(o["transactions"]) {
		t := Map(x)
		n, cur := ppAmount(t["amount"])
		if First(Str(o["intent"]), "sale") == "sale" {
			c := p.capture(w, r, who, t, n, cur, true)
			sale := map[string]any{"id": c["id"], "state": "completed", "amount": map[string]any{"total": ppText(n), "currency": cur}, "payment_mode": "INSTANT_TRANSFER", "parent_payment": o["id"], "create_time": c["create_time"], "update_time": c["update_time"]}
			c["parent_payment"] = o["id"]
			t["related_resources"] = []any{map[string]any{"sale": sale}}
			p.event(w, "PAYMENT.SALE.COMPLETED", "sale", sale)
			continue
		}
		id := p.id(w, "5AU900")
		w.Put(id, map[string]any{"id": id, "status": "CREATED", "state": "authorized", "amount": map[string]any{"total": ppText(n), "currency": cur}, "invoice_id": t["invoice_number"], "custom_id": t["custom"], "_payer": who, "parent_payment": o["id"], "create_time": p.now(w)})
		t["related_resources"] = []any{map[string]any{"authorization": w.Objects[id]}}
	}
	o["state"], o["update_time"] = "approved", p.now(w)
	return &Response{Status: 200, Body: o}
}

// subscriptions: the buyer approves on PayPal's page and PayPal then takes the money by itself. The code can only ask
// for what is owed, and what is owed can be taken once.
func (p PayPal) subscriptions(w *World, r *Request, id, verb string) *Response {
	if id == "" {
		return p.once(w, r, "subscription", "", 72*time.Hour, func() *Response {
			id := "I-" + p.id(w, "5S")
			o := r.Body
			o["id"], o["status"], o["create_time"] = id, "APPROVAL_PENDING", p.now(w)
			o["links"] = ppLinks("approve", "GET", "", "self", "GET", "/v1/billing/subscriptions/"+id)
			Map(List(o["links"])[0])["href"] = "https://www.paypal.com/webapps/billing/subscriptions?ba_token=BA-" + id[2:]
			return &Response{Status: 201, Body: w.Put(id, o)}
		})
	}
	o := w.Objects[id]
	if o == nil {
		o = w.Put(id, map[string]any{"id": id, "status": "ACTIVE", "plan_id": "P-5ML4271244454362WXNWU5NQ", "quantity": "1", "create_time": p.now(w), "start_time": p.now(w), "links": ppLinks("self", "GET", "/v1/billing/subscriptions/"+id)})
	}
	switch {
	case verb == "capture":
		return p.once(w, r, "capture subscription", id, ppPayments, func() *Response {
			n, cur := ppAmount(r.Body["amount"])
			if o["_owed_paid"] != nil {
				return ppErr(422, "ZERO_OUTSTANDING_BALANCE", "Current outstanding balance should be greater than zero.")
			}
			if n <= 0 {
				return ppErr(400, "MISSING_REQUIRED_PARAMETER", "A required field is missing. (/amount)")
			}
			o["_owed_paid"] = true
			return &Response{Status: 202, Body: p.capture(w, r, "subscriber of "+id, map[string]any{"description": r.Body["note"]}, n, cur, true)}
		})
	case verb == "cancel":
		o["status"] = "CANCELLED"
	case verb == "suspend":
		o["status"] = "SUSPENDED"
	case verb == "activate":
		o["status"] = "ACTIVE"
	case verb == "transactions":
		return &Response{Status: 200, Body: map[string]any{"transactions": []any{}, "total_items": 0, "total_pages": 0}}
	case r.Method == "GET":
		if o["status"] == "APPROVAL_PENDING" {
			o["status"] = "ACTIVE"
		}
		return &Response{Status: 200, Body: o}
	case verb == "revise":
		return &Response{Status: 200, Body: o}
	}
	return &Response{Status: 204}
}

// report lists transactions. The real one can be three hours behind; here it is never late, which is the reading that pays once.
func (PayPal) report(w *World) *Response {
	list := []any{}
	for _, x := range w.Ledger {
		if x.Provider != "paypal" || x.Void {
			continue
		}
		o, sign := w.Objects[x.ID], ""
		if x.Kind != "charge" {
			sign = "-"
		}
		list = append(list, map[string]any{"transaction_info": map[string]any{"transaction_id": First(Str(o["transaction_id"]), x.ID), "transaction_status": "S", "transaction_amount": map[string]any{"currency_code": x.Currency, "value": sign + ppText(ppNum(x.Amount))},
			"invoice_id": o["invoice_id"], "custom_field": o["custom_id"], "transaction_initiation_date": time.Unix(x.At, 0).UTC().Format(time.RFC3339)}})
	}
	return &Response{Status: 200, Body: map[string]any{"transaction_details": list, "total_items": len(list), "total_pages": 1, "page": 1}}
}
