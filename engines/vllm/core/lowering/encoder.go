// Original to blis-vllm.

package lowering

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// encoderRun is what the engine does with a graph's vision tower, as the plan states it; nil for a
// graph that prices none.
//
// language_model_only true makes every modality's limit 0 (vllm/config/multimodal.py:729-733@3b3ffc97),
// so _mark_tower_model builds the tower as a StageMissingLayer with no weights and the scheduler gives
// the encoder no budget (model_executor/models/interfaces.py:384-436@3b3ffc97): the tower is not
// resident. Unset or false is vLLM's default, which keeps it.
//
// A resident tower divides by its weights over the tensor-parallel ranks (mm_encoder_tp_mode's default,
// "weights", config/multimodal.py:419@3b3ffc97), except where the head count does not divide the width:
// is_vit_use_data_parallel forces the data mode then (model_executor/models/vision.py:150-156@3b3ffc97),
// every rank holding the whole tower and encoding its share of the images. The deployment cannot state
// mm_encoder_tp_mode "data" (eng.MMEncoderTPMode) also runs the data mode, for a model class that supports
// it (supports_encoder_tp_data, encoderTPData); another class falls back to weights
// (vllm/config/model.py:912-924@3b3ffc97).
//
// Under pipeline parallelism (pp above 1) a resident tower sits on the first stage only, and the
// kernel prices a resident tower at pp 1 only (it refuses the other, kernel/new.go). The lowering
// then states nothing about the tower rather than a falsehood: not Resident: true, which the kernel
// refuses, and not Resident: false, which says no tower is built. The kernel records that it prices
// none, and core/kernelmodel names the language_model_only substitution
// (languageModelOnlySubstitution), so such a deployment is priced as before, with the gap disclosed.
func encoderRun(eng vllmsettings.Settings, g *model.Graph, tp, pp int) *plan.EncoderRun {
	t, ok := g.ImageTower()
	if !ok {
		return nil
	}
	if eng.LanguageModelOnly != nil && *eng.LanguageModelOnly {
		return &plan.EncoderRun{Resident: false}
	}
	if pp > 1 {
		return nil
	}
	mode := plan.EncoderWeightsSharded
	if eng.MMEncoderTPMode == "data" && encoderTPData[g.Global.Architecture] {
		mode = plan.EncoderBatchSplit
	}
	for _, k := range t.LayerKinds {
		for _, n := range k.Nodes {
			if n.Op == model.EncoderAttention && tp > 1 && n.NumHeads%tp != 0 {
				mode = plan.EncoderBatchSplit
			}
		}
	}
	return &plan.EncoderRun{Resident: true, Mode: mode}
}

// encoderTPData are the model classes for which supports_encoder_tp_data is True at the pin, set on
// the class or inherited (vllm/model_executor/models/registry.py:1057@3b3ffc97): mm_encoder_tp_mode "data"
// runs for them. Each comment is the class that sets the flag. Derived from the pin's source with
// Python's ast (every class under vllm/, the flag read through its bases).
var encoderTPData = map[string]bool{
	"Alpamayo2EdgeForConditionalGeneration":   true, // model_executor/models/cosmos3_edge.py:575
	"Alpamayo2SuperForConditionalGeneration":  true, // model_executor/models/qwen3_vl.py:1891
	"BailingMoeV3VLForConditionalGeneration":  true, // model_executor/models/bailing_moe_v3_vl.py:527
	"CohereCompassForConditionalGeneration":   true, // model_executor/models/cohere_compass.py:1296
	"ColQwen3Model":                           true, // model_executor/models/qwen3_vl.py:1891
	"ColQwen3_5Model":                         true, // model_executor/models/qwen3_vl.py:1891
	"Cosmos3EdgeForConditionalGeneration":     true, // model_executor/models/cosmos3_edge.py:575
	"Cosmos3ForConditionalGeneration":         true, // model_executor/models/qwen3_vl.py:1891
	"DeepseekV41ForCausalLM":                  true, // models/deepseek_v41/amd/vl_model.py:121
	"Dots3NoteForCausalLM":                    true, // models/dots3_note/nvidia/multimodal.py:65
	"DotsOCRForCausalLM":                      true, // model_executor/models/dots_ocr.py:655
	"Eagle2_5_VLForConditionalGeneration":     true, // model_executor/models/eagle2_5_vl.py:125
	"Exaone4_5_ForConditionalGeneration":      true, // model_executor/models/qwen2_5_vl.py:1243
	"Gemma4ForConditionalGeneration":          true, // model_executor/models/gemma4_mm.py:1190
	"Gemma4UnifiedForConditionalGeneration":   true, // model_executor/models/gemma4_mm.py:1190
	"Glm4vForConditionalGeneration":           true, // model_executor/models/glm4_1v.py:1952
	"Glm4vMoeForConditionalGeneration":        true, // model_executor/models/glm4_1v.py:1952
	"Glm5NextForConditionalGeneration":        true, // model_executor/models/glm4_1v.py:1952
	"GlmOcrForConditionalGeneration":          true, // model_executor/models/glm4_1v.py:1952
	"H2OVLChatModel":                          true, // model_executor/models/internvl.py:554
	"HYV4FlashVLForConditionalGeneration":     true, // models/hy_v4/common/vl_model.py:65
	"HYV4VLForConditionalGeneration":          true, // models/hy_v4/common/vl_model.py:65
	"InternS1ProForConditionalGeneration":     true, // model_executor/models/qwen3_vl.py:1891
	"InternS2MobiusForConditionalGeneration":  true, // model_executor/models/qwen3_vl.py:1891
	"InternS2PreviewForConditionalGeneration": true, // model_executor/models/qwen3_vl.py:1891
	"InternVLChatModel":                       true, // model_executor/models/internvl.py:554
	"IsaacForConditionalGeneration":           true, // model_executor/models/isaac.py:782
	"KimiK25ForConditionalGeneration":         true, // model_executor/models/kimi_k25.py:293
	"KimiK3ForConditionalGeneration":          true, // models/kimi_k3/amd/model.py:59
	"KimiVLForConditionalGeneration":          true, // model_executor/models/kimi_vl.py:294
	"Llama4ForConditionalGeneration":          true, // model_executor/models/mllama4.py:722
	"MiMoV2OmniForCausalLM":                   true, // model_executor/models/mimo_v2_omni.py:1266
	"MiniCPMO":                                true, // model_executor/models/minicpmv.py:1247
	"MiniCPMO2_6":                             true, // model_executor/models/minicpmv.py:1247
	"MiniCPMO4_5":                             true, // model_executor/models/minicpmv.py:1247
	"MiniCPMOcrForConditionalGeneration":      true, // model_executor/models/minicpmv4_6.py:1472
	"MiniCPMV":                                true, // model_executor/models/minicpmv.py:1247
	"MiniCPMV2_5":                             true, // model_executor/models/minicpmv.py:1247
	"MiniCPMV2_6":                             true, // model_executor/models/minicpmv.py:1247
	"MiniCPMV4_0":                             true, // model_executor/models/minicpmv.py:1247
	"MiniCPMV4_5":                             true, // model_executor/models/minicpmv.py:1247
	"MiniCPMV4_6ForConditionalGeneration":     true, // model_executor/models/minicpmv4_6.py:1472
	"MiniCPMV4_7ForConditionalGeneration":     true, // model_executor/models/minicpmv4_6.py:1472
	"MiniCPMVBaseModel":                       true, // model_executor/models/minicpmv.py:1247
	"MiniMaxM3SparseForConditionalGeneration": true, // models/minimax_m3/amd/model.py:2118
	"MuseSparkForConditionalGeneration":       true, // models/muse_spark/common/omni.py:144
	"NVLM_D_Model":                            true, // model_executor/models/internvl.py:554
	"OpenCUAForConditionalGeneration":         true, // model_executor/models/opencua.py:218
	"QianfanOCRForConditionalGeneration":      true, // model_executor/models/internvl.py:554
	"Qwen2VLForConditionalGeneration":         true, // model_executor/models/qwen2_vl.py:1336
	"Qwen2_5_VLForConditionalGeneration":      true, // model_executor/models/qwen2_5_vl.py:1243
	"Qwen3VLForConditionalGeneration":         true, // model_executor/models/qwen3_vl.py:1891
	"Qwen3VLMoeForConditionalGeneration":      true, // model_executor/models/qwen3_vl.py:1891
	"Qwen3_5ForConditionalGeneration":         true, // model_executor/models/qwen3_vl.py:1891
	"Qwen3_5MoeForConditionalGeneration":      true, // model_executor/models/qwen3_vl.py:1891
	"Qwen4ExpForConditionalGeneration":        true, // model_executor/models/qwen3_vl.py:1891
	"Step3VLForConditionalGeneration":         true, // model_executor/models/step3_vl.py:488
	"Step3p7ForConditionalGeneration":         true, // model_executor/models/step3_vl.py:488
	"Step5ForConditionalGeneration":           true, // model_executor/models/step3_vl.py:488
	"StepVLForConditionalGeneration":          true, // model_executor/models/step3_vl.py:488
}
