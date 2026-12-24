package config

import "testing"

// A stated graph size is the size captured, and stays when the running limit is larger.
func TestStatedGraphSizesAreCaptured(t *testing.T) {
	five, big := 5, 2048
	r := &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{}}
	r.cfg.CudaGraphMaxBsDecode, r.cfg.CudaGraphMaxBsPrefill = &five, &big
	r.parseCudaGraphConfig()
	cg := r.cfg.CudaGraphConfig
	if cg.Decode.MaxBs == nil || *cg.Decode.MaxBs != five {
		t.Errorf("decode max_bs %v, want %d", cg.Decode.MaxBs, five)
	}
	if cg.Prefill.MaxBs == nil || *cg.Prefill.MaxBs != big {
		t.Errorf("prefill max_bs %v, want %d", cg.Prefill.MaxBs, big)
	}
	for _, phase := range []string{"decode", "prefill"} {
		if !r.cgLocked[[2]string{phase, "max_bs"}] {
			t.Errorf("%s max_bs is not locked", phase)
		}
	}
	unstated := &resolver{cfg: Defaults(), by: map[string]string{}, cgLocked: map[[2]string]bool{}}
	unstated.parseCudaGraphConfig()
	if c := unstated.cfg.CudaGraphConfig; c.Decode.MaxBs != nil || c.Prefill.MaxBs != nil {
		t.Errorf("an unstated size resolved to %v and %v before the memory step", c.Decode.MaxBs, c.Prefill.MaxBs)
	}
}
