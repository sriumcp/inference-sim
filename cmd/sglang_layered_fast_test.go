// EXPERIMENTAL (DESIGN_R4 §2.9): the fast-by-construction laws (internal/layeredfast) on every
// catalog model the SGLang engine lowers onto the layered core. The families are derived, as the
// vLLM engine's are: every graph under substrate/catalog/models is tried on one H200 node, and a
// model the core refuses is recorded with its refusal.

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/internal/layeredfast"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

type sglFamily struct {
	model, arch string
	doc         string // the deployment that lowered; empty when refused
	refusal     string
	typed       bool
}

func sglDoc(model string, tp int, eng string) string {
	return fmt.Sprintf(`kind: Scenario
name: f
model: %s
engine: {kind: sglang}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {%s}
`, model, tp, eng)
}

// sglLadder is the deployments tried for a model, in order: tp 1, 2, 4, 8, each with the default
// engine block, with remote code trusted, and with the radix cache off as well.
func sglLadder(model string) []string {
	var out []string
	for _, tp := range []int{1, 2, 4, 8} {
		out = append(out, sglDoc(model, tp, ""), sglDoc(model, tp, "trust_remote_code: true"),
			sglDoc(model, tp, "trust_remote_code: true, disable_radix_cache: true"))
	}
	return out
}

// sglangLayeredOfDoc opens doc's pool on the layered core as the engine assembles it.
func sglangLayeredOfDoc(doc string) (*latencykernel.Layered, error) {
	_, k, err := sglangOpenDoc(doc)
	return k, err
}

// sglangOpenDoc is sglangLayeredOfDoc with the inputs the kernel was opened from.
func sglangOpenDoc(doc string) (in latencykernel.Inputs, lk *latencykernel.Layered, err error) {
	if strings.Contains(doc, "b200") || strings.Contains(doc, "gb300") { // the B200 constants of the layered core are an overlay
		catalogOverlays, registryOverlays = []string{blackwellCatalog}, []string{blackwellTheta}
		defer func() { catalogOverlays, registryOverlays = nil, nil }()
	}
	data, err := runData()
	if err != nil {
		return in, nil, err
	}
	dir, err := os.MkdirTemp("", "sglfast")
	if err != nil {
		return in, nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		return in, nil, err
	}
	r := sglangRepos(dir, data)
	in, err = latencykernel.OpenInputs("s.yaml", r, 0)
	if err != nil {
		return in, nil, err
	}
	if in.Lowered == nil {
		if in.Lowered, err = r.Lower(in); err != nil {
			return in, nil, err
		}
	}
	in.DraftFirstPassRows, in.DraftPassRequests = in.Lowered.Plan.Drafts.FirstPassRows, in.Lowered.Plan.Drafts.PassRequests
	k, err := latencykernel.NewGrouped(in, latencykernel.GroupWith(in.Rules))
	if err != nil {
		return in, nil, err
	}
	l, err := sglangLayeredKernel(in, k, sglangLayers{Rules: sgldispatch.Set, Facts: sgldispatch.Facts{Next: motifs.FactFree{}},
		Aliases: sglanglower.LayeredAliases(), RoleAliases: sglanglower.LayeredRoleAliases()})
	if err != nil {
		return in, nil, err
	}
	lk, ok := l.(*latencykernel.Layered)
	if !ok {
		return in, nil, fmt.Errorf("the kernel is %T, not the layered core", l)
	}
	return in, lk, nil
}

var sglLayerRefusal = regexp.MustCompile(`^layer [1-6] \(|is not lowered \(inference-sim/inference-sim#[0-9]+\)`)

var (
	sglOnce    sync.Once
	sglDerived []sglFamily
	sglErr     error
)

func deriveSGLangFamilies(t *testing.T) []sglFamily {
	t.Helper()
	sglOnce.Do(func() {
		root := filepath.Join("..", "substrate", "catalog", "models")
		ents, err := os.ReadDir(root)
		if err != nil {
			sglErr = err
			return
		}
		for _, e := range ents {
			var g struct {
				Global struct {
					Architecture string `yaml:"architecture"`
				} `yaml:"global"`
			}
			b, err := os.ReadFile(filepath.Join(root, e.Name(), "graph.yaml"))
			if err != nil {
				sglErr = err
				return
			}
			if err := yaml.Unmarshal(b, &g); err != nil {
				sglErr = fmt.Errorf("%s: %w", e.Name(), err)
				return
			}
			f := sglFamily{model: e.Name(), arch: g.Global.Architecture}
			var first error
			for _, d := range sglLadder(e.Name()) {
				if _, err := sglangLayeredOfDoc(d); err != nil {
					if first == nil {
						first = err
					}
					continue
				}
				f.doc = d
				break
			}
			if f.doc == "" {
				var m *layered.MissingLayerError
				f.refusal = first.Error()
				f.typed = errors.As(first, &m) || sglLayerRefusal.MatchString(first.Error())
			}
			sglDerived = append(sglDerived, f)
		}
		// The committed scenarios (speculative decoding, DP attention) state settings the ladder does not.
		files, _ := filepath.Glob(filepath.Join(sglLayeredDir, "*.yaml"))
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				sglErr = err
				return
			}
			if _, err := sglangLayeredOfDoc(string(b)); err != nil {
				sglErr = fmt.Errorf("%s no longer opens on the layered core: %w", file, err)
				return
			}
			sglDerived = append(sglDerived, sglFamily{model: filepath.Base(file), doc: string(b)})
		}
	})
	if sglErr != nil {
		t.Fatal(sglErr)
	}
	return sglDerived
}

func lowerableSGLang(t *testing.T) []sglFamily {
	t.Helper()
	var out []sglFamily
	for _, f := range deriveSGLangFamilies(t) {
		if f.doc != "" {
			out = append(out, f)
		}
	}
	return out
}

// GIVEN every graph of the catalog WHEN each is tried on the SGLang layered core THEN it lowers or
// is refused with a refusal the core states by layer; none is skipped, and the refusals are logged.
func TestSGLangEveryCatalogGraphLowersOrIsRefusedWithAReason(t *testing.T) {
	refused := map[string][]string{}
	n := 0
	for _, f := range deriveSGLangFamilies(t) {
		switch {
		case f.doc != "":
			n++
		case !f.typed:
			t.Errorf("%s (%s): refused with an error that is not a layer refusal: %s", f.model, f.arch, f.refusal)
		default:
			refused[f.arch+": "+f.refusal] = append(refused[f.arch+": "+f.refusal], f.model)
		}
	}
	var keys []string
	for k := range refused {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("refused: %s [%d models: %s]", k, len(refused[k]), strings.Join(refused[k], ", "))
	}
	t.Logf("%d SGLang families lower, %d refusal kinds", n, len(keys))
	if n == 0 {
		t.Fatal("no catalog model lowers onto the SGLang layered core: the derivation is broken")
	}
}

// sglNotFromTotals is the shrink-only list of SGLang deployments whose kernel declares it cannot
// price decoders from totals. The layered core's operators can (DESIGN_R4 §2.9 rule 3); the
// refusal is the kernel's combined answer, today's core and the layered core's (kernel.Layered.ok):
// with MTP today's core states per-request verify rows. The steady-step laws still run on it.
var sglNotFromTotals = map[string]bool{"nemotron-3-super-bf16-h200-tp8-sglang-mtp.yaml": true, glmFlashH200: true, glmFlashH100: true}

// sglMix is k's steps that process prompts. SGLang runs a prompt batch apart from its decoders. Latent
// attention is lowered up to its absorbed bound of 1024 tokens a request, and a drafting deployment's
// passes gather its verifying rows, so it is held with decoders beside.
func sglMix(t *testing.T, k *latencykernel.Layered) layeredfast.Mix {
	t.Helper()
	prices := func(m layeredfast.Mix) (ok bool) {
		defer func() { ok = recover() == nil }()
		b := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: m.Chunk, PromptLen: 2 * m.Chunk}}}
		if m.Decoders {
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 1, Computed: 99, PromptLen: 50})
		}
		k.StepTime(b)
		return true
	}
	for _, m := range []layeredfast.Mix{{Chunk: 8192}, {Chunk: 1024}, {Chunk: 8192, Decoders: true}} {
		if prices(m) {
			return m
		}
	}
	t.Fatal("no step that processes a prompt prices")
	return layeredfast.Mix{}
}

// GIVEN each lowerable SGLang family WHEN steady decode steps are priced THEN the work a step does is
// flat in batch and context, a step allocates nothing, and (not -short) the wall-clock backstop holds;
// WHEN prompt steps are THEN each price is a function of its step alone and its cost is bounded.
func TestSGLangSteadyStepLawsOnEveryLoweredFamily(t *testing.T) {
	for _, f := range lowerableSGLang(t) {
		k, err := sglangLayeredOfDoc(f.doc)
		if err != nil {
			t.Fatalf("%s: %v", f.model, err)
		}
		_, ok := k.DecodeBounds()
		switch {
		case !ok && !sglNotFromTotals[f.model]:
			t.Errorf("%s: DecodeBounds declares the layered kernel cannot price decoders from totals", f.model)
		case ok && sglNotFromTotals[f.model]:
			t.Errorf("%s now prices decoders from totals: remove it from sglNotFromTotals (the list only shrinks)", f.model)
		}
		layeredfast.CheckSteadyWorkIsFlat(t, "sglang/"+f.model, k)
		layeredfast.CheckSteadyStepAllocatesNothing(t, "sglang/"+f.model, k)
		apart, err := sglangLayeredOfDoc(f.doc)
		if err != nil {
			t.Fatalf("%s: %v", f.model, err)
		}
		mix := sglMix(t, k)
		layeredfast.CheckMixedPriceIsAFunctionOfTheStep(t, "sglang/"+f.model, k, apart, mix)
		layeredfast.CheckMixedStepCost(t, "sglang/"+f.model, k, mix)
		if !testing.Short() {
			layeredfast.CheckSteadyWallClockBackstop(t, "sglang/"+f.model, k)
		}
	}
}
