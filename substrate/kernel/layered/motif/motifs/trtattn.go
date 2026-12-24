// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's TRT-LLM generated attention on compute
// capability 10, which ships as compiled binaries without source.

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelTRTAttention is one TRT-LLM generated attention launch (csrc/trtllm_fmha_kernel_launcher.cu, flashinfer
// v0.7.6.post1).
const KernelTRTAttention facts.KernelID = 116

// generationRows is the most queries a request brings to a generation kernel: a speculative verify's rows run there
// (trtllm_mha_backend.py forward_extend under target verify, spec_dec_params), sharing one read of the cache.
const generationRows = 16

// TRTAttention is KernelTRTAttention. Shape {Batch requests, M queries, K keys per request, N head dim, Groups
// Hq<<16|Hkv, In the cache type, Flags FlagGraph and the window}.
func TRTAttention(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hkv := Heads(&s)
	if s.Batch <= 0 || s.M <= 0 || s.K < s.M || s.N <= 0 || hkv <= 0 || hq%hkv != 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("trt attention: requests %d, queries %d, keys %d, head dim %d, heads %d/%d", s.Batch, s.M, s.K, s.N, hq, hkv)
	}
	f, sms, win := &trtform.Attention, float64(env.SMs), Window(&s)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = sms, sms, 1, Graph(&s)
	if s.M == 1 || s.M <= generationRows && s.K > s.M {
		k, read := s.K, f.ReadBF16
		if win > 0 {
			k = min(k, win)
		}
		if s.In.Bits() < 16 {
			read = f.ReadFP8
		}
		w.HBM = float64(s.Batch*k*2*hkv*s.N*int64(s.In.Bits())/8) * read
		// The heads' waves run while the cache streams in, so the two overlap as every kernel's compute and memory do.
		w.Dep = f.DecodeTrips
		w.Clocks = float64(s.Batch) * (f.DecodeKV*float64(hkv) + f.DecodeQ*float64(s.M*hq)) / sms
		return append(dst, w), nil
	}
	// The scores of the causal triangle over the new keys, the rectangle over the cached ones and the edge.
	m := float64(s.M)
	scores := float64(s.M*(s.K-s.M)) + float64(s.M*s.M/2)*f.Causal + float64(s.M/2)*f.Tile
	if edge := float64(win) + f.Tile; win > 0 && edge < float64(s.K) {
		in := m * edge
		if s.M == s.K {
			in -= edge * float64(int64(edge)/2)
		}
		scores = min(scores, in)
	}
	perScore := f.ScoreClocks + f.ExpClocks/ExpRate(env)
	w.Clocks = float64(s.Batch*hq) * scores * perScore / sms
	w.HBM = float64(s.Batch*s.M*(hq+hkv)*s.N*2*2) * f.IO
	w.MemSerial = 1
	w.Dep = f.PrefillTrips
	return append(dst, w), nil
}

// ExpRate is the chip's exponential-unit throughput over compute capability 10.0's (trtform.ExpRate).
func ExpRate(env *motif.Env) float64 {
	if env != nil && env.Chip != nil {
		if r, ok := trtform.ExpRate[env.Chip.ComputeCapability]; ok {
			return r
		}
	}
	return 1
}

func init() { Register(KernelTRTAttention, TRTAttention) }
