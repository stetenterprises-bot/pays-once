package sim

import (
	"net/http"
	"testing"
	"time"
)

func TestCustomGuards(t *testing.T) {
	now := time.Unix(1800000000, 0)
	w := NewWorld(func() time.Time { return now })
	c := &Custom{ID: "x", At: []string{"x.test"}, Source: "test", KeyHeader: "Idempotency-Key", KeyField: "ref", Routes: []Route{
		{Method: "POST", Path: "/pay", Kind: "payout", Amount: "amount", Currency: "=USD"},
		{Method: "POST", Path: "/quotes/{id}/execute", Kind: "payout", Once: "$path.id", Headers: map[string]string{"X-A": "b"}},
	}}
	post := func(path, key, ref string) *Response {
		b := map[string]any{"amount": "5"}
		if ref != "" {
			b["ref"] = ref
		}
		h := http.Header{}
		h.Set("Idempotency-Key", key)
		return c.Handle(w, &Request{Method: "POST", Path: path, Header: h, Body: b})
	}
	want := func(what string, n int) {
		t.Helper()
		if len(w.Ledger) != n {
			t.Fatalf("%s: %d payments, want %d", what, len(w.Ledger), n)
		}
	}
	post("/pay", "", "")
	post("/pay", "", "")
	want("no key", 2)
	post("/pay", "k", "r")
	post("/pay", "k", "r")
	want("same header", 3)
	post("/pay", "k2", "r")
	want("new header, same field", 3)
	if r := post("/quotes/q1/execute", "", ""); r.Header["X-A"] != "b" {
		t.Fatal("no header")
	}
	now = now.Add(400 * 24 * time.Hour)
	if r := post("/quotes/q1/execute", "", ""); r.Status != 409 {
		t.Fatalf("status %d", r.Status)
	}
	want("one quote, a year later", 4)
	post("/pay", "k", "r")
	want("the key has expired", 5)
}
