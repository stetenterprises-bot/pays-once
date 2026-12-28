package sim

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// bench is a World with a clock the test can move, and one provider.
type bench struct {
	*testing.T
	w   *World
	p   Provider
	now time.Time
	n   int
}

func newBench(t *testing.T, p Provider) *bench {
	b := &bench{T: t, p: p, now: time.Unix(1767225600, 0)}
	b.w = NewWorld(func() time.Time { return b.now })
	return b
}

func (b *bench) send(method, target, key, body string) *Response {
	b.n++
	u, _ := url.Parse(target)
	h := http.Header{}
	if key != "" {
		h.Set("Idempotency-Key", key)
	}
	return b.p.Handle(b.w, &Request{Method: method, Host: b.p.Hosts()[0], Path: u.Path, Query: u.Query(), Header: h, Raw: []byte(body), Body: Decode("", []byte(body)), Call: b.n})
}

// ok sends a request that must work, and returns its answer.
func (b *bench) ok(method, target, key, body string) map[string]any {
	b.Helper()
	r := b.send(method, target, key, body)
	if r.Status >= 300 {
		b.Fatalf("%s %s %s: %d %s", method, target, body, r.Status, Fingerprint(r.Body))
	}
	return Map(r.Body)
}

func (b *bench) no(status int, code, method, target, key, body string) {
	b.Helper()
	r := b.send(method, target, key, body)
	e := Map(r.Body)
	if in := Map(e["error"]); in != nil {
		e = in
	}
	if r.Status != status || code != "" && Str(e["code"]) != code {
		b.Fatalf("%s %s %s: want %d %s, got %d %s", method, target, body, status, code, r.Status, Fingerprint(r.Body))
	}
}

// paid checks how many payments of a kind stand.
func (b *bench) paid(kind string, want int) {
	b.Helper()
	n := 0
	for _, p := range b.w.Ledger {
		if p.Kind == kind && !p.Void {
			n++
		}
	}
	if n != want {
		b.Fatalf("%d standing %s payments, want %d: %s", n, kind, want, Fingerprint(b.w.Ledger))
	}
}

const card = "&payment_method=pm_card_visa&confirm=true"

func TestStripeKeys(t *testing.T) {
	b := newBench(t, Stripe{})
	const tr = "amount=400&currency=usd&destination=acct_1"
	one := b.ok("POST", "/v1/transfers", "k", tr)
	again := b.send("POST", "/v1/transfers", "k", tr)
	if Str(Map(again.Body)["id"]) != Str(one["id"]) || again.Header["Idempotent-Replayed"] != "true" {
		t.Fatal("the same key must give the same transfer and say so")
	}
	b.no(400, "", "POST", "/v1/transfers", "k", tr+"0")
	b.no(400, "", "POST", "/v1/payouts", "k", "amount=400&currency=usd")
	b.paid("transfer", 1)
	b.now = b.now.Add(25 * time.Hour)
	b.ok("POST", "/v1/transfers", "k", tr)
	b.paid("transfer", 2)

	// Validation is not saved: the same key works once the request is right. A decline is saved.
	b.no(400, "parameter_missing", "POST", "/v1/payouts", "v", "currency=usd")
	b.ok("POST", "/v1/payouts", "v", "amount=5&currency=usd")
	const no = "amount=900&currency=usd&confirm=true&payment_method=pm_card_visa_chargeDeclinedInsufficientFunds"
	b.no(402, "card_declined", "POST", "/v1/payment_intents", "d", no)
	r := b.send("POST", "/v1/payment_intents", "d", no)
	if r.Status != 402 || r.Header["Idempotent-Replayed"] != "true" || Str(Map(Map(r.Body)["error"])["decline_code"]) != "insufficient_funds" {
		t.Fatal(Fingerprint(r))
	}
	b.paid("charge", 0)
}

func TestStripeGuards(t *testing.T) {
	b := newBench(t, Stripe{})
	pi := Str(b.ok("POST", "/v1/payment_intents", "", "amount=2000&currency=usd&customer=cus_1"+card)["id"])
	b.no(400, "payment_intent_unexpected_state", "POST", "/v1/payment_intents/"+pi+"/confirm", "", "")
	b.no(400, "payment_intent_unexpected_state", "POST", "/v1/payment_intents/"+pi+"/capture", "", "")
	b.paid("charge", 1)
	b.ok("POST", "/v1/refunds", "", "payment_intent="+pi+"&amount=500")
	b.ok("POST", "/v1/refunds", "", "payment_intent="+pi+"&amount=500")
	b.ok("POST", "/v1/refunds", "", "payment_intent="+pi)
	b.no(400, "charge_already_refunded", "POST", "/v1/refunds", "", "payment_intent="+pi)
	b.paid("refund", 3)
	// A payment from before the test: by intent or by charge, it is refunded once.
	b.ok("POST", "/v1/refunds", "", "payment_intent=pi_old&amount=700")
	b.no(400, "charge_already_refunded", "POST", "/v1/refunds", "", "payment_intent=pi_old&amount=700")
	old := b.ok("GET", "/v1/payment_intents/pi_old", "", "")
	b.no(400, "charge_already_refunded", "POST", "/v1/refunds", "", "charge="+Str(old["latest_charge"]))
	b.paid("refund", 4)

	// A token, and a payment method that belongs to nobody, pay once. Test cards and saved cards pay as often as they are asked to.
	b.ok("POST", "/v1/charges", "", "amount=100&currency=usd&source=tok_1Real")
	b.no(400, "token_already_used", "POST", "/v1/charges", "", "amount=100&currency=usd&source=tok_1Real")
	b.ok("POST", "/v1/payment_intents", "", "amount=100&currency=usd&confirm=true&payment_method=pm_1Loose")
	b.no(400, "", "POST", "/v1/payment_intents", "", "amount=100&currency=usd&confirm=true&payment_method=pm_1Loose")
	b.paid("charge", 3)
	for i := 0; i < 2; i++ {
		b.ok("POST", "/v1/charges", "", "amount=100&currency=usd&source=tok_visa")
		b.ok("POST", "/v1/payment_intents", "", "amount=100&currency=usd&confirm=true&customer=cus_2&payment_method=pm_1Saved")
	}
	b.paid("charge", 7)

	b.no(400, "resource_missing", "POST", "/v1/transfers", "", "amount=100&currency=usd&destination=ba_1")
	ch := Str(b.ok("POST", "/v1/charges", "", "amount=1000&currency=usd&customer=cus_1")["id"])
	b.ok("POST", "/v1/transfers", "", "amount=600&currency=usd&destination=acct_1&source_transaction="+ch)
	b.no(400, "", "POST", "/v1/transfers", "", "amount=600&currency=usd&destination=acct_1&source_transaction="+ch)
	b.paid("transfer", 1)
	b.no(400, "amount_too_small", "POST", "/v1/payment_intents", "", "amount=10&currency=usd")

	// A hold is no payment until it is captured.
	b = newBench(t, Stripe{})
	pi = Str(b.ok("POST", "/v1/payment_intents", "", "amount=2000&currency=usd&capture_method=manual"+card)["id"])
	b.paid("charge", 0)
	b.ok("POST", "/v1/payment_intents/"+pi+"/capture", "", "amount_to_capture=1500")
	b.paid("charge", 1)
	if b.w.Ledger[0].Amount != "1500" {
		t.Fatal(b.w.Ledger[0].Amount)
	}
	if o := b.ok("POST", "/v1/payment_intents", "", "amount=2000&currency=usd&confirm=true&payment_method=pm_card_threeDSecure2Required"); o["status"] != "requires_action" {
		t.Fatal(o["status"])
	}
	b.paid("charge", 1)
}

func TestStripeMoneyOut(t *testing.T) {
	b := newBench(t, Stripe{})
	po := Str(b.ok("POST", "/v1/payouts", "", "amount=100&currency=usd&destination=ba_1")["id"])
	b.ok("POST", "/v1/payouts/"+po+"/cancel", "", "")
	b.no(400, "", "POST", "/v1/payouts/"+po+"/cancel", "", "")
	b.paid("payout", 0)
	po = Str(b.ok("POST", "/v1/payouts", "", "amount=100&currency=usd")["id"])
	b.now = b.now.Add(72 * time.Hour)
	if o := b.ok("GET", "/v1/payouts/"+po, "", ""); o["status"] != "paid" {
		t.Fatal(o["status"])
	}
	b.ok("POST", "/v1/topups", "", "amount=100&currency=usd")
	b.paid("payout", 1)
	b.paid("topup", 1)
	tr := Str(b.ok("POST", "/v1/transfers", "", "amount=100&currency=usd&destination=acct_1")["id"])
	b.ok("POST", "/v1/transfers/"+tr+"/reversals", "", "")
	b.no(400, "", "POST", "/v1/transfers/"+tr+"/reversals", "", "")
	b.paid("transfer", 0)
	b.no(404, "resource_missing", "GET", "/v1/transfers/tr_unknown", "", "")
}

func TestStripeInvoices(t *testing.T) {
	b := newBench(t, Stripe{})
	in := Str(b.ok("POST", "/v1/invoices", "", "customer=cus_1")["id"])
	b.ok("POST", "/v1/invoiceitems", "", "customer=cus_1&currency=usd&amount=700&invoice="+in)
	b.ok("POST", "/v1/invoiceitems", "", "customer=cus_1&currency=usd&unit_amount=100&quantity=3&invoice="+in)
	if o := b.ok("POST", "/v1/invoices/"+in+"/finalize", "", ""); Int(o["amount_due"]) != 1000 || o["status"] != "open" {
		t.Fatal(Fingerprint(o))
	}
	b.paid("charge", 0)
	b.ok("POST", "/v1/invoices/"+in+"/pay", "", "")
	b.no(400, "", "POST", "/v1/invoices/"+in+"/pay", "", "")
	pi := Str(b.ok("GET", "/v1/invoices/"+in, "", "")["payment_intent"])
	b.no(400, "payment_intent_unexpected_state", "POST", "/v1/payment_intents/"+pi+"/confirm", "", "payment_method=pm_card_visa")
	b.paid("charge", 1)

	// auto_advance: Stripe will charge it by itself. Paying it as well is the same charge; deleting it takes it back.
	in = Str(b.ok("POST", "/v1/invoices", "", "customer=cus_1&auto_advance=true")["id"])
	b.ok("POST", "/v1/invoiceitems", "", "customer=cus_1&currency=usd&amount=700&invoice="+in)
	b.ok("POST", "/v1/invoiceitems", "", "customer=cus_1&currency=usd&amount=100&invoice="+in)
	b.paid("charge", 2)
	if b.w.Ledger[1].Amount != "800" {
		t.Fatal(b.w.Ledger[1].Amount)
	}
	b.ok("POST", "/v1/invoices/"+in+"/finalize", "", "")
	b.ok("POST", "/v1/invoices/"+in+"/pay", "", "")
	b.paid("charge", 2)
	in = Str(b.ok("POST", "/v1/invoices", "", "customer=cus_1&auto_advance=true")["id"])
	b.ok("POST", "/v1/invoiceitems", "", "customer=cus_1&currency=usd&amount=700&invoice="+in)
	b.ok("DELETE", "/v1/invoices/"+in, "", "")
	b.paid("charge", 2)
	b.ok("POST", "/v1/invoiceitems", "", "customer=cus_9&currency=usd&amount=700")
	b.ok("POST", "/v1/invoices/"+Str(b.ok("POST", "/v1/invoices", "", "customer=cus_9")["id"])+"/pay", "", "")
	b.paid("charge", 2) // pending items are left out unless asked for
	b.ok("POST", "/v1/invoices/"+Str(b.ok("POST", "/v1/invoices", "", "customer=cus_9&pending_invoice_items_behavior=include")["id"])+"/pay", "", "")
	b.paid("charge", 3)
}

func TestStripeSubscriptions(t *testing.T) {
	b := newBench(t, Stripe{})
	const sub = "customer=cus_1&items[0][price]=price_9&items[0][quantity]=2&metadata[order]=7"
	o := b.ok("POST", "/v1/subscriptions", "", sub+"&expand[]=latest_invoice.payment_intent")
	if o["status"] != "active" || Str(Map(Map(o["latest_invoice"])["payment_intent"])["status"]) != "succeeded" || b.w.Ledger[0].Amount != "2000" || b.w.Ledger[0].Meta != "description=Subscription creation, order=7" {
		t.Fatal(Fingerprint(o), Fingerprint(b.w.Ledger))
	}
	b.paid("charge", 1)
	b.paid("subscription", 0)
	if l := List(b.ok("GET", "/v1/subscriptions?customer=cus_1&price=price_9&status=active", "", "")["data"]); len(l) != 1 {
		t.Fatal("a list by customer and price must find it")
	}

	// A trial is a charge to come, as long as there is a card and it is not canceled.
	one := Str(b.ok("POST", "/v1/subscriptions", "", sub+"&trial_period_days=14")["id"])
	two := Str(b.ok("POST", "/v1/subscriptions", "", sub+"&trial_period_days=14")["id"])
	b.paid("subscription", 2)
	b.paid("charge", 1)
	b.ok("DELETE", "/v1/subscriptions/"+one, "", "")
	b.ok("POST", "/v1/subscriptions/"+two, "", "cancel_at_period_end=true")
	b.paid("subscription", 0)
	poor := Str(b.ok("POST", "/v1/customers", "", "email=a@example.com")["id"])
	b.ok("POST", "/v1/subscriptions", "", "customer="+poor+"&items[0][price]=price_9&trial_period_days=14")
	b.paid("subscription", 0)
	b.no(400, "resource_missing", "POST", "/v1/subscriptions", "", "customer="+poor+"&items[0][price]=price_9")
	o = b.ok("POST", "/v1/subscriptions", "", sub+"&payment_behavior=default_incomplete&expand[0]=latest_invoice")
	b.paid("charge", 1)
	b.ok("POST", "/v1/payment_intents/"+Str(Map(o["latest_invoice"])["payment_intent"])+"/confirm", "", "payment_method=pm_card_visa")
	b.paid("charge", 2)
	if o = b.ok("GET", "/v1/subscriptions/"+Str(o["id"]), "", ""); o["status"] != "active" {
		t.Fatal(o["status"])
	}
}

func TestStripeNoMoney(t *testing.T) {
	b := newBench(t, Stripe{})
	cs := b.ok("POST", "/v1/checkout/sessions", "", "mode=payment&success_url=https://a.example&line_items[0][price_data][currency]=usd&line_items[0][price_data][unit_amount]=900&line_items[0][price_data][product_data][name]=Tea&line_items[0][quantity]=2&expand[]=line_items")
	if Int(cs["amount_total"]) != 1800 || cs["payment_status"] != "unpaid" || len(List(Map(cs["line_items"])["data"])) != 1 {
		t.Fatal(Fingerprint(cs))
	}
	b.ok("POST", "/v1/checkout/sessions/"+Str(cs["id"])+"/expire", "", "")
	b.no(400, "", "POST", "/v1/checkout/sessions/"+Str(cs["id"])+"/expire", "", "")
	if si := b.ok("POST", "/v1/setup_intents", "", "customer=cus_1"+card); si["status"] != "succeeded" {
		t.Fatal(Fingerprint(si))
	}
	b.ok("POST", "/v1/payment_intents", "", "amount=100&currency=usd")
	if len(b.w.Ledger) != 0 {
		t.Fatal(Fingerprint(b.w.Ledger))
	}
	if got := (Stripe{}).Route("POST", "/v1/checkout/sessions/cs_1/expire"); got != "POST /v1/checkout/sessions/{id}/expire" {
		t.Fatal(got)
	}
}

func TestStripeReading(t *testing.T) {
	b := newBench(t, Stripe{})
	ids := []string{}
	for _, order := range []string{"a", "b", "c"} {
		ids = append(ids, Str(b.ok("POST", "/v1/payment_intents", "", "amount=100&currency=usd&metadata[order]="+order+"&metadata[live]=true&metadata[amount]=5"+card)["id"]))
		b.now = b.now.Add(time.Minute)
	}
	list := func(target string) (string, bool) {
		b.Helper()
		o := b.ok("GET", target, "", "")
		got := []string{}
		for _, x := range List(o["data"]) {
			got = append(got, Str(Map(Map(x)["metadata"])["order"]))
		}
		return strings.Join(got, ""), o["has_more"] == true
	}
	q := func(s string) string { return "/v1/payment_intents/search?query=" + url.QueryEscape(s) }
	for target, want := range map[string]string{
		"/v1/payment_intents":                                      "cba",
		"/v1/payment_intents?limit=2":                              "cb+",
		"/v1/payment_intents?limit=2&starting_after=" + ids[1]:     "a",
		"/v1/payment_intents?limit=1&ending_before=" + ids[0]:      "b+",
		"/v1/payment_intents?created[gte]=1767225660":              "cb",
		"/v1/payment_intents?customer=cus_1":                       "",
		"/v1/charges?payment_intent=" + ids[0]:                     "a",
		q(`metadata['order']:'a' AND metadata["live"]:"true"`):     "a",
		q(`metadata['order']:'a' AND metadata["live"]:"false"`):    "",
		q(`status:'succeeded' metadata['order']:'b'`):              "b",
		q(`metadata['order']:'a' OR metadata['order']:'c'`):        "ca",
		q(`-metadata['order']:'a' AND amount>50 AND currency:USD`): "cb",
		q(`-metadata['order']:null`):                               "cba",
		q(`metadata['other']:null AND created<1767225660`):         "a",
	} {
		got, more := list(target)
		if more {
			got += "+"
		}
		if got != want {
			t.Errorf("%s: %q, want %q", target, got, want)
		}
	}
	o := b.ok("GET", "/v1/payment_intents/"+ids[0]+"?expand[]=latest_charge.balance_transaction&expand[]=customer", "", "")
	if Str(Map(Map(o["latest_charge"])["balance_transaction"])["type"]) != "charge" || Str(Map(o["metadata"])["live"]) != "true" {
		t.Fatal(Fingerprint(o))
	}
	if _, isText := Map(o["metadata"])["amount"].(string); !isText {
		t.Fatal("metadata values are text")
	}
	if strings.Contains(Fingerprint(o), `"_`) {
		t.Fatal("the stand-in's own notes must not leave it")
	}
	// An object given with "seed" holds only what the project wrote.
	b.w.Put("stripe:pi_seed", map[string]any{"id": "pi_seed", "object": "payment_intent", "amount": 500.0, "status": "succeeded"})
	b.w.Put("pi_seed", b.w.Objects["stripe:pi_seed"])
	b.ok("POST", "/v1/refunds", "", "payment_intent=pi_seed&amount=200")
	b.ok("POST", "/v1/refunds", "", "payment_intent=pi_seed&amount=200")
	b.no(400, "", "POST", "/v1/refunds", "", "payment_intent=pi_seed&amount=200")
	b.ok("POST", "/v1/payment_intents/pi_seed", "", "metadata[x]=1")
	if o := b.ok("GET", "/v1/payment_intents/pi_seed", "", ""); Str(Map(o["metadata"])["x"]) != "1" {
		t.Fatal(Fingerprint(o))
	}
	b.ok("POST", "/v1/payment_intents/pi_seed", "", "metadata[x]=")
	if o := b.ok("GET", "/v1/payment_intents/pi_seed", "", ""); len(Map(o["metadata"])) != 0 {
		t.Fatal(Fingerprint(o))
	}

	// A filter on something the stand-in does not keep finds too much, never too little.
	for _, k := range []string{"small", "large", "other"} {
		b.ok("POST", "/v1/prices", "", "currency=usd&unit_amount=100&product=prod_1&lookup_key="+k)
	}
	for target, want := range map[string]int{"?lookup_keys[]=small&lookup_keys[]=large": 2, "?lookup_keys[0]=small&lookup_keys[1]=large": 2, "?lookup_keys[]=none": 0, "?active=true&unknown=1": 3, "?active=false": 0} {
		if n := len(List(b.ok("GET", "/v1/prices"+target, "", "")["data"])); n != want {
			t.Errorf("%s: %d, want %d", target, n, want)
		}
	}
}

func TestStripeCustomers(t *testing.T) {
	b := newBench(t, Stripe{})
	c := b.ok("POST", "/v1/customers", "", "email=a@example.com&source=tok_1Once&invoice_settings[footer]=x")
	b.no(400, "token_already_used", "POST", "/v1/customers", "", "source=tok_1Once")
	ch := b.ok("POST", "/v1/charges", "", "amount=100&currency=usd&customer="+Str(c["id"]))
	b.ok("POST", "/v1/refunds", "", "charge="+Str(ch["id"]))
	o := b.ok("GET", "/v1/charges/"+Str(ch["id"])+"?expand[]=refunds", "", "")
	if o["refunded"] != true || len(List(Map(o["refunds"])["data"])) != 1 {
		t.Fatal(Fingerprint(o))
	}
	bare := Str(b.ok("POST", "/v1/customers", "", "email=b@example.com")["id"])
	b.no(402, "missing", "POST", "/v1/charges", "", "amount=100&currency=usd&customer="+bare)
	b.ok("POST", "/v1/customers/"+bare+"/sources", "", "source=tok_chargeCustomerFail")
	b.no(402, "card_declined", "POST", "/v1/charges", "", "amount=100&currency=usd&customer="+bare)
	b.ok("POST", "/v1/payment_methods/pm_1New/attach", "", "customer="+bare)
	b.ok("POST", "/v1/customers/"+bare, "", "invoice_settings[default_payment_method]=pm_1New")
	b.ok("POST", "/v1/subscriptions", "", "customer="+bare+"&items[0][price]=price_1")
	b.paid("charge", 2)
	if l := List(b.ok("GET", "/v1/payment_methods?type=card&customer="+bare, "", "")["data"]); len(l) != 1 {
		t.Fatal("an attached payment method must be listed", l)
	}
}
