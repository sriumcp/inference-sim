package sim

// EXPERIMENTAL (substrate/registry/experiments/invariance/e2e): when SetExpGapsFile names a file
// (cmd: --exp-gaps-file), every completed request's client-observed chunk gaps (Request.ClientITL,
// the gaps the Result's icl_* series pools) are appended to it, one JSON line {"id", "phase",
// "gaps_us"}, so a harness can pool them per benchmark phase. Unset, nothing here runs and no
// output changes. A diagnostic output: it changes no byte of the Result.

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

const expGapsFlag = "--exp-gaps-file"

var expGaps struct {
	once sync.Once
	mu   sync.Mutex
	path string
	f    *os.File
}

// SetExpGapsFile names the file completed requests' chunk gaps are appended to; "" turns it off.
// Call it before the run starts.
func SetExpGapsFile(path string) { expGaps.path = path }

func expRecordGaps(req *Request) {
	path := expGaps.path
	if path == "" {
		return
	}
	expGaps.once.Do(func() {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			panic(fmt.Errorf("%s: %w", expGapsFlag, err))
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
		panic(fmt.Errorf("%s: %w", expGapsFlag, err))
	}
}
