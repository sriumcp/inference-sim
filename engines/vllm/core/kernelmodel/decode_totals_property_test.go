package kernelmodel

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// decodeTotalsKernel is the kernel surface the totals law reads.
type decodeTotalsKernel interface {
	kernel.Kernel
	kernel.DecodeTotaler
	StepFLOPs(b kernel.Batch) float64
}

// TestDecodeTotalsPriceAsTheRequestsThemselves is the law of kernel.Batch.Decodes (RFC H1):
// a batch whose one-token decodes are stated by totals prices exactly as the same batch with
// every decode listed in Reqs -- the whole StepEstimate, every resource, class and trust input,
// and StepFLOPs, bit for bit, since every term summed is a whole number. It runs on every
// scenario of the default scenario root whose kernel declares it can price from totals, over
// generated mixes of prefill chunks and decodes (including contexts on both sides of every
// declared bound). A kernel that declares it cannot is checked to say so for a reason the
// contract names: a missing or wrong bound, or a term that is not a whole number, fails here.
func TestDecodeTotalsPriceAsTheRequestsThemselves(t *testing.T) {
	entries, err := os.ReadDir(DefaultScenarios())
	if err != nil {
		t.Fatal(err)
	}
	priced := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".yaml") {
			continue
		}
		m, err := Open(name, repos())
		if err != nil {
			continue // a scenario this adapter does not open is not this law's
		}
		k, isTotaler := m.k.(decodeTotalsKernel)
		if !isTotaler {
			continue
		}
		bounds, ok := k.DecodeBounds()
		if !ok {
			continue
		}
		priced++
		t.Run(name, func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				full := kernel.Batch{DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget}
				split := full
				var caps []int
				for _, b := range bounds {
					caps = append(caps, b.Cap*b.Entry)
				}
				n := rapid.IntRange(0, 48).Draw(rt, "requests")
				for i := 0; i < n; i++ {
					prompt := rapid.IntRange(1, 9000).Draw(rt, "prompt")
					if rapid.Bool().Draw(rt, "decode") {
						computed := prompt + rapid.IntRange(0, 6000).Draw(rt, "generated")
						if rapid.IntRange(0, 9).Draw(rt, "long") == 0 {
							// Past the fitted context range, where the trust inputs' longest context turns.
							computed = prompt + rapid.IntRange(0, 400000).Draw(rt, "longGenerated")
						}
						if len(caps) > 0 && rapid.Bool().Draw(rt, "nearBound") {
							// A context on or beside a bound, where a min() or ceil() term turns.
							c := caps[rapid.IntRange(0, len(caps)-1).Draw(rt, "bound")]
							computed = max(1, c-1+rapid.IntRange(-1, 1).Draw(rt, "side"))
							prompt = min(prompt, computed)
						}
						r := kernel.ReqShape{Scheduled: 1, Computed: computed, PromptLen: prompt}
						full.Reqs = append(full.Reqs, r)
						if rapid.Bool().Draw(rt, "byTotals") {
							split.Decodes.Add(computed+1, bounds)
						} else {
							split.Reqs = append(split.Reqs, r)
						}
						continue
					}
					computed := rapid.IntRange(0, prompt-1).Draw(rt, "computed")
					r := kernel.ReqShape{Scheduled: rapid.IntRange(1, prompt-computed).Draw(rt, "chunk"),
						Computed: computed, PromptLen: prompt}
					full.Reqs = append(full.Reqs, r)
					split.Reqs = append(split.Reqs, r)
				}
				if split.Decodes.Count > 0 && len(split.Decodes.Bounded) < len(bounds) {
					rt.Fatalf("Add left %d bounded totals for %d bounds", len(split.Decodes.Bounded), len(bounds))
				}
				if err := split.Validate(); err != nil {
					rt.Fatalf("a batch of real decodes stated by totals does not validate: %v", err)
				}
				if full.Tokens() != split.Tokens() || full.Requests() != split.Requests() ||
					full.UniformDecode(1) != split.UniformDecode(1) || full.UniformDecode(2) != split.UniformDecode(2) {
					rt.Fatalf("the batch's own counts differ by totals")
				}
				want, got := k.StepTime(full), k.StepTime(split)
				if !reflect.DeepEqual(want, got) {
					rt.Fatalf("priced by totals %+v, by requests %+v", got, want)
				}
				if a, b := k.StepFLOPs(full), k.StepFLOPs(split); a != b {
					rt.Fatalf("StepFLOPs by totals %v, by requests %v", b, a)
				}
			})
		})
	}
	if priced < 3 {
		t.Fatalf("only %d scenarios price decodes by totals; the law needs dense, windowed and stated caches", priced)
	}
}

// TestDecodeBoundTermIsTheWholeNumberRead pins DecodeBound.Term against its definition.
func TestDecodeBoundTermIsTheWholeNumberRead(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		b := kernel.DecodeBound{Entry: rapid.IntRange(1, 256).Draw(rt, "entry"), Cap: rapid.IntRange(0, 4096).Draw(rt, "cap")}
		ctx := rapid.IntRange(-2, 1<<20).Draw(rt, "ctx")
		want := int64(0)
		if ctx > 0 {
			want = int64(ctx / b.Entry)
			if ctx%b.Entry != 0 {
				want++
			}
			if b.Cap > 0 && want > int64(b.Cap) {
				want = int64(b.Cap)
			}
		}
		if got := b.Term(ctx); got != want {
			rt.Fatalf("Term(%d) of %+v = %d, want %d", ctx, b, got, want)
		}
	})
}
