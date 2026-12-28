// Original to blis. EXPERIMENTAL: realistic stand-ins for Layers 2-5, for the layered core's
// tests and benchmark until W4 supplies the real ones.

// Package layeredtest holds stand-ins for Layers 2-5 of the layered core. They are pure, read
// every field of their inputs that a real layer would (so an incomplete key or a dropped batch
// field changes a price), and price with round 3's θ terms. Their numbers are not fitted: the
// tests hold laws, not values. It is test support, never on a pricing path.
package layeredtest

import (
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/dispatchtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
	"github.com/inference-sim/inference-sim/substrate/validate/dataset"
)

// Stream is a generator seeded from its name (a named stream, DEV-6), so a failure reproduces.
func Stream(name string) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return rand.New(rand.NewPCG(h.Sum64(), 0))
}

// The rows the stand-in operators name: each launch its own kernel_impls row (W2 finding 6).
const (
	RowGEMM facts.RowID = iota
	RowAttention
	RowNorm
	RowRotary
	RowKVWrite
	RowMoE
	RowA2A
	RowScan
	NumRows
)

func Rows() []facts.Row {
	mk := func(lib, ver, variant, hash string) facts.Row {
		return facts.Row{Library: lib, Version: ver, Variant: variant, Arch: "sm_90a", CodeHash: hash, Toolchain: "cuda-12.9"}
	}
	return []facts.Row{
		RowGEMM:      mk("cublas", "12.9.1", "cublasLtMatmul", "b1"),
		RowAttention: mk("flashinfer", "0.4.1", "BatchDecodeWithPagedKVCache", "a1"),
		RowNorm:      mk("vllm", "0.35.0", "rms_norm", "n1"),
		RowRotary:    mk("vllm", "0.35.0", "rotary_embedding", "r1"),
		RowKVWrite:   mk("vllm", "0.35.0", "reshape_and_cache_flash", "k1"),
		RowMoE:       mk("vllm", "0.35.0", "fused_moe_kernel", "m1"),
		RowA2A:       mk("nccl", "2.27.3", "alltoall", "c1"),
		RowScan:      mk("vllm", "0.35.0", "gather_state", "s1"),
	}
}

// ops is the stand-in Layer 5.
type Ops struct {
	p       *plan.PoolPlan
	handles op.Feature
	scan    bool
	// PerLayer gives every attention layer a context class of its own (no sharing).
	PerLayer bool
}

// WithScan is o also lowering, under each attention layer, a state gather over every decoder's
// context on a side stream: a context problem whose price reads Load.Context alone (the kind a
// declared grid may interpolate, DESIGN_R4 §2.7.3).
func (o *Ops) WithScan() *Ops {
	x := *o
	x.scan = true
	return &x
}

func (o *Ops) Rows() []facts.Row   { return Rows() }
func (o *Ops) Handles() op.Feature { return o.handles }
func (o *Ops) DecodeBounds() ([]kernel.DecodeBound, bool) {
	return []kernel.DecodeBound{{Entry: 16}, {Entry: 1, Cap: 4096}}, true
}

func (o *Ops) Passes(c *op.Counts) (int, int) {
	d, m := 0, 1
	if o.p.Drafts.Chain > 0 && !c.SkipDrafts {
		d = o.p.Drafts.Chain
		if o.p.Drafts.BlockQueries > 0 {
			d = op.PassSequential
			if c.DraftRequests == 0 {
				d = op.PassContext
			}
		}
	}
	if o.p.Microbatch && c.Padded >= 64 {
		m = 2
	}
	return d, m
}

// rows is the rows a layer runs in this pass and micro-batch.
func rows(l *plan.LoweredLayer, c *op.Counts) int64 {
	n := c.Padded
	switch {
	case c.Pass > 0:
		n = max(c.DraftPaddedTokens, c.Requests)
	case c.TailFrom > 0 && l.Layer >= c.TailFrom:
		n = c.TailTokens + c.TailPadTokens
	}
	if c.Microbatches > 1 {
		share := n / c.Microbatches
		if c.Microbatch == 0 {
			share += n % c.Microbatches
		}
		n = share
	}
	return int64(n)
}

func (o *Ops) Counts(l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	m := rows(l, c)
	sh := l.Shape
	switch l.Primitive {
	case plan.PrimGEMM:
		return append(dst,
			op.Problem{Row: RowGEMM, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM,
				Shape: motif.Shape{M: m, N: int64(sh.N), K: int64(sh.K), In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: uint32(max(4+c.LaunchDelta, 0))}}},
			op.Problem{Row: RowNorm, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: m, N: int64(sh.K), In: plan.DtypeBF16}}},
		), nil
	case plan.PrimAttentionDecode:
		return append(dst,
			op.Problem{Row: RowRotary, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: m, N: int64(sh.Heads * sh.HeadDim), In: plan.DtypeBF16}}},
			op.Problem{Row: RowKVWrite, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCopy, Shape: motif.Shape{M: int64(c.Tokens), N: int64(sh.KVHeads * sh.HeadDim), In: plan.DtypeBF16}}},
		), nil
	case plan.PrimMoEGroupedGEMM:
		g := m
		if c.GroupTokens > 0 && c.Pass == 0 {
			g = int64(c.GroupTokens)
		}
		stream := uint8(0)
		if c.Microbatches > 1 {
			stream = 1 // two-batch overlap: one micro-batch's all-to-all beside the other's experts
		}
		dst = append(dst, op.Problem{Row: RowMoE, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM,
			Shape: motif.Shape{M: g, N: int64(sh.N), K: int64(sh.K), Groups: int64(sh.Experts), Batch: int64(c.ExpertRankTokens), In: plan.DtypeBF16}}})
		if col := l.Collective; col != nil {
			dst = append(dst, op.Problem{Row: RowA2A, Stream: stream, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCollective,
				Shape: motif.Shape{M: g, Coll: motif.Collective{Group: int32(col.Group), Bytes: int64(col.Bytes.Value()) * g, CrossesNodes: col.CrossesNodes}}}})
		}
		return dst, nil
	}
	return dst, fmt.Errorf("no rule for %s", l.Primitive)
}

// ContextClass is one class per attention geometry (heads, KV heads, head dim): what Context reads
// of a layer. With PerLayer set, every layer is its own class.
func (o *Ops) ContextClass(l *plan.LoweredLayer) int {
	if l.Primitive != plan.PrimAttentionDecode {
		return -1
	}
	if o.PerLayer {
		return l.Layer
	}
	return l.Shape.Heads<<20 | l.Shape.KVHeads<<10 | l.Shape.HeadDim
}

func (o *Ops) Context(l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	if l.Primitive != plan.PrimAttentionDecode || s.Microbatch > 0 {
		return dst, nil
	}
	sh := l.Shape
	attn := func(n, flags int64, ld motif.Load) op.Problem {
		return op.Problem{Row: RowAttention, Load: ld, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemAttention,
			Shape: motif.Shape{M: n, N: int64(sh.Heads), K: int64(sh.HeadDim), In: plan.DtypeBF16, Flags: uint32(flags)}}}
	}
	if s.Pass > 0 { // the drafter attends over each request's context once per pass
		return append(dst, attn(int64(s.Requests), 2, motif.Load{Context: s.Decodes.Context, Longest: int64(s.Decodes.Longest)})), nil
	}
	if ctx := s.Decodes.Context; o.scan && ctx > 0 { // a state gather over every decoder's context: reads Context alone
		dst = append(dst, op.Problem{Row: RowScan, Stream: 1, Load: motif.Load{Context: ctx},
			Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemScan, Shape: motif.Shape{N: int64(sh.KVHeads * sh.HeadDim), In: plan.DtypeBF16}}})
	}
	if s.Decodes.Count > 0 {
		dst = append(dst, attn(int64(s.Decodes.Count), 1, motif.Load{Context: s.Decodes.Context, Longest: int64(s.Decodes.Longest), Bounded: s.Decodes.Bounded}))
	}
	var small, large motif.Load
	var nSmall, nLarge int64
	for _, r := range s.Prefill { // order-free sums: the price is invariant under request order
		ctx := int64(r.Computed + r.Scheduled)
		ld, n := &large, &nLarge
		if r.Scheduled <= s.DecodeThreshold {
			ld, n = &small, &nSmall
		}
		ld.Context += ctx * int64(r.Scheduled)
		ld.Longest = max(ld.Longest, ctx)
		*n += int64(r.Scheduled)
	}
	if v := &s.Verifies; v.Count > 0 { // the same sums over verifies stated by width totals
		w := int64(v.RowWidth())
		ld, n := &large, &nLarge
		if int(w) <= s.DecodeThreshold {
			ld, n = &small, &nSmall
		}
		ld.Context += w * v.Context
		ld.Longest = max(ld.Longest, int64(v.Longest))
		*n += int64(v.Count) * w
	}
	if nSmall > 0 {
		dst = append(dst, attn(nSmall, 1, small))
	}
	if nLarge > 0 {
		dst = append(dst, attn(nLarge, 0, large))
	}
	return dst, nil
}

// factsSrc is the stand-in Layer 2: every known row has facts; a key of another row is an error.
type Facts struct{}

func (Facts) Facts(k facts.Key) (facts.KernelFacts, error) {
	for _, r := range Rows() {
		if r == k.Row {
			return facts.KernelFacts{Regs: 128, Threads: 256, Stages: 3, Smem: 48 << 10}, nil
		}
	}
	return facts.KernelFacts{}, fmt.Errorf("layer 2: %s", k)
}

// costs is the stand-in Layer 3 cost: every shape field it is given moves its work.
type Costs struct{}

func (Costs) Cost(inst facts.Instance, s motif.Shape, ld motif.Load, f facts.KernelFacts, env *motif.Env) (motif.Work, error) {
	w := motif.NewWork()
	w.Graph = float64(inst.Algo & 1)
	w.HostOps = 1
	el := int64(s.In.Bits() / 8)
	switch dispatch.ProblemKind(inst.Kernel) {
	case dispatch.ProblemGEMM, dispatch.ProblemGroupedGEMM:
		g := max(s.Groups, 1)
		w.TCBF16 = float64(2 * s.M * s.N * s.K)
		w.HBM = float64((g*s.N*s.K + s.M*(s.N+s.K)) * el)
		w.Grid = float64(((s.M + 127) / 128) * ((s.N + 127) / 128))
		w.Skew = float64(1 + s.Batch*g/(s.M+1))
		w.Dep = float64(s.Batch) // the most loaded rank's rows run one after another
		w.HostOps += float64(s.Flags)
	case dispatch.ProblemAttention:
		var paged int64
		for _, b := range ld.Bounded {
			paged += b
		}
		w.HBM = float64(ld.Context*s.N*s.K*el*2 + paged*int64(f.Smem/64))
		w.Grid = float64(s.M * int64(inst.Split) * s.N)
		w.Dep = float64(ld.Longest/256+1) / float64(inst.Split)
		if s.Flags&1 != 0 { // the decode kernel: one query row a request
			w.Dep *= 2
		}
	case dispatch.ProblemScan:
		w.HBM = float64(ld.Context * s.N * el)
	case dispatch.ProblemCollective:
		c := s.Coll
		w.LinkBytes = float64(c.Bytes * int64(c.Group-1) / int64(max(c.Group, 1)))
		w.LinkSteps = float64(c.Group - 1)
		if c.CrossesNodes {
			w.NetBytes, w.NetSteps = w.LinkBytes, w.LinkSteps
		}
	default:
		w.HBM = float64(2 * s.M * s.N * el)
		w.Grid = float64((s.M*s.N + 1023) / 1024)
	}
	return w, nil
}

// prices is the stand-in Layer 3 price: x·w(θ), maxed over the device's regimes.
type Prices struct{}

func (Prices) Price(w motif.Work, env *motif.Env, th *theta.View) motif.Priced {
	tc := w.TCBF16 * w.Skew / (env.Chip.BF16Peak * 1e12 * th.At(theta.EpsBF16))
	hbm := w.HBM / (env.Chip.MemoryBandwidthTBs * 1e12 * th.At(theta.EtaHBM))
	var comm float64
	if w.LinkBytes > 0 {
		comm = w.LinkBytes/th.At(theta.LinkBW) + w.LinkSteps*th.At(theta.LinkAlpha)
	}
	if w.NetBytes > 0 {
		comm += w.NetBytes/th.At(theta.NetBW) + w.NetSteps*th.At(theta.NetAlpha)
	}
	waves := math.Ceil(w.Grid/float64(env.SMs)) * th.At(theta.CCTA)
	p := motif.Priced{Device: max(tc, hbm, comm) + waves + w.Dep*th.At(theta.Lat)}
	switch {
	case comm >= max(tc, hbm):
		p.Resource, p.Class = kernel.ResourceNVLink, kernel.ClassCollectives
	case tc > hbm:
		p.Resource, p.Class = kernel.ResourceSM, kernel.ClassDenseGEMM
	default:
		p.Resource, p.Class = kernel.ResourceHBM, kernel.ClassElementwise
	}
	if w.Graph == 0 {
		p.Device += th.At(theta.TLaunch)
		p.Host = w.HostOps * th.At(theta.THost)
	} else {
		p.Host = w.HostOps * th.At(theta.TPyop) / 8
	}
	return p
}

// Model is a plan of n model layers (attention, a GEMM, MoE with an all-to-all), split into the
// given pipeline stages.
func Model(n, stages int) *plan.PoolPlan {
	p := &plan.PoolPlan{Hardware: "h200", Graphs: plan.GraphPolicy{Mode: plan.GraphByTokens, Decode: plan.LaunchGraph,
		Other: plan.LaunchPiecewise, Ceiling: 512}}
	per := (n + stages - 1) / stages
	for s := 0; s < stages && stages > 1; s++ {
		p.Stages = append(p.Stages, plan.LayerSpan{Start: s * per, End: min((s+1)*per, n)})
	}
	impl := func(lib, hash string) plan.KernelImpl {
		return plan.KernelImpl{Library: lib, Variant: "v", CodeHash: hash, Toolkit: "cuda-12.9"}
	}
	for i := 0; i < n; i++ {
		st := 0
		if stages > 1 {
			st = i / per
		}
		p.Layers = append(p.Layers,
			plan.LoweredLayer{Layer: i, Stage: st, Primitive: plan.PrimAttentionDecode, KernelImpl: impl("flashinfer", "a1"),
				Shape: plan.PrimitiveShape{Heads: 8, KVHeads: 2, HeadDim: 128}},
			plan.LoweredLayer{Layer: i, Stage: st, Primitive: plan.PrimGEMM, KernelImpl: impl("cublas", "b1"),
				Shape: plan.PrimitiveShape{N: 4096, K: 4096}},
			plan.LoweredLayer{Layer: i, Stage: st, Primitive: plan.PrimMoEGroupedGEMM, KernelImpl: impl("vllm", "m1"),
				Shape:      plan.PrimitiveShape{N: 1536, K: 4096, Experts: 64},
				Collective: &plan.Collective{Group: 8, Bytes: units.Rank(units.Bytes(8192))}})
	}
	return p
}

// All is every feature the stand-in operators handle.
const All = op.FeatureDrafts | op.FeatureMicrobatch | op.FeatureLaunches | op.FeatureTail | op.FeatureGroupTokens | op.FeatureExpertLoad

// Chooser is the stand-in Layer 4 over the stand-in rows' libraries.
func Chooser() dispatchtest.Chooser {
	return dispatchtest.Chooser{Libraries: map[string]bool{"cublas": true, "flashinfer": true, "vllm": true, "nccl": true}}
}

// NewOps is the stand-in Layer 5 for plan p, handling the features handles.
func NewOps(p *plan.PoolPlan, handles op.Feature) *Ops { return &Ops{p: p, handles: handles} }

// Chip is the catalog's H200 (the θ of record's chip).
func Chip(t testing.TB) *hardware.Chip {
	t.Helper()
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.Chip("h200")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Theta is the coefficient sets of the layered namespace, from the data in use (the embedded
// registry).
func Theta(t testing.TB) []*coefficient.Set {
	t.Helper()
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	return d.LayeredSets()
}

// ThetaWithout is Theta with every entry of one optional term removed.
func ThetaWithout(t testing.TB, term string) []*coefficient.Set {
	t.Helper()
	var out []*coefficient.Set
	for _, s := range Theta(t) {
		c := *s
		c.Coefficients = slices.DeleteFunc(slices.Clone(s.Coefficients), func(e coefficient.Entry) bool { return e.Name == term })
		out = append(out, &c)
	}
	return out
}

// ThetaWith is Theta with term added, in the units and scope of like, at value in like's registry units.
func ThetaWith(t testing.TB, like, term string, value float64) []*coefficient.Set {
	t.Helper()
	sets, added := append([]*coefficient.Set(nil), Theta(t)...), false
	for i, s := range sets {
		for _, e := range s.Coefficients {
			if e.Name == like {
				c := *s
				e.Name, e.Value, e.Plausible = term, value, nil
				c.Coefficients = append(append([]coefficient.Entry(nil), s.Coefficients...), e)
				sets[i], added = &c, true
				break
			}
		}
	}
	if !added {
		t.Fatalf("no set states %s", like)
	}
	return sets
}

// round3Record is the round-3 θ's file, with the all-reduce's waits, which it predates and a multi-GPU deployment needs, as
// h200-r12m states them. reg is the checkout's registry directory.
func round3Record(t testing.TB, reg string) []byte {
	t.Helper()
	record, err := os.ReadFile(filepath.Join(reg, "experiments", "invariance", "theta", "r11a-record", "coefficients", "layered", "h200-r11a.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	now, err := os.ReadFile(filepath.Join(reg, "coefficients", "layered", "h200-r12m.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	terms := strings.Split(string(now), "\n  - ")
	for _, name := range []string{"t_fence", "t_remote", "t_local", "t_barrier"} {
		i := slices.IndexFunc(terms, func(term string) bool { return strings.HasPrefix(term, name+":") })
		if i < 0 {
			t.Fatalf("h200-r12m states no %s", name)
		}
		record = append(record, ("  - " + strings.TrimRight(terms[i], "\n") + "\n")...)
	}
	return record
}

// ThetaR11a is the round-3 θ of record (h200-r11a), which h200-r12m replaced in the embedded
// registry (PREREG3 amendment M, eps_mma2 alone refit): the θ a differential test against a
// round-3 reference prices at. It is read from its record in the experiments tree.
func ThetaR11a(t testing.TB) []*coefficient.Set {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	raw := round3Record(t, filepath.Join(filepath.Dir(here), "..", "..", "..", "registry"))
	r, problems := dataset.CheckRegistry(map[string][]byte{"coefficients/layered/h200-r11a.yaml": raw})
	if len(problems) != 0 || r.Layered["h200-r11a"] == nil {
		t.Fatalf("the r11a record: %v", problems)
	}
	return []*coefficient.Set{r.Layered["h200-r11a"]}
}

// Round3Registry is a registry directory for a differential test against a round-3 reference: the
// checkout's registry data (substrate.RegistryPatterns) with the layered θ of record h200-r11a in
// place of h200-r12m (PREREG3 amendment M). A test points BLIS_REGISTRY at it.
func Round3Registry(t testing.TB) string {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	reg := filepath.Join(filepath.Dir(here), "..", "..", "..", "registry")
	dst := t.TempDir()
	for _, pat := range []string{"acceptance/*.yaml", "coefficients/*.yaml", "routing/*.yaml"} {
		files, err := filepath.Glob(filepath.Join(reg, pat))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			copyFile(t, f, filepath.Join(dst, filepath.Dir(pat), filepath.Base(f)))
		}
	}
	record := round3Record(t, reg)
	if err := os.MkdirAll(filepath.Join(dst, "coefficients", "layered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "coefficients", "layered", "h200-r11a.yaml"), record, 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

func copyFile(t testing.TB, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// RandomBatch is a batch from r: listed prefills and decodes, steady decoders as totals against
// bounds, and every count field the contract has, valid together.
func RandomBatch(r *rand.Rand, bounds []kernel.DecodeBound) kernel.Batch {
	b := kernel.Batch{DecodeThreshold: 1 + r.IntN(4), SMBudget: []int{0, 0, 100, 132}[r.IntN(4)]}
	for i, n := 0, r.IntN(4); i < n; i++ {
		prompt := 1 + r.IntN(4000)
		b.Reqs = append(b.Reqs, kernel.ReqShape{PromptLen: prompt, Computed: r.IntN(prompt), Scheduled: 1 + r.IntN(512)})
	}
	for i, n := 0, r.IntN(6); i < n; i++ {
		ctx := 1 + r.IntN(16000)
		b.Reqs = append(b.Reqs, kernel.ReqShape{PromptLen: ctx / 2, Computed: ctx - 1, Scheduled: 1})
	}
	for i, n := 0, r.IntN(40); i < n; i++ {
		b.Decodes.Add(1+r.IntN(16000), bounds)
	}
	switch r.IntN(4) {
	case 0:
		b.PadTokens = r.IntN(64)
	case 1:
		b.GroupTokens = 8 * (b.Tokens() + b.PadTokens)
	case 2:
		b.ExpertRankTokens = 1 + r.IntN(256)
	}
	return b
}
