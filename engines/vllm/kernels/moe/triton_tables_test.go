package moe

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/internal/testgz"
)

// GIVEN the registry's Layer 2 data: every tuned H200 fused_moe config at the pin and the compiled facts of the
// block-FP8 fused_moe_kernel
// WHEN the generated tables (triton_tables.go) are compared with them
// THEN every tuned entry and every compiled configuration is in the tables with the same values, and nothing
// else is: the tables are the data, not a second source.
func TestTritonTablesMatchTheRegistry(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "substrate", "registry", "kernelfacts")
	var tuned struct {
		Tiles []struct {
			File                         string
			M, BM, BN, BK, Warps, Stages int64
		} `json:"tiles"`
	}
	read(t, filepath.Join(root, "estimated", "vllm-3b3ffc97-triton-fused-moe-h200.json.gz"), &tuned)
	n := 0
	for _, x := range tuned.Tiles {
		want := TunedTile{M: x.M, BM: x.BM, BN: x.BN, BK: x.BK, Warps: x.Warps, Stages: x.Stages}
		found := false
		for _, y := range tunedH200[filepath.Base(x.File)] {
			found = found || y == want
		}
		if !found {
			t.Errorf("%s M %d: %+v not in the table", x.File, x.M, want)
		}
		n++
	}
	m := 0
	for _, v := range tunedH200 {
		m += len(v)
	}
	if n != m || n == 0 {
		t.Errorf("registry %d tuned entries, table %d", n, m)
	}
	var comp struct {
		Kernels []struct {
			BM, BN, BK, Warps, Stages int64
			Gemm                      string
			Regs, Smem                uint32
			MMA                       string `json:"mma"`
			Loop                      map[string]uint32
		} `json:"kernels"`
	}
	read(t, filepath.Join(root, "compiled", "vllm-0.30-triton-3.7.1-fused-moe-fp8block-sm90a.json.gz"), &comp)
	for _, k := range comp.Kernels {
		c := TritonConfig{BM: k.BM, BN: k.BN, BK: k.BK, Warps: k.Warps, Stages: k.Stages, Down: k.Gemm == "w2"}
		l := k.Loop
		want := compiledKernel{regs: k.Regs, smem: k.Smem, mmaSync: k.MMA == "mma.sync", mma: l["wgmma"] + l["mma_sync"],
			fp32: l["fp32"], lds: l["lds"], sts: l["sts"], ldg: l["ldg"] + l["ldgsts"], sync: l["sync"],
			other: l["imad"] + l["int_alu"] + l["uniform"] + l["branch"] + l["convert"] + l["move"]}
		if got, ok := compiledFusedMoE[c]; !ok || got != want {
			t.Errorf("%+v: table %+v, registry %+v", c, got, want)
		}
	}
	if len(comp.Kernels) != len(compiledFusedMoE) || len(comp.Kernels) == 0 {
		t.Errorf("registry %d compiled configurations, table %d", len(comp.Kernels), len(compiledFusedMoE))
	}
}

func read(t *testing.T, path string, v any) {
	t.Helper()
	b, err := testgz.ReadFile(strings.TrimSuffix(path, ".gz"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}
