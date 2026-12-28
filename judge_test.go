package main

import (
	"testing"

	"github.com/stetenterprises-bot/pays-once/sim"
)

func ledger(p ...sim.Payment) *Outcome {
	o := &Outcome{Attempts: []Attempt{{OK: true, Answer: "ok"}}}
	for i := range p {
		p[i].Call = i + 1
		o.Calls = append(o.Calls, Call{Index: i + 1, Name: "x"})
		o.Ledger = append(o.Ledger, &p[i])
	}
	return o
}

func TestJudge(t *testing.T) {
	pay := func(id, party, amount string) sim.Payment {
		return sim.Payment{ID: id, Provider: "x", Kind: "charge", Party: party, Amount: amount, Currency: "usd"}
	}
	back := func(id, of, amount string) sim.Payment {
		return sim.Payment{ID: id, Provider: "x", Kind: "refund", Party: "charge " + of, Amount: amount, Currency: "usd"}
	}
	void := func(p sim.Payment) sim.Payment { p.Void = true; return p }
	one := normOf(ledger(pay("a", "bob", "10.50")))
	for _, c := range []struct {
		name string
		norm *Norm
		out  *Outcome
		want string
	}{
		{"once", one, ledger(pay("a", "bob", "10.50")), ""},
		{"twice", one, ledger(pay("a", "bob", "10.50"), pay("b", "bob", "10.50")), PaysTwice},
		{"cancelled and sent again", one, ledger(void(pay("a", "bob", "10.50")), pay("b", "bob", "10.50")), ""},
		{"twice, then given back in full", one, ledger(pay("a", "bob", "10.50"), pay("b", "bob", "10.50"), back("r", "b", "10.50")), ""},
		{"twice, then almost given back", one, ledger(pay("a", "bob", "10.50"), pay("b", "bob", "10.50"), back("r", "b", "10.20")), PaysTwice},
		{"two equal ones are due", normOf(ledger(pay("a", "bob", "5"), pay("b", "bob", "5"))), ledger(pay("a", "bob", "5"), pay("b", "bob", "5")), ""},
		{"a second route", one, ledger(pay("a", "bob", "10.50"), sim.Payment{ID: "z", Provider: "y", Kind: "payout", Party: "bob@example.com", Amount: "10.50", Currency: "usd"}), PaysTwice},
		{"another amount instead", one, ledger(pay("a", "bob", "11")), ""},
	} {
		got := ""
		if p := judge(c.norm, c.out, Trigger{Repeat: "always"}, false); p != nil {
			got = p.Verdict
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
