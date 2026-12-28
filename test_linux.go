package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/stetenterprises-bot/pays-once/sim"
)

const version = "0.1.0"

// Options are the few things a person can set.
type Options struct {
	Deep    int // histories with two faults
	Confirm int // how often a finding must repeat before it is reported
	Workers int
	Say     func(string, ...any)
}

type Finding struct {
	Verdict   string   `json:"verdict"`
	Title     string   `json:"title"`
	Summary   string   `json:"summary"`
	Timeline  []string `json:"timeline"`
	Payments  []string `json:"payments"`
	Diagnosis string   `json:"diagnosis"`
	Fix       Fix      `json:"fix"`
	Replay    *Replay  `json:"replay"`
	Confirmed string   `json:"confirmed"`
	Prompt    string   `json:"prompt"` // for a coding agent
	Seen      int      `json:"seen"`   // histories that showed the same defect
}

// Replay is a file that anyone can run again.
type Replay struct {
	Tool    string  `json:"tool"`
	Version string  `json:"version"`
	Project string  `json:"project"`
	Verdict string  `json:"verdict"`
	Group   string  `json:"group"`
	Allowed int     `json:"allowed"`
	Plan    Plan    `json:"plan"`
	Config  *Config `json:"config"`
	Norm    *Norm   `json:"norm"`
}

type Report struct {
	Tool      string         `json:"tool"`
	Version   string         `json:"version"`
	Project   string         `json:"project"`
	Commit    string         `json:"commit,omitempty"`
	Date      string         `json:"date"`
	Verdict   string         `json:"verdict"`
	Reason    string         `json:"reason,omitempty"`
	Clean     []string       `json:"clean"` // what the run without faults pays
	Histories int            `json:"histories"`
	Moments   int            `json:"moments"` // distinct points where the code was killed
	Coverage  map[string]int `json:"coverage"`
	Seconds   float64        `json:"seconds"`
	Findings  []*Finding     `json:"findings"`
	Notes     []string       `json:"notes,omitempty"`
	Log       string         `json:"log,omitempty"`
	Unknown   []string       `json:"hosts_without_a_stand_in,omitempty"`
}

type tried struct {
	plan Plan
	out  *Outcome
	bad  *Problem
}

func test(dir string, c *Config, opt Options) (*Report, error) {
	t0 := time.Now()
	r := &Report{Tool: "pays-once", Version: version, Project: c.Name, Date: time.Now().UTC().Format("2006-01-02"), Commit: commitOf(dir), Findings: []*Finding{}, Coverage: map[string]int{}}
	l, err := newLab(dir, c, opt.Workers)
	if err != nil {
		return nil, err
	}
	done := func(v, reason string) (*Report, error) {
		r.Verdict, r.Reason, r.Histories, r.Seconds = v, reason, l.Count, float64(int(time.Since(t0).Seconds()*10))/10
		return r, nil
	}

	// 1. Clean runs: what should be paid, and which moments exist.
	opt.Say("Clean runs, to learn what this code pays when nothing goes wrong")
	clean := []*Outcome{l.Run(Plan{}, true)}
	if clean[0].Error != "" {
		r.Log = clean[0].Log
		return done(NoVerdict, "The code could not be run: "+clean[0].Error)
	}
	norm := normOf(clean[0])
	r.Clean, r.Unknown = groupsOf(norm), clean[0].Unknown
	if norm.Total == 0 {
		r.Log = clean[0].Log
		why := "The clean run made no payment."
		if len(clean[0].Calls) == 0 {
			why += " No call reached a payment provider."
		} else {
			why += " Calls seen: " + strings.Join(callNames(clean[0]), ", ") + "."
		}
		if a := clean[0].Attempts; len(a) > 0 && !a[len(a)-1].OK {
			why += " The trigger ended with: " + a[len(a)-1].Status + ". " + clip(a[len(a)-1].Answer, 300)
		}
		return done(NoVerdict, why)
	}
	for _, o := range runMany(l, []Plan{{}, {}, {}}, true) {
		clean = append(clean, o)
		if o.Error != "" || !normOf(o).same(norm) {
			r.Log = o.Log
			return done(NoVerdict, "The clean run is not stable: the same run without faults paid differently. "+o.Error)
		}
	}

	// The clock can move past the key window of every provider this code uses, and by a month.
	window := time.Duration(0)
	for _, p := range sim.All {
		for _, x := range clean[0].Calls {
			if strings.HasPrefix(x.Name, p.Name()+" ") && p.KeyWindow() > window {
				window = p.KeyWindow()
			}
		}
	}
	jump := int64((window + time.Hour) / time.Second)
	twins := runMany(l, []Plan{{Jump: jump}, {Jump: jump}}, false)
	later := norm
	for _, o := range twins {
		if o.Error == "" {
			later = later.atLeast(normOf(o))
		}
	}
	normFor := func(p Plan) *Norm {
		if p.Jump != 0 {
			return later
		}
		return norm
	}

	seen := map[string][]*tried{}
	order := []string{}
	errorsSeen := map[string]int{}
	var all []*tried
	try := func(plans []Plan) {
		for i, o := range l.RunAll(plans) {
			t := &tried{plan: plans[i], out: o}
			if o.Error != "" {
				errorsSeen[strings.SplitN(o.Error, "\n", 2)[0]]++
			}
			t.bad = judge(normFor(plans[i]), o, c.Trigger, c.SaysPaid != "")
			all = append(all, t)
			if t.bad != nil {
				k := t.bad.cause(o)
				if seen[k] == nil {
					order = append(order, k)
				}
				seen[k] = append(seen[k], t)
			}
		}
	}

	// 2. One fault at every moment.
	plans, moments := single(clean, c, jump)
	r.Moments = moments
	for _, p := range plans {
		r.Coverage[planKind(p)]++
	}
	opt.Say("%d histories with one fault each, at %d different moments", len(plans), moments)
	try(plans)

	// 3. Two faults: the second one hits the recovery from the first.
	second := pairs(all, opt.Deep, jump)
	if len(second) > 0 {
		opt.Say("%d histories with two faults: the second hits the recovery", len(second))
		r.Coverage["two faults"] = len(second)
		try(second)
	}

	// 4. Nothing is reported that does not repeat.
	sort.SliceStable(order, func(i, j int) bool { return rank(seen[order[i]][0]) < rank(seen[order[j]][0]) })
	for _, k := range order {
		list := seen[k]
		sort.SliceStable(list, func(i, j int) bool { return rank(list[i]) < rank(list[j]) })
		kept := false
		for i := 0; i < len(list) && i < 4 && !kept; i++ {
			t := list[i]
			opt.Say("Checking a finding: the same history %d more times", opt.Confirm)
			ok := l.confirm(t.plan, opt.Confirm, func(o *Outcome) bool {
				b := judge(normFor(t.plan), o, c.Trigger, c.SaysPaid != "")
				return b != nil && b.cause(o) == k
			})
			if ok != opt.Confirm {
				continue
			}
			kept = true
			f := explain(dir, c, t, len(list))
			f.Confirmed = fmt.Sprintf("%d of %d", ok, opt.Confirm)
			g, allowed := t.bad.Missing, 0
			if t.bad.Extra != nil {
				g = t.bad.Extra.Group()
				allowed = normFor(t.plan).Groups[g]
			}
			f.Replay = &Replay{"pays-once", version, c.Name, f.Verdict, g, allowed, t.plan, c, normFor(t.plan)}
			f.Prompt = fixPrompt(c, f)
			r.Findings = append(r.Findings, f)
		}
		if !kept {
			r.Notes = append(r.Notes, fmt.Sprintf("Seen in %d histories but not every time it was repeated, so not reported as a finding: %s", len(list), k))
		}
	}
	for e, n := range errorsSeen {
		r.Notes = append(r.Notes, fmt.Sprintf("%d histories could not be completed: %s", n, e))
	}
	sort.Strings(r.Notes)
	sort.SliceStable(r.Findings, func(i, j int) bool { return severity(r.Findings[i].Verdict) < severity(r.Findings[j].Verdict) })
	failed := 0
	for _, n := range errorsSeen {
		failed += n
	}
	switch {
	case len(r.Findings) > 0:
		return done(r.Findings[0].Verdict, "")
	case failed*10 > len(all):
		r.Log = lastLog(all)
		return done(NoVerdict, fmt.Sprintf("%d of %d histories could not be completed", failed, len(all)))
	}
	return done(PaysOnce, "")
}

// confirm plays a history again and again and stops at the first time it does not show the defect. A history that a busy
// computer could not finish says nothing either way, so it is played once more.
func (l *Lab) confirm(p Plan, times int, bad func(*Outcome) bool) int {
	ok := 0
	for _, n := range []int{min(5, times), times - min(5, times)} {
		plans := make([]Plan, n)
		for i := range plans {
			plans[i] = p
		}
		for _, o := range l.RunAll(plans) {
			if o.Error != "" {
				o = l.Run(p, false)
			}
			if bad(o) {
				ok++
			}
		}
		if ok != min(5, times) {
			break
		}
	}
	return ok
}

func lastLog(all []*tried) string {
	for _, t := range all {
		if t.out.Error != "" {
			return t.out.Log
		}
	}
	return ""
}

func severity(v string) int {
	return map[string]int{PaysTwice: 0, PaysTwiceOnRepeat: 1, LosesPayment: 2}[v]
}

func runMany(l *Lab, plans []Plan, record bool) []*Outcome {
	out := make([]*Outcome, len(plans))
	ch := make(chan int)
	for i := range plans {
		go func() { out[i] = l.Run(plans[i], record); ch <- i }()
	}
	for range plans {
		<-ch
	}
	return out
}

func callNames(o *Outcome) []string {
	seen, out := map[string]bool{}, []string{}
	for _, c := range o.Calls {
		if !seen[c.Name] {
			seen[c.Name] = true
			out = append(out, c.Name)
		}
	}
	return out
}

// single lists every history with one fault.
func single(clean []*Outcome, c *Config, jump int64) ([]Plan, int) {
	plans := []Plan{}
	add := func(f Fault, jumps ...int64) {
		for _, j := range jumps {
			plans = append(plans, Plan{Faults: []Fault{f}, Jump: j})
		}
	}
	kills := map[string]bool{}
	seen := map[string]bool{}
	for _, o := range clean {
		paid := false
		since := map[string]int{} // the same write again and again, with no provider call between, is one moment
		for _, s := range o.Steps {
			if s.Kind == "call" {
				clear(since)
			} else if s.Kind == "effect" {
				if since[s.Name]++; since[s.Name] > 3 {
					continue
				}
			}
			id := fmt.Sprint(s.Kind, s.Name, s.N)
			switch s.Kind {
			case "call":
				if s.Name == "" {
					continue
				}
				if seen[id] {
					paid = paid || callAt(o, s).Paid > 0
					continue
				}
				seen[id] = true
				f := func(do string) Fault { return Fault{"call", s.Name, s.N, do} }
				kills["before "+id], kills["after "+id] = true, true
				post := !strings.Contains(s.Name, " GET ")
				if callAt(o, s).Paid > 0 {
					paid = true
					for _, do := range []string{doLoseAnswer, doKillAfter, do500Paid, doKill, doLoseCall, do500} {
						add(f(do), 0, jump)
					}
					add(f(do429), 0)
					if c.Trigger.Repeat != "never" && c.Trigger.HTTP != nil || c.Trigger.Webhook != nil {
						add(f(doHold), 0)
					}
				} else {
					add(f(doLoseAnswer), 0)
					add(f(do500), 0)
					add(f(doKill), 0)
					if post {
						add(f(doKillAfter), 0, jump)
					}
				}
			case "paid":
				paid = true
			case "effect":
				if seen[id] {
					continue
				}
				seen[id] = true
				kills[id] = true
				add(Fault{"effect", s.Name, s.N, doKill}, 0)
				if paid {
					add(Fault{"effect", s.Name, s.N, doKill}, jump)
				}
			}
		}
	}
	if c.Trigger.Repeat == "always" {
		plans = append(plans, Plan{Again: "after"}, Plan{Again: "together"}, Plan{Again: "after", Jump: jump}, Plan{Again: "after", Restart: true})
	}
	plans = append(plans, Plan{Restart: true})
	if clean[0].Hooks > 0 {
		plans = append(plans, Plan{Hooks: "twice"}, Plan{Hooks: "late", Restart: true}, Plan{Hooks: "late", Jump: jump})
	}
	return plans, len(kills)
}

func callAt(o *Outcome, s Step) Call {
	for _, c := range o.Calls {
		if c.Name == s.Name && c.N == s.N {
			return c
		}
	}
	return Call{}
}

// pairs adds a second fault to histories that recovered well: at a call that was made after the first fault.
func pairs(all []*tried, most int, jump int64) []Plan {
	out := []Plan{}
	seen := map[string]bool{}
	for _, t := range all {
		if t.bad != nil || t.out.Error != "" || len(t.plan.Faults) != 1 {
			continue
		}
		hit := false
		for _, s := range t.out.Steps {
			if s.Kind == "fault" {
				hit = true
				continue
			}
			if !hit || s.Kind != "call" || s.Name == "" || strings.Contains(s.Name, " GET ") {
				continue
			}
			for _, do := range []string{doLoseAnswer, doKillAfter} {
				p := Plan{Faults: []Fault{t.plan.Faults[0], {"call", s.Name, s.N, do}}, Jump: t.plan.Jump}
				b, _ := json.Marshal(p)
				if !seen[string(b)] {
					seen[string(b)] = true
					out = append(out, p)
				}
			}
		}
	}
	if len(out) > most {
		// Spread evenly instead of taking the first ones.
		kept := make([]Plan, 0, most)
		for i := 0; i < most; i++ {
			kept = append(kept, out[i*len(out)/most])
		}
		out = kept
	}
	return out
}

func planKind(p Plan) string {
	if len(p.Faults) > 0 {
		f := p.Faults[0]
		k := map[string]string{doKill: "killed", doKillAfter: "killed", doLoseAnswer: "answer lost", doLoseCall: "request lost", do500Paid: "error 500", do500: "error 500", do429: "error 429", doHold: "slow answer"}[f.Do]
		if p.Jump != 0 {
			k += ", then the clock jumps"
		}
		return k
	}
	return "repeats and restarts"
}

// rank puts the simplest and least arguable history first.
func rank(t *tried) int {
	r := 100 * len(t.plan.Faults)
	if t.plan.Jump != 0 {
		r += 20
	}
	for _, f := range t.plan.Faults {
		r += map[string]int{doLoseAnswer: 0, doKillAfter: 1, doKill: 2, doHold: 3, doLoseCall: 4, do500: 5, do429: 6, do500Paid: 7}[f.Do]
	}
	return r
}
