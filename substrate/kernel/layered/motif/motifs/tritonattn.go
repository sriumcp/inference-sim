// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package motifs

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// SGLang's Triton attention on compute capability 10 (attention_backend triton; EXT extend_attention.py and DEC
// decode_attention.py of python/sglang/kernels/ops/attention @c4af57ff), over a bf16 cache. Shape {Batch requests, M queries, K
// keys per request, N head dim, Groups Hq<<16|Hkv, In bf16, Flags FlagGraph}.
const (
	// KernelTritonExtend is a prompt chunk's: a program per request, query head and tile of queries, each walking the cached keys
	// and then the new ones up to its own. Instance: Tile the query and key tiles.
	KernelTritonExtend facts.KernelID = 175
	// KernelTritonDecode is one query a request: a program per request, tile of query heads and split of the keys, then one per
	// request and query head that merges the splits. Instance: Tile the head and key tiles, Split the most splits.
	KernelTritonDecode facts.KernelID = 176
)

const (
	tritonSMCTAs    = 32
	tritonSMThreads = 2048
	tritonSMRegs    = 65536
	tritonSMSmem    = 228 * 1024
	tritonCTASmem   = 1024
	tritonLanes     = 32
	tritonIssueOps  = 2  // an issued instruction in operations per lane: the FP32 peak counts two per lane per cycle
	tritonMinSplit  = 32 // DEC _MIN_BLOCK_KV: a split's keys are a multiple of it
	tritonIndex     = 8  // bytes of a kv_indices entry
	tritonLogKeys   = 64 // the context of one core share in get_num_kv_splits_triton
	tritonElem      = 2  // bf16
	tritonPartial   = 4  // a split's partial output and log-sum are fp32
)

// tritonPhase is a loop of a program: its compiled code, the steps a program runs on average and at most, and the dependent
// round trips a step waits for.
type tritonPhase struct {
	code        facts.BlockSparseKernel
	steps, most float64
	trips       int64
}

// tritonProgram is the work of units programs that run the phases in turn. No load is prefetched where serial.
func tritonProgram(units float64, sms int, trips int64, serial bool, phases ...tritonPhase) motif.Work {
	k := &phases[0].code
	threads := k.Warps * tritonLanes
	w := motif.NewWork()
	w.Grid, w.Units, w.MMAV2 = units, units, float64(k.Sync)
	w.Occ = float64(max(min(tritonSMCTAs, tritonSMThreads/threads, tritonSMRegs/(k.Regs*threads), tritonSMSmem/(k.Smem+tritonCTASmem)), 1))
	issued, longest := float64(k.Fixed), float64(k.Fixed)
	w.UChain, w.UGdep = float64(k.FixedBars), float64(trips)
	for _, p := range phases {
		issued += p.steps * float64(p.code.Step)
		longest += p.most * float64(p.code.Step)
		w.UChain += p.steps * float64(p.code.StepBars)
		w.UGdep += p.steps * float64(p.trips)
		w.TCBF16 += p.steps * float64(p.code.Tensor)
		w.SFU += p.steps * float64(p.code.SFU*threads)
	}
	w.CC = issued * float64(threads*tritonIssueOps)
	if serial {
		w.MemSerial = 1
	}
	// The launch ends with its last program: the SMs' equal share, or the longest program where that is more.
	w.Skew = max(longest/(math.Ceil(units/(float64(sms)*w.Occ))*issued), 1)
	return w
}

func tritonShape(s *motif.Shape, env *motif.Env) (hq, hkv int64, err error) {
	hq, hkv = Heads(s)
	if s.Batch <= 0 || s.M <= 0 || s.K < s.M || hkv <= 0 || hq%hkv != 0 || s.In.Bits() != 8*tritonElem || Window(s) != 0 || env == nil || env.SMs <= 0 {
		return 0, 0, fmt.Errorf("triton attention: requests %d, queries %d, keys %d, head dim %d, heads %d/%d, cache %s, window %d", s.Batch, s.M, s.K, s.N, hq, hkv, s.In, Window(s))
	}
	return hq, hkv, nil
}

// TritonExtend is KernelTritonExtend.
func TritonExtend(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hkv, err := tritonShape(&s, env)
	if err != nil {
		return dst, err
	}
	cached, err := facts.TritonAttention(facts.TritonExtendCached, s.N)
	if err != nil {
		return dst, err
	}
	fresh, err := facts.TritonAttention(facts.TritonExtendNew, s.N)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 {
		return dst, fmt.Errorf("triton attention: tile %dx%d", bm, bn)
	}
	rows, prefix := Cdiv(s.M, bm), float64(Cdiv(s.K-s.M, bn))
	_, triangle, longest := tileIters(s.M, s.M, 1, bm, bn, false, true, -1)
	w := tritonProgram(float64(s.Batch*hq*rows), env.SMs, 2, true,
		tritonPhase{cached, prefix, prefix, 3}, // the key's index, the keys, then the values
		tritonPhase{fresh, float64(triangle) / float64(rows), float64(longest), 2})
	key := 2 * s.N * tritonElem // a key and its value
	w.HBM = float64(s.Batch * (2*s.M*hq*s.N*tritonElem + s.K*hkv*key + (s.K-s.M)*tritonIndex))
	w.L2 = max(w.Units*(prefix+float64(triangle)/float64(rows))*float64(bn*key), w.HBM)
	w.Graph = Graph(&s)
	return append(dst, w), nil
}

// TritonDecode is KernelTritonDecode.
func TritonDecode(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hkv, err := tritonShape(&s, env)
	if err != nil {
		return dst, err
	}
	split, err := facts.TritonAttention(facts.TritonDecodeSplit, s.N)
	if err != nil {
		return dst, err
	}
	merge, err := facts.TritonAttention(facts.TritonDecodeMerge, s.N)
	if err != nil {
		return dst, err
	}
	bh, bn, most := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Split)
	if s.M != 1 || hq == hkv || bh <= 0 || bn <= 0 || most <= 0 {
		return dst, fmt.Errorf("triton attention decode: %d queries a request, heads %d/%d (grouped heads and one query only), tile %dx%d, %d splits", s.M, hq, hkv, bh, bn, most)
	}
	heads := s.Batch * hkv * Cdiv(hq/hkv, bh)
	splits, keys := tritonSplits(s.K, s.Batch*Cdiv(hq, min(bh, hq/hkv)), most, int64(env.SMs))
	g := Graph(&s)
	steps := float64(Cdiv(keys, bn))
	// The splits' keys are prefetched a step ahead; their indices are not.
	w := tritonProgram(float64(heads*splits), env.SMs, 2, false, tritonPhase{split, steps, steps, 1})
	key, partial := 2*s.N*tritonElem, s.Batch*hq*splits*(s.N+1)*tritonPartial
	w.HBM = float64(s.Batch*(s.K*hkv*key+s.K*tritonIndex+hq*s.N*tritonElem) + partial)
	w.L2 = max(w.Units*steps*float64(bn*key), w.HBM)
	w.Graph = g
	m := tritonProgram(float64(s.Batch*hq), env.SMs, 2, false, tritonPhase{code: merge})
	m.SFU = float64(merge.SFU * merge.Warps * tritonLanes)
	m.HBM = float64(partial + s.Batch*hq*s.N*tritonElem)
	m.L2, m.Graph = m.HBM, g
	return append(dst, w, m), nil
}

// tritonSplits is get_num_kv_splits_triton (python/sglang/kernels/ops/attention/metadata.py) over requests of one length: the
// splits a request's keys take where programs of one split each launch, and a split's keys. A longer context takes more, as if the
// GPU had log2(keys/64) times its SMs.
func tritonSplits(keys, programs, most, sms int64) (splits, each int64) {
	share := int64(tritonLogKeys)
	cores := int64(float64(sms) * max(math.Log2(float64(keys)/float64(share)), 1))
	n := Cdiv(keys, Cdiv(keys, min(Cdiv(cores, programs), most)))
	each = Cdiv(Cdiv(keys, n), tritonMinSplit) * tritonMinSplit
	return Cdiv(keys, each), each
}

func init() {
	Register(KernelTritonExtend, TritonExtend)
	Register(KernelTritonDecode, TritonDecode)
}
