// Command darwingate judges the `go test -json` output of the macOS lane.
//
// Every top-level TestDarwin* test must PASS. A test may skip only if it is
// named with -allow-skip NAME=REASON (its env-var gate). A test named with
// -require must appear, so a renamed or deleted test turns the lane red; so
// does a failed package (build failure, panic), an unnamed skip, and an input
// with no TestDarwin test at all. Any test, required or not, that started
// ("run") and never reached pass, fail or skip is red (the process was
// killed). A name seen twice keeps its worst outcome, so a later pass cannot
// hide an earlier fail. A skipped subtest of a TestDarwin test is red unless
// its full name (TestDarwinX/sub) is allow-listed. It prints one line per test so the job log
// shows what passed and what skipped.
//
// Standard flag package, not cobra: this is a CI helper inside a library
// module, and a cobra dependency would land in the library's go.mod.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const prefix = "TestDarwin"

type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
}

type result struct {
	action  string
	elapsed float64
}

// rank orders outcomes so that the worst of repeated results is kept.
var rank = map[string]int{"pass": 0, "skip": 1, "fail": 2}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

var osExit = os.Exit

func main() { osExit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, in io.Reader, out, errw io.Writer) int {
	fs := flag.NewFlagSet("darwingate", flag.ContinueOnError)
	fs.SetOutput(errw)
	var allow, require multi
	fs.Var(&allow, "allow-skip", "NAME=REASON: a test that may skip (repeatable)")
	fs.Var(&require, "require", "NAME: a test that must appear (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	allowed := map[string]string{}
	for _, a := range allow {
		name, reason, ok := strings.Cut(a, "=")
		if !ok || name == "" || reason == "" {
			fmt.Fprintf(errw, "darwingate: -allow-skip wants NAME=REASON, got %q\n", a)
			return 2
		}
		allowed[name] = reason
	}

	results := map[string]result{}
	failedPkgs := map[string]bool{}
	started := map[string]int{}
	finished := map[string]int{}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			fmt.Fprintf(errw, "darwingate: not go test -json output: %q\n", line)
			return 2
		}
		switch ev.Action {
		case "run":
			if ev.Test != "" {
				started[ev.Test]++
			}
			continue
		case "pass", "fail", "skip":
		default:
			continue
		}
		if ev.Test == "" {
			if ev.Action == "fail" {
				failedPkgs[ev.Package] = true
			}
			continue
		}
		finished[ev.Test]++
		if !strings.HasPrefix(ev.Test, prefix) {
			continue
		}
		// A subtest of a TestDarwin* test is judged only when it skips or
		// fails: a passing subtest adds nothing to the parent's verdict, but a
		// skip inside a passing parent would otherwise go unseen.
		if strings.Contains(ev.Test, "/") && ev.Action == "pass" {
			continue
		}
		// The same name twice (go test -count=2, or two invocations appended
		// to one file) keeps the worst outcome: a later pass must not hide an
		// earlier fail.
		if old, ok := results[ev.Test]; ok && rank[old.action] > rank[ev.Action] {
			continue
		}
		results[ev.Test] = result{ev.Action, ev.Elapsed}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(errw, "darwingate: %v\n", err)
		return 2
	}

	bad := 0
	names := make([]string, 0, len(results))
	for n := range results {
		names = append(names, n)
	}
	sort.Strings(names)
	var pass, skip int
	for _, n := range names {
		r := results[n]
		switch {
		case r.action == "pass":
			pass++
			fmt.Fprintf(out, "PASS  %-60s %7.2fs\n", n, r.elapsed)
		case r.action == "skip" && allowed[n] != "":
			skip++
			fmt.Fprintf(out, "SKIP  %-60s %7.2fs  allowed: %s\n", n, r.elapsed, allowed[n])
		default:
			bad++
			fmt.Fprintf(out, "BAD   %-60s %7.2fs  %s (not allowed)\n", n, r.elapsed, r.action)
		}
	}
	// Any test, required or not, that emitted "run" and never a terminal
	// action was cut short (the process was killed).
	hung := make([]string, 0)
	for n, runs := range started {
		if finished[n] < runs {
			hung = append(hung, n)
		}
	}
	sort.Strings(hung)
	for _, n := range hung {
		bad++
		fmt.Fprintf(out, "BAD   %s: started but never finished (process killed?)\n", n)
	}
	for _, n := range require {
		if finished[n] == 0 && started[n] == 0 {
			bad++
			fmt.Fprintf(out, "BAD   %s: required test never ran\n", n)
		}
	}
	for n := range allowed {
		if finished[n] == 0 {
			bad++
			fmt.Fprintf(out, "BAD   %s: allow-listed test never ran (renamed or removed?)\n", n)
		}
	}
	for p := range failedPkgs {
		bad++
		fmt.Fprintf(out, "BAD   package %s failed (build error, panic or failing test)\n", p)
	}
	if len(results) == 0 {
		bad++
		fmt.Fprintf(out, "BAD   no %s* test ran\n", prefix)
	}
	fmt.Fprintf(out, "darwingate: %d passed, %d allowed skips, %d problems\n", pass, skip, bad)
	if bad > 0 {
		return 1
	}
	return 0
}
