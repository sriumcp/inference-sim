package sim

// EXPERIMENTAL (substrate/registry/experiments/invariance/e2e): when BLIS_EXP_GAPS_FILE names a
// file, every completed request's client-observed chunk gaps (Request.ClientITL, the gaps the
// Result's icl_* series pools) are appended to it, one JSON line {"id", "phase", "gaps_us"}, so a
// harness can pool them per benchmark phase. Unset, nothing here runs and no output changes.

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

const expGapsEnv = "BLIS_EXP_GAPS_FILE"

var expGaps struct {
	once sync.Once
	mu   sync.Mutex
	f    *os.File
}

func expRecordGaps(req *Request) {
	path := os.Getenv(expGapsEnv)
	if path == "" {
		return
	}
	expGaps.once.Do(func() {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			panic(fmt.Errorf("%s: %w", expGapsEnv, err))
		}
		expGaps.f = f
	})
	b, err := json.Marshal(struct {
		ID    string  `json:"id"`
		Phase Phase   `json:"phase,omitempty"`
		Gaps  []int64 `json:"gaps_us"`
	}{req.ID, req.Phase, req.ClientITL})
	if err != nil {
		panic(err)
	}
	expGaps.mu.Lock()
	defer expGaps.mu.Unlock()
	if _, err := expGaps.f.Write(append(b, '\n')); err != nil {
		panic(fmt.Errorf("%s: %w", expGapsEnv, err))
	}
}
