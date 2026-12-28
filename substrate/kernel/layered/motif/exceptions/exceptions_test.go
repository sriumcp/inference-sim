package exceptions

import (
	"strings"
	"testing"
)

// An exception is a kernel whose code may not be read, measured as one unknown, and it says on what evidence and how far it
// holds: without any of these it is a fitted number.
func TestAnExceptionSaysWhy(t *testing.T) {
	names := map[string]bool{}
	for _, e := range All {
		if e.Name == "" || names[e.Name] {
			t.Errorf("exception %q: no name of its own", e.Name)
		}
		names[e.Name] = true
		if e.Reason != ClosedLicense {
			t.Errorf("%s: %q is not a reason a kernel cannot be counted", e.Name, e.Reason)
		}
		if !strings.ContainsAny(e.Library, "0123456789") || e.Unit == "" || e.Fitted == "" || e.Tested == "" {
			t.Errorf("%s: needs its library's version, its unit, what set it and what tested it", e.Name)
		}
		if (e.Clocks > 0) == (e.Pieces > 0) {
			t.Errorf("%s: an exception has one unknown, clocks or pieces", e.Name)
		}
		for _, r := range []Sizes{e.M, e.N, e.K} {
			if r.Min < 1 || r.Max < r.Min {
				t.Errorf("%s: no tested sizes", e.Name)
			}
		}
	}
}

func TestAPriceOutsideTheTestedSizesSaysSo(t *testing.T) {
	for _, e := range All {
		if e.Beyond(e.M.Max, e.N.Max, e.K.Max) != nil || e.Beyond(e.M.Min, e.N.Min, e.K.Min) != nil {
			t.Errorf("%s: marked at its own tested sizes", e.Name)
		}
		for _, x := range [][3]int64{{e.M.Max + 1, e.N.Max, e.K.Max}, {e.M.Max, e.N.Min - 1, e.K.Max}, {e.M.Max, e.N.Max, 2 * e.K.Max}} {
			if out := e.Beyond(x[0], x[1], x[2]); out == nil || out.Trust().Flag != "extrapolated" {
				t.Errorf("%s at %v: not marked extrapolated", e.Name, x)
			}
		}
	}
}

// Two public kernels are not counted yet. Neither passes for an exception, and no third may join them.
func TestWhatIsNotCountedYetIsNoException(t *testing.T) {
	if len(Open) > 2 {
		t.Errorf("%d kernels are not counted: count the new one, or give its reason in All", len(Open))
	}
	for _, e := range Open {
		if e.Reason != NotCounted || e.Trust().Flag != "extrapolated" {
			t.Errorf("%s: an open kernel says it is not counted and marks its price", e.Name)
		}
	}
}
