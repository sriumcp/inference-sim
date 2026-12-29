package coll_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN the sum of eight ranks' rows with the residual and the norm after it, and with a convolution of width 4 between them
// WHEN it runs in one kernel over a multicast address, and as a push to every peer with the norm behind it
// THEN the one kernel brings the peers' rows over as many bytes of the link, meets the ranks once, and is one launch; and the
// convolution adds to its memory traffic its state, three rows a token read and written, and its weights, read once.
func TestMulticastPushSendsWhatAPushDoes(t *testing.T) {
	one := func(tokens, conv int64) motif.Work {
		s := shape(8, tokens, 6144, coll.FlagNorm|motifs.FlagGraph)
		s.K = conv
		ws := cost(t, facts.Instance{Kernel: coll.KernelMulticastAR, Algo: coll.AlgoMulticastPush, Split: 1}, s)
		if len(ws) != 1 {
			t.Fatalf("%d launches", len(ws))
		}
		return ws[0]
	}
	for _, tokens := range []int64{1, 16, 96} {
		S := float64(tokens * 6144 * 2)
		w, bare := one(tokens, 4), one(tokens, 0)
		peers := cost(t, facts.Instance{Kernel: coll.KernelCustomAR, Algo: coll.AlgoPushOneShot}, shape(8, tokens, 6144, coll.FlagNorm|motifs.FlagGraph))
		if w.NVLSBytes+w.LinkBytes != linkBytes(peers[0]) || w.Barriers != 1 || w.Grid != float64(tokens) {
			t.Errorf("%d tokens: %g bytes over the switch and %g barriers in %g blocks; a push sends %g", tokens, w.NVLSBytes, w.Barriers, w.Grid, linkBytes(peers[0]))
		}
		if got, want := w.HBM-bare.HBM, 6*S+4*6144*2; got != want {
			t.Errorf("%d tokens: the convolution moves %g bytes, want %g", tokens, got, want)
		}
	}
}

// GIVEN an all-reduce through the switch
// WHEN its rows already stand in the symmetric buffer
// THEN it moves over the links what the copying one does, without the two copies; and a convolution inside it adds work and no traffic.
func TestInPlaceAllReduceSkipsTheCopies(t *testing.T) {
	s := shape(8, 8192, 6144, motifs.FlagGraph)
	in := cost(t, facts.Instance{Kernel: coll.KernelMulticastAR, Algo: coll.AlgoInPlace, Split: 96}, s)
	out := cost(t, facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoMultimem, Split: 8}, s)
	if len(in) != 1 || len(out) != 3 || in[0].NVLSBytes != out[1].NVLSBytes || in[0].HBM != 0 {
		t.Fatalf("in place %+v, copied %+v", in, out)
	}
	s.K = 4
	conv := cost(t, facts.Instance{Kernel: coll.KernelMulticastAR, Algo: coll.AlgoInPlace, Split: 96}, s)
	if conv[0].NVLSBytes != in[0].NVLSBytes || conv[0].CC <= in[0].CC {
		t.Errorf("with a convolution %+v, without %+v", conv[0], in[0])
	}
}
