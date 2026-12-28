package main

import (
	"fmt"
	"html"
	"strings"
)

// badgeSVG says what was tested and when, never more.
func badgeSVG(r *Report) string {
	commit := ""
	if len(r.Commit) >= 7 {
		commit = " at " + r.Commit[:7]
	}
	label := html.EscapeString(fmt.Sprintf("Pays once: %s%s passed the SET Crash Test %s on %s, in %d histories. Not a guarantee.", r.Project, commit, r.Version, r.Date, r.Histories))
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="186" height="20" role="img" aria-label="%s"><title>%s</title><rect width="186" height="20" rx="3" fill="#06222e"/><path d="M76 0h107a3 3 0 0 1 3 3v14a3 3 0 0 1-3 3H76z" fill="#dff1f7"/><g font-family="Verdana,Geneva,DejaVu Sans,sans-serif" font-size="11"><text x="8" y="14" fill="#fff" textLength="60">Pays once</text><text x="84" y="14" fill="#06222e" textLength="94">tested %s</text></g></svg>
`, label, label, html.EscapeString(r.Date))
}

// fixPrompt is a task for a coding agent: the defect, the evidence, and a check it can run by itself.
func fixPrompt(c *Config, f *Finding) string {
	var b strings.Builder
	p := func(s string, a ...any) { fmt.Fprintf(&b, s+"\n", a...) }
	p("# Fix: %s\n", f.Title)
	p("The crash test `pays-once` ran this project against a stand-in for the payment provider and found a history that goes wrong every time it is repeated (%s).\n", f.Confirmed)
	p("%s\n", f.Diagnosis)
	p("## What happens\n")
	for i, s := range f.Timeline {
		p("%d. %s", i+1, s)
	}
	p("\nPayments at the provider in the end:\n")
	for _, s := range f.Payments {
		p("- %s", s)
	}
	p("\n## What to change\n")
	p("%s %s", f.Fix.Rule, f.Fix.Steps)
	if f.Fix.Where != "" {
		p("\nLook first at: %s", f.Fix.Where)
	}
	if f.Fix.Code != "" {
		p("\n```\n%s\n```", f.Fix.Code)
	}
	p("\nRules: change the project's code, not `%s` and not the test. Keep the change small. Do not remove retries to make the test pass, and do not hide an unclear outcome: a payment whose result is unknown must be looked up or held for a person, not reported as failed and not sent again under a new key. Two genuine payments must still both be made.", configName)
	p("\n## How to check\n")
	p("```bash\npays-once replay --times 20 --dir . REPLAY_FILE   # exit 0: this history no longer goes wrong\npays-once run .                                    # exit 0: no other history does either\n```")
	return b.String()
}
