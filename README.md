# SET Crash Test (`pays-once`)

Finds out whether a crash, a lost answer, a repeated request or webhook, or a clock jump can make a program pay twice, or lose a payment it says it made.

It runs the program unchanged, in any language, in a sealed Linux sandbox. The payment provider inside the sandbox is a stand-in with its own ledger. The tool stops the program at every point where it can leave a trace, plays on as the real world would, and counts the payments in the ledger.

Early version (0.1.0), made by [Simple Easy Transactions](https://simpleeasytransactions.com). Linux on x86-64.

```bash
go install github.com/stetenterprises-bot/pays-once@latest
```

or, from a copy of this repository:

```bash
go build -o pays-once .
```

```bash
./pays-once run examples/payout-job
./pays-once check npm:some-package        # from a link to a verdict: also owner/repository, a git address, pypi:package, a folder
./pays-once init path/to/project          # find a way to make a project pay and write its pays-once.json
./pays-once init --prompt                 # the task for a coding agent that writes pays-once.json (docs/AGENT.md)
```

- `docs/CONTRACT.md`: `pays-once.json`, the faults, how payments are counted, the results.
- `docs/PROVIDERS.md`: what each provider documents about repeats, quoted, with the page.
- `examples/`: small programs with their expected results, which `go test .` checks.

## Needs

Linux on x86-64, kernel 5.12 or newer, with unprivileged user namespaces. On Ubuntu 24.04 that takes `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`. Postgres, MySQL (MariaDB) or Redis only when the project uses them. On a Mac or Windows computer use the Dockerfile, WSL 2 or a codespace; an Arm processor is not supported yet.

## How it works

| File | Part |
|---|---|
| `run_linux.go` | Starts histories, many at once, each in its own namespaces |
| `sandbox_linux.go` | Inside: the sealed file system, network, names, certificates, databases; plays one history |
| `trace_linux.go` | Stops the program before each write that leaves the process (seccomp and ptrace) and answers clock reads |
| `sim/` | The stand-ins and their shared ledger |
| `test_linux.go` | Which histories to play, and what is reported |
| `judge.go` | Compares a ledger with the clean run's |
| `link.go`, `seal_linux.go` | `check`: fetches a stranger's project without running it, and installs it without credentials |
| `init.go`, `entry.go`, `mcp_linux.go`, `driver.go`, `guess.go`, `probe/` | `init`: finds the ways into the code that asks for money, makes up arguments and tries each with one clean history |
| `ai.go` | `init --ai`: the same with Claude |
| `explain.go`, `locate.go`, `share.go` | Diagnosis, source lines, fix prompt, badge |

**Every possible moment.** Only a write that leaves the process, to a file, a database or a provider, can change what is there after a crash. Between two such writes, a crash at any instant leaves the same state. So the tool kills just before each of them, and around each provider call. It does not simulate a power cut that loses data the operating system had accepted.

**No false alarms.** What counts as too many is learned from the same program without faults, with the same clock. A finding is reported only when all of 100 repeats show it.

## Words to use about a result

"Passed this test on this date for this version." Never that a program is certified, or that it cannot pay twice. Findings about someone else's project go to its maintainers privately, and are never published by us.

## License

[Functional Source License 1.1, Apache 2.0 future license](LICENSE.md) (`FSL-1.1-ALv2`). In short: use it for your own projects, paid work included, change it and share it. Do not offer it to others as a product or service that competes with ours. Two years after a version is published, that version is also available under Apache 2.0. The license text decides, not this summary.
