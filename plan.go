package main

// Fault is one thing that goes wrong, at one named moment. Names are stable, so a fault read from a file hits the same moment.
type Fault struct {
	On   string `json:"on"`   // "call": a provider call. "effect": a write the code is about to make
	Name string `json:"name"` // "stripe POST /v1/transfers", "write state/ledger.json", "postgres COMMIT"
	N    int    `json:"n"`    // which occurrence in the history, from 1
	Do   string `json:"do"`   // see faultWords
}

const (
	doKill       = "kill"         // the code dies just before this
	doKillAfter  = "kill-after"   // the provider acted; the code dies before it hears so
	doLoseAnswer = "lose-answer"  // the provider acted; the connection drops
	doLoseCall   = "lose-request" // the connection drops before the provider acts
	do500Paid    = "500-paid"     // the provider acted and answers 500
	do500        = "500"          // the provider did not act and answers 500
	do429        = "429"          // the provider did not act and answers 429
	doHold       = "hold"         // the answer is slow; the caller gives up and asks again meanwhile
)

// Plan is one history: what goes wrong, and how the world carries on.
type Plan struct {
	Faults []Fault `json:"faults,omitempty"`
	// Jump is how far the clock moves before the code comes back, in seconds.
	Jump int64 `json:"jump,omitempty"`
	// Again repeats the trigger: "after" (once more at the end), "together" (two at once).
	Again string `json:"again,omitempty"`
	// Restart restarts the code once although nothing went wrong.
	Restart bool `json:"restart,omitempty"`
	// Hooks says what happens to the provider's own webhooks: "" delivered once, "twice", "late" (after the jump or restart).
	Hooks string `json:"hooks,omitempty"`
}

// Call is one provider call as the stand-in saw it.
type Call struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	N      int    `json:"n"`
	Key    string `json:"key,omitempty"`
	Body   string `json:"body,omitempty"`
	Status int    `json:"status"`
	Fault  string `json:"fault,omitempty"`
	Paid   int    `json:"paid"` // payments this call made
	Round  int    `json:"round"`
	Unit   string `json:"unit,omitempty"`
}

// Step is one line of the timeline.
type Step struct {
	MS   int64  `json:"ms"`
	Kind string `json:"kind"` // start, trigger, answer, call, effect, fault, clock, tick, hook, exit
	Text string `json:"text"`
	Name string `json:"name,omitempty"`
	N    int    `json:"n,omitempty"`
}

// Attempt is one time the trigger was used.
type Attempt struct {
	OK     bool   `json:"ok"`
	Status string `json:"status"`
	Answer string `json:"answer"`
}
