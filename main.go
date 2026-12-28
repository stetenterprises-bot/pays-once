// Command pays-once finds out whether a crash, a lost answer, a repeated request or a clock jump can make a program pay twice.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const usage = `pays-once ` + version + `: finds out whether your code can pay twice

  pays-once run [flags] [dir]     test a project (exit 0: pays once, 1: a finding, 2: no verdict)
  pays-once replay [flags] FILE   run one finding's exact history again (exit 1: it still happens)
  pays-once try [flags] [dir]     play one clean history and show everything it does (to get pays-once.json right)
  pays-once check [flags] LINK    from a link to a verdict: a git address, owner/repository, npm:package, pypi:package or a folder
  pays-once init [flags] [dir]    find a way to make a project pay and write pays-once.json (--prompt: a task for your coding agent; --ai: let Claude do it)

Flags for run: --json FILE, --replays DIR, --badge FILE, --deep N, --confirm N, --workers N, --no-setup, --quiet
Flags for replay: --times N, --dir DIR, --workers N
Flags for try: --plan JSON, --no-setup
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "__sandbox":
		sandboxMain()
	case "__trace":
		traceMain(os.Args[2:])
	case "__exec":
		execMain(os.Args[2:])
	case "run":
		os.Exit(runCommand(os.Args[2:]))
	case "replay":
		os.Exit(replayCommand(os.Args[2:]))
	case "try":
		os.Exit(tryCommand(os.Args[2:]))
	case "__seal":
		sealMain(os.Args[2], os.Args[3], os.Args[4])
	case "__mcplist":
		mcpListMain(os.Args[2])
	case "check":
		os.Exit(checkCommand(os.Args[2:]))
	case "init":
		os.Exit(initCommand(os.Args[2:]))
	case "version", "--version":
		fmt.Println("pays-once " + version)
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
}

func folder(args []string) (string, error) {
	dir := "."
	if len(args) > 0 {
		dir = args[0]
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

func runCommand(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	jsonOut := fs.String("json", "", "write the report as JSON")
	replays := fs.String("replays", "", "write one replay file per finding into this folder")
	deep := fs.Int("deep", 120, "how many histories with two faults")
	confirm := fs.Int("confirm", 100, "how often a finding must repeat before it is reported")
	workers := fs.Int("workers", 0, "histories at the same time")
	noSetup := fs.Bool("no-setup", false, "skip the setup commands")
	badge := fs.String("badge", "", "write the badge here when the result is PAYS_ONCE")
	quiet := fs.Bool("quiet", false, "print only the verdict")
	_ = fs.Parse(args)
	dir, err := folder(fs.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	c, err := readConfig(dir)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "No %s in %s. Run: pays-once init %s\n", configName, dir, dir)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		return 2
	}
	if !*noSetup {
		if err := setup(dir, c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	t0 := time.Now()
	say := func(f string, a ...any) {
		if !*quiet {
			fmt.Fprintf(os.Stderr, "%6.1fs  %s\n", time.Since(t0).Seconds(), fmt.Sprintf(f, a...))
		}
	}
	r, err := test(dir, c, Options{Deep: *deep, Confirm: *confirm, Workers: *workers, Say: say})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *jsonOut != "" {
		if err := writeJSON(*jsonOut, r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	if *replays != "" {
		_ = os.MkdirAll(*replays, 0o755)
		for i, f := range r.Findings {
			name := filepath.Join(*replays, fmt.Sprintf("%s-%d", strings.ToLower(f.Verdict), i+1))
			err := writeJSON(name+".replay.json", f.Replay)
			if err == nil {
				err = os.WriteFile(name+".fix.md", []byte(strings.ReplaceAll(f.Prompt, "REPLAY_FILE", name+".replay.json")), 0o644)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
		}
	}
	if *badge != "" {
		// A stale badge is a false claim, so it goes away when the result is anything else.
		if r.Verdict == PaysOnce {
			err = os.WriteFile(*badge, []byte(badgeSVG(r)), 0o644)
		} else if err = os.Remove(*badge); os.IsNotExist(err) {
			err = nil
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	fmt.Print(r.Text(*quiet))
	switch r.Verdict {
	case PaysOnce:
		return 0
	case NoVerdict:
		return 2
	}
	return 1
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func replayCommand(args []string) int {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	times := fs.Int("times", 1, "how often")
	at := fs.String("dir", ".", "the project")
	workers := fs.Int("workers", 0, "histories at the same time")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	b, err := os.ReadFile(fs.Arg(0))
	var r Replay
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err == nil && (r.Config == nil || r.Norm == nil) {
		err = fmt.Errorf("%s is not a replay file", fs.Arg(0))
	}
	var dir string
	if err == nil {
		dir, err = folder([]string{*at})
	}
	if err == nil {
		err = r.Config.check(dir)
	}
	var l *Lab
	if err == nil {
		l, err = newLab(dir, r.Config, *workers)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	plans := make([]Plan, *times)
	for i := range plans {
		plans[i] = r.Plan
	}
	hits, failed := 0, 0
	var shown *Outcome
	for _, o := range l.RunAll(plans) {
		if o.Error != "" {
			failed++
			shown = o
			continue
		}
		if judge(r.Norm, o, r.Config.Trigger, r.Config.SaysPaid != "") != nil {
			hits++
			shown = o
		} else if shown == nil {
			shown = o
		}
	}
	if shown.Error != "" {
		fmt.Fprintln(os.Stderr, shown.Error)
	}
	for _, s := range timeline(shown) {
		fmt.Println("  " + s)
	}
	fmt.Printf("\n%s: %d of %d replays\n", r.Verdict, hits, *times)
	switch {
	case hits > 0:
		return 1
	case failed > 0:
		return 2
	}
	fmt.Println("It no longer happens.")
	return 0
}

func tryCommand(args []string) int {
	fs := flag.NewFlagSet("try", flag.ExitOnError)
	plan := fs.String("plan", "{}", "a plan, as in a replay file")
	noSetup := fs.Bool("no-setup", false, "skip the setup commands")
	_ = fs.Parse(args)
	dir, err := folder(fs.Args())
	var c *Config
	if err == nil {
		c, err = readConfig(dir)
	}
	var p Plan
	if err == nil {
		err = json.Unmarshal([]byte(*plan), &p)
	}
	if err == nil && !*noSetup {
		err = setup(dir, c)
	}
	var l *Lab
	if err == nil {
		l, err = newLab(dir, c, 1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	o := l.Run(p, true)
	for _, s := range o.Steps {
		mark := "  "
		if s.Kind == "effect" {
			mark = "    . "
		}
		fmt.Printf("%7d ms %s%s\n", s.MS, mark, s.Text)
	}
	fmt.Printf("\nWhat the code printed:\n%s\n", indent(o.Log, "  "))
	for i, a := range o.Attempts {
		fmt.Printf("Answer %d: %s %s\n", i+1, a.Status, a.Answer)
	}
	for _, x := range standing(o.Ledger, true) {
		fmt.Printf("Payment: %s\n", x.Group())
	}
	if o.SaysPaid != "" {
		fmt.Println("says_paid: " + o.SaysPaid)
	}
	if len(o.Unknown) > 0 {
		fmt.Println("Hosts without a stand-in (answered 200 {}): " + strings.Join(o.Unknown, ", "))
	}
	if o.Error != "" {
		fmt.Println("Error: " + o.Error)
		return 2
	}
	return 0
}
