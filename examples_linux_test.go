package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Every example is run by the real program, sandbox and all. "same key" means that only the expired key is left.
func TestExamples(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "pays-once")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	raw, err := os.ReadFile("examples/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{}, 3)
	for name, w := range want {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gate <- struct{}{}
			defer func() { <-gate }()
			file := filepath.Join(t.TempDir(), "r.json")
			out, _ := exec.Command(bin, "run", "--quiet", "--deep", "20", "--confirm", "4", "--json", file, "examples/"+name).CombinedOutput()
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("no report: %s", out)
			}
			var r Report
			if err := json.Unmarshal(b, &r); err != nil {
				t.Fatal(err)
			}
			verdict, story, _ := strings.Cut(w, " / ")
			if r.Verdict != verdict {
				t.Fatalf("%s %s, want %s\n%v", r.Verdict, r.Reason, verdict, r.Notes)
			}
			if story == "" {
				return
			}
			said := map[string]string{"no key": "Neither request carried", "same key": "carried the same key", "new key": "different idempotency keys"}[story]
			for _, f := range r.Findings {
				if strings.Contains(f.Diagnosis, said) {
					return
				}
			}
			t.Fatalf("no finding with %q", story)
		})
	}
}
