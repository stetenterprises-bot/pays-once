package sim

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Transactions as viem and @solana/kit write them.
const (
	cbTo      = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	txEth     = "0x02e401808080809470997970c51812dc3a010c7d01b50e0d17dc79c887b1a2bc2ec5000080c0"
	txNonce   = "0x02e401078080809470997970c51812dc3a010c7d01b50e0d17dc79c887b1a2bc2ec5000080c0"
	txUSDC    = "0x02f862018080808094833589fcd6edb6e08f4c7c32d4f71b54bda0291380b844a9059cbb00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8000000000000000000000000000000000000000000000000000000000016e360c0"
	txApprove = "0x02f862018080808094833589fcd6edb6e08f4c7c32d4f71b54bda0291380b844095ea7b300000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8000000000000000000000000000000000000000000000000000000000016e360c0"
	txOld     = "0xe703018252089470997970c51812dc3a010c7d01b50e0d17dc79c8880de0b6b3a764000080018080"
	solEmpty  = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACAAQABA+pKbGPinFIKvvVQexMuxfmVR3auvr57kkIe6mkURtIsfowIh2C/3h3dzzLBfyCbgkLuUqrxMfrNiNDqLG0LBvIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAQICAAEMAgAAAEB4fQEAAAAAAA=="
	solFixed  = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACAAQABA+pKbGPinFIKvvVQexMuxfmVR3auvr57kkIe6mkURtIsfowIh2C/3h3dzzLBfyCbgkLuUqrxMfrNiNDqLG0LBvIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAMxJDpKM0uOHO7ND/JXaMxecpg9Nv0bCw26RKZ1V1Oa5AQICAAEMAgAAAEB4fQEAAAAAAA=="
)

func cdp(t *testing.T) *desk { return newDesk(t, Coinbase{}, "api.cdp.coinbase.com") }

func TestCoinbaseEvmSend(t *testing.T) {
	d := cdp(t)
	path := "/platform/v2/evm/accounts/0xAbC/send/transaction"
	send := func(key, tx string) (int, map[string]any) {
		return d.call("POST", path, key, fmt.Sprintf(`{"network":"base","transaction":%q}`, tx))
	}
	s, one := send("X-Idempotency-Key: k", txUSDC)
	d.want(200, s, one, 1)
	if g := d.w.Ledger[0].Group(); g != "coinbase | transfer | "+strings.ToLower(cbTo)+" | 1.5 | usdc" {
		t.Fatal(g)
	}
	s, two := send("X-Idempotency-Key: k", txUSDC)
	d.want(200, s, two, 1)
	if one["transactionHash"] != two["transactionHash"] || len(Str(one["transactionHash"])) != 66 {
		t.Fatal(two)
	}
	s, b := send("X-Idempotency-Key: k", txEth)
	d.want(422, s, b, 1)
	if b["errorType"] != "idempotency_error" {
		t.Fatal(b)
	}
	d.now = d.now.Add(25 * time.Hour)
	s, b = send("X-Idempotency-Key: k", txUSDC)
	d.want(200, s, b, 2)
	send("", txEth) // no key and no nonce: each request pays
	s, b = send("", txEth)
	d.want(200, s, b, 4)
	if p := d.w.Ledger[3]; p.Amount != "0.05" || p.Currency != "eth" {
		t.Fatal(p)
	}
	_, one = send("", txNonce) // with a nonce the chain takes it once
	s, two = send("X-Idempotency-Key: another", txNonce)
	d.want(200, s, two, 5)
	if one["transactionHash"] != two["transactionHash"] {
		t.Fatal(two)
	}
	s, b = send("", txApprove) // an approval pays nobody
	d.want(200, s, b, 5)
	s, b = send("", "0x1234")
	d.want(400, s, b, 5)
	if b["errorType"] != "malformed_transaction" {
		t.Fatal(b)
	}
	s, b = d.call("POST", "/platform/v2/embedded-wallet-api/end-users/u1/evm/0xabc/send/usdc", "", `{"to":"`+cbTo+`","amount":"1.50","network":"base"}`)
	d.want(200, s, b, 6)
	if d.w.Ledger[5].Group() != d.w.Ledger[0].Group() {
		t.Fatal(d.w.Ledger[5].Group())
	}
}

func TestCoinbaseReadsOldTransactions(t *testing.T) {
	tx, err := readTx(txOld)
	if err != nil || tx.to != cbTo || tx.nonce != 3 {
		t.Fatal(tx, err)
	}
	if party, amount, coin, pays := tx.moves("polygon"); party != cbTo || amount != "1" || coin != "pol" || !pays {
		t.Fatal(party, amount, coin)
	}
	for i := 0; i < len(txUSDC); i += 2 { // a cut transaction is refused, never a crash
		_, _ = readTx(txUSDC[:i])
		_, _, _ = readSolana(solEmpty[:i/4*4])
	}
}

func TestCoinbaseSolanaSend(t *testing.T) {
	d := cdp(t)
	send := func(tx string) (int, map[string]any) {
		return d.call("POST", "/platform/v2/solana/accounts/send/transaction", "", fmt.Sprintf(`{"network":"solana","transaction":%q}`, tx))
	}
	send(solEmpty)
	s, b := send(solEmpty)
	d.want(200, s, b, 2)
	if g := d.w.Ledger[0].Group(); g != "coinbase | transfer | 9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM | 0.025 | sol" {
		t.Fatal(g)
	}
	send(solFixed)
	s, b = send(solFixed)
	d.want(200, s, b, 3)
}

func TestCoinbaseUserOperation(t *testing.T) {
	d := cdp(t)
	path := "/platform/v2/evm/smart-accounts/0xsmart/user-operations"
	body := `{"network":"base","calls":[{"to":"` + cbTo + `","value":"50000000000000000","data":"0x"}]}`
	s, op := d.call("POST", path, "", body)
	d.want(201, s, op, 0)
	send := path + "/" + Str(op["userOpHash"]) + "/send"
	d.call("POST", send, "", `{"signature":"0x11"}`)
	s, op = d.call("POST", send, "", `{"signature":"0x11"}`)
	d.want(200, s, op, 1)
	if op["status"] != "broadcast" {
		t.Fatal(op)
	}
	if _, op = d.call("GET", path+"/"+Str(op["userOpHash"]), "", ""); op["status"] != "complete" || op["transactionHash"] == nil {
		t.Fatal(op)
	}
	d.call("POST", path+"/prepare-and-send", "", body)
	s, op = d.call("POST", path+"/prepare-and-send", "", body)
	d.want(200, s, op, 3)
}

const cbTransfer = `{"source":{"accountId":"account_1","asset":"usd"},"target":{"address":"0xAA","network":"base","asset":"usdc"},"amount":"100.00","asset":"usdc","execute":%v,"metadata":{"order":"42"}}`

func TestCoinbaseTransfers(t *testing.T) {
	d := cdp(t)
	s, b := d.call("POST", "/platform/v2/transfers", "", fmt.Sprintf(cbTransfer, false))
	d.want(200, s, b, 0)
	if b["status"] != "quoted" {
		t.Fatal(b)
	}
	run := "/platform/v2/transfers/" + Str(b["transferId"]) + "/execute"
	d.call("POST", run, "", "")
	s, b = d.call("POST", run, "X-Idempotency-Key: z", "")
	d.want(200, s, b, 1)
	if p := d.w.Ledger[0]; p.Group() != "coinbase | transfer | 0xaa | 100 | usdc" || p.Meta != "order=42" {
		t.Fatal(p)
	}
	// A quote that has run out moves nothing.
	_, b = d.call("POST", "/platform/v2/transfers", "", fmt.Sprintf(cbTransfer, false))
	d.now = d.now.Add(time.Hour)
	s, b = d.call("POST", "/platform/v2/transfers/"+Str(b["transferId"])+"/execute", "", "")
	d.want(422, s, b, 1)
	s, b = d.call("POST", "/platform/v2/transfers", "", strings.Replace(fmt.Sprintf(cbTransfer, true), `"execute"`, `"validateOnly":true,"execute"`, 1))
	d.want(200, s, b, 1)
	d.call("POST", "/platform/v2/transfers", "", fmt.Sprintf(cbTransfer, true))
	s, b = d.call("POST", "/platform/v2/transfers", "", fmt.Sprintf(cbTransfer, true))
	d.want(200, s, b, 3)
	if _, b = d.call("GET", "/platform/v2/transfers?targetAddress=0xaa&status=processing", "", ""); len(List(b["transfers"])) != 3 {
		t.Fatal(b)
	}
	if _, b = d.call("GET", "/platform/v2/transfers?targetAddress=0xbb", "", ""); len(List(b["transfers"])) != 0 {
		t.Fatal(b)
	}
	d.call("POST", "/platform/v2/transfers/transfer_unseen/execute", "", "")
	s, b = d.call("POST", "/platform/v2/transfers/transfer_unseen/execute", "", "")
	d.want(200, s, b, 4)
}

func TestCoinbaseDisbursementsAndSessions(t *testing.T) {
	d := cdp(t)
	body := `{"source":{"accountId":"a","asset":"usdc"},"target":{"coinbaseUserId":"u1"},"amount":"5","asset":"usdc","externalReferenceId":"r1"}`
	d.call("POST", "/platform/v2/disbursements", "X-Idempotency-Key: 1", body)
	s, b := d.call("POST", "/platform/v2/disbursements", "X-Idempotency-Key: 1", body)
	d.want(200, s, b, 1)
	if _, b = d.call("GET", "/platform/v2/disbursements?externalReferenceId=r1", "", ""); len(List(b["disbursements"])) != 1 {
		t.Fatal(b)
	}
	_, b = d.call("POST", "/platform/v2/payment-sessions", "", `{"amount":"10.00","asset":"usdc","target":{"address":"0x1"}}`)
	path := "/platform/v2/payment-sessions/" + Str(b["paymentSessionId"])
	d.call("POST", path+"/captures", "", `{"amount":"4","finalCapture":false}`)
	d.call("POST", path+"/captures", "", `{"amount":"4","finalCapture":false}`)
	s, b = d.call("POST", path+"/captures", "", `{"amount":"4","finalCapture":false}`)
	d.want(422, s, b, 3)
	d.call("POST", path+"/refunds", "", `{"source":{}}`)
	s, b = d.call("POST", path+"/refunds", "", `{"source":{}}`)
	d.want(422, s, b, 4)
	if p := d.w.Ledger[3]; p.Amount != "8" || p.Kind != "refund" {
		t.Fatal(p)
	}
	d.call("POST", "/platform/v2/payment-sessions/unseen/refunds", "", `{"amount":"2"}`)
	s, b = d.call("POST", "/platform/v2/payment-sessions/unseen/refunds", "", `{"amount":"2"}`)
	d.want(422, s, b, 5)
}

func TestCoinbaseX402SettlesOnce(t *testing.T) {
	d := cdp(t)
	body := `{"x402Version":1,"paymentPayload":{"network":"base","payload":{"signature":"0x","authorization":{"from":"0xF","to":"0xE","value":"10000","nonce":"0x01"}}},"paymentRequirements":{"network":"base","payTo":"0xE","asset":"0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913","maxAmountRequired":"10000"}}`
	_, b := d.call("POST", "/platform/v2/x402/settle", "", body)
	if b["success"] != true {
		t.Fatal(b)
	}
	s, b := d.call("POST", "/platform/v2/x402/settle", "", body)
	d.want(200, s, b, 1)
	if b["success"] != false || d.w.Ledger[0].Amount != "0.01" {
		t.Fatal(b)
	}
}

func TestCoinbaseAccounts(t *testing.T) {
	d := cdp(t)
	s, a := d.call("POST", "/platform/v2/evm/accounts", "", `{"name":"payer"}`)
	if s != 201 {
		t.Fatal(a)
	}
	if s, _ = d.call("POST", "/platform/v2/evm/accounts", "", `{"name":"payer"}`); s != 409 {
		t.Fatal(s)
	}
	if _, b := d.call("GET", "/platform/v2/evm/accounts/by-name/payer", "", ""); b["address"] != a["address"] {
		t.Fatal(b)
	}
	if _, b := d.call("GET", "/platform/v2/evm/accounts", "", ""); len(List(b["accounts"])) != 1 {
		t.Fatal(b)
	}
	_, b := d.call("POST", "/platform/v2/solana/accounts", "", `{}`)
	if n := len(Str(b["address"])); n < 43 || n > 44 {
		t.Fatal(b)
	}
	if got := checksum(strings.ToLower(cbTo)); got != cbTo {
		t.Fatal(got)
	}
	if got := keyAddress("0x034f355bdcb7cc0af728ef3cceb9615d90684bb5b2ca5f859ab0f0b704075871aa", ""); got != "0x19E7E376E7C213B7E7e7e46cc70A5dD086DAff2A" {
		t.Fatal(got)
	}
}

func TestCoinbaseOlderWallets(t *testing.T) {
	d := cdp(t)
	_, b := d.call("POST", "/platform/v1/wallets", "", `{"wallet":{"network_id":"base-sepolia","use_server_signer":false}}`)
	wallet := "/platform/v1/wallets/" + Str(b["id"])
	_, b = d.call("POST", wallet+"/addresses", "", `{"public_key":"0x034f355bdcb7cc0af728ef3cceb9615d90684bb5b2ca5f859ab0f0b704075871aa"}`)
	path := wallet + "/addresses/" + Str(b["address_id"]) + "/transfers"
	s, b := d.call("POST", path, "", `{"amount":"2500000","network_id":"base-sepolia","asset_id":"usdc","destination":"`+cbTo+`"}`)
	d.want(200, s, b, 0)
	path += "/" + Str(b["transfer_id"])
	d.call("POST", path+"/broadcast", "", `{"signed_payload":"00"}`)
	s, b = d.call("POST", path+"/broadcast", "", `{"signed_payload":"00"}`)
	d.want(200, s, b, 1)
	if p := d.w.Ledger[0]; p.Amount != "2.5" || p.Currency != "usdc" {
		t.Fatal(p)
	}
	if _, b = d.call("GET", path, "", ""); Map(b["transaction"])["status"] != "complete" {
		t.Fatal(b)
	}
}

func TestCoinbaseNode(t *testing.T) {
	d := cdp(t)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":[%q]}`, txEth)
	_, one := d.call("POST", "/rpc/v1/base/key", "", body)
	s, two := d.call("POST", "/rpc/v1/base/key", "", body)
	d.want(200, s, two, 1)
	if one["result"] != two["result"] {
		t.Fatal(two)
	}
	_, b := d.call("POST", "/rpc/v1/base/key", "", `[{"jsonrpc":"2.0","id":2,"method":"eth_getTransactionReceipt","params":["`+Str(one["result"])+`"]}]`)
	if Map(Map(List(b["_"])[0])["result"])["status"] != "0x1" {
		t.Fatal(b)
	}
}

func TestCoinbaseAppSend(t *testing.T) {
	d := newDesk(t, Coinbase{}, "api.coinbase.com")
	path := "/v2/accounts/acc/transactions"
	body := `{"type":"send","to":"1AUJ8z5RuHkTPQ1eikyfUUetzGmdwLGkpT","amount":"%s","currency":"BTC"%s}`
	s, one := d.call("POST", path, "", fmt.Sprintf(body, "0.10", `,"idem":"x"`))
	d.want(201, s, one, 1)
	if Map(Map(one["data"])["amount"])["amount"] != "-0.10" || d.w.Ledger[0].Amount != "0.1" {
		t.Fatal(one)
	}
	d.now = d.now.Add(400 * 24 * time.Hour) // `idem` has no end, and holds for any body
	s, two := d.call("POST", path, "", fmt.Sprintf(body, "0.2", `,"idem":"x"`))
	d.want(201, s, two, 1)
	if Map(one["data"])["id"] != Map(two["data"])["id"] {
		t.Fatal(two)
	}
	s, two = d.call("POST", path, "", fmt.Sprintf(body, "0.1", ""))
	d.want(201, s, two, 2)
	if _, b := d.call("GET", path+"/"+Str(Map(two["data"])["id"]), "", ""); Map(b["data"])["status"] != "completed" {
		t.Fatal(b)
	}
	if _, b := d.call("GET", path, "", ""); len(List(b["data"])) != 2 {
		t.Fatal(b)
	}
	s, b := d.call("POST", path, "", `{"type":"send","to":"a","amount":"1"}`)
	d.want(400, s, b, 2)
	s, b = d.call("POST", "/v2/accounts/acc/withdrawals", "", `{"amount":"10","currency":"USD","payment_method":"bank"}`)
	d.want(201, s, b, 2)
	commit := "/v2/accounts/acc/withdrawals/" + Str(Map(b["data"])["id"]) + "/commit"
	d.call("POST", commit, "", "")
	s, b = d.call("POST", commit, "", "")
	d.want(200, s, b, 3)
}

func TestCoinbaseCommerce(t *testing.T) {
	d := newDesk(t, Coinbase{}, "api.commerce.coinbase.com")
	d.call("POST", "/charges", "", `{"name":"n","pricing_type":"fixed_price","local_price":{"amount":"1","currency":"USD"}}`)
	s, b := d.call("POST", "/charges", "", `{"name":"n","pricing_type":"fixed_price","local_price":{"amount":"1","currency":"USD"}}`)
	d.want(201, s, b, 0) // a second page to pay on is not a second payment
	c := Map(b["data"])
	if _, b = d.call("GET", "/charges/"+Str(c["code"]), "", ""); Map(b["data"])["id"] != c["id"] {
		t.Fatal(b)
	}
	if _, b = d.call("GET", "/charges", "", ""); len(List(b["data"])) != 2 {
		t.Fatal(b)
	}
	if h := d.w.Hooks[0]; h.Type != "charge:created" || Map(h.Body["event"])["type"] != "charge:created" {
		t.Fatal(h)
	}
}

func TestCoinbaseSignatures(t *testing.T) {
	h := Coinbase{}.Sign("s", []byte("{}"), "", time.Unix(1700000000, 0))
	mac := func(text string) string {
		m := hmac.New(sha256.New, []byte("s"))
		m.Write([]byte(text))
		return hex.EncodeToString(m.Sum(nil))
	}
	if h["X-Cc-Webhook-Signature"] != mac("{}") || h["X-Webhook-Signature"] != "t=1700000000,h=content-type,v1="+mac("1700000000.content-type.application/json.{}") {
		t.Fatal(h)
	}
}

func TestCoinbaseRoute(t *testing.T) {
	for path, want := range map[string]string{
		"/platform/v2/evm/accounts/0xAb/send/transaction":          "/platform/v2/evm/accounts/{id}/send/transaction",
		"/platform/v2/evm/accounts/by-name/transfers":              "/platform/v2/evm/accounts/by-name/{id}",
		"/platform/v2/transfers/transfer_1/execute":                "/platform/v2/transfers/{id}/execute",
		"/v2/accounts/BTC/transactions":                            "/v2/accounts/{id}/transactions",
		"/platform/v1/wallets/w/addresses/a/transfers/t":           "/platform/v1/wallets/{id}/addresses/{id}/transfers/{id}",
		"/platform/v2/evm/smart-accounts/a/user-operations/h/send": "/platform/v2/evm/smart-accounts/{id}/user-operations/{id}/send",
		"/charges/ABCD": "/charges/{id}",
	} {
		if got := (Coinbase{}).Route("POST", path); got != "POST "+want {
			t.Error(got)
		}
	}
	b := Map(Coinbase{}.Failure(500))
	if b["errorType"] != "internal_server_error" || len(List(b["errors"])) != 1 {
		t.Error(b)
	}
}
