package main

import (
	"fmt"
	"os/exec"
	"strings"
)

// Fix is what to change.
type Fix struct {
	Rule  string `json:"rule"`
	Steps string `json:"steps"`
	Code  string `json:"code,omitempty"`
	Where string `json:"where,omitempty"`
}

func commitOf(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	c := strings.TrimSpace(string(out))
	if s, err := exec.Command("git", "-C", dir, "status", "--porcelain", "--", dir).Output(); err == nil && len(strings.TrimSpace(string(s))) > 0 {
		c += " with local changes"
	}
	return c
}

func timeline(o *Outcome) []string {
	out := []string{}
	for _, s := range o.Steps {
		if s.Kind == "effect" {
			continue
		}
		out = append(out, s.Text)
	}
	return out
}

func explain(dir string, c *Config, t *tried, seen int) *Finding {
	p, o := t.bad, t.out
	f := &Finding{Verdict: p.Verdict, Timeline: timeline(o), Seen: seen}
	for _, x := range o.Ledger {
		k := "no key"
		if x.Key != "" {
			k = "key " + x.Key
		}
		gone := ""
		if x.Void {
			gone = ", cancelled"
		}
		f.Payments = append(f.Payments, fmt.Sprintf("%s %s %s to %s (%s, %s%s)", x.Kind, x.Amount, strings.ToUpper(x.Currency), x.Party, x.ID, k, gone))
	}
	if p.Verdict == LosesPayment {
		f.Title = "Says it paid, but no payment was made"
		f.Diagnosis = "The code recorded the payment as made, or reported success, before it knew that the provider had made it. After the fault nothing looked again."
		f.Fix = Fix{Rule: "Record the payment as paid only after the provider has confirmed it.", Steps: "Write the row as \"sending\" before the call, with the idempotency key you will use. Set \"paid\" only from the provider's answer or its webhook. When the code starts, look for rows still in \"sending\" and ask again with the stored key."}
		f.Summary = "The code says the payment was made. The provider has no such payment."
		return f
	}
	a, b := p.First, p.Extra
	what := fmt.Sprintf("%s %s", a.Amount, strings.ToUpper(a.Currency))
	f.Title = fmt.Sprintf("Two %ss of %s to %s", a.Kind, what, a.Party)
	if a.Provider != b.Provider || a.Kind != b.Kind {
		f.Title = fmt.Sprintf("Paid by %s (%s) and again by %s (%s)", a.Provider, a.Kind, b.Provider, b.Kind)
	}
	who := "The code itself sent the second one."
	switch {
	case p.Verdict == PaysTwiceOnRepeat:
		who = "The second one came when the caller repeated the same request after getting no good answer."
	case asksBefore(o, b.Call) > 1:
		who = "The second one came when the same event was delivered again, which its sender is documented to do."
	}
	key := ""
	story := keyStory(p)
	field := map[string]string{"stripe": "Idempotency-Key", "bridge": "Idempotency-Key", "paypal": "PayPal-Request-Id", "coinbase": "idem"}[b.Provider]
	if field == "" {
		field = "Idempotency-Key"
	}
	switch story {
	case "no key":
		key = "Neither request carried an idempotency key, so the provider could not tell that the second one was a repeat."
		f.Fix = Fix{Rule: "Send a key that stays the same for the same payment.", Steps: "Take the key from the order, invoice or payout id that this payment belongs to, never from the time or a random number, and send it with every attempt. Providers forget keys after a while, so before asking again after a long pause, look the payment up by its reference first."}
	case "new key":
		key = fmt.Sprintf("The two requests carried different idempotency keys (%s and %s), so the provider saw two payments.", clip(a.Key, 48), clip(b.Key, 48))
		f.Fix = Fix{Rule: "Keep the first key and use it again.", Steps: "The key is made anew for each attempt or each start. Make it once per payment, from the order or payout id, or save it before the first request, and read it back for every retry."}
	case "same key":
		key = "Both requests carried the same key, but the second came after the provider had forgotten it."
		f.Fix = Fix{Rule: "A key protects only as long as the provider remembers it.", Steps: "Save the time of the first request beside the key. Once the provider's window has passed, do not send again: look the payment up by its reference, and hold it for a person when the provider cannot say."}
	case "one without a key":
		key = "One of the two requests carried no idempotency key, so the provider could not match them."
		f.Fix = Fix{Rule: "Send the same key on every path that can make this payment.", Steps: "Use one function to make the payment, and let the first attempt, the retry and the recovery job all call it with the key taken from the payment's own id."}
	case "another provider":
		key = "After an unclear answer from the first provider the code used a second one. A key cannot protect across providers."
		f.Fix = Fix{Rule: "Never switch provider while the first answer is unknown.", Steps: "Fall back only when the first provider clearly refused. A timeout, a dropped connection or a 500 means the payment may exist: ask the first provider before using the second."}
	}
	f.Summary = who
	f.Diagnosis = who + " " + key
	f.Fix.Where, f.Fix.Code = locate(dir, b.Provider, b.Kind, field)
	if story == "same key" || story == "another provider" {
		f.Fix.Code = "" // a key would not help here
	}
	if story == "same key" {
		f.Title += ", when the repeat comes after the key has expired"
	}
	return f
}
