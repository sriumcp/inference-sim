#!/usr/bin/env python3
"""The kernel implementations the attention_prefill_*_mla coefficients were measured on, with their code hashes.

    python scripts/hash_mla_prefill_kernels.py --generator <the vLLM engine's gen_kernel_impls.py> \\
        --flashinfer <flashinfer clone at v0.6.12> --sgl-attn <sgl-attn clone at 65c54cc5> \\
        --sglang <sglang clone at v0.5.14> > docs/mla-prefill-kernel-impls.json

The rows are AISimulate's sglang/0.5.14 context_mla_perf tables, collected by collector/sglang/collect_mla.py
(ai-dynamo/aisimulate@35b52923), which picks the attention backend as SGLang does (_select_default_mla_backend):

  SM100, SM103  trtllm_mla: flashinfer.prefill.trtllm_ragged_attention_deepseek
                (srt/layers/attention/trtllm_mla_backend.py:690). FlashInfer is 0.6.12, python/pyproject.toml:35.
  SM90          fa3: sgl_kernel's flash_ops module, FlashAttention 3 built from sgl-attn at the commit
                sgl-kernel/CMakeLists.txt:84 fetches (sglang-kernel 0.4.4, python/pyproject.toml:69).

The hash rule and the closures are the engine's generator's, whose path the caller gives: the substrate names no
file of an engine module (X7). Every checkout must be at the pin named here, or the script refuses.
"""
import argparse
import importlib.util
import json
import sys

FLASHINFER = "d768c14e7cf5dd5df45a8a1de78ae815879f108a"  # v0.6.12
SGL_ATTN = "65c54cc5a6d29fee56036484c749bc5b8e00fd66"
SGLANG = "49e384ce9d304648e9959666ecb8ce8cd98d0deb"  # v0.5.14


def main():
    p = argparse.ArgumentParser()
    for a in ("generator", "flashinfer", "sgl-attn", "sglang"):
        p.add_argument("--" + a, required=True)
    a = p.parse_args()
    spec = importlib.util.spec_from_file_location("gen_kernel_impls", a.generator)
    gen = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(gen)
    with open(gen.classification_path(), encoding="utf-8") as f:
        cls = json.load(f)

    for root, want in ((a.flashinfer, FLASHINFER), (a.sgl_attn, SGL_ATTN), (a.sglang, SGLANG)):
        head = gen.git(root, "rev-parse", "HEAD")
        if head != want:
            sys.exit(f"{root} is at {head}, not {want}")

    # The ragged entry point is compiled from the same launcher and cubins as the paged one, whose
    # build closure the engine's classification lists; SGLang's own caller takes vLLM's place.
    paged = next(k for k in cls["kernels"] if k["variant"] == "trtllm_batch_context_with_kv_cache")
    ragged = {"variant": "trtllm_ragged_attention_deepseek", "hash": {**paged["hash"], "engine_source": []}}
    rows = []
    basis, inputs = gen.hash_inputs(a.sglang, cls, ragged, "flashinfer", a.flashinfer, "vllm-csrc")
    inputs = sorted(inputs + ["sglang:" + gen.object_id(a.sglang, "python/sglang/srt/layers/attention/trtllm_mla_backend.py")])
    for arch, parts in (("sm_100a", ["b200", "gb200-nvl72"]), ("sm_103a", ["b300", "gb300"])):
        rows.append(("flashinfer", "0.6.12", ragged["variant"], arch, parts, basis, inputs))
    fa3 = [gen.object_id(a.sgl_attn, t) for t in ("hopper",)]
    fa3 += ["sglang:" + gen.object_id(a.sglang, f) for f in (
        "sgl-kernel/CMakeLists.txt", "sgl-kernel/csrc/flash_extension.cc", "sgl-kernel/python/sgl_kernel/flash_attn.py",
        "python/sglang/srt/layers/attention/flashattention_backend.py")]
    rows.append(("sgl-attn", SGL_ATTN[:12], "flash_ops.fwd", "sm_90a", ["h100", "h200"], "source", sorted(fa3)))

    json.dump({"rows": "AISimulate sglang/0.5.14 context_mla_perf", "sglang": SGLANG, "implementations": [
        {"library": lib, "library_version": ver, "variant": var, "target_arch": arch, "hardware": parts,
         "hash_basis": b, "hash_inputs": ins, "code_hash": gen.code_hash(b, lib, var, arch, ins)}
        for lib, ver, var, arch, parts, b, ins in rows]}, sys.stdout, indent=2)
    print()


if __name__ == "__main__":
    main()
