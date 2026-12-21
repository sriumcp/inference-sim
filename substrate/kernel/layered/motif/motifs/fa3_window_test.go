package motifs

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// fa3Main is the FA3 main kernel's work for b requests of sq queries over sk keys with window w.
func fa3Main(t *testing.T, b, sq, sk, w, hq, hkv, d, BM, BN int64) motif.Work {
	t.Helper()
	s := motif.Shape{Batch: b, M: sq, K: sk, N: d, Groups: hq<<16 | hkv, In: plan.DtypeBF16, Flags: uint32(w) << WindowShift}
	a := FA3NonTMA | FA3Pack
	if WindowLeft(w, sk) >= 0 {
		a |= FA3Local
	}
	ws, err := FA3(facts.Instance{Kernel: KernelFA3, Tile: [3]uint16{uint16(BM), uint16(BN)}, Split: 1, Algo: a}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws[0]
}

// GIVEN a sliding-window FA3 call (decode, and a short chunk), packed GQA, one split
// WHEN the context grows past window+kBlockN
// THEN the key blocks each tile visits and the KV bytes read do not change (law), and for decode they
// are the source's count: the window starts at the exact token n_offset = sk-sq-window_size_left, so
// a decode query visits ceil(window/kBlockN) blocks and reads window keys per KV head
// (vllm-flash-attn 8bfb5666 hopper/block.h:24-35; the KV loads start at n_offset,
// hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:751,786), not a block-aligned start.
func TestFA3WindowReadsAreContextFree(t *testing.T) {
	const b, hq, hkv, d, elem = 128, 64, 8, 64, 2
	for _, tile := range [][2]int64{{192, 160}, {128, 128}, {64, 192}} {
		BM, BN := tile[0], tile[1]
		for _, w := range []int64{128, 200, 1024, 4096} {
			for _, sq := range []int64{1, 16} {
				var ref motif.Work
				for i, sk := range []int64{w + BN + sq, w + BN + sq + 37, 3*w + 5*BN + 11, 65536, 131071} {
					m := fa3Main(t, b, sq, sk, w, hq, hkv, d, BM, BN)
					qo := float64(2 * b * sq * hq * d * elem)
					kv := m.HBM - qo
					blocks := m.TCBF16 / float64(4*BM*BN*RoundHD(d))
					if i == 0 {
						ref = m
						if sq == 1 {
							if want := float64(b * hkv * w * 2 * d * elem); kv != want {
								t.Errorf("tile %v w %d: KV bytes %v, want %v (window keys per KV head)", tile, w, kv, want)
							}
							if want := float64(Cdiv(w, BN)); blocks != want {
								t.Errorf("tile %v w %d: blocks per tile %v, want ceil(w/BN) %v", tile, w, blocks, want)
							}
						}
						continue
					}
					if m.HBM != ref.HBM || m.TCBF16 != ref.TCBF16 || m.CC != ref.CC {
						t.Errorf("tile %v w %d sq %d sk %d: HBM %v TC %v CC %v, at the first context %v %v %v", tile, w, sq, sk, m.HBM, m.TCBF16, m.CC, ref.HBM, ref.TCBF16, ref.CC)
					}
				}
			}
		}
	}
}
