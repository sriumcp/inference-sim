// Original to inference-sim.

package kernelfacts

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

type tileDoc struct {
	Engine string `json:"engine"`
	Device string `json:"device"`
	Tiles  []struct {
		File   string `json:"file"`
		M      int    `json:"m"`
		BM     int    `json:"bm"`
		BN     int    `json:"bn"`
		BK     int    `json:"bk"`
		Warps  int    `json:"warps"`
		Stages int    `json:"stages"`
		ABytes int    `json:"a_bytes"`
		BBytes int    `json:"b_bytes"`
	} `json:"tiles"`
}

// Every tile an engine tuned on the H200 compiled there (the tuner records only configs that ran),
// so the estimate of its shared memory fits the sm_90 per-block limit; and the tile is a legal
// Triton launch (power-of-two blocks, 1-16 warps, at least one stage). The rule is tight: the
// tuned configs include tiles whose stages x (A+B) tiles would not fit, so counting every stage
// is refuted by them.
func TestEveryTunedH200TritonTileFitsTheChip(t *testing.T) {
	files, _ := filepath.Glob("../../registry/kernelfacts/estimated/*-triton-fused-moe-h200.json.gz")
	if len(files) < 2 {
		t.Fatalf("want the vLLM and SGLang tile files, found %v", files)
	}
	pow2 := func(x int) bool { return x > 0 && x&(x-1) == 0 }
	lim := int(smemPerBlock["sm_90"])
	refuted := 0
	for _, f := range files {
		b, err := ReadData(f)
		if err != nil {
			t.Fatal(err)
		}
		var d tileDoc
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		if d.Device != "NVIDIA_H200" || len(d.Tiles) == 0 {
			t.Fatalf("%s: device %q, %d tiles", f, d.Device, len(d.Tiles))
		}
		for _, x := range d.Tiles {
			tile := TritonTile{BM: x.BM, BN: x.BN, BK: x.BK, Warps: x.Warps, Stages: x.Stages, ABytes: x.ABytes, BBytes: x.BBytes}
			if !pow2(x.BM) || !pow2(x.BN) || !pow2(x.BK) || !pow2(x.Warps) || x.Warps > 16 || x.Stages < 1 || x.ABytes < 1 || x.BBytes < 1 {
				t.Errorf("%s %s M=%d: not a Triton launch: %+v", d.Engine, x.File, x.M, tile)
				continue
			}
			if s := tile.EstimatedSmem(); s > lim {
				t.Errorf("%s %s M=%d: estimated %d B of shared memory, over sm_90's %d", d.Engine, x.File, x.M, s, lim)
			}
			if x.Stages*(x.BM*x.BK*x.ABytes+x.BK*x.BN*x.BBytes) > lim {
				refuted++
			}
			if tile.Threads() != 32*x.Warps {
				t.Errorf("threads of %d warps: %d", x.Warps, tile.Threads())
			}
		}
	}
	if refuted == 0 {
		t.Error("no tuned tile refutes counting every stage; the stages-1 rule is not shown tight")
	}
}
