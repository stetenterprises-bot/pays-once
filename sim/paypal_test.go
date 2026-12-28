package sim

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// desk sends requests to one stand-in, with a clock that the test moves.
type desk struct {
	t    *testing.T
	w    *World
	p    Provider
	host string
	now  time.Time
	n    int
}

func newDesk(t *testing.T, p Provider, host string) *desk {
	d := &desk{t: t, p: p, host: host, now: time.Unix(1800000000, 0)}
	d.w = NewWorld(func() time.Time { return d.now })
	return d
}

// call sends one request and returns the status and the answer as the client reads it. key is "Header: value" or "".
func (d *desk) call(method, path, key, body string) (int, map[string]any) {
	d.t.Helper()
	d.n++
	u, err := url.Parse(path)
	if err != nil {
		d.t.Fatal(err)
	}
	h := http.Header{"Content-Type": {"application/json"}}
	if name, v, ok := strings.Cut(key, ": "); ok {
		h.Set(name, v)
	}
	r := d.p.Handle(d.w, &Request{Method: method, Host: d.host, Path: u.Path, Query: u.Query(), Header: h, Raw: []byte(body), Body: Decode("application/json", []byte(body)), Call: d.n})
	b, err := json.Marshal(r.Body)
	if err != nil {
		d.t.Fatal(err)
	}
	var v any
	_ = json.Unmarshal(b, &v)
	if m := Map(v); m != nil {
		return r.Status, m
	}
	return r.Status, map[string]any{"_": v}
}

func (d *desk) want(status, got int, body map[string]any, standing int) {
	d.t.Helper()
	n := 0
	for _, p := range d.w.Ledger {
		if !p.Void {
			n++
		}
	}
	if got != status || n != standing {
		d.t.Fatalf("status %d, want %d; %d payments, want %d; answer %s", got, status, n, standing, Fingerprint(body))
	}
}

func ppIssue(b map[string]any) string {
	if l := List(b["details"]); len(l) > 0 {
		return Str(Map(l[0])["issue"])
	}
	return Str(b["name"])
}

const batch = `{"sender_batch_header":{"sender_batch_id":%q,"email_subject":"Paid"},"items":[{"recipient_type":"EMAIL","amount":{"value":"10.50","currency":"USD"},"receiver":"a@example.com","sender_item_id":"i1","note":"thanks"},{"amount":{"value":"3.00","currency":"USD"},"receiver":"b@example.com"}]}`

func TestPayPalPayoutBatch(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	s, b := d.call("POST", "/v1/payments/payouts", "", fmt.Sprintf(batch, "b1"))
	d.want(201, s, b, 2)
	id := Str(Map(b["batch_header"])["payout_batch_id"])
	if len(id) != 13 || Map(b["batch_header"])["batch_status"] != "PENDING" {
		t.Fatal(b)
	}
	if p := d.w.Ledger[0]; p.Group() != "paypal | payout | a@example.com | 10.5 | usd" || p.Meta != "note=thanks, sender_batch_id=b1, sender_item_id=i1" {
		t.Fatal(p.Group(), p.Meta)
	}
	// The same sender_batch_id is refused with a link to the first batch, also with a new request id.
	s, b = d.call("POST", "/v1/payments/payouts", "PayPal-Request-Id: other", fmt.Sprintf(batch, "b1"))
	d.want(400, s, b, 2)
	if b["name"] != "USER_BUSINESS_ERROR" || !strings.HasSuffix(Str(Map(List(b["links"])[0])["href"]), "/v1/payments/payouts/"+id) {
		t.Fatal(b)
	}
	s, b = d.call("GET", "/v1/payments/payouts/"+id, "", "")
	if s != 200 || Map(b["batch_header"])["batch_status"] != "SUCCESS" || len(List(b["items"])) != 2 {
		t.Fatal(b)
	}
	s, b = d.call("GET", "/v1/payments/payouts-item/"+Str(Map(List(b["items"])[0])["payout_item_id"]), "", "")
	if s != 200 || b["transaction_status"] != "SUCCESS" {
		t.Fatal(b)
	}
	if s, _ = d.call("GET", "/v1/payments/payouts/NOPE", "", ""); s != 404 {
		t.Fatal(s)
	}
	d.now = d.now.Add(29 * 24 * time.Hour)
	s, b = d.call("POST", "/v1/payments/payouts", "", fmt.Sprintf(batch, "b1"))
	d.want(400, s, b, 2)
	d.now = d.now.Add(2 * 24 * time.Hour)
	s, b = d.call("POST", "/v1/payments/payouts", "", fmt.Sprintf(batch, "b1"))
	d.want(201, s, b, 4)
}

func TestPayPalPayoutRequestID(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	_, one := d.call("POST", "/v1/payments/payouts", "PayPal-Request-Id: k", fmt.Sprintf(batch, "b1"))
	s, two := d.call("POST", "/v1/payments/payouts", "PayPal-Request-Id: k", fmt.Sprintf(batch, "b1"))
	d.want(200, s, two, 2) // the request id wins over the batch id
	if Fingerprint(one) != Fingerprint(two) {
		t.Fatal(two)
	}
	// Without a batch id and without a request id each call pays.
	body := strings.Replace(fmt.Sprintf(batch, "x"), `"sender_batch_id":"x",`, "", 1)
	d.call("POST", "/v1/payments/payouts", "", body)
	s, b := d.call("POST", "/v1/payments/payouts", "", body)
	d.want(201, s, b, 6)
	if s, b = d.call("POST", "/v1/payments/payouts", "", `{"items":[]}`); s != 400 {
		t.Fatal(b)
	}
}

func TestPayPalCancelUnclaimed(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	d.call("POST", "/v1/payments/payouts?sync_mode=true", "", strings.Replace(fmt.Sprintf(batch, "b"), "a@example.com", "unclaimed@example.com", 1))
	s, b := d.call("POST", "/v1/payments/payouts-item/"+d.w.Ledger[0].ID+"/cancel", "", "{}")
	d.want(200, s, b, 1)
	s, b = d.call("POST", "/v1/payments/payouts-item/"+d.w.Ledger[1].ID+"/cancel", "", "{}")
	d.want(400, s, b, 1)
	if ppIssue(b) != "ITEM_INCORRECT_STATUS" {
		t.Fatal(b)
	}
}

const ppOrder = `{"intent":"%s","purchase_units":[{"custom_id":"o1","amount":{"currency_code":"USD","value":"100.00"}}]%s}`

func TestPayPalOrderIsCapturedOnce(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.sandbox.paypal.com")
	s, o := d.call("POST", "/v2/checkout/orders", "", fmt.Sprintf(ppOrder, "CAPTURE", ""))
	d.want(201, s, o, 0)
	path := "/v2/checkout/orders/" + Str(o["id"])
	if len(Str(o["id"])) != 17 || o["status"] != "CREATED" {
		t.Fatal(o)
	}
	if _, o = d.call("GET", path, "", ""); o["status"] != "APPROVED" {
		t.Fatal(o)
	}
	s, o = d.call("POST", path+"/capture", "PayPal-Request-Id: c", "")
	d.want(201, s, o, 1)
	c := Map(List(Map(Map(List(o["purchase_units"])[0])["payments"])["captures"])[0])
	if c["status"] != "COMPLETED" || c["id"] != d.w.Ledger[0].ID {
		t.Fatal(o)
	}
	s, o = d.call("POST", path+"/capture", "PayPal-Request-Id: c", "")
	d.want(200, s, o, 1)
	d.now = d.now.Add(7 * time.Hour) // the key is forgotten; the order is not
	s, o = d.call("POST", path+"/capture", "PayPal-Request-Id: c", "")
	d.want(422, s, o, 1)
	if ppIssue(o) != "ORDER_ALREADY_CAPTURED" {
		t.Fatal(o)
	}
	// An order from before the test exists, and is captured once too.
	d.call("POST", "/v2/checkout/orders/5O190127TN364715T/capture", "", "")
	s, o = d.call("POST", "/v2/checkout/orders/5O190127TN364715T/capture", "", "")
	d.want(422, s, o, 2)
}

func TestPayPalSingleStepOrder(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	body := fmt.Sprintf(ppOrder, "CAPTURE", `,"payment_source":{"card":{"vault_id":"v1"}}`)
	s, o := d.call("POST", "/v2/checkout/orders", "", body)
	d.want(400, s, o, 0)
	s, o = d.call("POST", "/v2/checkout/orders", "PayPal-Request-Id: a", body)
	d.want(201, s, o, 1)
	s, o = d.call("POST", "/v2/checkout/orders", "PayPal-Request-Id: a", body)
	d.want(200, s, o, 1)
	s, o = d.call("POST", "/v2/checkout/orders", "PayPal-Request-Id: b", body)
	d.want(201, s, o, 2)
	if d.w.Ledger[0].Group() != d.w.Ledger[1].Group() || d.w.Ledger[0].Party != "v1" {
		t.Fatal(d.w.Ledger[1].Group())
	}
	// With an invoice id PayPal refuses the second payment.
	body = strings.Replace(body, `"custom_id"`, `"invoice_id":"inv1","custom_id"`, 1)
	d.call("POST", "/v2/checkout/orders", "PayPal-Request-Id: c", body)
	s, o = d.call("POST", "/v2/checkout/orders", "PayPal-Request-Id: d", body)
	d.want(422, s, o, 3)
	if ppIssue(o) != "DUPLICATE_INVOICE_ID" {
		t.Fatal(o)
	}
}

func TestPayPalAuthorization(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	_, o := d.call("POST", "/v2/checkout/orders", "", fmt.Sprintf(ppOrder, "AUTHORIZE", ""))
	s, o := d.call("POST", "/v2/checkout/orders/"+Str(o["id"])+"/authorize", "", "")
	d.want(201, s, o, 0)
	id := Str(Map(List(Map(Map(List(o["purchase_units"])[0])["payments"])["authorizations"])[0])["id"])
	path := "/v2/payments/authorizations/" + id
	part := `{"amount":{"currency_code":"USD","value":"60.00"}}`
	s, o = d.call("POST", path+"/capture", "", part)
	d.want(201, s, o, 1)
	s, o = d.call("POST", path+"/capture", "", part)
	d.want(422, s, o, 1)
	s, o = d.call("POST", path+"/capture", "", "") // the 40 that are left
	d.want(201, s, o, 2)
	s, o = d.call("POST", path+"/capture", "", "")
	d.want(422, s, o, 2)
	if ppIssue(o) != "AUTHORIZATION_ALREADY_CAPTURED" {
		t.Fatal(o)
	}
	if s, o = d.call("POST", path+"/void", "", ""); s != 422 {
		t.Fatal(o)
	}
	if s, _ = d.call("POST", "/v2/payments/authorizations/UNSEEN/void", "", ""); s != 204 {
		t.Fatal(s)
	}
	s, o = d.call("POST", "/v2/payments/authorizations/UNSEEN/capture", "", "")
	d.want(422, s, o, 2)
}

func TestPayPalRefunds(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	d.call("POST", "/v2/checkout/orders", "PayPal-Request-Id: o", fmt.Sprintf(ppOrder, "CAPTURE", `,"payment_source":{"token":{"id":"B-1","type":"BILLING_AGREEMENT"}}`))
	path := "/v2/payments/captures/" + d.w.Ledger[0].ID + "/refund"
	part := `{"amount":{"currency_code":"USD","value":"40.00"}}`
	d.call("POST", path, "PayPal-Request-Id: r1", part)
	s, b := d.call("POST", path, "PayPal-Request-Id: r1", part)
	d.want(200, s, b, 2)
	s, b = d.call("POST", path, "PayPal-Request-Id: r2", part) // a part can be given back twice
	d.want(201, s, b, 3)
	s, b = d.call("POST", path, "PayPal-Request-Id: r3", part)
	d.want(422, s, b, 3)
	if ppIssue(b) != "REFUND_AMOUNT_EXCEEDED" {
		t.Fatal(b)
	}
	d.call("POST", path, "", "{}")
	s, b = d.call("POST", path, "", "{}")
	d.want(422, s, b, 4)
	if ppIssue(b) != "CAPTURE_FULLY_REFUNDED" {
		t.Fatal(b)
	}
	// A capture from before the test: its size is not known, so a second refund is refused, also after a look at it.
	d.call("GET", "/v2/payments/captures/UNSEEN", "", "")
	d.call("POST", "/v2/payments/captures/UNSEEN/refund", "", `{"amount":{"currency_code":"USD","value":"2.50"}}`)
	s, b = d.call("POST", "/v2/payments/captures/UNSEEN/refund", "", `{"amount":{"currency_code":"USD","value":"2.50"}}`)
	d.want(422, s, b, 5)
	s, b = d.call("POST", "/v2/payments/captures/OTHER/refund", "PayPal-Request-Id: r1", part)
	d.want(400, s, b, 5)
	if ppIssue(b) != "DUPLICATE_REQUEST_ID" {
		t.Fatal(b)
	}
	if p := d.w.Ledger[4]; p.Party != "charge UNSEEN" || p.Amount != "2.5" {
		t.Fatal(p)
	}
}

func TestPayPalOldPayments(t *testing.T) {
	d := newDesk(t, PayPal{}, "api.sandbox.paypal.com")
	body := `{"intent":"sale","payer":{"payment_method":"paypal"},"transactions":[{"amount":{"total":"7.00","currency":"USD"},"invoice_number":"n1"}],"redirect_urls":{}}`
	s, b := d.call("POST", "/v1/payments/payment", "", body)
	d.want(201, s, b, 0)
	path := "/v1/payments/payment/" + Str(b["id"]) + "/execute"
	s, b = d.call("POST", path, "", `{"payer_id":"X"}`)
	d.want(200, s, b, 1)
	sale := Str(Map(Map(List(Map(List(b["transactions"])[0])["related_resources"])[0])["sale"])["id"])
	s, b = d.call("POST", path, "", `{"payer_id":"X"}`)
	d.want(400, s, b, 1)
	if b["name"] != "PAYMENT_ALREADY_DONE" {
		t.Fatal(b)
	}
	s, b = d.call("POST", "/v1/payments/sale/"+sale+"/refund", "", "{}")
	d.want(201, s, b, 2)
	if b["state"] != "completed" || Map(b["amount"])["total"] != "7.00" {
		t.Fatal(b)
	}
	s, b = d.call("POST", "/v1/payments/sale/"+sale+"/refund", "", "{}")
	d.want(400, s, b, 2)
	card := `{"intent":"sale","payer":{"payment_method":"credit_card","funding_instruments":[{"credit_card_token":{"credit_card_id":"CARD-1"}}]},"transactions":[{"amount":{"total":"7.00","currency":"USD"}}]}`
	d.call("POST", "/v1/payments/payment", "", card)
	s, b = d.call("POST", "/v1/payments/payment", "", card)
	d.want(201, s, b, 4)
}

func TestPayPalSubscriptionAndRest(t *testing.T) {
	d := newDesk(t, PayPal{}, "api-m.paypal.com")
	body := `{"note":"late","capture_type":"OUTSTANDING_BALANCE","amount":{"currency_code":"USD","value":"9.00"}}`
	d.call("POST", "/v1/billing/subscriptions/I-1/capture", "", body)
	s, b := d.call("POST", "/v1/billing/subscriptions/I-1/capture", "", body)
	d.want(422, s, b, 1)
	s, b = d.call("POST", "/v1/billing/plans", "", `{"name":"p"}`)
	if s != 201 || b["id"] == "" {
		t.Fatal(b)
	}
	if s, b = d.call("GET", "/v1/billing/plans/"+Str(b["id"]), "", ""); s != 200 || b["name"] != "p" {
		t.Fatal(b)
	}
	if _, b = d.call("GET", "/v1/reporting/transactions", "", ""); len(List(b["transaction_details"])) != 1 {
		t.Fatal(b)
	}
	if _, b = d.call("POST", "/v1/oauth2/token", "", "grant_type=client_credentials"); b["access_token"] == nil {
		t.Fatal(b)
	}
}

func TestPayPalSignature(t *testing.T) {
	body := []byte(`{"id":"WH-1"}`)
	h := PayPal{}.Sign("WEBHOOK", body, "WH-1", time.Unix(1800000000, 0))
	d := newDesk(t, PayPal{}, "api.paypal.com")
	_, b := d.call("GET", strings.TrimPrefix(h["Paypal-Cert-Url"], "https://api.paypal.com"), "", "")
	block, _ := pem.Decode([]byte(Str(b["_"])))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := base64.StdEncoding.DecodeString(h["Paypal-Transmission-Sig"])
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|WEBHOOK|%d", h["Paypal-Transmission-Id"], h["Paypal-Transmission-Time"], crc32.ChecksumIEEE(body))))
	if err := rsa.VerifyPKCS1v15(cert.PublicKey.(*rsa.PublicKey), crypto.SHA256, sum[:], sig); err != nil {
		t.Fatal(err)
	}
	if _, b = d.call("POST", "/v1/notifications/verify-webhook-signature", "", "{}"); b["verification_status"] != "SUCCESS" {
		t.Fatal(b)
	}
}

func TestPayPalRoute(t *testing.T) {
	for path, want := range map[string]string{
		"/v2/checkout/orders/5O190127TN364715T/capture":  "/v2/checkout/orders/{id}/capture",
		"/v2/payments/captures/3C679366HH908993F/refund": "/v2/payments/captures/{id}/refund",
		"/v1/payments/payouts/":                          "/v1/payments/payouts",
		"/v1/payments/payouts-item/8AELMXH8UB2P8/cancel": "/v1/payments/payouts-item/{id}/cancel",
		"/v1/payments/payment/PAYID-abc/execute":         "/v1/payments/payment/{id}/execute",
		"/v3/vault/payment-tokens/8kk845":                "/v3/vault/payment-tokens/{id}",
		"/v1/notifications/verify-webhook-signature":     "/v1/notifications/verify-webhook-signature",
	} {
		if got := (PayPal{}).Route("POST", path); got != "POST "+want {
			t.Error(got)
		}
	}
	if (PayPal{}).Failure(429).(map[string]any)["name"] != "RATE_LIMIT_REACHED" || (PayPal{}).Failure(500).(map[string]any)["name"] != "INTERNAL_SERVER_ERROR" {
		t.Error("failure names")
	}
}
