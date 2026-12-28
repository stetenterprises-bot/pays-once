package main

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

func setup(dir string, c *Config) error {
	for _, s := range c.Setup {
		fmt.Fprintln(os.Stderr, "setup: "+s)
		x := exec.Command("sh", "-c", s)
		x.Dir, x.Stdout, x.Stderr = dir, os.Stderr, os.Stderr
		if err := x.Run(); err != nil {
			return fmt.Errorf("setup command failed: %s: %w", s, err)
		}
	}
	return nil
}

// Text is the report for a person.
func (r *Report) Text(short bool) string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	p("")
	switch r.Verdict {
	case PaysOnce:
		p("PAYS ONCE  %s", r.Project)
		p("In %d histories, with the code stopped at %d different moments, every payment was made exactly as often as it should be.", r.Histories, r.Moments)
		p("This says that this version passed this test on %s. It is not a guarantee.", r.Date)
	case NoVerdict:
		p("NO VERDICT  %s", r.Project)
		p("%s", r.Reason)
	default:
		p("%s  %s", strings.ReplaceAll(r.Verdict, "_", " "), r.Project)
	}
	if short {
		return b.String()
	}
	if len(r.Clean) > 0 {
		p("When nothing goes wrong it makes: %s", strings.Join(r.Clean, "; "))
	}
	for i, f := range r.Findings {
		p("\n%d. %s  [%s]", i+1, f.Title, f.Verdict)
		p("   %s", f.Diagnosis)
		p("   Repeated: %s. The same defect showed in %d histories.", f.Confirmed, f.Seen)
		p("   What happened:")
		for _, s := range f.Timeline {
			p("     - %s", s)
		}
		p("   Fix: %s", f.Fix.Rule)
		p("   %s", f.Fix.Steps)
		if f.Fix.Where != "" {
			p("   Where: %s", f.Fix.Where)
		}
		if f.Fix.Code != "" {
			p("%s", indent(f.Fix.Code, "     "))
		}
	}
	if len(r.Coverage) > 0 {
		keys := []string{}
		for k := range r.Coverage {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		p("\n%d histories in %.0f seconds:", r.Histories, r.Seconds)
		for _, k := range keys {
			p("  %5d  %s", r.Coverage[k], k)
		}
	}
	for _, n := range r.Notes {
		p("Note: %s", n)
	}
	if r.Log != "" {
		p("\nThe last lines the code printed:\n%s", indent(lastLines(r.Log, 20), "  "))
	}
	return b.String()
}

func indent(s, by string) string {
	return by + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+by)
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}
