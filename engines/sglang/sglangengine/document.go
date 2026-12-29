// Original to blis-sglang.

package sglangengine

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
	"github.com/inference-sim/inference-sim/engines/sglang/core/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/lower"
)

// Pool is what a host holds for the pool a spec selects and an engine cannot read through the
// contracts: the pool's cost model, the device and the model it runs, as SGLang's resolution
// reads them. The host opens its catalog and registry; the engine imports neither (X7).
type Pool struct {
	Kernel kernel.Kernel
	Chip   config.Chip
	Model  config.ModelFacts
	// PreModelLoadGiB is the device's free memory before the weights load.
	PreModelLoadGiB float64
	ContextLen      int
	// Graph is the graph the kernel priced, including any separate draft checkpoint.
	Graph *model.Graph
	// Drafter is the catalog name of the separate draft checkpoint, "" for none.
	Drafter string
	// HostTier is the host KV tier (offload tiers) the pool's deployment names: HiCache's host tier,
	// which the engine runs with the host pool the tier's bytes give; nil when it names none.
	HostTier *HostTier
	// Nodes is the nodes of the pool the engine's instance belongs to and Fabric the network between them
	// (a pool of several nodes names it): the plan of a P/D node's transfers states them.
	Nodes       int
	Fabric      string
	EOSTokenIDs []int64
	VocabSize   int
	// Args are the pool's ServerArgs fields by SGLang's names, as the host lowered the pool with
	// them (the engine block with the pool's tensor- and data-parallel widths: lower.Args). Nil
	// reads the spec's engine block alone.
	Args map[string]any
	// Env is the process environment the settings read; the zero value is the defaults.
	Env *sglang.Env
	// Composed is whether a pass takes the kernel's composed step (StepEstimate.Overlap: per stage
	// the max over its streams and host channels), as the layered pricing core states it
	// (DESIGN_R4 §2 composer; EXPERIMENTAL), rather than today's NoOverlap edge.
	Composed bool
	// Release is what the release the pool's engine block names runs where the pin runs something else.
	Release config.Release
}

// HostTier is a deployment's host KV tier: the catalog device whose rates price a copy, the bytes of
// that device's memory the deployment gives the pool, and the ranks that share them. Each rank's
// host pool is its share (HiCache sizes a pool per rank).
type HostTier struct {
	Device string
	Bytes  int64
	Ranks  int
}

// RootScenario is the key of engine.Spec.Roots that names the scenario file a host opens the
// pool from.
const RootScenario = "scenario"

// Host opens the pool a spec selects.
type Host interface {
	Open(s engine.Spec) (Pool, error)
}

// RegisterWith makes the factory available under its kind, building each engine from the pool the
// host opens for its spec.
func RegisterWith(h Host) { engine.Register(FactoryFor(h)) }

// FactoryFor builds engines of kind "sglang" from a deployment document's engine block.
func FactoryFor(h Host) engine.Factory { return factory{host: h} }

// resolution is a pool's configuration as SGLang resolves it: the ServerArgs, the process
// environment its settings read, the scheduler's arguments and the pool sizes they produce. The
// engine and the memory report are both built from it, so neither describes a pool the other did
// not size.
type resolution struct {
	pool Pool
	args config.ServerArgs
	env  sglang.Env
	sa   sglang.SchedArgs
	rt   sglang.Runtime
}

// resolvePool opens the pool s selects and resolves it (resolveFromPool).
func resolvePool(h Host, s engine.Spec) (resolution, error) {
	// The release check runs before anything is opened: a spec naming a release this build does
	// not model is refused without sizing (and recording) a pool the run can never use.
	if err := checkUpstreamVersion(s); err != nil {
		return resolution{}, err
	}
	pool, err := h.Open(s)
	if err != nil {
		return resolution{}, err
	}
	return resolveFromPool(pool, s)
}

// checkUpstreamVersion refuses a spec that names a release this build does not model. It is
// called before a pool is opened and again where an already-opened pool is resolved, so both
// paths refuse by name.
func checkUpstreamVersion(s engine.Spec) error {
	if s.UpstreamVersion != "" && s.UpstreamVersion != blissglang.Upstream.Version {
		return fmt.Errorf("sglangengine: this build models SGLang %s, not %s", blissglang.Upstream.Version, s.UpstreamVersion)
	}
	return nil
}

// resolveFromPool resolves an opened pool's ServerArgs as SGLang resolves them, and sizes the
// pools. Anything the engine does not model is refused by name.
func resolveFromPool(pool Pool, s engine.Spec) (resolution, error) {
	if err := checkUpstreamVersion(s); err != nil {
		return resolution{}, err
	}
	args := pool.Args
	var err error
	if args == nil {
		if err := s.Config.Decode(&args); err != nil {
			return resolution{}, fmt.Errorf("sglangengine: the engine block: %w", err)
		}
	}
	// The engine block's env map is the process environment the scheduler's settings read: it is
	// not a ServerArgs field, so it comes out of the arguments before they are resolved.
	env := sglang.DefaultEnv()
	if pool.Env != nil {
		env = *pool.Env
	}
	if raw, ok := args["env"]; ok {
		m, isMap := raw.(map[string]any)
		if !isMap {
			return resolution{}, fmt.Errorf("sglangengine: the engine block's env must be a map of variable names to values, got %T", raw)
		}
		if env, err = sglang.EnvFrom(env, m); err != nil {
			return resolution{}, fmt.Errorf("sglangengine: %w", err)
		}
		rest := make(map[string]any, len(args))
		for k, v := range args {
			if k != "env" {
				rest[k] = v
			}
		}
		args = rest
	}
	if pool.HostTier != nil {
		// A host KV tier in the deployment is HiCache's host tier: SGLang is launched with the
		// hierarchical cache on, and resolves its settings (write policy, IO backend, layout) as it does then.
		args = withArg(args, "enable_hierarchical_cache", true)
	}
	res, err := config.Resolve(config.Input{Args: args, Chip: pool.Chip, Model: pool.Model})
	if err != nil {
		return resolution{}, err
	}
	a := res.Args
	if err := config.CheckServerArgs(&a); err != nil {
		return resolution{}, err
	}
	if err := config.CheckMegaMoEBudget(&a, pool.Model, env.MegaMoETokensPerRank); err != nil {
		return resolution{}, err
	}
	if env.NoDeepGEMM {
		if err := config.CheckNoDeepGEMM(&a, pool.Model); err != nil {
			return resolution{}, err
		}
	}
	if err := lower.CheckAttentionBackends(&a, pool.Model.AttentionArch, pool.Chip.Capability[0]); err != nil {
		return resolution{}, err
	}
	if err := refuseUnmodelled(&a); err != nil {
		return resolution{}, err
	}
	sa, err := schedArgs(&a, s.Seed)
	if err != nil {
		return resolution{}, err
	}
	in := sglang.PoolInput{PreModelLoadGiB: pool.PreModelLoadGiB, MemFractionStatic: *a.MemFractionStatic,
		PageSize: sa.PageSize, MaxTotalTokens: a.MaxTotalTokens, MaxRunningRequests: a.MaxRunningRequests,
		ContextLen: pool.ContextLen, AttnDPSize: max(a.AttnDpSize, 1), SizedBeforeDraft: pool.Release.SizesPoolsBeforeDraft, TwoBlockScales: pool.Release.TwoBlockScales}
	// A hybrid model holds a state slot per running request whether or not its radix cache keeps the
	// states of cached prefixes: with the radix cache disabled the pool is still allocated, one slot per
	// running request (MambaRatio is 1; kv_cache_configurator.py:3119-3229@297e54fd). The pool is
	// planned from the state a request holds, which the graph states when there is one and the cost
	// model's per-sequence bytes otherwise.
	var perReq int64
	if pool.Graph != nil {
		if perReq, err = lower.StatePerRequestBytes(pool.Graph, max(a.TpSize, 1), a.MambaSsmDtype); err != nil {
			return resolution{}, err
		}
	}
	if a.UsesMambaRadixCache || (a.DisableRadixCache && config.HoldsMambaStates(pool.Model.Architecture)) {
		// Its state pool shares the cache budget (mamba_full_memory_ratio, 0.9 unset:
		// arg_groups/fields/schedule.py:261-268).
		ratio := 0.9
		if a.MambaFullMemoryRatio != nil {
			ratio = *a.MambaFullMemoryRatio
		}
		in.Mamba = &sglang.MambaPoolInput{StatePerReqBytes: perReq, Strategy: cache.MambaStrategy(a.MambaRadixCacheStrategy),
			DisableOverlap: a.DisableOverlapSchedule, MaxMambaCacheSize: a.MaxMambaCacheSize, FullMemoryRatio: ratio,
			SpecDraftTokens: sa.SpeculativeNumDraftTokens, DisableRadixCache: a.DisableRadixCache}
		if a.EnableLinearReplayssmSpec && pool.Graph != nil {
			if in.Mamba.ReplayRingBytes, in.Mamba.ReplayPerSlot, err = lower.ReplayRecordBytes(pool.Graph, max(a.TpSize, 1), a.LinearReplayssmCacheLen); err != nil {
				return resolution{}, err
			}
		}
		if a.UsesMambaRadixCache {
			sa.MambaStrategy = a.MambaRadixCacheStrategy
		}
	}
	if pool.Graph != nil && sa.SpeculativeNumDraftTokens > 0 {
		if sa.SpeculativeBlock {
			in.DraftCellDelta, err = lower.DSparkCellDelta(pool.Graph, lower.ParallelOf(&a).AttnTPSize, a.KvCacheDtype, a.SpeculativeDraftKvCacheDtype)
		} else {
			in.EagleFullCellBytes, err = lower.EagleFullCellBytes(pool.Graph, lower.ParallelOf(&a).AttnTPSize, a.KvCacheDtype)
		}
		if err != nil {
			return resolution{}, err
		}
	}
	if pool.Graph != nil && (sa.SpeculativeNumDraftTokens == 0 || sa.SpeculativeBlock) {
		if in.CellBytes, err = lower.MiniMaxSparseCellBytes(pool.Graph, &a, pool.Chip); err != nil {
			return resolution{}, err
		}
		if in.CellBytes > 0 && sa.SpeculativeBlock {
			drafts, err := lower.DraftCellBytes(pool.Graph, lower.ParallelOf(&a).AttnTPSize, a.KvCacheDtype, a.SpeculativeDraftKvCacheDtype)
			if err != nil {
				return resolution{}, err
			}
			in.CellBytes += drafts
		}
	}
	if pool.Graph != nil {
		in.IndexCellBytes = lower.DSAIndexCellBytes(pool.Graph, pool.Release, sa.SpeculativeNumDraftTokens > 0)
	}
	if pool.Graph != nil && !a.DisableHybridSwaMemory {
		if in.SWA, err = hybridSWA(&a, sa, pool.Graph); err != nil {
			return resolution{}, err
		}
	}
	rt, err := sglang.PoolPlan(pool.Kernel, in)
	if err != nil {
		return resolution{}, err
	}
	rt.EOSTokenIDs, rt.VocabSize = pool.EOSTokenIDs, pool.VocabSize
	return resolution{pool: pool, args: a, env: env, sa: sa, rt: rt}, nil
}

// hybridSWA is how SGLang splits a hybrid sliding-window model's KV budget between its full and its SWA
// pools: by swa_full_tokens_ratio (HybridSWAPoolConfigurator), or from the request cap when
// SWARequestCapPoolConfigurator applies, which create_memory_pool_configurator tries first
// (model_executor/pool_configurator.py:1124-1138, 1893-1905@c4af57ff). Nil is a model SGLang sizes otherwise.
func hybridSWA(a *config.ServerArgs, sa sglang.SchedArgs, g *model.Graph) (*cache.HybridSWA, error) {
	cell, err := lower.SWACellBytes(g, lower.ParallelOf(a).AttnTPSize, a.KvCacheDtype)
	if err != nil || cell == 0 {
		return nil, err
	}
	// swa_full_tokens_ratio falls back to 0.8 when unset (arg_groups/fields/schedule.py:186-197@c4af57ff).
	ratio := 0.8
	if a.SwaFullTokensRatio != nil {
		ratio = *a.SwaFullTokensRatio
	}
	s := &cache.HybridSWA{SWACellBytes: cell, Ratio: ratio, Window: lower.SlidingWindowSize(g)}
	chunk, extra := 0, 0
	if a.ChunkedPrefillSize != nil {
		chunk = *a.ChunkedPrefillSize
	}
	if a.DisaggregationDecodeExtraSlots != nil {
		extra = *a.DisaggregationDecodeExtraSlots
	}
	// get_decode_reserve at top-k 1 (mem_cache/allocation_sizing.py:39-73@c4af57ff): twice the larger of
	// the steps and the draft tokens.
	s.RequestCap = cache.SWARequestCapOf(a.MaxRunningRequests, a.DisableRadixCache, cache.SWARequestCapInput{
		PageSize: sa.PageSize, Window: s.Window, AttnDPSize: max(a.AttnDpSize, 1),
		EvictionInterval: blissglang.SWAEvictionInterval,
		DraftTokens:      sa.SpeculativeNumDraftTokens, DecodeReserve: 2 * max(sa.SpeculativeNumSteps, sa.SpeculativeNumDraftTokens),
		Decode: a.DisaggregationMode == "decode", DecodeExtraSlots: extra, DisableOverlap: a.DisableOverlapSchedule, ChunkedPrefill: chunk,
	})
	return s, nil
}

// newFromDocument resolves the document's ServerArgs as SGLang resolves them, sizes the pools,
// and builds the engine (resolvePool), then derives the scheduler's settings and capture buckets
// from that one resolution.
func newFromDocument(h Host, s engine.Spec) (engine.Engine, error) {
	r, err := resolvePool(h, s)
	if err != nil {
		return nil, err
	}
	a, rt := r.args, r.rt
	cfg, err := sglang.SchedConfig(r.sa, rt, r.env)
	if err != nil {
		return nil, err
	}
	if cfg.HiCache {
		layers := 1
		if r.pool.Graph != nil {
			layers = max(len(r.pool.Graph.Stack.Expand()), 1)
		}
		if cfg.Host, err = hostTierConfig(r, r.pool.Kernel, layers); err != nil {
			return nil, err
		}
	}
	var buckets []int
	// A verify pass carries the target's whole draft width per request (num_draft_tokens), and the
	// decode runner captures its batch sizes at that width (base_cuda_graph_runner.py:65-110).
	width := max(r.sa.SpeculativeNumDraftTokens, 1)
	if !a.DisableCudaGraph {
		if buckets, err = lower.CaptureBatchSizes(&a, rt.ReqPoolSize, width); err != nil {
			return nil, err
		}
	}
	list, err := blissglang.Fields()
	if err != nil {
		return nil, err
	}
	pr := &pricer{k: r.pool.Kernel, buckets: buckets, width: width, composed: r.pool.Composed}
	var eng pdNode
	if a.AttnDpSize > 1 {
		g, err := newDPGroup(r, cfg, pr, list)
		if err != nil {
			return nil, err
		}
		eng = g
	} else {
		e, err := sglang.New(cfg, pr, list)
		if err != nil {
			return nil, err
		}
		e.SetHost(lower.HostPlan(&a))
		e.SetHostFacts(hostFactsOf(&a, cfg))
		if r.sa.SpeculativeNumDraftTokens > 0 {
			e.SetDrafting(r.drafting())
		}
		eng = e
	}
	if a.DisaggregationMode == "prefill" || a.DisaggregationMode == "decode" {
		// The address the peer reaches the node at: SGLang's bootstrap server of a prefill node
		// (host and disaggregation_bootstrap_port), the server of a decode node (host and port). Every
		// instance of a pool is built from one engine block, so a host that runs several assigns each
		// its own (Engine.SetPeerAddr).
		port := a.Port
		if a.DisaggregationMode == "prefill" {
			port = a.DisaggregationBootstrapPort
		}
		if err := eng.SetPeerAddr(fmt.Sprintf("%s:%d", a.Host, port)); err != nil {
			return nil, err
		}
		eng.SetKVBytesPerToken(sglang.KVCellBytes(r.pool.Kernel))
		// The pool's nodes and the network between them, which its transfers' plan names.
		if err := eng.SetPoolPlacement(r.pool.Nodes, r.pool.Fabric); err != nil {
			return nil, err
		}
	}
	if cfg.PPSize > 1 {
		if err := ppAwaitsOracle(cfg.PPSize); err != nil {
			return nil, err
		}
		colocated, ok := eng.(*sglang.Engine)
		if !ok {
			return nil, fmt.Errorf("sglangengine: pipeline parallelism runs on a colocated pool only (event_loop_pp); a disaggregated node runs event_loop_pp_disagg_*, which the port does not run")
		}
		return ppEngine{colocated, pr}, nil
	}
	return eng, nil
}

// ppAwaitsOracle is the one refusal left of pipeline parallelism: the pool resolves, lowers and sizes
// as SGLang's does (pp_size, its stages and the event_loop_pp scheduler, core/sched pp.go), and is
// refused after every other check until the scheduler oracle records event_loop_pp traces for the
// port to be compared with (X9: a loop runs once it is modelled with oracle evidence). A test that
// drives the ported loop replaces it.
var ppAwaitsOracle = func(pp int) error {
	return fmt.Errorf("sglangengine: pipeline parallelism (pp_size %d, event_loop_pp) runs once the scheduler oracle records its traces (%s)", pp, sched.PPRefusal)
}

// ppEngine is a pipeline-parallel engine: its passes run through pp_size stages, each priced over its
// own layers (Plan.Stages), so a simulator overlaps the stages of successive batches (engine.Pipelined).
// An engine at pp_size 1 is not wrapped and prices each pass once.
type ppEngine struct {
	*sglang.Engine
	pr *pricer
}

// StageTimes implements engine.Pipelined.
func (e ppEngine) StageTimes(b engine.Batch) []engine.Duration { return e.pr.StageTimes(b) }

// hostFactsOf states what the host adopts of the pool beside its plan, from the settings SGLang
// resolved: the request bound and where it is enforced (validate_input_length runs in the
// tokenizer manager and again in the scheduler), the stream interval (SGLang has no per-request
// value), the series the pool publishes, the roles, and the values recorded and not interpreted.
func hostFactsOf(a *config.ServerArgs, cfg sched.Config) engine.HostFacts {
	over := engine.OverBoundRefuse
	if cfg.AllowAutoTruncate {
		over = engine.OverBoundTruncate
	}
	// With priority scheduling every series carries the priority label, "" for the total.
	var labels []engine.Label
	if cfg.EnablePriorityScheduling {
		labels = []engine.Label{{Name: "priority", Value: ""}}
	}
	sel := func(name string) engine.Selector { return engine.Selector{Series: name, Labels: labels} }
	kvEvents := engine.None[engine.SeriesFormat]()
	if cfg.EnableKVEvents {
		kvEvents = engine.Some(engine.SeriesFormat("sglang"))
		if cfg.KVEventsDynamo {
			kvEvents = engine.Some(engine.SeriesFormat("dynamo"))
		}
	}
	spec := "none"
	if a.SpeculativeAlgorithm != nil && *a.SpeculativeAlgorithm != "" {
		spec = *a.SpeculativeAlgorithm
	}
	chunk := "off"
	if cfg.ChunkedPrefillSize != nil {
		chunk = strconv.Itoa(*cfg.ChunkedPrefillSize)
	}
	st := engine.Some(engine.Stated{})
	return engine.HostFacts{
		Plan: engine.PlanStatement{Page: st, Batch: st, Context: st},
		Admission: engine.Admission{
			MaxInput:           engine.Some(units.Tokens(cfg.MaxReqInputLen - 1)),
			MaxTotal:           engine.Some(units.Tokens(cfg.MaxReqLen)),
			SpeculationReserve: engine.None[units.Tokens](),
			OverBound:          over,
			Layers:             []engine.Layer{engine.LayerTokenizerManager, engine.LayerScheduler},
		},
		Stream: engine.Some(engine.Stream{Interval: max(a.StreamInterval, 1), Exact: true, Layer: engine.LayerScheduler, PerRequest: engine.PerRequestIgnore}),
		Series: engine.SeriesSet{
			Queued: sel("sglang:num_queue_reqs"), Running: sel("sglang:num_running_reqs"), KVUsage: sel("sglang:token_usage"),
			PageSize: engine.Some(sel("sglang:page_size")), BlockCount: engine.Some(sel("sglang:num_pages")),
			KVEvents: kvEvents,
		},
		Roles: engineRoles(),
		Recorded: []engine.Labelled{
			{Name: "draft_method", Value: spec},
			{Name: "long_prefill_chunk", Value: chunk},
			{Name: "preemption", Value: "retract"},
			{Name: "prefix_cache", Value: strconv.FormatBool(!cfg.Disable)},
			{Name: "queue_order", Value: cfg.Policy},
		},
	}
}

// draftingOf states how a speculating pool drafts, in the acceptance registry's words. EAGLE and
// the other algorithms the model's own speculator serves take the method its graph states for it
// ("mtp" when it states none); DSPARK and DFLASH name a separate drafter checkpoint, the catalog
// drafter named for the repository its speculative_draft_model_path ends in. SGLang's EAGLE chain
// drafts greedily (top-k 1) and verifies token by token, which is also what it does unstated.
func draftingOf(a *config.ServerArgs, g *model.Graph) engine.DraftSpec {
	d := engine.DraftSpec{Engine: Kind, Method: "mtp",
		DraftSampler: "greedy", DefaultDraftSampler: "greedy", Verifier: "standard", DefaultVerifier: "standard"}
	alg := ""
	if a.SpeculativeAlgorithm != nil {
		alg = strings.ToUpper(*a.SpeculativeAlgorithm)
	}
	switch alg {
	case "DSPARK":
		d.Method = "dspark"
	case "DFLASH", "DFLASH2":
		d.Method = "dflash"
	case "EAGLE3":
		// The head's vocabulary may be reduced: its lm_head spans draft_vocab_size (ParallelLMHead,
		// srt/models/llama_eagle3.py:309-314@c4af57ff) and d2t maps drafted ids to the target's (:350-353).
		// EAGLE3 drafts with a separate head checkpoint (the catalog drafter named for the repository its
		// speculative_draft_model_path ends in); without a path it reads the target's own speculator.
		if a.SpeculativeDraftModelPath == nil || *a.SpeculativeDraftModelPath == "" {
			return d
		}
		d.Method = "eagle3"
	default:
		if g != nil && g.Speculator != nil && g.Speculator.Method != "" {
			d.Method = g.Speculator.Method
		}
		return d
	}
	if a.SpeculativeDraftModelPath != nil && *a.SpeculativeDraftModelPath != "" {
		d.Drafter = lower.DrafterName(*a.SpeculativeDraftModelPath)
	}
	return d
}

// drafting is draftingOf for the resolved pool. The path DSpark resolves an unstated drafter to is the target
// checkpoint or its dspark/ subfolder (config handleDSpark), which names no catalog model: the host does.
func (r resolution) drafting() engine.DraftSpec {
	d := draftingOf(&r.args, r.pool.Graph)
	if d.Method == "dspark" {
		d.Drafter = r.pool.Drafter
	}
	return d
}

// pdNode is what the engine builds for a pool: one scheduler or an attention-DP group, either of which
// can be a node of a P/D pair.
type pdNode interface {
	engine.Engine
	SetPeerAddr(addr string) error
	SetKVBytesPerToken(n int64)
	SetPoolPlacement(nodes int, fabric string) error
}

type factory struct{ host Host }

func (factory) Kind() string { return Kind }

func (f factory) New(s engine.Spec) (engine.Engine, error) { return newFromDocument(f.host, s) }

// refuseUnmodelled names what a resolved configuration asks for that the engine does not run.
func refuseUnmodelled(a *config.ServerArgs) error {
	switch {
	case a.SpeculativeEagleTopk != nil && *a.SpeculativeEagleTopk > 1:
		return fmt.Errorf("sglangengine: tree drafting and tree verification (speculative_eagle_topk %d) are not modelled by the engine (inference-sim/inference-sim#2355)", *a.SpeculativeEagleTopk)
	case a.DpSize > 1:
		return fmt.Errorf("sglangengine: data-parallel replicas behind the DP controller (dp_size %d) are not modelled by the engine: state the pool's data parallelism as its attention groups", a.DpSize)
	case a.UsesMambaRadixCache && a.EnableLinearReplayssm:
		return fmt.Errorf("sglangengine: the replay-SSM decode ring (enable_linear_replayssm) is not modelled by the engine (inference-sim/inference-sim#2355)")
	case a.UsesMambaRadixCache && a.EnableInt8MambaCheckpoint:
		return fmt.Errorf("sglangengine: int8 mamba checkpoints are not modelled by the engine (inference-sim/inference-sim#2460)")
	case a.EnableHierarchicalCache:
		return refuseHiCache(a)
	}
	return nil
}

// withArg is args with name set, leaving args as it was.
func withArg(args map[string]any, name string, v any) map[string]any {
	out := make(map[string]any, len(args)+1)
	for k, x := range args {
		out[k] = x
	}
	out[name] = v
	return out
}

// delayerQueueMs is what an unset prefill_delayer_max_delay_ms is (managers/prefill_delayer.py:92-94@c4af57ff).
const delayerQueueMs = 5000.0

func schedArgs(a *config.ServerArgs, seed int64) (sglang.SchedArgs, error) {
	if a.PageSize == nil || a.MemFractionStatic == nil {
		return sglang.SchedArgs{}, fmt.Errorf("sglangengine: page_size and mem_fraction_static must resolve")
	}
	rs := int(seed)
	if a.RandomSeed != nil {
		rs = *a.RandomSeed
	}
	delayer, slots := 0, 0
	var queue *sched.QueueTrigger
	if a.MinFreeSlotsDelay != nil {
		slots = *a.MinFreeSlotsDelay
	}
	if a.EnablePrefillDelayer {
		delayer = a.PrefillDelayerMaxDelayPasses
		if r := a.PrefillDelayerQueueMinRatio; r != nil {
			queue = &sched.QueueTrigger{Ratio: *r, Seconds: delayerQueueMs / 1e3}
			if ms := a.PrefillDelayerMaxDelayMs; ms != nil {
				queue.Seconds = *ms / 1e3
			}
		}
	}
	return sglang.SchedArgs{
		PrefillDelayerPasses: delayer, PrefillDelayerQueue: queue, MinFreeSlots: slots,
		PageSize: *a.PageSize, SchedulePolicy: a.SchedulePolicy, MaxPrefillTokens: a.MaxPrefillTokens,
		ChunkedPrefillSize: a.ChunkedPrefillSize, EnableMixedChunk: a.EnableMixedChunk,
		DisableRadixCache: a.DisableRadixCache, DisableOverlapSchedule: a.DisableOverlapSchedule,
		ScheduleConservativeness: a.ScheduleConservativeness, PrefillDecodeInterval: a.PrefillDecodeInterval,
		PrefillDecodeIntervalMinBs: a.PrefillDecodeIntervalMinBs,
		EnablePriorityScheduling:   a.EnablePriorityScheduling, DisablePriorityPreemption: a.DisablePriorityPreemption,
		PriorityPreemptionThreshold: a.PrioritySchedulingPreemptionThreshold, ScheduleLowPriorityValuesFirst: a.ScheduleLowPriorityValuesFirst,
		AbortOnPriorityWhenDisabled: a.AbortOnPriorityWhenDisabled, MaxQueuedRequests: a.MaxQueuedRequests,
		HiCache:            a.EnableHierarchicalCache,
		PrefillMaxRequests: a.PrefillMaxRequests, RetractionPolicy: a.RetractionPolicy, AllowAutoTruncate: a.AllowAutoTruncate,
		PD:         pdArgs(a),
		RandomSeed: rs, DisaggregationMode: a.DisaggregationMode, PPSize: a.PpSize, PPMaxMicroBatchSize: a.PpMaxMicroBatchSize,
		RadixEvictionPolicy: a.RadixEvictionPolicy, EnableMetrics: a.EnableMetrics, DecodeLogInterval: a.DecodeLogInterval,
		HybridCacheCheckpointsLevel: a.HybridCacheCheckpointsLevel, MambaTrackInterval: a.MambaTrackInterval,
		MambaMaxStatesPerPath:     a.MambaMaxStatesPerPath,
		SpeculativeNumSteps:       specValue(a.SpeculativeAlgorithm, a.SpeculativeNumSteps),
		SpeculativeNumDraftTokens: specValue(a.SpeculativeAlgorithm, a.SpeculativeNumDraftTokens),
		SpeculativeBlock:          config.DraftsBlock(a.SpeculativeAlgorithm),
		SchedulerRecvInterval:     a.SchedulerRecvInterval,
	}, nil
}

// specValue is a speculative setting when an algorithm is on, and zero otherwise.
func specValue(algorithm *string, v *int) int {
	if algorithm == nil || v == nil {
		return 0
	}
	return *v
}

// pricer prices a pass with the host's cost model. A decode-only pass is padded to the CUDA graph
// bucket that holds it (decode_cuda_graph_runner.py, base_cuda_graph_runner.py:166-180).
type pricer struct {
	k kernel.Kernel
	// composed: a pass takes the estimate's Overlap (Pool.Composed), else its NoOverlap.
	composed bool
	buckets  []int
	// width is the tokens a decode request carries in a pass: 1, or num_draft_tokens under
	// speculation (the verify pass feeds the pending token and the drafts after it).
	width int
	// gather is whether the MoE input is gathered across attention-DP groups (require_mlp_tp_gather),
	// so each group's batch states the tokens of the whole group.
	gather bool
	// prefillBuckets are the prefill CUDA graph's captured token counts, ascending, when an
	// attention-DP group replays it (breakable or full prefill backend); nil otherwise.
	prefillBuckets []int
}

// edge is the step time of e a pass takes: its composed Overlap under Pool.Composed, else NoOverlap.
func (p *pricer) edge(e kernel.StepEstimate) time.Duration {
	if p.composed {
		return e.Overlap
	}
	return e.NoOverlap
}

// stageEdge is edge for one pipeline stage.
func (p *pricer) stageEdge(st kernel.StageEstimate) time.Duration {
	if p.composed {
		return st.Overlap
	}
	return st.NoOverlap
}

func (p *pricer) StepTime(b engine.Batch) engine.Duration {
	// NoOverlap is the edge the vLLM engine measured nearly unbiased (engines/vllm/core/kernelmodel); microseconds,
	// at least one so a pass always takes time.
	return max(engine.Duration(p.edge(p.k.StepTime(p.shape(b))).Microseconds()), 1)
}

// StageTimes is the pass split by pipeline stage, in stage order (the kernel's StepEstimate.Stages):
// each stage's NoOverlap in microseconds, at least one, the last absorbing the rounding so they sum to
// StepTime. A kernel that states no stages gives the one StepTime.
func (p *pricer) StageTimes(b engine.Batch) []engine.Duration {
	e := p.k.StepTime(p.shape(b))
	total := max(engine.Duration(p.edge(e).Microseconds()), 1)
	if len(e.Stages) == 0 {
		return []engine.Duration{total}
	}
	out := make([]engine.Duration, len(e.Stages))
	var sum engine.Duration
	for i, st := range e.Stages {
		out[i] = max(engine.Duration(p.stageEdge(st).Microseconds()), 1)
		sum += out[i]
	}
	if d := total - sum; d != 0 {
		out[len(out)-1] = max(out[len(out)-1]+d, 1)
	}
	return out
}

// StepClassNanos is where the pass's time goes by kernel class (core/sglang.ClassPricer), from the same shape StepTime priced.
func (p *pricer) StepClassNanos(b engine.Batch) map[string]int64 {
	return classNanos(p.k.StepTime(p.shape(b)))
}

// HostIssue is the pass's host time that no kernel of its own covers, and all its host time (engine.HostLed).
func (p *pricer) HostIssue(b engine.Batch) (ahead, issued engine.Duration) {
	k, ok := p.k.(interface {
		HostIssue(kernel.Batch) (time.Duration, time.Duration)
	})
	if !ok {
		return 0, 0
	}
	a, i := k.HostIssue(p.shape(b))
	return engine.Duration(a.Microseconds()), engine.Duration(i.Microseconds())
}

// StepTimeClasses is StepTime and StepClassNanos from one estimate (core/sglang.ClassStepPricer).
func (p *pricer) StepTimeClasses(b engine.Batch) (engine.Duration, map[string]int64) {
	e := p.k.StepTime(p.shape(b))
	return max(engine.Duration(p.edge(e).Microseconds()), 1), classNanos(e)
}

// classNanos is an estimate's time by kernel class, in nanoseconds; nil when it states none.
func classNanos(e kernel.StepEstimate) map[string]int64 {
	if len(e.PerClass) == 0 {
		return nil
	}
	out := make(map[string]int64, len(e.PerClass))
	for c, d := range e.PerClass {
		out[string(c)] = d.Nanoseconds()
	}
	return out
}

// shape is the batch the cost model prices for a pass.
func (p *pricer) shape(b engine.Batch) kernel.Batch { return p.shapeTotals(b, nil) }

// shapeTotals is shape for a pass whose steady decoders d states by totals (nil for none): they are
// decode requests of the pass beside those it lists, and the CUDA graph bucket holds them all.
func (p *pricer) shapeTotals(b engine.Batch, d *kernel.DecodeTotals) kernel.Batch {
	kb := p.shapeOf(b)
	n := len(b.Reqs)
	if d != nil {
		kb.Decodes = *d
		n += d.Count
	}
	decode := n > 0
	width := max(p.width, 1)
	for _, r := range b.Reqs {
		decode = decode && r.Tokens == width && r.Drafts == width-1
	}
	if decode && len(p.buckets) > 0 {
		if padded, ok := lower.PadToBucket(n, p.buckets); ok {
			kb.PadTokens = (padded - n) * width
		}
	}
	return kb
}

// DecodeBounds implements core/sglang.TotalsPricer: the kernel's declared decode bounds, and false
// when it cannot price decodes from totals. A pass whose decodes verify drafts states them by
// width totals, with the drafter's pass (kernel.DecodeTotals.Width, Draft), only where the kernel
// prices a drafter from totals (DraftWidth). A pricer that gathers the MoE input across
// attention-DP ranks prices only through its group (StepTimesAcrossDPTotals), which sums the
// ranks' tokens, totals included.
func (p *pricer) DecodeBounds() ([]kernel.DecodeBound, bool) {
	if p.width > 1 {
		d, ok := p.k.(kernel.DraftTotaler)
		if !ok || d.DraftWidth() < 1 {
			return nil, false
		}
		return d.DraftDecodeBounds()
	}
	t, ok := p.k.(kernel.DecodeTotaler)
	if !ok {
		return nil, false
	}
	return t.DecodeBounds()
}

// DraftWidth implements core/sglang.DraftTotalsPricer: the rows the kernel's drafter pass runs a
// request, zero when the kernel does not price a drafter from totals.
func (p *pricer) DraftWidth() int {
	if d, ok := p.k.(kernel.DraftTotaler); ok {
		return d.DraftWidth()
	}
	return 0
}

// StepTimeTotals implements core/sglang.TotalsPricer: StepTime of b's listed requests and the steady
// decoders d states.
func (p *pricer) StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration {
	return max(engine.Duration(p.edge(p.k.StepTime(p.shapeTotals(b, d))).Microseconds()), 1)
}

// StepTimeClassesTotals implements core/sglang.TotalsPricer.
func (p *pricer) StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64) {
	e := p.k.StepTime(p.shapeTotals(b, d))
	return max(engine.Duration(p.edge(e).Microseconds()), 1), classNanos(e)
}

// kernelBatch is a rank's batch in a lock-step step and whether the rank ran requests.
type kernelBatch struct {
	b   kernel.Batch
	run bool
}

// shapeOf is the batch's requests as the cost model states them, without padding.
func (p *pricer) shapeOf(b engine.Batch) kernel.Batch {
	// A request that schedules its decode width is a decode: SGLang's decode pass runs one token per
	// request, a verify pass num_draft_tokens, so the kernel counts a request as a prefill only above it.
	// With the threshold left at zero the kernel prices every decode request through the prefill
	// attention path (kernel/step.go: `Scheduled > DecodeThreshold`). the vLLM engine sets 8 for its own
	// classifier (engines/vllm/core/kernelmodel DecodeThreshold); SGLang has no such short-chunk class.
	width := max(p.width, 1)
	kb := kernel.Batch{Reqs: make([]kernel.ReqShape, len(b.Reqs)), DecodeThreshold: width}
	for i, r := range b.Reqs {
		kb.Reqs[i] = kernel.ReqShape{Scheduled: r.Tokens, Computed: r.Computed, PromptLen: r.PromptLen, CachedTokens: r.CachedTokens}
	}
	return kb
}

// engineRoles are the roles the engine serves, in the engine contract's words.
func engineRoles() []engine.Role {
	out := make([]engine.Role, 0, 1)
	for _, r := range Roles() {
		out = append(out, engine.Role(r))
	}
	return out
}

// pdArgs is the disaggregation settings of a prefill or decode node, as Resolve left them; nil for a
// colocated engine. The settings Resolve refuses (a decode radix cache, KV offload, an allocation policy
// other than early, optimistic prefill) never reach here set; they are carried so the scheduler states
// its own refusal if one does.
func pdArgs(a *config.ServerArgs) *sglang.PDArgs {
	if a.DisaggregationMode != "prefill" && a.DisaggregationMode != "decode" {
		return nil
	}
	extra := 0
	if a.DisaggregationDecodeExtraSlots != nil {
		extra = *a.DisaggregationDecodeExtraSlots
	}
	return &sglang.PDArgs{NumReservedDecodeTokens: a.NumReservedDecodeTokens, DecodePollingInterval: a.DisaggregationDecodePollingInterval,
		DecodeExtraSlots: extra, TransferBackend: a.DisaggregationTransferBackend, AllocationPolicy: a.DisaggregationDecodeAllocationPolicy,
		OptimisticPrefillAttempts: a.OptimisticPrefillAttempts, KVChecksum: a.DisaggregationEnableKvChecksum,
		DecodeRadixCache: a.DisaggregationDecodeEnableRadixCache, DecodeOffload: a.DisaggregationDecodeEnableOffloadKvcache}
}
