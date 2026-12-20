package scaledmm

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func readGz(t *testing.T, path string, v any) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(z).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func blockProblem(m, n, k int64) *dispatch.Query {
	return &dispatch.Query{Row: facts.Row{Library: Row.Library, Variant: Row.Variant}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM,
		Shape: motif.Shape{M: m, N: n, K: k, In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: motifs.FlagGraph | gemm.FlagBlockScaled}}}
}

func costBlock(t *testing.T, m, n, k int64) (facts.Instance, motif.Work) {
	t.Helper()
	q := blockProblem(m, n, k)
	c, err := Rule(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := motifs.Coster{}.Cost(c.Instance(), q.Desc.Shape, motif.Load{}, facts.KernelFacts{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Instance(), w
}

// GIVEN round 3's CUTLASS blockwise lowering (breadth/lower_gemm.py gemm() with
// lowering/vllm_fp8_linear.py cutlass_fp8_block_configs; fixture by w4/fixtures_cutlass_block.py) at six
// (N, K) and twenty M from 1 to 8192, both sides of the M % 4 swap
// WHEN a block-scaled problem on the _C.cutlass_scaled_mm row is chosen (Layer 4) and costed (Layer 3)
// THEN the GEMM's grid, occupancy, units, fp8 tensor work, promotion work, ilp, dependent chain, HBM
// and L2 bytes equal round 3's to 1e-9 relative (HBM: round 3's cold-weight hit fraction is ~1e-40).
func TestBlockwiseMatchesRound3(t *testing.T) {
	// The fixture's keys are round 3's column names.
	var raw struct {
		Cases []map[string]float64 `json:"cases"`
	}
	readGz(t, filepath.Join("testdata", "r3_cutlass_block.json.gz"), &raw)
	if len(raw.Cases) < 100 {
		t.Fatalf("only %d cases", len(raw.Cases))
	}
	swaps := map[bool]int{}
	for _, c := range raw.Cases {
		m, n, k := int64(c["m"]), int64(c["n"]), int64(c["k"])
		inst, w := costBlock(t, m, n, k)
		_, _, swap := unpack(inst.Algo)
		swaps[swap]++
		for _, f := range []struct {
			name      string
			got, want float64
		}{
			{"grid", w.Grid, c["grid"]}, {"occ", w.Occ, c["occ"]}, {"units", w.Units, c["units"]},
			{"u_tc_fp8", w.TCFP8, c["u_tc_fp8"]}, {"u_cc", w.CC, c["u_cc"]}, {"ilp", w.ILP, c["ilp"]},
			{"u_chain", w.UChain, c["u_chain"]}, {"hbm", w.HBM, c["hbm_bytes"]}, {"l2", w.L2, c["l2_bytes"]},
		} {
			if d := math.Abs(f.got-f.want) / math.Max(math.Abs(f.want), 1); d > 1e-9 {
				t.Errorf("M %d N %d K %d %s: %.17g, round 3 %.17g", m, n, k, f.name, f.got, f.want)
			}
		}
	}
	if swaps[true] == 0 || swaps[false] == 0 {
		t.Fatalf("the fixture does not reach both configurations: %v", swaps)
	}
}

func unpack(a uint8) (cm, cn int, swap bool) { return int(a & 7), int((a >> 3) & 7), a&(1<<6) != 0 }

// GIVEN block-scaled problems at M 1..1024 on several weights
// WHEN the rule chooses (scaled_mm_blockwise_sm90_fp8_dispatch.cuh:210-224@3b3ffc97)
// THEN M % 4 != 0 runs the ping-pong 128 x 16 swap-AB kernel without a cluster, every other M the
// cooperative 128 x 128 kernel with a 1 x 2 cluster; the per-token rule is never reached; and the
// laws of the GEMM hold: its tiles cover the output (units x tensor work >= 2·M·N·K) and its HBM
// bytes are the compulsory bytes, strictly increasing in M.
func TestBlockwiseDispatchAndLaws(t *testing.T) {
	for _, nk := range [][2]int64{{2048, 3072}, {3072, 1536}, {7168, 16384}, {1000, 3000}} {
		n, k := nk[0], nk[1]
		prev := 0.0
		for m := int64(1); m <= 1024; m++ {
			inst, w := costBlock(t, m, n, k)
			cm, cn, swap := unpack(inst.Algo)
			if inst.Kernel != gemm.KernelFP8Blockwise {
				t.Fatalf("M %d: kernel %d", m, inst.Kernel)
			}
			want := [3]uint16{128, 128, 128}
			if m%4 != 0 {
				want = [3]uint16{128, 16, 128}
			}
			if swap != (m%4 != 0) || inst.Tile != want || cm != 1 || cn != map[bool]int{true: 1, false: 2}[swap] {
				t.Fatalf("M %d: tile %v cluster %dx%d swap %v", m, inst.Tile, cm, cn, swap)
			}
			if w.Units*w.TCFP8 < float64(2*m*n*k) {
				t.Fatalf("N %d K %d M %d: tiles do %g tensor operations, the problem %d", n, k, m, w.Units*w.TCFP8, 2*m*n*k)
			}
			if w.HBM <= prev {
				t.Fatalf("N %d K %d M %d: HBM %g after %g", n, k, m, w.HBM, prev)
			}
			prev = w.HBM
		}
	}
	// Without the flag the per-token rule answers (the flag alone routes the problem).
	q := blockProblem(64, 2048, 3072)
	q.Desc.Shape.Flags &^= gemm.FlagBlockScaled
	c, err := Rule(q, nil)
	if err != nil || c.Instance().Kernel != gemm.KernelFP8ScaledMM {
		t.Fatalf("per-token problem: kernel %d, %v", c.Instance().Kernel, err)
	}
}

// GIVEN the registry's Layer 2 facts of vLLM's csrc at the pin (the wheel's _C.cutlass_scaled_mm
// group for sm_90a)
// WHEN its cutlass_3x_gemm_fp8_blockwise kernels with a bf16 output are read
// THEN they are exactly the two configurations the rule chooses (128 x 16 ping-pong and 128 x 128
// cooperative), each compiled to 384 threads at a register count whose register file admits one CTA
// per SM, the occupancy the motif takes.
func TestBlockwiseConfigurationsAreTheShippedKernels(t *testing.T) {
	var file struct {
		Groups []struct {
			Variant string            `json:"variant"`
			Arch    string            `json:"arch"`
			Kernels []json.RawMessage `json:"kernels"`
		} `json:"groups"`
	}
	readGz(t, filepath.Join("..", "..", "..", "..", "substrate", "registry", "kernelfacts",
		"vllm-csrc-3b3ffc977c2acdaebfd3b02ac61ad88584266408.json.gz"), &file)
	const smRegs = 65536 // sm_90 register file per SM (CUDA C Programming Guide, compute capability 9.0)
	found := map[string]bool{}
	for _, g := range file.Groups {
		if g.Variant != Row.Variant || g.Arch != "sm_90a" {
			continue
		}
		prev := ""
		for _, raw := range g.Kernels {
			// Front-coded: [shared, suffix, arch, member, cubin, regs, maxreg, frame, smem, maxntid, reqntid, cluster, mbar]
			// (substrate/kernel/kernelfacts/coding.go).
			var k []json.RawMessage
			if err := json.Unmarshal(raw, &k); err != nil {
				t.Fatal(err)
			}
			var shared int
			var suffix string
			var regs uint32
			var maxntid [3]uint32
			if json.Unmarshal(k[0], &shared) != nil || json.Unmarshal(k[1], &suffix) != nil || json.Unmarshal(k[5], &regs) != nil ||
				json.Unmarshal(k[9], &maxntid) != nil {
				t.Fatalf("kernel entry %s", raw)
			}
			name := prev[:shared] + suffix
			prev = name
			if !strings.Contains(name, "cutlass_3x_gemm_fp8_blockwise") || !strings.Contains(name, "bfloat16") {
				continue
			}
			var cfg string
			switch {
			// The mangled tile and cluster: ping-pong Shape<_128, _16, _128>, cooperative Cluster <_1, _2, _1>.
			case strings.Contains(name, "PingpongFP8Blockwise") && strings.Contains(name, "ILi16EE"):
				cfg = BlockwisePingpong.Name
			case strings.Contains(name, "CooperativeFP8Blockwise") && strings.Contains(name, "ILi2EE"):
				cfg = BlockwiseCooperative.Name
			default:
				t.Fatalf("an unexpected blockwise kernel: %s", name)
			}
			threads := int64(maxntid[0])
			if threads != 384 || smRegs/(int64(regs)*threads) != 1 {
				t.Errorf("%s: %d threads at %d registers (occupancy %d)", cfg, threads, regs, smRegs/(int64(regs)*max(threads, 1)))
			}
			found[cfg] = true
		}
	}
	if len(found) != 2 || !found[BlockwisePingpong.Name] || !found[BlockwiseCooperative.Name] {
		t.Fatalf("shipped bf16 blockwise configurations %v, want the rule's two", found)
	}
}
