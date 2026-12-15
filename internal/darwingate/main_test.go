package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func ev(action, pkg, test string) string {
	s := `{"Action":"` + action + `","Package":"` + pkg + `"`
	if test != "" {
		s += `,"Test":"` + test + `"`
	}
	return s + `,"Elapsed":1.5}` + "\n"
}

func gate(t *testing.T, input string, args ...string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, strings.NewReader(input), &out, &errb)
	return code, out.String() + errb.String()
}

func TestUnreadableInputIsExit2(t *testing.T) {
	// A line longer than the scanner's 16 MiB cap is a read error, not a verdict.
	in := ev("pass", "p", "TestDarwinA") + strings.Repeat("x", 17<<20) + "\n"
	code, out := gate(t, in)
	if code != 2 || !strings.Contains(out, "token too long") {
		t.Fatalf("code %d: %.200s", code, out)
	}
}

func TestKilledTestIsNamedAsStarted(t *testing.T) {
	in := ev("run", "p", "TestDarwinA") + ev("fail", "p", "")
	code, out := gate(t, in, "-require", "TestDarwinA", "-require", "TestDarwinB")
	if code != 1 ||
		!strings.Contains(out, "TestDarwinA: started but never finished") ||
		!strings.Contains(out, "TestDarwinB: required test never ran") {
		t.Fatalf("code %d: %s", code, out)
	}
}

// The reviewer's input: B starts and is never heard of again (the process was
// killed), the run of R passes, and there is no package-level fail event.
func TestUnrequiredStartedTestWithoutOutcomeIsRed(t *testing.T) {
	in := ev("run", "p", "A") + ev("pass", "p", "A") + ev("run", "p", "B") +
		ev("run", "p", "R") + ev("pass", "p", "R")
	code, out := gate(t, in, "-require", "R")
	if code == 0 || !strings.Contains(out, "B: started but never finished") {
		t.Fatalf("code %d: %s", code, out)
	}
}

func TestRepeatedRunKilledTheSecondTimeIsRed(t *testing.T) {
	in := ev("run", "p", "TestDarwinA") + ev("pass", "p", "TestDarwinA") + ev("run", "p", "TestDarwinA")
	if code, out := gate(t, in); code != 1 || !strings.Contains(out, "TestDarwinA: started but never finished") {
		t.Fatalf("code %d: %s", code, out)
	}
}

func TestLaterPassDoesNotHideEarlierFail(t *testing.T) {
	in := ev("fail", "p", "TestDarwinA") + ev("pass", "p", "TestDarwinA")
	if code, out := gate(t, in); code != 1 || !strings.Contains(out, "BAD   TestDarwinA") {
		t.Fatalf("fail then pass: code %d: %s", code, out)
	}
	in = ev("pass", "p", "TestDarwinA") + ev("fail", "p", "TestDarwinA")
	if code, out := gate(t, in); code != 1 || !strings.Contains(out, "BAD   TestDarwinA") {
		t.Fatalf("pass then fail: code %d: %s", code, out)
	}
	in = ev("skip", "p", "TestDarwinA") + ev("pass", "p", "TestDarwinA")
	if code, out := gate(t, in); code != 1 || !strings.Contains(out, "skip (not allowed)") {
		t.Fatalf("skip then pass: code %d: %s", code, out)
	}
}

func TestSubtestSkipIsRedUnlessAllowedByFullName(t *testing.T) {
	in := ev("pass", "p", "TestDarwinA") + ev("skip", "p", "TestDarwinA/sub") + ev("pass", "p", "")
	if code, out := gate(t, in); code != 1 || !strings.Contains(out, "BAD   TestDarwinA/sub") {
		t.Fatalf("unnamed: code %d: %s", code, out)
	}
	code, out := gate(t, in, "-allow-skip", "TestDarwinA/sub=needs a device")
	if code != 0 || !strings.Contains(out, "allowed: needs a device") || !strings.Contains(out, "1 passed, 1 allowed skips") {
		t.Fatalf("allowed: code %d: %s", code, out)
	}
	// Allowing the parent does not allow the subtest.
	if code, _ := gate(t, in, "-allow-skip", "TestDarwinA=x"); code != 1 {
		t.Fatalf("parent allow: code %d", code)
	}
	// A subtest that passes is not listed and not counted.
	ok := ev("pass", "p", "TestDarwinA") + ev("pass", "p", "TestDarwinA/sub")
	if code, out := gate(t, ok); code != 0 || !strings.Contains(out, "1 passed, 0 allowed skips") {
		t.Fatalf("passing subtest: code %d: %s", code, out)
	}
}

func TestAllPassIsGreen(t *testing.T) {
	in := ev("pass", "p", "TestDarwinA") + ev("pass", "p", "TestDarwinA/sub") + ev("pass", "p", "")
	code, out := gate(t, in, "-require", "TestDarwinA")
	if code != 0 || !strings.Contains(out, "1 passed, 0 allowed skips, 0 problems") {
		t.Fatalf("code %d: %s", code, out)
	}
}

func TestUnnamedSkipIsRed(t *testing.T) {
	code, out := gate(t, ev("pass", "p", "TestDarwinA")+ev("skip", "p", "TestDarwinB"))
	if code != 1 || !strings.Contains(out, "BAD   TestDarwinB") {
		t.Fatalf("code %d: %s", code, out)
	}
}

func TestAllowedSkipIsGreen(t *testing.T) {
	in := ev("pass", "p", "TestDarwinA") + ev("skip", "p", "TestDarwinM")
	code, out := gate(t, in, "-allow-skip", "TestDarwinM=HFSPLUS_MEASURE")
	if code != 0 || !strings.Contains(out, "allowed: HFSPLUS_MEASURE") {
		t.Fatalf("code %d: %s", code, out)
	}
}

func TestAllowedTestFailingIsRed(t *testing.T) {
	code, _ := gate(t, ev("fail", "p", "TestDarwinM"), "-allow-skip", "TestDarwinM=x")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
}

func TestMissingRequiredAndMissingAllowedAreRed(t *testing.T) {
	in := ev("pass", "p", "TestDarwinA")
	if code, out := gate(t, in, "-require", "TestDarwinGone"); code != 1 || !strings.Contains(out, "never ran") {
		t.Fatalf("require: code %d: %s", code, out)
	}
	if code, out := gate(t, in, "-allow-skip", "TestDarwinGone=x"); code != 1 || !strings.Contains(out, "renamed or removed") {
		t.Fatalf("allow: code %d: %s", code, out)
	}
}

func TestFailedPackageIsRed(t *testing.T) {
	in := ev("pass", "p", "TestDarwinA") + ev("fail", "p", "")
	if code, out := gate(t, in); code != 1 || !strings.Contains(out, "package p failed") {
		t.Fatalf("code %d: %s", code, out)
	}
}

func TestNothingRanIsRed(t *testing.T) {
	for _, in := range []string{"", ev("pass", "p", "TestOther")} {
		if code, out := gate(t, in); code != 1 || !strings.Contains(out, "no TestDarwin* test ran") {
			t.Fatalf("code %d: %s", code, out)
		}
	}
}

func TestBadInputAndFlags(t *testing.T) {
	if code, _ := gate(t, "not json\n"); code != 2 {
		t.Fatalf("bad json: %d", code)
	}
	if code, _ := gate(t, "", "-allow-skip", "noreason"); code != 2 {
		t.Fatalf("bad allow: %d", code)
	}
	if code, _ := gate(t, "", "-nosuchflag"); code != 2 {
		t.Fatalf("bad flag: %d", code)
	}
}

func TestMainUsesOsExit(t *testing.T) {
	old, oldArgs := osExit, os.Args
	defer func() { osExit, os.Args = old, oldArgs }()
	os.Args = []string{"darwingate"}
	got := -1
	osExit = func(c int) { got = c }
	// main reads os.Stdin; under go test it is /dev/null, so nothing ran: red.
	main()
	if got != 1 {
		t.Fatalf("exit %d", got)
	}
}
