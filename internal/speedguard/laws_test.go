package speedguard

import (
	"errors"
	"math/rand/v2"
	"strings"
	"testing"
)

const testFile = `
tolerance:
  start: {statements: 0.1, objects: 0.1, bytes: 0.1}
  serve: {statements: 0.02, objects: 0.03, bytes: 0.05}
raised: []
limits:
  a/blis: {start: {statements: 1000, objects: 1000, bytes: 1000}, serve: {statements: 100000, objects: 100000, bytes: 100000}}
  b/tripod: {start: {statements: 1000, objects: 1000, bytes: 1000}, serve: {statements: 100000, objects: 100000, bytes: 100000}}
`

func parsed(t *testing.T) *File {
	t.Helper()
	f, err := Parse([]byte(testFile))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func atLimits(f *File) map[string]Limit {
	got := map[string]Limit{}
	for c, l := range f.Limits {
		got[c] = l
	}
	return got
}

// TestCheck_ReportsEveryMeasureOutsideItsTolerance: any one measure of any phase that moves past
// its own tolerance is reported, as more or less work, and one inside it is not.
func TestCheck_ReportsEveryMeasureOutsideItsTolerance(t *testing.T) {
	f := parsed(t)
	if m, err := f.Check(atLimits(f)); len(m) != 0 || err != nil {
		t.Fatalf("work at its limits: %v, %v", m, err)
	}
	for _, p := range phases {
		for _, q := range measures {
			tol := f.Tolerance[p.name][q.name]
			for _, c := range []struct {
				by   float64
				want string
			}{{1 + 0.9*tol, ""}, {1 + 1.1*tol, "more"}, {1 - 0.9*tol, ""}, {1 - 1.1*tol, "less"}} {
				got := atLimits(f)
				l := got["b/tripod"]
				v := q.of(p.of(&l))
				*v = int64(float64(*v) * c.by)
				got["b/tripod"] = l
				moves, err := f.Check(got)
				if err != nil {
					t.Fatal(err)
				}
				if c.want == "" {
					if len(moves) != 0 {
						t.Errorf("%s %s x%.4f: %v", p.name, q.name, c.by, moves)
					}
					continue
				}
				if len(moves) != 1 || !strings.HasPrefix(moves[0].String(), "b/tripod: "+p.name+" "+q.name) || moves[0].More() != (c.want == "more") {
					t.Errorf("%s %s x%.4f: %v, want one move, %s work", p.name, q.name, c.by, moves, c.want)
				}
			}
		}
	}
}

// TestCheck_HoldsEveryCase: a run without a limit and a limit without a run are both errors.
func TestCheck_HoldsEveryCase(t *testing.T) {
	f := parsed(t)
	got := atLimits(f)
	got["new/blis"] = got["a/blis"]
	if _, err := f.Check(got); err == nil || !strings.Contains(err.Error(), "new/blis") {
		t.Errorf("a run without a limit: %v", err)
	}
	got = atLimits(f)
	delete(got, "a/blis")
	if _, err := f.Check(got); err == nil || !strings.Contains(err.Error(), "a/blis") {
		t.Errorf("a limit without a run: %v", err)
	}
}

// TestUpdate_LimitsRiseOnlyForAReason: recording more work without a reason changes nothing and
// is refused; with one, the limit rises and the reason is kept.
func TestUpdate_LimitsRiseOnlyForAReason(t *testing.T) {
	f := parsed(t)
	got := atLimits(f)
	l := got["a/blis"]
	l.Serve.Statements *= 2
	got["a/blis"] = l
	for _, none := range []string{"", "  "} {
		if err := f.Update(got, none); err == nil || f.Limits["a/blis"].Serve.Statements != 100000 {
			t.Fatalf("reason %q: err %v, limit %d", none, err, f.Limits["a/blis"].Serve.Statements)
		}
	}
	if err := f.Update(got, "models the new cache"); err != nil {
		t.Fatal(err)
	}
	if m, err := f.Check(got); len(m) != 0 || err != nil {
		t.Errorf("after recording: %v, %v", m, err)
	}
	if len(f.Raised) != 1 || f.Raised[0].Reason != "models the new cache" || strings.Join(f.Raised[0].Cases, ",") != "a/blis" {
		t.Errorf("raised = %+v", f.Raised)
	}
}

// TestUpdate_NeverLetsWorkDriftUp is the ratchet. GIVEN any sequence of small changes, each
// recorded without a reason, THEN no limit ever rises, a real gain lowers it, and work that crept
// up past the tolerance is refused however small each step was.
func TestUpdate_NeverLetsWorkDriftUp(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		f := parsed(t)
		got := atLimits(f)
		low := f.Limits["a/blis"].Serve.Statements
		for range 50 {
			l := got["a/blis"]
			l.Serve.Statements = int64(float64(l.Serve.Statements) * (0.985 + 0.035*r.Float64()))
			next := atLimits(f)
			next["a/blis"] = l
			err := f.Update(next, "")
			now := f.Limits["a/blis"].Serve.Statements
			if now > low {
				t.Fatalf("a limit rose from %d to %d with no reason", low, now)
			}
			if over := float64(l.Serve.Statements) > 1.02*float64(low); over != (err != nil) {
				t.Fatalf("work %d on a limit of %d: %v", l.Serve.Statements, low, err)
			}
			if err != nil {
				break
			}
			low = now
			got["a/blis"] = l
		}
	}
}

// TestUpdate_TakesNewCasesAndDropsGoneOnes: neither needs a reason.
func TestUpdate_TakesNewCasesAndDropsGoneOnes(t *testing.T) {
	f := parsed(t)
	got := atLimits(f)
	got["new/blis"] = got["a/blis"]
	delete(got, "a/blis")
	if err := f.Update(got, ""); err != nil {
		t.Fatal(err)
	}
	if m, err := f.Check(got); len(m) != 0 || err != nil || len(f.Raised) != 0 {
		t.Errorf("%v, %v, raised %v", m, err, f.Raised)
	}
}

// TestParse_RefusesAFileThatHoldsNothing: a tolerance or a limit left out, or a raise without its
// reason, is refused.
func TestParse_RefusesAFileThatHoldsNothing(t *testing.T) {
	for name, edit := range map[string][2]string{
		"no tolerance":     {"serve: {statements: 0.02, ", "serve: {"},
		"all is tolerated": {"statements: 0.02", "statements: 1.5"},
		"no limit":         {"{statements: 100000, ", "{"},
		"no reason":        {"raised: []", "raised: [{cases: [a/blis]}]"},
		"no cases":         {"raised: []", "raised: [{reason: x}]"},
		"unknown key":      {"raised: []", "raise: []"},
	} {
		s := strings.Replace(testFile, edit[0], edit[1], 1)
		if s == testFile {
			t.Fatalf("%s: the edit changes nothing", name)
		}
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestCasesCoverBothSimulatorsAndBothEngines: the guarded runs hold BLIS and Tripod on each
// engine, and no two share a name, which is their limit's key.
func TestCasesCoverBothSimulatorsAndBothEngines(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range Cases() {
		if seen[c.Name] {
			t.Errorf("two cases are named %s", c.Name)
		}
		seen[c.Name] = true
		for _, engine := range []string{"vllm", "sglang"} {
			for _, sim := range []string{"/blis", "/tripod"} {
				if strings.Contains(c.Name, engine) && strings.HasSuffix(c.Name, sim) {
					seen[engine+sim] = true
				}
			}
		}
	}
	for _, k := range []string{"vllm/blis", "vllm/tripod", "sglang/blis", "sglang/tripod"} {
		if !seen[k] {
			t.Errorf("no case runs %s", k)
		}
	}
}

// machine is a clock as unsteady as a shared machine's: every run jitters, one in ten loses its
// core for a while, and for spells of a few runs each build may be slowed on its own. The changed
// build takes ratio times the base's time on the case named slow, and the same time on the others.
func machine(r *rand.Rand, ratio float64) Clock {
	spell := [2]float64{1, 1}
	return func(c Case, head bool) (float64, error) {
		b := 0
		if head {
			b = 1
		}
		if r.IntN(8) == 0 {
			spell[b] = 1 + 0.15*r.Float64()
		}
		s := spell[b] * (1 + 0.2*r.Float64())
		if r.IntN(10) == 0 {
			s *= 1.5
		}
		if head && c.Name == "slow" {
			s *= ratio
		}
		return s, nil
	}
}

// TestCompare_CallsARealSlowdownAndNotANoisyMachine: over many noisy machines, a tree whose runs
// all take the same time is not called slower, and one with a run that takes a third more is,
// for that run alone.
func TestCompare_CallsARealSlowdownAndNotANoisyMachine(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	cases := []Case{{Name: "a"}, {Name: "b"}, {Name: "slow"}, {Name: "c"}}
	const machines = 500
	for _, c := range []struct {
		ratio float64
		want  string
		wrong int // allowed, of a hundred
	}{{1, "", 1}, {1.33, "slow", 5}} {
		wrong := 0
		for range machines {
			timings, slower, err := Compare(cases, machine(r, c.ratio), 5, 0.10)
			if err != nil || len(timings) != len(cases) {
				t.Fatalf("%d timings of %d, %v", len(timings), len(cases), err)
			}
			if strings.Join(slower, ",") != c.want {
				wrong++
			}
		}
		if wrong > c.wrong*machines/100 {
			t.Errorf("a run at x%.2f: the verdict is not %q on %d of %d machines", c.ratio, c.want, wrong, machines)
		}
	}
}

// TestCompare_StopsAtAFailedRun: a run that fails is the comparison's error, not a time.
func TestCompare_StopsAtAFailedRun(t *testing.T) {
	boom := errors.New("boom")
	if _, _, err := Compare([]Case{{Name: "c"}}, func(_ Case, head bool) (float64, error) {
		if head {
			return 0, boom
		}
		return 1, nil
	}, 3, 0.1); !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
}
