package sglang

import (
	"path/filepath"
	"testing"
)

// A stated cap on the states one path keeps takes the place of the checkpoint level's own, and a cap that
// SGLang cannot hold is an error.
func TestAStatedPathStateCapReplacesTheLevels(t *testing.T) {
	sc := readJSON(t, filepath.Join("../../oracle/scenarios-sched-mamba", "hybrid-basic.json"))
	rt := Runtime{MaxTotalNumTokens: 4096, ReqPoolSize: 8, MaxRunningRequests: 8, ContextLen: 4096, VocabSize: 100, MambaSize: 8}
	capOf := func(level int, stated *int) (int, error) {
		a := hybridArgs(t, sc, level, 256)
		a.MambaMaxStatesPerPath = stated
		c, err := SchedConfig(a, rt, DefaultEnv())
		if err != nil {
			return 0, err
		}
		return c.Mamba.PathStateCap, nil
	}
	for _, level := range []int{2, 3} {
		for _, n := range []int{-1, 1, 3} {
			if got, err := capOf(level, &n); err != nil || got != n {
				t.Errorf("level %d with a stated cap of %d keeps %d (%v)", level, n, got, err)
			}
		}
		for _, n := range []int{0, -2} {
			if _, err := capOf(level, &n); err == nil {
				t.Errorf("level %d took a cap of %d", level, n)
			}
		}
	}
}
