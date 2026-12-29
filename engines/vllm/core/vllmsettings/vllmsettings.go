// Moved from blis-latency-kernel/vllmsettings/vllmsettings.go at f556c19c1b1b7cb58c7f279a131c94b78a66b36b.

// Package vllmsettings converts a vLLM engine block into the settings the cost-model lowering
// resolves (package lowering): the settings that change a step's time or the pool's occupancy,
// and nothing else. It is the one copy of that conversion: the kernel tests and blis-vllm's
// kernel model use it.
//
// The settings were the substrate's typed engine-settings carrier until engine lowering took the
// resolution over (inference-sim/inference-sim#2479); they are vLLM's, so they live here, and the cost model
// receives only the plan the lowering resolves them to.
package vllmsettings

import (
	"slices"
	"strings"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/engines/vllm/core/sched"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
)

// Settings is one pool's vLLM settings, in the engine block's own terms: an unset pointer is "the
// engine decides", as in the block it was decoded from, and the lowering resolves it.
type Settings struct {
	Quantization    string
	CacheDType      string
	MambaCacheDType string
	// MambaSSMCacheDType is mamba_ssm_cache_dtype as stated: the recurrent state's, beside MambaCacheDType, the convolution's.
	MambaSSMCacheDType string
	MambaCacheMode     string
	MoEBackend         string
	// VLLMBuild is the named vLLM build the pool runs (engineconfig.LookupBuild); empty is the pin.
	VLLMBuild string
	// DraftKVPool is draft_kv_pool (vllm/config/cache.py:418@6cec31a2), build pr-72024 only: the
	// drafter's sliding-window KV in its own block pool.
	DraftKVPool bool
	// DraftKVPoolCacheFraction is draft_kv_pool_cache_fraction (cache.py:427@6cec31a2); nil is
	// vLLM's default, engineconfig.DefaultDraftKVPoolCacheFraction.
	DraftKVPoolCacheFraction *float64
	// CPUOffloadGB is cpu_offload_gb: the GiB of weights each GPU keeps in host memory; zero is none.
	CPUOffloadGB float64

	BlockSize           int
	MaxNumSeqs          int
	MaxNumBatchedTokens int
	// GPUMemoryUtilization is the fraction of each GPU's memory the engine may take, as the
	// block states it; zero when unstated (the engine's default). Under pipeline parallelism
	// every worker sizes its KV pool from its own share of it and the engine keeps the
	// smallest pool (vLLM's get_kv_cache_configs, vllm/v1/core/kv_cache_planning.py:1355-1498@3b3ffc97),
	// so which stage binds depends on it.
	GPUMemoryUtilization float64
	// MaxModelLen is the context bound as stated: a count, auto, or unstated (MaxModelLen).
	MaxModelLen MaxModelLen
	// EnablePrefixCaching is nil when unstated (the engine's default, on).
	EnablePrefixCaching *bool
	// AsyncScheduling is nil when unstated (the engine decides).
	AsyncScheduling *bool
	// DisableCascadeAttn is nil when unstated.
	DisableCascadeAttn *bool
	// LanguageModelOnly is nil when unstated (vLLM's default, false: a multimodal model keeps its
	// towers resident).
	LanguageModelOnly *bool
	// MMEncoderTPMode is mm_encoder_tp_mode as stated: "", "weights" or "data".
	MMEncoderTPMode string

	All2AllBackend         string
	AllReduceBackend       string
	DisableCustomAllReduce *bool

	CUDAGraphMode string
	// EnforceEager is model_config.enforce_eager: no CUDA graph, whatever CUDAGraphMode states.
	EnforceEager            bool
	MaxCUDAGraphCaptureSize *int
	CUDAGraphCaptureSizes   []int

	DCPCommBackend          string
	DCPQReplicate           *bool
	CPKVCacheInterleaveSize int
	// DCPKVCacheInterleaveSize is dcp_kv_cache_interleave_size, the deprecated name of the same setting.
	DCPKVCacheInterleaveSize int

	// Frontend is the API server: "" or "python" (the default), or "rust".
	Frontend string
	// LaunchBlocking is the engine environment's CUDA_LAUNCH_BLOCKING=1: every launch waits for its work.
	LaunchBlocking bool

	DBO         *DBO
	EPLB        *EPLB
	Speculative *Speculative
	// ServedWeights is the layout the engine serves the checkpoint in, nil for as stored.
	ServedWeights *plan.WeightLayout
	EngramConfig  *EngramConfig
	// QuantizationConfigMoE is quantization_config.moe's weight key as stated, "" for none; with
	// Quantization "online" it is the format the routed experts are quantized to at load
	// (OnlineMoE).
	QuantizationConfigMoE string
	// MXFP8MoEActivation is engineconfig.Engine.MXFP8MoEActivation: MXFP8 activations stated for a quantized checkpoint's
	// experts.
	MXFP8MoEActivation bool
	// KVCacheDTypeSkipLayers is kv_cache_dtype_skip_layers as stated.
	KVCacheDTypeSkipLayers []string
	// BatchShardedSampling is enable_batch_sharded_sampling.
	BatchShardedSampling bool
	// SamplingDefaults is override_generation_config's sampling parameters, the defaults of a
	// request that states none; nil when it states none of them.
	SamplingDefaults *SamplingDefaults
	// FlashInferSampler is the env VLLM_USE_FLASHINFER_SAMPLER as stated; empty is unset (on).
	FlashInferSampler string
	// UseTRTLLMAttention is attention_config.use_trtllm_attention as stated (nil: auto-detect),
	// DisableFlashInferQQuantization attention_config.disable_flashinfer_q_quantization, and
	// AttentionBackend attention_backend ("" selects automatically).
	UseTRTLLMAttention             *bool
	DisableFlashInferQQuantization bool
	AttentionBackend               string
	// AttentionConfigBackend is attention_config.backend when attention_backend is stated too (Of
	// puts attention_config.backend in AttentionBackend when it is stated alone): vLLM refuses a run
	// that states both (core/lowering).
	AttentionConfigBackend string
	// IndexerKVDType is attention_config.indexer_kv_dtype as stated (engineconfig.EngineConfig).
	IndexerKVDType string
	// SparseIndexerTopKBackend is sparse_indexer_topk_backend as stated; DecodeBackend
	// additional_config.decode_backend.
	SparseIndexerTopKBackend string
	DecodeBackend            string
	// NCCLNVLSEnable and NCCLMNNVLEnable are env NCCL_NVLS_ENABLE and NCCL_MNNVL_ENABLE as stated
	// ("" when unstated).
	NCCLNVLSEnable, NCCLMNNVLEnable string
	// GEMMRS is env VLLM_ENABLE_GEMM_RS as stated ("" when unstated).
	GEMMRS string
	// UseDeepGEMM and BlockScaleFP8FlashInfer are env VLLM_USE_DEEP_GEMM and
	// VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER as stated ("" when unstated: on, vllm/envs.py:1730,1825@3b3ffc97).
	// Only the layered core's lowering reads them (core/lowering fp8BlockLinearRow).
	UseDeepGEMM, BlockScaleFP8FlashInfer string
	// UseDeepGEMME8M0 is env VLLM_USE_DEEP_GEMM_E8M0 as stated ("" when unstated: on, vllm/envs.py:218-220
	// @3b3ffc97); only the layered core's lowering reads it (core/lowering tritonActQuant).
	UseDeepGEMME8M0 string
	// Float32MatmulPrecision is env VLLM_FLOAT32_MATMUL_PRECISION as stated ("" when unstated: highest,
	// vllm/envs.py:99@3b3ffc97); only the layered core's lowering reads it (core/lowering fp32LinearGate).
	Float32MatmulPrecision string
	// CompilationMode is compilation_config.mode as stated ("" when unstated); BreakableCUDAGraph is
	// env VLLM_USE_BREAKABLE_CUDAGRAPH as stated ("" when unstated). The lowering resolves both
	// (core/lowering compileMode).
	CompilationMode    string
	BreakableCUDAGraph string
	// ReasoningParser and ToolCallParser are the API server's reasoning_parser and tool_call_parser,
	// and AutoToolChoice its enable_auto_tool_choice: vLLM builds the tool parser only with it
	// (ParserManager.get_tool_parser, vllm/parser/parser_manager.py:34-35@3b3ffc97).
	ReasoningParser, ToolCallParser string
	AutoToolChoice                  bool
	// BeamAlwaysConstrainOutput is env VLLM_BEAM_ALWAYS_CONSTRAIN_OUTPUT as stated, nil when unstated;
	// BeamConstrainsOutput reads it as vLLM does.
	BeamAlwaysConstrainOutput *string
}

// BeamAlwaysConstrainOutputEnv is the environment variable the Beam parser reads to decide whether a
// chat request with no tool or structured-output constraint is still grammar-constrained
// (vllm/parser/beam.py:192-201@3b3ffc97).
const BeamAlwaysConstrainOutputEnv = "VLLM_BEAM_ALWAYS_CONSTRAIN_OUTPUT"

// BeamConstrainsOutput is VLLM_BEAM_ALWAYS_CONSTRAIN_OUTPUT as vLLM reads it: true when unset, and a
// stated value is true only when it is "true" or "1" in any case (vllm/envs.py:276,2036-2038@3b3ffc97).
func (s Settings) BeamConstrainsOutput() bool {
	if s.BeamAlwaysConstrainOutput == nil {
		return true
	}
	v := strings.ToLower(*s.BeamAlwaysConstrainOutput)
	return v == "true" || v == "1"
}

// FrontendRust is the Rust API-server frontend.
const FrontendRust = "rust"

// RustFrontend reports whether the pool serves through the Rust frontend.
func (s Settings) RustFrontend() bool { return s.Frontend == FrontendRust }

// Speculating reports whether the pool drafts tokens.
func (s Settings) Speculating() bool { return s.Speculative != nil && s.Speculative.NumSpecTokens > 0 }

// DBO is dual-batch overlap.
type DBO struct{ Enabled bool }

// EPLB is expert-parallel load balancing. NumRedundantExperts is nil where the block states
// none, which the engine resolves from the layout (engineconfig.RedundantExperts).
type EPLB struct {
	Enabled             bool
	NumRedundantExperts *int
}

// Speculative is the drafter: its method and how many tokens it drafts a step.
type Speculative struct {
	Method        string
	NumSpecTokens int
	// DraftModel names the catalog model whose graph is the drafter, where the drafter is a
	// checkpoint of its own (the engine's speculative_config.model). Empty means the target
	// graph's own speculator.
	DraftModel string
	// EnableAdaptiveVerification is vLLM's speculative_config.enable_adaptive_verification: the
	// verifier runs a confidence-chosen draft budget rather than every scheduled draft
	// (vllm/config/speculative.py:629-631@3b3ffc97). A plain bool, so a copy of the struct is a
	// deep copy (Clone).
	EnableAdaptiveVerification bool
	// AttentionBackend is speculative_config.attention_backend, "" when unstated.
	AttentionBackend string
	// KVCacheDType is speculative_config.kv_cache_dtype, "" when unstated: the drafter then has the target's.
	KVCacheDType string
	// Probabilistic is a draft_sample_method of "probabilistic": the drafter draws each token and keeps the logits it drew
	// from, which the verification reads.
	Probabilistic bool
}

// EngramConfig is where an Engram table lives. Each nil field is the engine's default.
type EngramConfig struct {
	CPUOffload     *bool
	DPSharedMemory *bool
	UseTHP         *bool
	// EmbeddingAcrossDP splits the table over every data-parallel rank and not the node's alone.
	EmbeddingAcrossDP *bool
}

// MaxModelLen is a context bound as an engine block states it: a positive count, auto
// (MaxModelLenAuto, fitted to the KV memory) or zero (unstated, derived from the model).
type MaxModelLen int

// MaxModelLenAuto is a bound fitted to the KV memory at startup.
const MaxModelLenAuto MaxModelLen = -1

// Auto reports whether the bound is auto.
func (m MaxModelLen) Auto() bool { return m == MaxModelLenAuto }

// Stated returns the bound and true when it is a count.
func (m MaxModelLen) Stated() (int, bool) {
	if m > 0 {
		return int(m), true
	}
	return 0, false
}

// Clone is a deep copy: a caller editing the settings it passed does not change a lowering
// already made from them.
func (s Settings) Clone() Settings {
	for _, b := range []**bool{&s.EnablePrefixCaching, &s.AsyncScheduling, &s.DisableCascadeAttn,
		&s.DisableCustomAllReduce, &s.DCPQReplicate, &s.LanguageModelOnly, &s.UseTRTLLMAttention} {
		if *b != nil {
			v := **b
			*b = &v
		}
	}
	if s.MaxCUDAGraphCaptureSize != nil {
		v := *s.MaxCUDAGraphCaptureSize
		s.MaxCUDAGraphCaptureSize = &v
	}
	if s.DraftKVPoolCacheFraction != nil {
		v := *s.DraftKVPoolCacheFraction
		s.DraftKVPoolCacheFraction = &v
	}
	if s.BeamAlwaysConstrainOutput != nil {
		v := *s.BeamAlwaysConstrainOutput
		s.BeamAlwaysConstrainOutput = &v
	}
	s.CUDAGraphCaptureSizes = slices.Clone(s.CUDAGraphCaptureSizes)
	s.KVCacheDTypeSkipLayers = slices.Clone(s.KVCacheDTypeSkipLayers)
	if s.DBO != nil {
		v := *s.DBO
		s.DBO = &v
	}
	if s.EPLB != nil {
		v := *s.EPLB
		if v.NumRedundantExperts != nil {
			n := *v.NumRedundantExperts
			v.NumRedundantExperts = &n
		}
		s.EPLB = &v
	}
	if s.Speculative != nil {
		v := *s.Speculative
		s.Speculative = &v
	}
	if s.ServedWeights != nil {
		v := *s.ServedWeights
		s.ServedWeights = &v
	}
	if s.EngramConfig != nil {
		v := *s.EngramConfig
		for _, b := range []**bool{&v.CPUOffload, &v.DPSharedMemory, &v.UseTHP, &v.EmbeddingAcrossDP} {
			if *b != nil {
				c := **b
				*b = &c
			}
		}
		s.EngramConfig = &v
	}
	return s
}

// Of is the settings of a vLLM engine block, as blis-vllm decodes it (engineconfig.Decode).
func Of(e engineconfig.Engine) Settings {
	s := Settings{
		Quantization:             e.Quantization,
		CacheDType:               e.CacheDType,
		MambaCacheDType:          e.MambaCacheDType,
		MambaSSMCacheDType:       e.MambaSSMCacheDType,
		MambaCacheMode:           e.MambaCacheMode,
		MoEBackend:               e.MoEBackend,
		VLLMBuild:                e.VLLMBuild,
		DraftKVPool:              e.DraftKVPool,
		DraftKVPoolCacheFraction: e.DraftKVPoolCacheFraction,
		BlockSize:                e.BlockSize,
		MaxNumSeqs:               e.MaxNumSeqs,
		MaxNumBatchedTokens:      e.MaxNumBatchedTokens,
		GPUMemoryUtilization:     e.GPUMemoryUtilization,
		CPUOffloadGB:             e.CPUOffloadGB,
		MaxModelLen:              MaxModelLen(e.MaxModelLen),
		EnablePrefixCaching:      e.EnablePrefixCaching,
		AsyncScheduling:          e.AsyncScheduling,
		DisableCascadeAttn:       e.DisableCascadeAttn,
		LanguageModelOnly:        e.LanguageModelOnly,
		MMEncoderTPMode:          e.MMEncoderTPMode,
		All2AllBackend:           e.All2AllBackend,
		AllReduceBackend:         e.AllReduceBackend,
		DisableCustomAllReduce:   e.DisableCustomAllReduce,
		CUDAGraphMode:            e.CUDAGraphMode,
		EnforceEager:             e.EnforceEager,
		MaxCUDAGraphCaptureSize:  e.MaxCUDAGraphCaptureSize,
		CUDAGraphCaptureSizes:    e.CUDAGraphCaptureSizes,
		DCPCommBackend:           e.DCPCommBackend,
		DCPQReplicate:            e.DCPQReplicate,
		CPKVCacheInterleaveSize:  e.CPKVCacheInterleaveSize,
		DCPKVCacheInterleaveSize: e.DCPKVCacheInterleaveSize,
		Frontend:                 string(e.Frontend),
		LaunchBlocking:           e.Env["CUDA_LAUNCH_BLOCKING"] == "1",
		KVCacheDTypeSkipLayers:   e.KVCacheDTypeSkipLayers,
		BatchShardedSampling:     e.EnableBatchShardedSampling,
		SamplingDefaults:         samplingDefaults(e.OverrideGenerationConfig),
		FlashInferSampler:        e.Env["VLLM_USE_FLASHINFER_SAMPLER"],
		UseTRTLLMAttention:       e.UseTRTLLMAttention,
		AttentionBackend:         e.AttentionBackend,
		NCCLNVLSEnable:           e.Env["NCCL_NVLS_ENABLE"],
		IndexerKVDType:           e.IndexerKVDType,
		SparseIndexerTopKBackend: e.SparseIndexerTopKBackend,
		NCCLMNNVLEnable:          e.Env["NCCL_MNNVL_ENABLE"],
		GEMMRS:                   e.Env["VLLM_ENABLE_GEMM_RS"],
		UseDeepGEMM:              e.Env["VLLM_USE_DEEP_GEMM"],
		BlockScaleFP8FlashInfer:  e.Env["VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER"],
		UseDeepGEMME8M0:          e.Env["VLLM_USE_DEEP_GEMM_E8M0"],
		Float32MatmulPrecision:   e.Env["VLLM_FLOAT32_MATMUL_PRECISION"],
		CompilationMode:          e.CompilationMode,
		BreakableCUDAGraph:       e.Env["VLLM_USE_BREAKABLE_CUDAGRAPH"],
		ReasoningParser:          e.ReasoningParser,
		ToolCallParser:           e.ToolCallParser,
		AutoToolChoice:           e.EnableAutoToolChoice != nil && *e.EnableAutoToolChoice,
	}
	if v, ok := e.Env[BeamAlwaysConstrainOutputEnv]; ok {
		s.BeamAlwaysConstrainOutput = &v
	}
	// attention_config.backend is the same choice as attention_backend (vllm/engine/arg_utils.py:2805-2814@3b3ffc97).
	if s.AttentionBackend == "" {
		s.AttentionBackend = e.AttentionConfigBackend
	} else {
		s.AttentionConfigBackend = e.AttentionConfigBackend
	}
	if d := e.DisableFlashInferQQuantization; d != nil {
		s.DisableFlashInferQQuantization = *d
	}
	s.MXFP8MoEActivation = e.MXFP8MoEActivation()
	if q := e.QuantizationConfig; q != nil && q.MoE != nil {
		s.QuantizationConfigMoE = q.MoE.Weight
	}
	if e.DBO != nil {
		s.DBO = &DBO{Enabled: e.DBO.Enabled}
	}
	if e.EPLB != nil {
		s.EPLB = &EPLB{Enabled: e.EPLB.Enabled, NumRedundantExperts: e.EPLB.NumRedundantExperts}
	}
	if e.Speculative != nil {
		s.Speculative = &Speculative{Method: e.Speculative.Method,
			NumSpecTokens: e.Speculative.NumSpecTokens, DraftModel: e.Speculative.DraftModel,
			// Tri-state in the engine block, nil being vLLM's default false
			// (vllm/config/speculative.py:629@3b3ffc97).
			EnableAdaptiveVerification: e.Speculative.EnableAdaptiveVerification != nil &&
				*e.Speculative.EnableAdaptiveVerification,
			AttentionBackend: e.Speculative.AttentionBackend, KVCacheDType: e.Speculative.KVCacheDType,
			Probabilistic: e.Speculative.DraftSampleMethod == "probabilistic"}
	}
	if e.AdditionalConfig != nil {
		s.DecodeBackend = e.AdditionalConfig.DecodeBackend
	}
	if e.EngramConfig != nil {
		s.EngramConfig = &EngramConfig{CPUOffload: e.EngramConfig.CPUOffload,
			DPSharedMemory: e.EngramConfig.DPSharedMemory, UseTHP: e.EngramConfig.UseTHP,
			EmbeddingAcrossDP: e.EngramConfig.EmbeddingAcrossDP}
	}
	return s.Clone()
}

// OfPool is Of for one pool of a deployment: the pool's engine block decoded by blis-vllm,
// strictly.
func OfPool(dep *deployment.Deployment, pool int) (Settings, error) {
	e, err := Decode(dep.Pools[pool])
	if err != nil {
		return Settings{}, err
	}
	return Of(e), nil
}

// Decode is a pool's engine block as blis-vllm decodes it (engineconfig.Decode).
func Decode(pool deployment.Pool) (engineconfig.Engine, error) {
	return engineconfig.Decode(pool.Engine)
}

// DraftPasses states how vLLM runs a drafter's passes, in the plan's neutral words, for the kernel
// to price (latencykernel.Inputs.DraftFirstPassRows, DraftPassRequests).
// EAGLE, EAGLE3 and MTP share one speculator class
// (vllm/v1/worker/gpu/spec_decode/target_dependent_ar/speculator.py): its first pass runs over every
// token the target scheduled this step, prefill tokens included (`_prefill` over `num_tokens`,
// target_dependent_ar/speculator.py:339-390@3b3ffc97), and the head and later passes run for every
// request of the step (`propose`, target_dependent_ar/speculator.py:103-272@3b3ffc97).
// DFlash, and DSpark which subclasses it, are parallel-block drafters with no first pass to state;
// their query pass, and DSpark's sequential head, run for every request of the input batch, a
// request mid-prompt included (num_query_tokens = num_reqs * num_query_per_req,
// vllm/v1/worker/gpu/spec_decode/dflash/speculator.py:538-542@3b3ffc97; dspark/speculator.py:54@3b3ffc97).
// A method that does neither, or no speculation, is left unstated, so the kernel refuses a drafter
// this engine model has not read (draft_passes_unstated).
func DraftPasses(e engineconfig.Engine) (plan.FirstPassRows, plan.PassRequests) {
	if e.Speculative == nil {
		return "", ""
	}
	switch e.Speculative.Method {
	case "eagle", "eagle3", "mtp":
		return plan.FirstPassScheduled, plan.PassRequestsAll
	case "dflash", "dspark":
		return "", plan.PassRequestsAll
	}
	return "", ""
}

// BlockQueries is a parallel-block drafter's query rows a request (plan.DraftPolicy.BlockQueries):
// DFlashSpeculator's num_query_per_req, the speculator config's num_query_tokens
// (vllm/v1/worker/gpu/spec_decode/dflash/speculator.py:93-96@3b3ffc97, dflash/config.py:104-107@3b3ffc97),
// which is also num_lookahead_tokens (sched.ResolveSpec): K + 1 for DFlash's fill-in layout, its
// default (sample_from_anchor false, dflash/config.py:72-102@3b3ffc97), and K for DSpark's
// anchor-first one (dspark/config.py:200-205@3b3ffc97), for a method drafting k tokens. 0 for
// every other method and for none.
func BlockQueries(method string, k int) int {
	if s := sched.ResolveSpec(sched.SpecOptions{Method: method, NumTokens: k}); s.DraftQueryPass {
		return s.Lookahead
	}
	return 0
}

// OnlineMoE is the format quantization "online" quantizes the routed experts to when the engine
// loads them, "" when the block does not (engineconfig.Engine.OnlineMoEWeight refuses every other
// online form before a run).
func (s Settings) OnlineMoE() string {
	if s.Quantization != "online" {
		return ""
	}
	return s.QuantizationConfigMoE
}

// SamplingDefaults are the sampling parameters of a request that states none
// (override_generation_config's temperature, top_k, top_p, min_p); nil is unstated.
type SamplingDefaults struct {
	Temperature, TopP, MinP *float64
	TopK                    *int
}

// samplingDefaults is o's sampling parameters, nil when it states none.
func samplingDefaults(o *engineconfig.GenerationOverride) *SamplingDefaults {
	if o == nil || (o.Temperature == nil && o.TopK == nil && o.TopP == nil && o.MinP == nil) {
		return nil
	}
	return &SamplingDefaults{Temperature: o.Temperature, TopK: o.TopK, TopP: o.TopP, MinP: o.MinP}
}
