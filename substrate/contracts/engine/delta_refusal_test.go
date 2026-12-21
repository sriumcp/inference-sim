package engine

import "testing"

// refusalEngine is an Engine whose capability and gate a case sets; only the methods
// DeltaRefusal reads are real.
type refusalEngine struct{ Engine }

type withDeltas struct{ refusalEngine }

func (withDeltas) ScheduleDelta(Time) (Batch, error)                    { return Batch{}, nil }
func (withDeltas) CompleteDelta(BatchID, Outcome, Time) (Result, error) { return Result{}, nil }

type gated struct {
	withDeltas
	ready bool
}

func (g gated) DeltaReady() bool { return g.ready }

type refusing struct {
	gated
	why string
}

func (r refusing) DeltaRefusal() string { return r.why }

// TestDeltaRefusal is DeltaRefusal's table: "" exactly when Deltas returns the capability; an
// engine with none, a gate that declines with no reason, and a refuser that declines saying
// nothing are each the host's named reason; a refuser's own reason is returned as stated.
func TestDeltaRefusal(t *testing.T) {
	for name, c := range map[string]struct {
		e    Engine
		want string
	}{
		"no capability":         {refusalEngine{}, RefusalNoCapability},
		"no gate":               {withDeltas{}, ""},
		"gate ready":            {gated{ready: true}, ""},
		"gate declines":         {gated{}, RefusalUnstated},
		"refuser declines":      {refusing{why: "stages"}, "stages"},
		"refuser says nothing":  {refusing{}, RefusalUnstated},
		"refuser ready, reason": {refusing{gated: gated{ready: true}, why: "stale"}, ""},
	} {
		if got := DeltaRefusal(c.e); got != c.want {
			t.Errorf("%s: DeltaRefusal = %q, want %q", name, got, c.want)
		}
		s, _, err := Deltas(c.e)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (s != nil) != (c.want == "") {
			t.Errorf("%s: Deltas offers the capability %v, DeltaRefusal %q", name, s != nil, c.want)
		}
	}
}
