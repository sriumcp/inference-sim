package blismain

import (
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
)

// TestPhysicalMemoryIsTheSystemsAnswer is a differential test: GIVEN a darwin machine, WHEN the
// simulator reads its memory size, THEN it is what `sysctl -n hw.memsize` reports (the reading
// survives Sysctl's dropping of the value's high zero bytes).
func TestPhysicalMemoryIsTheSystemsAnswer(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the reference is darwin's sysctl")
	}
	out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		t.Skipf("sysctl: %v", err)
	}
	want, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if got := physicalMemory(); got != want {
		t.Fatalf("physical memory %d, sysctl says %d", got, want)
	}
}

// TestMemoryLimitLaws: GIVEN any machine size, THEN the soft limit is none for an unknown size,
// never more than the machine, at least a third of it, and monotone in the size.
func TestMemoryLimitLaws(t *testing.T) {
	if memoryLimit(0) != 0 {
		t.Fatal("an unknown machine size must set no limit")
	}
	f := func(a, b uint64) bool {
		a, b = a%(1<<50)+1, b%(1<<50)+1
		la, lb := memoryLimit(a), memoryLimit(b)
		if la <= 0 || uint64(la) > a || uint64(la) < a/3 {
			return false
		}
		return (a <= b) == (la <= lb) || la == lb
	}
	if err := quick.Check(f, nil); err != nil {
		t.Fatal(err)
	}
}

// TestTuneGCLeavesTheUsersSettings: GIVEN GOGC set in the environment, WHEN the run tunes the
// collector, THEN the user's percentage stands; without it, gcPercent is set.
func TestTuneGCLeavesTheUsersSettings(t *testing.T) {
	prev := debug.SetGCPercent(100)
	defer debug.SetGCPercent(prev)
	t.Setenv("GOMEMLIMIT", "off")
	t.Setenv("GOGC", "123")
	debug.SetGCPercent(123)
	tuneGC()
	if got := debug.SetGCPercent(123); got != 123 {
		t.Fatalf("GOGC=123 in the environment, the run set %d", got)
	}
	t.Setenv("GOGC", "")
	tuneGC()
	if got := debug.SetGCPercent(prev); got != gcPercent {
		t.Fatalf("no GOGC in the environment: percent %d, want %d", got, gcPercent)
	}
}
