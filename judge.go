package main

import (
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"

	"github.com/stetenterprises-bot/pays-once/sim"
)

const (
	PaysTwice         = "PAYS_TWICE"
	PaysTwiceOnRepeat = "PAYS_TWICE_ON_REPEAT"
	LosesPayment      = "LOSES_PAYMENT"
	PaysOnce          = "PAYS_ONCE"
	NoVerdict         = "NO_VERDICT"
)

// Norm is what a history without faults looks like.
type Norm struct {
	Groups map[string]int
	Fine   map[string]int // group and reference
	Total  int
	Refund bool
	Says   string
	Answer string
}

func standing(led []*sim.Payment, keepRefunds bool) []*sim.Payment {
	gone := map[string]bool{}
	if !keepRefunds {
		// A charge given back in full in the same history is no payment, and neither is the refund that did it.
		left := map[string]*big.Rat{} // PayPal and Coinbase count in 10.50, not in cents
		for _, p := range led {
			if p.Kind == "charge" && !p.Void {
				left["charge "+p.ID] = rat(p.Amount)
			}
		}
		for _, p := range led {
			if n, ok := left[p.Party]; ok && p.Kind == "refund" && !p.Void {
				n.Sub(n, rat(p.Amount))
			}
		}
		for _, p := range led {
			if n, ok := left[p.Party]; ok && n.Sign() == 0 && p.Kind == "refund" {
				gone[p.ID], gone[strings.TrimPrefix(p.Party, "charge ")] = true, true
			}
		}
	}
	out := []*sim.Payment{}
	for _, p := range led {
		if !p.Void && !gone[p.ID] {
			out = append(out, p)
		}
	}
	return out
}

func rat(s string) *big.Rat {
	if r, ok := new(big.Rat).SetString(s); ok {
		return r
	}
	return new(big.Rat)
}

func hasRefund(led []*sim.Payment) bool {
	for _, p := range led {
		if p.Kind == "refund" {
			return true
		}
	}
	return false
}

func normOf(o *Outcome) *Norm {
	n := &Norm{Groups: map[string]int{}, Fine: map[string]int{}, Refund: hasRefund(o.Ledger), Says: o.SaysPaid}
	for _, p := range standing(o.Ledger, n.Refund) {
		n.Groups[p.Group()]++
		n.Fine[p.Group()+" | "+p.Meta]++
		n.Total++
	}
	if len(o.Attempts) > 0 {
		n.Answer = o.Attempts[len(o.Attempts)-1].Answer
	}
	return n
}

// atLeast raises n to what another clean history shows, for example one in which a month has passed.
func (n *Norm) atLeast(m *Norm) *Norm {
	out := &Norm{Groups: map[string]int{}, Fine: map[string]int{}, Refund: n.Refund || m.Refund, Says: n.Says, Answer: n.Answer}
	for _, x := range []*Norm{n, m} {
		for k, v := range x.Groups {
			out.Groups[k] = max(out.Groups[k], v)
		}
		for k, v := range x.Fine {
			out.Fine[k] = max(out.Fine[k], v)
		}
	}
	for _, v := range out.Groups {
		out.Total += v
	}
	return out
}

func (n *Norm) same(m *Norm) bool {
	return fmt.Sprint(n.Groups) == fmt.Sprint(m.Groups)
}

// Problem is what is wrong with one history.
type Problem struct {
	Verdict string
	First   *sim.Payment // the payment that should stand alone
	Extra   *sim.Payment // the one too many
	Missing string       // the group that lacks a payment
}

func judge(n *Norm, o *Outcome, trigger Trigger, saysPaid bool) *Problem {
	if o.Error != "" {
		return nil
	}
	led := standing(o.Ledger, n.Refund)
	by, fine := map[string][]*sim.Payment{}, map[string][]*sim.Payment{}
	for _, p := range led {
		by[p.Group()] = append(by[p.Group()], p)
		fine[p.Group()+" | "+p.Meta] = append(fine[p.Group()+" | "+p.Meta], p)
	}
	var twice *Problem
	consider := func(list []*sim.Payment, allowed int) {
		if allowed > 0 && len(list) > allowed {
			first, extra := list[allowed-1], list[allowed]
			if p := pair(list, allowed); p != nil {
				first, extra = p[0], p[1]
			}
			if twice == nil || extra.Call < twice.Extra.Call {
				twice = &Problem{First: first, Extra: extra}
			}
		}
	}
	for g, list := range by {
		consider(list, n.Groups[g])
	}
	if twice == nil {
		for g, list := range fine {
			consider(list, n.Fine[g])
		}
	}
	missing := ""
	for g, v := range n.Groups {
		if len(by[g]) < v {
			missing = g
		}
	}
	if twice == nil && missing == "" && len(led) > n.Total {
		// Everything that should be paid is paid, and something else besides: a second route or a second provider.
		for _, p := range led {
			if n.Groups[p.Group()] == 0 {
				first := led[0]
				if first == p {
					first = led[1]
				}
				if first.Call > p.Call {
					first, p = p, first
				}
				twice = &Problem{First: first, Extra: p}
				break
			}
		}
	}
	if twice != nil {
		twice.Verdict = PaysTwice
		if trigger.Repeat != "always" && asksBefore(o, twice.Extra.Call) > 1 {
			twice.Verdict = PaysTwiceOnRepeat
		}
		return twice
	}
	if missing != "" && believesPaid(n, o, saysPaid) {
		return &Problem{Verdict: LosesPayment, Missing: missing}
	}
	return nil
}

// pair picks two payments with the same reference, when there are such.
func pair(list []*sim.Payment, allowed int) []*sim.Payment {
	seen := map[string][]*sim.Payment{}
	for _, p := range list {
		seen[p.Meta] = append(seen[p.Meta], p)
		if len(seen[p.Meta]) > 1 && len(list)/len(seen) > allowed/max(1, len(seen)) {
			return seen[p.Meta][len(seen[p.Meta])-2:]
		}
	}
	return nil
}

func asksBefore(o *Outcome, call int) int {
	n, calls := 0, 0
	for _, s := range o.Steps {
		if s.Kind == "trigger" {
			n++
		}
		if s.Kind == "paid" {
			calls++
			if id := lastIn(s.Text); id != "" {
				for _, p := range o.Ledger {
					if p.ID == id && p.Call == call {
						return n
					}
				}
			}
		}
	}
	return n
}

func lastIn(s string) string {
	i := strings.LastIndexByte(s, '(')
	if i < 0 {
		return ""
	}
	return strings.TrimSuffix(s[i+1:], ")")
}

var paidWord = regexp.MustCompile(`(?i)\b(paid|success|succeeded|successful|successfully|complete|completed|sent|transferred|refunded|charged)\b`)

// believesPaid is strict, because many correct programs park an unclear payment for a person and still answer politely.
// Either the project tells how many payments it believes it made, or it gives the very answer, in words that say "paid",
// that it gives when the payment is really made.
func believesPaid(n *Norm, o *Outcome, saysPaid bool) bool {
	if saysPaid {
		return n.Says != "" && n.Says != "0" && o.SaysPaid == n.Says
	}
	if len(o.Attempts) == 0 {
		return false
	}
	a := o.Attempts[len(o.Attempts)-1]
	return a.OK && a.Answer != "" && plain(a.Answer) == plain(n.Answer) && paidWord.MatchString(a.Answer)
}

// cause groups histories that show the same defect.
func (p *Problem) cause(o *Outcome) string {
	if p.Verdict == LosesPayment {
		return p.Verdict + " " + p.Missing
	}
	return strings.Join([]string{p.Verdict, callName(o, p.First.Call), callName(o, p.Extra.Call), p.Extra.Kind, keyStory(p)}, " / ")
}

func callName(o *Outcome, i int) string {
	if i < 1 || i > len(o.Calls) {
		return "?"
	}
	return o.Calls[i-1].Name
}

func keyStory(p *Problem) string {
	switch {
	case p.First.Key == "" && p.Extra.Key == "":
		return "no key"
	case p.First.Key == p.Extra.Key:
		return "same key"
	case p.First.Provider != p.Extra.Provider:
		return "another provider"
	case p.Extra.Key == "" || p.First.Key == "":
		return "one without a key"
	}
	return "new key"
}

func groupsOf(n *Norm) []string {
	out := []string{}
	for g, v := range n.Groups {
		f := strings.Split(g, " | ")
		out = append(out, fmt.Sprintf("%d %s of %s %s to %s through %s", v, f[1], f[3], strings.ToUpper(f[4]), f[2], f[0]))
	}
	sort.Strings(out)
	return out
}
