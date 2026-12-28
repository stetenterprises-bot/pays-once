package sim

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

type desky struct{ Bridge }

// Handle adds the header every request needs.
func (d desky) Handle(w *World, r *Request) *Response {
	r.Header.Set("Api-Key", "sk-test-sim")
	return d.Bridge.Handle(w, r)
}

const fromWallet = `{"amount":"42.0","on_behalf_of":"cust_1","client_reference_id":"order-42","source":{"payment_rail":"bridge_wallet","currency":"usdc","bridge_wallet_id":"bw_1"},"destination":{"payment_rail":"ach","currency":"usd","external_account_id":"ea_1"}}`
const fromOutside = `{"amount":"42.0","on_behalf_of":"cust_1","source":{"payment_rail":"base","currency":"usdc","from_address":"0xAA"},"destination":{"payment_rail":"ach","currency":"usd","external_account_id":"ea_1"}}`

func TestBridgeKeys(t *testing.T) {
	b := newBench(t, desky{})
	b.no(400, "required", "POST", "/v0/transfers", "", fromWallet)
	one := b.ok("POST", "/v0/transfers", "k", fromWallet)
	if one["state"] != "funds_received" || one["_kind"] != nil {
		t.Fatal(Fingerprint(one))
	}
	if again := b.ok("POST", "/v0/transfers", "k", fromWallet); Fingerprint(again) != Fingerprint(one) {
		t.Fatal("the same key must give the original response")
	}
	b.no(400, "not_truly_idempotent", "POST", "/v0/transfers", "k", strings.Replace(fromWallet, "42.0", "43.0", 1))
	b.no(400, "not_truly_idempotent", "POST", "/v0/customers", "k", fromWallet)
	b.now = b.now.Add(24 * time.Hour)
	b.no(422, "unprocessable_entity", "POST", "/v0/transfers", "k", fromWallet)
	b.now = b.now.Add(1000 * time.Hour)
	b.no(422, "unprocessable_entity", "POST", "/v0/transfers", "k", fromWallet)
	b.paid("transfer", 1)
	b.ok("POST", "/v0/transfers", "new", fromWallet) // the same reference is no guard
	b.paid("transfer", 2)
	if g := b.w.Ledger[0].Group(); g != "bridge | transfer | ea_1 | 42 | usd" {
		t.Fatal(g)
	}
	if o := b.ok("GET", "/v0/transfers/"+Str(one["id"]), "", ""); o["state"] != "payment_processed" {
		t.Fatal(o["state"])
	}
	// A refused request does not use its key up.
	b.no(400, "invalid_parameters", "POST", "/v0/transfers", "v", strings.Replace(fromWallet, "42.0", "x", 1))
	b.ok("POST", "/v0/transfers", "v", fromWallet)
	if r := (Bridge{}).Handle(b.w, &Request{Method: "GET", Path: "/v0/customers", Header: http.Header{}}); r.Status != 401 {
		t.Fatal(r.Status)
	}
}

func TestBridgeFunding(t *testing.T) {
	b := newBench(t, desky{})
	o := b.ok("POST", "/v0/transfers", "1", fromOutside)
	b.ok("POST", "/v0/transfers", "2", fromOutside)
	if o["state"] != "awaiting_funds" {
		t.Fatal(o["state"])
	}
	if v := b.ok("POST", "/v0/transfers", "3", `{"dry_run":true,`+fromWallet[1:]); v["state"] != "valid" {
		t.Fatal(Fingerprint(v))
	}
	if len(b.w.Ledger) != 0 {
		t.Fatal("nothing was deposited, so nothing is paid", Fingerprint(b.w.Ledger))
	}
	// The code pays its own transfer from a wallet: now it is funded, once.
	to := Str(Map(o["source_deposit_instructions"])["to_address"])
	fund := strings.Replace(fromWallet, `{"payment_rail":"ach","currency":"usd","external_account_id":"ea_1"}`, `{"payment_rail":"base","currency":"usdc","to_address":"`+to+`"}`, 1)
	b.ok("POST", "/v0/transfers", "4", fund)
	b.paid("transfer", 2)
	b.ok("POST", "/v0/transfers", "5", fund)
	b.paid("transfer", 3)
	b.no(409, "resource_state_conflict", "DELETE", "/v0/transfers/"+Str(o["id"]), "", "")
	if l := b.ok("GET", "/v0/transfers?state=awaiting_funds", "", ""); Int(l["count"]) != 1 {
		t.Fatal(Fingerprint(l))
	} else if c := b.ok("DELETE", "/v0/transfers/"+Str(Map(List(l["data"])[0])["id"]), "", ""); c["state"] != "canceled" {
		t.Fatal(Fingerprint(c))
	}
	b.no(404, "resource_not_found", "GET", "/v0/transfers/unknown", "", "")
}

func TestBridgeRest(t *testing.T) {
	b := newBench(t, desky{})
	const la = `{"chain":"base","currency":"usdc","external_account_id":"ea_1","destination_payment_rail":"ach","destination_currency":"usd"}`
	a := b.ok("POST", "/v0/customers/cust_1/liquidation_addresses", "1", la)
	b.no(400, "", "POST", "/v0/customers/cust_1/liquidation_addresses", "2", la)
	b.ok("POST", "/v0/transfers", "3", strings.Replace(fromWallet, `{"payment_rail":"ach","currency":"usd","external_account_id":"ea_1"}`, `{"payment_rail":"base","currency":"usdc","to_address":"`+Str(a["address"])+`"}`, 1))
	b.paid("payout", 1)
	if l := b.ok("GET", "/v0/customers/cust_1/liquidation_addresses/"+Str(a["id"])+"/drains", "", ""); Int(l["count"]) != 1 || Map(List(l["data"])[0])["state"] != "payment_processed" {
		t.Fatal(Fingerprint(l))
	}
	if l := b.ok("GET", "/v0/wallets/bw_1/history", "", ""); Int(l["count"]) != 1 {
		t.Fatal(Fingerprint(l))
	}
	c := b.ok("POST", "/v0/customers", "4", `{"type":"individual","first_name":"Ann","email":"ann@example.com"}`)
	if l := b.ok("GET", "/v0/customers?email=ANN@example.com", "", ""); Int(l["count"]) != 1 {
		t.Fatal(Fingerprint(l))
	}
	base := "/v0/customers/" + Str(c["id"])
	ea := b.ok("POST", base+"/external_accounts", "5", `{"currency":"usd","account_type":"us","account_owner_name":"Ann","account":{"routing_number":"121000248","account_number":"1234561111"}}`)
	if ea["last_4"] != "1111" || strings.Contains(Fingerprint(ea), "1234561111") {
		t.Fatal(Fingerprint(ea))
	}
	b.ok("DELETE", base+"/external_accounts/"+Str(ea["id"]), "", "")
	b.no(400, "deactivated_external_account", "POST", "/v0/transfers", "6", strings.Replace(fromWallet, "ea_1", Str(ea["id"]), 1))
	b.ok("POST", base+"/wallets", "7", `{"chain":"solana"}`)
	if l := b.ok("GET", base+"/wallets", "", ""); len(Str(Map(List(l["data"])[0])["address"])) != 44 {
		t.Fatal(Fingerprint(l))
	}
	b.ok("POST", base+"/virtual_accounts", "8", `{"source":{"currency":"usd"},"destination":{"payment_rail":"base","currency":"usdc","address":"0xAA"}}`)
	if l := b.ok("GET", "/v0/prefunded_accounts", "", ""); len(List(l["data"])) != 1 {
		t.Fatal(Fingerprint(l))
	}
	b.paid("payout", 1)
	b.ok("POST", base+"/card_accounts/ca_1/withdrawals", "9", `{"amount":"5","currency":"usdc","destination":{"chain":"base","address":"0xAA"}}`)
	b.paid("payout", 2)
	for path, want := range map[string]string{
		"/v0/transfers":                       "POST /v0/transfers",
		"/v0/transfers/static_templates":      "POST /v0/transfers/static_templates",
		"/v0/customers/abc/wallets/def":       "POST /v0/customers/{id}/wallets/{id}",
		"/v0/liquidation_addresses/drains":    "POST /v0/liquidation_addresses/drains",
		"/v0/customers/a-1/transfers":         "POST /v0/customers/{id}/transfers",
		"/v0/customers/a/kyc_link":            "POST /v0/customers/{id}/kyc_link",
		"/v0/customers/a/virtual_accounts/b1": "POST /v0/customers/{id}/virtual_accounts/{id}",
	} {
		if got := (Bridge{}).Route("POST", path); got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
}

func TestBridgeWebhooks(t *testing.T) {
	b := newBench(t, desky{})
	b.ok("POST", "/v0/transfers", "k", fromWallet)
	got := []string{}
	for _, h := range b.w.Hooks {
		got = append(got, h.Type+"="+Str(h.Body["event_object_status"]))
	}
	const s = "transfer.updated.status_transitioned="
	if strings.Join(got, " ") != "transfer.created=funds_received "+s+"payment_submitted "+s+"payment_processed" {
		t.Fatal(got)
	}
	// The check of Bridge's guide, with the public key as the API hands it out.
	block, _ := pem.Decode([]byte(Str(b.ok("POST", "/v0/webhooks", "w", `{"url":"https://a.example","event_epoch":"webhook_creation"}`)["public_key"])))
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if n := pub.(*rsa.PublicKey).N.BitLen(); n != 2048 {
		t.Fatal(n)
	}
	body := []byte(`{"a":1}`)
	var ms int64
	var sig string
	if _, err := fmt.Sscanf(strings.Replace((Bridge{}).Sign("", body, "", b.now)["X-Webhook-Signature"], ",v0=", " ", 1), "t=%d %s", &ms, &sig); err != nil || ms != b.now.UnixMilli() {
		t.Fatal(err, ms)
	}
	raw, _ := base64.StdEncoding.DecodeString(sig)
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d.%s", ms, body)))
	digest = sha256.Sum256(digest[:])
	if err := rsa.VerifyPKCS1v15(pub.(*rsa.PublicKey), crypto.SHA256, digest[:], raw); err != nil {
		t.Fatal(err)
	}
	if bridgeKey().Validate() != nil {
		t.Fatal("not a sound key")
	}
}
