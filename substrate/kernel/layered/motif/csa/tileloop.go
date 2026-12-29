// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelTileLoop is a kernel whose CTAs each walk a loop of equal tile products: Qwen3.8's split-K hyper-connection
// products, the scores of its pooled index and the attention over the tokens it selects (Triton and CuTe kernels under
// python/sglang/kernels/ops and srt/layers/attention/qsa at SGLang c4af57ff). The operator that launches one states its
// geometry (TileLoop), so one motif serves both engines.
const KernelTileLoop facts.KernelID = 177

// TileLoop is the geometry of one launch of KernelTileLoop.
type TileLoop struct {
	// Units are its CTAs, Steps the loop steps they run together and Longest the steps of the CTA with most. At 0 Units the
	// kernel is persistent: one CTA an SM, which share out the steps of each of Longest phases.
	Units, Steps, Longest int64
	// Levels are the powers of two (bit i: 2^i) by which the launcher may split every one of Units, whose loops it then divides:
	// the least that gives Waves CTAs an SM, or, where Capped, a step each to the longest; past them the greatest. 0: no split.
	Levels, Waves int64
	Capped        bool
	// A step multiplies Rows x Depth by Depth x Cols, Products times.
	Rows, Cols, Depth, Products int64
	// Threads of a CTA, and the Stages of its pipeline (at most 1: a step waits for its own loads).
	Threads, Stages int64
	// StepBytes is what a step reads, Bytes what the launch moves to and from memory, a line read twice counted once.
	StepBytes, Bytes int64
	// Trips are the device-wide waits outside the loop.
	Trips int64
	// Held is the shared memory a CTA holds beside its stages, in KiB, and Loads the loads of a step that wait for one
	// another where nothing is prefetched (0: one).
	Held, Loads int64
	Dtype       plan.Dtype
	// Flags: FlagSoftmax, FlagRectified, FlagSyncTiles and motifs.FlagGraph.
	Flags uint32
}

// What the loop does beside its products (family flags, bits 8-15).
const (
	// FlagSoftmax: a step's Rows x Cols scores are masked and folded into a running softmax, and the accumulated output rescaled.
	FlagSoftmax uint32 = 1 << (11 + iota)
	// FlagRectified: a step's scores are clipped at zero and summed over the heads.
	FlagRectified
	// FlagSyncTiles: the products use the warp-level instruction, not the warp-group one.
	FlagSyncTiles
	flagCapped
	// FlagUnpacked: a step converts what it reads from fp8 to bf16 and multiplies in bf16.
	FlagUnpacked
)

// unpackedOps is the CUDA-core operations of one element's conversion from fp8 to bf16 in a Triton loop: what the block-sparse
// decode's compiled step issues more over an fp8 cache than over a bf16 one, for the block of keys and values it reads.
func unpackedOps() (float64, error) {
	plain, err := facts.BlockSparse(facts.CodeAttendDecode, 16, 0, false)
	if err != nil {
		return 0, err
	}
	packed, err := facts.BlockSparse(facts.CodeAttendDecode, 16, facts.CacheFP8, false)
	return float64((packed.StepIssue-plain.StepIssue)*packed.Warps*lanes) / blockBytes, err
}

// The operations of a score: the mask, the running maximum, the scaled difference and the sum of a softmax; the clip, the
// head weight and the sum of a rectified score.
const (
	softmaxOps, rectifiedOps = 8, 3
	loopTensorOps            = 2 // a multiply and an add
	tileField                = 16
	tileMask                 = 1<<tileField - 1
	heldField, heldBits      = 3 * tileField, 8 // of Wide[2], above the levels
	heldMask                 = 1<<heldBits - 1
	loadsField, loadsMask    = heldField + heldBits, 1<<3 - 1
	kib                      = 1024
)

// Shape is t as a problem's extents.
func (t *TileLoop) Shape() motif.Shape {
	flags := t.Flags
	if t.Capped {
		flags |= flagCapped
	}
	return motif.Shape{M: t.Units, K: t.Steps, N: t.Rows<<(2*tileField) | t.Cols<<tileField | t.Depth,
		Groups: t.Threads<<(2*tileField) | t.Stages<<tileField | t.Products, Batch: t.Bytes,
		Wide: [3]int64{t.Longest, t.StepBytes, t.Loads<<loadsField | t.Held<<heldField | t.Levels<<(2*tileField) | t.Waves<<tileField | t.Trips},
		In:   t.Dtype, Out: t.Dtype, Flags: flags | Tag(KernelTileLoop)}
}

// tileLoopOf reads the geometry back.
func tileLoopOf(s *motif.Shape) TileLoop {
	return TileLoop{Units: s.M, Steps: s.K, Longest: s.Wide[0], StepBytes: s.Wide[1], Bytes: s.Batch, Dtype: s.In, Flags: s.Flags,
		Loads: s.Wide[2] >> loadsField, Held: s.Wide[2] >> heldField & heldMask,
		Levels: s.Wide[2] >> (2 * tileField) & tileMask, Waves: s.Wide[2] >> tileField & tileMask, Trips: s.Wide[2] & tileMask, Capped: s.Flags&flagCapped != 0,
		Rows: s.N >> (2 * tileField), Cols: s.N >> tileField & tileMask, Depth: s.N & tileMask,
		Threads: s.Groups >> (2 * tileField), Stages: s.Groups >> tileField & tileMask, Products: s.Groups & tileMask}
}

// launch settles t's CTAs on a device of sms SMs.
func (t *TileLoop) launch(sms int64) {
	if t.Units == 0 {
		t.Units, t.Longest = sms, t.Longest*cdiv(t.Steps, t.Longest*sms)
		return
	}
	split, wanted := int64(1), cdiv(t.Waves*sms, t.Units)
	for level, left := int64(1), t.Levels; left != 0; level, left = 2*level, left>>1 {
		if left&1 == 0 {
			continue
		}
		split = level
		if level >= wanted || t.Capped && level >= t.Longest {
			break
		}
	}
	t.Units, t.Longest = t.Units*split, cdiv(t.Longest, split)
}

// CostTileLoop (KernelTileLoop). An SM holds as many CTAs as its slots, threads and shared memory allow; the launch ends with
// its last CTA.
func CostTileLoop(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t := tileLoopOf(&s)
	if t.Units < 0 || t.Units == 0 && t.Longest <= 0 || t.Steps < 0 || t.Rows <= 0 || t.Cols <= 0 || t.Depth <= 0 || t.Products <= 0 || t.Threads <= 0 || t.Held > heldMask || t.Loads > loadsMask || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("tile loop: %+v", t)
	}
	t.launch(int64(env.SMs))
	units, steps := float64(t.Units), float64(t.Steps)/float64(t.Units)
	w := motif.NewWork()
	w.Grid, w.Units = units, units
	w.Occ = float64(max(min(smCTAs, smThreads/t.Threads, smSmem/(max(t.Stages, 1)*t.StepBytes+t.Held*kib+ctaSmem)), 1))
	scores := t.Rows * t.Cols
	tensor := float64(loopTensorOps*scores*t.Depth*t.Products) * steps
	switch t.Dtype {
	case plan.DtypeBF16:
		w.TCBF16 = tensor
	case plan.DtypeFP8:
		w.TCFP8 = tensor
	default:
		return dst, fmt.Errorf("tile loop over %q", t.Dtype)
	}
	if t.Flags&FlagSyncTiles != 0 {
		w.MMAV2 = 1
	}
	switch {
	case t.Flags&FlagSoftmax != 0:
		w.CC, w.SFU = float64(softmaxOps*scores+t.Rows*t.Depth)*steps, float64(scores)*steps
	case t.Flags&FlagRectified != 0:
		w.CC = float64(rectifiedOps*scores) * steps
	}
	if t.Flags&FlagUnpacked != 0 {
		ops, err := unpackedOps()
		if err != nil {
			return dst, err
		}
		w.CC += ops * float64(t.StepBytes) * steps
	}
	w.UChain, w.UGdep = float64(t.Products)*steps, float64(t.Trips)
	if t.Stages <= 1 { // nothing is prefetched
		w.UGdep += float64(max(t.Loads, 1)) * steps
		w.MemSerial = 1
	}
	w.HBM = float64(t.Bytes)
	w.L2 = math.Max(float64(t.Steps*t.StepBytes), w.HBM)
	if t.Steps > 0 {
		even := math.Ceil(units/(float64(env.SMs)*w.Occ)) * steps
		w.Skew = math.Max(float64(t.Longest)/even, 1)
	}
	w.Graph = motifs.Graph(&s)
	motifs.Pipelined(&w, t.Stages, t.StepBytes)
	return append(dst, w), nil
}

func init() { motifs.Register(KernelTileLoop, CostTileLoop) }
