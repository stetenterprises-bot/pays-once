package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"regexp"
	"slices"
	"strings"
)

// Made-up values that look right to the code and to the stand-ins. Everything here is fake.

type rule struct {
	name *regexp.Regexp // matched against the lower-case name without _ and -
	text string
}

func rules(pairs ...string) []rule {
	out := []rule{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, rule{regexp.MustCompile(pairs[i]), pairs[i+1]})
	}
	return out
}

var (
	idemName  = regexp.MustCompile(`idempot|^requestid$|^dedup|clienttoken|clientreference|senderbatchid|paypalrequestid`)
	moneyName = regexp.MustCompile(`amount|cents|^(total|value|price|sum|gross|net|unitamount)$|totalprice|minorunits`)
	yesName   = regexp.MustCompile(`confirm|approve|capture|execute|force|yes|offsession|agree|consent|live$|enabled|autoadvance|finalcapture|accept`)
	noName    = regexp.MustCompile(`dry|test|simulat|preview|sandbox|draft|mock|cancel|instant|debug|verbose`)
	idPrefix  = regexp.MustCompile(`\b(pi|ch|cus|acct|in|sub|price|prod|pm|re|tr|po|cs|seti|py)_`)
	sdkClient = regexp.MustCompile(`^(stripe|stripeclient|stripeinstance|stripesdk)$`)
	secretArg = regexp.MustCompile(`secret|apikey|accesskey|^key$|token|password|privatekey|credential|clientid`)
)

// The order matters: the first rule that matches the name wins.
var nameRules = map[string][]rule{
	"stripe": rules(
		`paymentintent|^intent|^pi$|^piid$|paymentid$|^payment$`, "pi_1Order", `refundid`, "re_1Order", `payoutid`, "po_1Order", `transferid`, "tr_1Order", `^charge$|chargeid|transactionid|^txn`, "ch_1Order", `invoice`, "in_1Order",
		`subscription`, "sub_1Order", `paymentmethodtypes?`, "card", `paymentmethod|^pm$|^card(id)?$`, "pm_card_visa", `customeremail|useremail`, "buyer@example.com", `customer(id)?$|^payer|^cus(id)?$|^buyer`, "cus_1Buyer",
		`destination|connect|stripeaccount|account(id)?$|seller|recipient|payee|vendor|merchant|provider(id)?$|creator|driver|^to$|beneficiary`, "acct_1Seller", `source|token`, "tok_visa", `price(id)?$`, "price_1", `product`, "prod_1", `session`, "cs_test_1"),
	"paypal": rules(`captureid`, "2GG279541U471931P", `authorizationid`, "0VF52814937998046", `batchid`, "order-42", `(paypal)?orderid|^order$`, "5O190127TN364715T", `payerid`, "7E7MGXCWTTKK2", `recipienttype`, "EMAIL",
		`receiver|recipient|payee|destination|^to$|seller`, "seller@example.com", `captur|transactionid|paymentid|saleid`, "2GG279541U471931P", `^invoice`, "INV-42"),
	"coinbase": rules(`network|chain`, "base", `asset|crypto|^coin$`, "usdc", `account|wallet`, "2bbf394c-193b-5b2a-9155-3b4732659ede", `address|recipient|destination|^to$`, "0x000000000000000000000000000000000000dEaD", `productid`, "BTC-USD", `^side$`, "BUY"),
	"bridge":   rules(`onbehalf|customer`, "cust_1Buyer", `externalaccount`, "ea_1Seller", `rail`, "ach", `address|recipient|destination|^to$`, "0x000000000000000000000000000000000000dEaD", `network|chain`, "base"),
	"": rules(`payee.*mail|(seller|receiver|recipient|vendor)email`, "seller@example.com", `e?mail`, "buyer@example.com", `currency`, "usd", `^reason$`, "requested_by_customer", `phone`, "+15555550100", `firstname`, "Ada", `lastname`, "Buyer", `country`, "US", `language|locale`, "en-US",
		`postal|zip`, "94107", `^city$`, "San Francisco", `^state$`, "CA", `line1|street|^address$`, "1 Main Street", `webhook.*secret|signingsecret`, "whsec_test", `(url|uri|link)$`, "https://example.com/order/42", `date|^at$`, "2030-01-31", `orderid|^order$|orderno|ordernumber`, "order_42",
		`userid|^user$|memberid`, "user_1", `jobid|taskid`, "job_42", `reference|externalid`, "order_42", `name$`, "Order 42", `description|note|memo|message|title|subject|label|comment|statement`, "Order 42", `environment|^env$|^mode$`, "sandbox",
		`metadata|meta$`, "", `^id$`, "order_42"),
}

func bare(name string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "", ".", "", "$", "", "?", "").Replace(name))
}

// purpose is what a tool or function does with money.
type purpose struct {
	provider string
	verb     string // refund, transfer, payout, capture, confirm, invoice, charge
}

func purposeOf(name, provider string) purpose {
	n := bare(name)
	for _, v := range [][2]string{{"refund", "refund"}, {"payout|disburse|withdraw", "payout"}, {"transfer|send|tip|donat", "transfer"}, {"capture", "capture"}, {"confirm", "confirm"}, {"invoice", "invoice"}} {
		if regexp.MustCompile(v[0]).MatchString(n) {
			return purpose{provider, v[1]}
		}
	}
	return purpose{provider, "charge"}
}

// guess makes a value for one argument. hint is its description, or the text around it. ok is false when nothing fits.
func guess(name, kind, hint string, p purpose) (v any, ok bool) {
	n, h := bare(name), strings.ToLower(regexp.MustCompile(`(?s)(\. |\n\s*\*?\s*\n).*`).ReplaceAllString(hint, "")) // the first sentence
	kind = strings.ToLower(kind)
	number := strings.Contains(kind, "int") || strings.Contains(kind, "number") || strings.Contains(kind, "float") || strings.Contains(kind, "decimal")
	switch {
	case strings.Contains(kind, "bool"):
		return yesName.MatchString(n) && !noName.MatchString(n), true
	case idemName.MatchString(n):
		return "order-42", true
	case p.provider != "" && regexp.MustCompile(`^(payment)?(gateway|provider|processor|psp|rail)(name|type)?$`).MatchString(n):
		return p.provider, true
	case strings.Contains(n, "currency"):
		if p.provider == "stripe" || p.provider == "" {
			return "usd", true
		}
		return "USD", true
	case moneyName.MatchString(n) && (number || kind == "" || strings.Contains(kind, "string") || kind == "str" || kind == "any"):
		major := p.provider != "stripe" || regexp.MustCompile(`dollar|major unit|base (currency )?unit|whole unit|decimal|e\.g\.,? ?\$?\d+\.\d\d`).MatchString(h)
		if strings.Contains(n, "cents") || regexp.MustCompile(`cents|smallest|minor unit`).MatchString(h) {
			major = false
		}
		switch {
		case number && major:
			return 7.0, true
		case !number && major && p.provider != "":
			return "7.00", true
		case !number && strings.Contains(kind, "str"):
			return "700", true
		}
		return 700.0, true
	}
	if moneyName.MatchString(n) && strings.Contains(kind, "object") && p.provider == "paypal" {
		return map[string]any{"currency_code": "USD", "value": "7.00"}, true
	}
	if number {
		return 1.0, regexp.MustCompile(`quantity|count|limit|^page|size|attempt|retr`).MatchString(n)
	}
	if m := idPrefix.FindStringSubmatch(hint); m != nil && (strings.HasSuffix(n, "id") || strings.Contains(h, m[1]+"_")) && !strings.Contains(n, "mail") {
		return stripeID(m[1], p), true
	}
	for _, list := range [][]rule{nameRules[p.provider], nameRules[""]} {
		for _, r := range list {
			if !r.name.MatchString(n) {
				continue
			}
			switch {
			case r.text == "":
				return map[string]any{"order_id": "42"}, true
			case r.text == "pi_1Order" || r.text == "pm_card_visa" || r.text == "in_1Order":
				return stripeID(strings.SplitN(r.text, "_", 2)[0], p), true
			}
			return r.text, true
		}
	}
	switch {
	case p.provider == "stripe" && p.verb == "refund" && (n == "id" || n == "paymentid"):
		return "pi_1Order", true
	case strings.Contains(kind, "object") || strings.Contains(kind, "dict") || strings.Contains(kind, "record"):
		return map[string]any{}, false
	}
	return "order_42", false
}

func stripeID(prefix string, p purpose) string {
	switch {
	case prefix == "pi" && p.verb == "capture":
		return "pi_1Held"
	case prefix == "pi" && p.verb != "refund":
		return "pi_1Open"
	case prefix == "in":
		return "in_1Open"
	case prefix == "pm":
		return "pm_card_visa"
	case prefix == "cus":
		return "cus_1Buyer"
	case prefix == "acct":
		return "acct_1Seller"
	}
	return prefix + "_1Order"
}

// seeds are the objects that the made-up ids stand for, so that a refund or a capture has something to work on.
func seeds(provider string) string {
	if provider == "paypal" {
		return `{"paypal": [{"id": "2GG279541U471931P", "status": "COMPLETED", "amount": {"currency_code": "USD", "value": "100.00"}, "final_capture": true}]}`
	}
	if provider != "stripe" {
		return ""
	}
	return `{"stripe": [
		{"id": "ch_1Order", "object": "charge", "amount": 500000, "amount_refunded": 0, "currency": "usd", "status": "succeeded", "paid": true, "captured": true, "customer": "cus_1Buyer"},
		{"id": "pi_1Order", "object": "payment_intent", "amount": 500000, "amount_received": 500000, "currency": "usd", "status": "succeeded", "customer": "cus_1Buyer", "metadata": {}},
		{"id": "pi_1Open", "object": "payment_intent", "amount": 500000, "currency": "usd", "status": "requires_confirmation", "customer": "cus_1Buyer", "payment_method": "pm_card_visa", "metadata": {}},
		{"id": "pi_1Held", "object": "payment_intent", "amount": 500000, "currency": "usd", "status": "requires_capture", "latest_charge": "ch_1Held", "amount_capturable": 500000, "customer": "cus_1Buyer", "metadata": {}},
		{"id": "ch_1Held", "object": "charge", "amount": 500000, "amount_refunded": 0, "currency": "usd", "status": "succeeded", "paid": true, "captured": false, "customer": "cus_1Buyer"},
		{"id": "in_1Open", "object": "invoice", "amount_due": 5000, "currency": "usd", "status": "open", "paid": false, "customer": "cus_1Buyer", "metadata": {}}]}`
}

var quietEnv = regexp.MustCompile(`^(NODE_ENV|CI|DEBUG|HOME|PATH|PWD|USER|SHELL|TMPDIR|TZ|LANG|TERM|NO_COLOR|FORCE_COLOR|HOSTNAME|npm_.*|VERCEL.*|npm_config.*|HTTPS?_PROXY|NO_PROXY|APPDATA|USERPROFILE|LOCALAPPDATA|XDG_.*|LOG_LEVEL|NODE_.*|PYTHON.*|AWS_LAMBDA.*|DATABASE_URL|REDIS_URL|MYSQL_URL)$`)

// fakeEnv makes a value for an environment variable the code reads. Empty means: better left unset.
func fakeEnv(name string) string {
	n := strings.ToUpper(name)
	has := func(s ...string) bool {
		for _, x := range s {
			if strings.Contains(n, x) {
				return true
			}
		}
		return false
	}
	switch {
	case quietEnv.MatchString(name) || has("CERT", "PEM", "REQUEST_ID"):
		return ""
	case has("STRIPE") && has("WEBHOOK", "WHSEC", "SIGNING"):
		return "whsec_test"
	case has("STRIPE") && has("PUBLISH", "PUBLIC", "_PK"):
		return "pk_test_x"
	case has("STRIPE") && has("PRICE"):
		return "price_1"
	case has("STRIPE") && has("PRODUCT"):
		return "prod_1"
	case has("STRIPE") && has("ACCOUNT", "CONNECT"):
		return "acct_1Platform"
	case has("STRIPE") && has("KEY", "SECRET", "TOKEN", "_SK") || n == "STRIPE":
		return "sk_test_x"
	case has("STRIPE", "PAYPAL", "COINBASE", "CDP", "BRIDGE") && has("URL", "HOST", "BASE", "VERSION", "ENDPOINT", "DEMO", "MOCK", "TIMEOUT"):
		return ""
	case has("PAYPAL", "BRAINTREE") && has("ENV", "MODE", "SANDBOX"):
		return "sandbox"
	case has("PAYPAL") && has("WEBHOOK"):
		return "WH-1"
	case has("CDP_WALLET_SECRET"):
		return walletSecret()
	case has("CDP", "COINBASE") && has("SECRET", "PRIVATE"):
		if has("CDP") {
			_, k, _ := ed25519.GenerateKey(rand.Reader)
			return base64.StdEncoding.EncodeToString(k)
		}
		return ecKey()
	case has("CDP", "COINBASE") && has("KEY"):
		return "organizations/00000000-0000-4000-8000-000000000001/apiKeys/00000000-0000-4000-8000-000000000002"
	case has("BRIDGE") && has("KEY", "TOKEN") && !has("WEBHOOK"):
		return "sk-test-x"
	case has("POSTGRES", "PG_", "DB_URL", "DATABASE") && has("URL", "URI", "DSN"):
		return "postgres://app:app@127.0.0.1:5432/app"
	case has("REDIS") && has("URL", "URI"):
		return "redis://127.0.0.1:6379"
	case strings.HasSuffix(n, "PORT"):
		return "3000"
	case has("EMAIL"):
		return "test@example.com"
	case has("CURRENCY"):
		return "usd"
	case has("SANDBOX", "TEST_MODE"):
		return "true"
	case has("DISABLE", "SKIP", "DRY"):
		return ""
	case has("URL", "URI", "ORIGIN", "DOMAIN", "HOST"):
		return "http://127.0.0.1:3000"
	case has("PRIVATE_KEY") && !has("ENCRYPT"):
		return "0x" + strings.Repeat("0", 63) + "1"
	case has("ENCRYPT", "SECRET", "KEY", "TOKEN", "PASSWORD", "SALT"):
		return "test0000000000000000000000000000"
	}
	return "test"
}

func ecKey() string {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return ""
	}
	b, _ := x509.MarshalECPrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b}))
}

func walletSecret() string {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return ""
	}
	b, _ := x509.MarshalPKCS8PrivateKey(k)
	return base64.StdEncoding.EncodeToString(b)
}

// fromSchema fills a JSON schema. style: 0 = what is required and what matters for money, 1 = only what is required, 2 = everything.
func fromSchema(name string, s map[string]any, p purpose, style int, depth int) any {
	if d, ok := s["const"]; ok {
		return d
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if l, _ := s[k].([]any); len(l) > 0 {
			for _, x := range l {
				if m, _ := x.(map[string]any); m != nil && m["type"] != "null" {
					if m["description"] == nil && s["description"] != nil {
						m["description"] = s["description"]
					}
					return fromSchema(name, m, p, style, depth)
				}
			}
		}
	}
	kind, _ := s["type"].(string)
	if l, _ := s["type"].([]any); len(l) > 0 {
		kind, _ = l[0].(string)
	}
	hint, _ := s["description"].(string)
	if e, _ := s["enum"].([]any); len(e) > 0 {
		return pick(e, p)
	}
	if props, _ := s["properties"].(map[string]any); len(props) > 0 && depth < 6 {
		out := map[string]any{}
		must := map[string]bool{}
		req, _ := s["required"].([]any)
		for _, r := range req {
			if x, _ := r.(string); x != "" {
				must[x] = true
			}
		}
		for _, k := range sorted(props) {
			m, _ := props[k].(map[string]any)
			if m == nil {
				m = map[string]any{}
			}
			if must[k] || style == 2 && !noName.MatchString(bare(k)) || style == 0 && matters(k, props, must, p) {
				out[k] = fromSchema(k, m, p, style, depth+1)
			}
		}
		return out
	}
	n := bare(name)
	if m := described(hint); kind == "object" && depth < 6 && len(m) > 0 {
		return fromSchema(name, map[string]any{"type": "object", "properties": m, "required": anyOf(m)}, p, style, depth)
	}
	if kind == "array" {
		item, _ := s["items"].(map[string]any)
		if item == nil {
			item = map[string]any{"type": "string"}
		} else if item["description"] == nil && item["properties"] == nil {
			item["description"] = hint
		}
		one := strings.TrimSuffix(name, "s")
		return []any{fromSchema(one, item, p, style, depth+1)}
	}
	v, ok := guess(name, kind, hint, p)
	if ok || s["default"] == nil {
		if ex, _ := s["examples"].([]any); len(ex) > 0 && !ok {
			return ex[0]
		}
		if f, isNum := v.(float64); isNum {
			if lo, has := s["minimum"].(float64); has && f < lo {
				return lo
			}
			if hi, has := s["maximum"].(float64); has && f > hi {
				return hi
			}
			return f
		}
		if (kind == "number" || kind == "integer") && !moneyName.MatchString(n) {
			return 1.0
		}
		return v
	}
	return s["default"]
}

// described reads the fields of an object that only its description lists: "Amount { value, currency }".
func described(hint string) map[string]any {
	out := map[string]any{}
	if !strings.Contains(hint, "{") {
		return out
	}
	for _, f := range split(block(hint), ",") {
		name, sub, _ := strings.Cut(f, ":")
		name = strings.Trim(strings.TrimSpace(name), "?\"'`")
		if !regexp.MustCompile(`^\w+$`).MatchString(name) || regexp.MustCompile(`body|email_|note|url`).MatchString(name) {
			continue
		}
		kind := "string"
		if strings.Contains(sub, "{") {
			kind = "object"
		}
		out[name] = map[string]any{"type": kind, "description": strings.TrimSpace(sub)}
	}
	return out
}

func anyOf(m map[string]any) []any {
	out := []any{}
	for _, k := range sorted(m) {
		out = append(out, k)
	}
	return out
}

func pick(e []any, p purpose) any {
	for _, want := range []string{p.provider, p.verb, "usd", "succeed", "live", "email", "standard", "automatic"} {
		for _, x := range e {
			if t, _ := x.(string); want != "" && strings.Contains(strings.ToLower(t), want) {
				return x
			}
		}
	}
	return e[0]
}

// matters says which optional arguments a careful caller would send: the amount, who is paid, a yes to the question
// "really?", and above all the idempotency key if the code offers one. Leaving that out would be unfair to the code.
func matters(name string, all map[string]any, must map[string]bool, p purpose) bool {
	n := bare(name)
	if companies.MatchString(n) || slices.ContainsFunc(standins(), func(x string) bool { return x != p.provider && strings.Contains(n, x) }) {
		return false // an option for another provider
	}
	if idemName.MatchString(n) || moneyName.MatchString(n) || strings.Contains(n, "currency") || yesName.MatchString(n) && !noName.MatchString(n) && !strings.Contains(n, "method") && !strings.Contains(n, "url") && !strings.HasSuffix(n, "id") {
		return true
	}
	switch p.verb {
	case "refund": // one of the two, not both
		first := ""
		for _, k := range sorted(all) {
			if x := bare(k); strings.Contains(x, "intent") || x == "charge" || x == "chargeid" || strings.Contains(x, "captureid") {
				if must[k] {
					return false
				}
				if first == "" || strings.Contains(x, "intent") {
					first = k
				}
			}
		}
		return name == first
	case "charge", "confirm":
		return strings.Contains(n, "paymentmethod") && !strings.Contains(n, "type") && !strings.Contains(n, "option") && !strings.Contains(n, "automatic") || n == "customer" || n == "customerid" || n == "source"
	case "transfer", "payout":
		return regexp.MustCompile(`destination|recipient|receiver|^to$|account`).MatchString(n)
	}
	return false
}
