package cubin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Round 3 read the same wheels with substrate/registry/experiments/invariance/lowering/
// cubin_facts.py extract; its per-kernel output (the input of cubin_facts.yaml) is kept with the
// wheels in the local cache. This Go reader must agree with it on every sm_90 kernel of every
// cached round-3 wheel: a disagreement is a reader defect (DESIGN_R4 §2.6 rule 4). The test needs
// the cache (DESIGN_R4 §8.0: the Mac's --check data) and is skipped without it.
func TestAgreesWithRoundThreeKernelForKernel(t *testing.T) {
	home, _ := os.UserHomeDir()
	cache := filepath.Join(home, ".cache", "blis-invariance")
	for _, pkg := range []string{"vllm-0.30.0", "sglang-kernel-0.4.4"} {
		ref := filepath.Join(cache, "cubin_facts", pkg+".json")
		wheels, _ := filepath.Glob(filepath.Join(cache, "bin", pkg, "*.whl"))
		if _, err := os.Stat(ref); err != nil || len(wheels) != 1 {
			t.Skipf("no round-3 cache for %s", pkg)
		}
		raw, err := os.ReadFile(ref)
		if err != nil {
			t.Fatal(err)
		}
		var files []struct {
			Path   string `json:"path"`
			Cubins []struct {
				SM      uint32 `json:"sm"`
				Kernels []struct {
					Name       string   `json:"name"`
					Regs       *uint32  `json:"regs"`
					Frame      *uint32  `json:"frame_size"`
					StaticSmem uint64   `json:"static_smem"`
					MaxThreads []uint32 `json:"max_threads"`
					MaxReg     *uint32  `json:"maxreg"`
					Cluster    []uint32 `json:"cta_per_cluster"`
					MBar       *uint32  `json:"num_mbarriers"`
					Param      *uint32  `json:"param_bytes"`
				} `json:"kernels"`
			} `json:"cubins"`
		}
		if err := json.Unmarshal(raw, &files); err != nil {
			t.Fatal(err)
		}
		// Round 3 read a subset of each wheel's members; compare on those, by member path.
		member := func(p string) string {
			if _, after, ok := strings.Cut(p, "extracted/"); ok {
				return after
			}
			return p
		}
		read := map[string]bool{}
		want := map[string]int{}
		for _, f := range files {
			read[member(f.Path)] = true
			ord := map[string]int{}
			for _, c := range f.Cubins {
				for _, k := range c.Kernels {
					id := fmt.Sprintf("%s|%s", member(f.Path), k.Name)
					ord[id]++
					v := func(p *uint32) uint32 {
						if p == nil {
							return 0
						}
						return *p
					}
					var thr, clu Dim3
					copy(thr[:], k.MaxThreads)
					copy(clu[:], k.Cluster)
					want[fmt.Sprintf("%s#%d regs=%d frame=%d smem=%d thr=%v maxreg=%d clu=%v mbar=%d param=%d", id, ord[id], v(k.Regs), v(k.Frame), k.StaticSmem, thr, v(k.MaxReg), clu, v(k.MBar), v(k.Param))]++
				}
			}
		}
		res, err := ReadWheel(wheels[0], func(sm uint32) bool { return sm == 90 })
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		ord := map[string]int{}
		for _, im := range res.Images {
			if !read[im.Member] {
				continue
			}
			for _, k := range im.Cubin.Kernels {
				id := fmt.Sprintf("%s|%s", im.Member, k.Name)
				ord[id]++
				got[fmt.Sprintf("%s#%d regs=%d frame=%d smem=%d thr=%v maxreg=%d clu=%v mbar=%d param=%d", id, ord[id], k.Regs, k.FrameSize, k.StaticSmem, k.MaxThreads, k.MaxReg, k.CTAPerCluster, k.NumMBarriers, k.ParamBytes)]++
			}
		}
		miss, extra := 0, 0
		for k, n := range want {
			if got[k] != n {
				miss++
				if miss <= 3 {
					t.Errorf("%s: round 3 has %s, the Go reader does not", pkg, k)
				}
			}
		}
		for k := range got {
			if want[k] == 0 {
				extra++
			}
		}
		if miss > 0 || extra > 0 {
			t.Errorf("%s: %d round-3 kernel facts not reproduced, %d extra", pkg, miss, extra)
		}
		t.Logf("%s: %d kernel facts agree", pkg, len(want))
	}
}
