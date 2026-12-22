#!/usr/bin/env python3
"""W5: state each SGLang dev cell's server launch (server_args) in cells_r4_dev.yaml.

usage: sgl_server_args.py CELLS_YAML   (rewrites the file in place; idempotent)

The launch is the run's own, never guessed:
  - nightly (Nemotron-3-Super BF16): the test file at every row's commit
    (test/registered/e2e/models_large/test_nvidia_nemotron_3_super_nightly.py, identical at af80e8ce,
    0ebfaa35, c17042d2, 7716b0de and 31694664: BASE_ARGS L17-25, BF16_LOADER_ARGS L27-30, MTP_ARGS L37-44),
    with what the harness adds: ModelLaunchSettings appends --tp <tp_size> (its check is for the token
    "--tp", which "--tp=8" is not) and --enable-multimodal (python/sglang/test/test_utils.py:2558-2564@31694664);
    popen_launch_server appends --device <auto_config_device()> (cuda on the H200 runners) and --host/--port
    (test_utils.py:767-771, 822-824), and sets SGLANG_WAIT_PORT_TIMEOUT=120 (test_utils.py:784); the test sets
    SGLANG_ENABLE_ASYNC_ASSERT=0 around the launch (L81), which the server inherits.
  - weekly (Kimi-K2.5, GLM-4.6, LongCat-Flash-Lite): the `command=` line popen_launch_server prints
    (test_utils.py:832), the same at both runs' commits (291fbfcc, f157ba0e), plus the env it sets.
No measured value is read.
"""
import re, sys

NEM = ["--model-path", "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-BF16", "--tp=8", "--trust-remote-code",
       "--reasoning-parser", "nemotron_3", "--tool-call-parser", "qwen3_coder", "--disable-radix-cache",
       "--model-loader-extra-config", '{"enable_multithread_load": true, "num_threads": 50}']
MTP = ["--speculative-algorithm=EAGLE", "--speculative-num-steps=3", "--speculative-eagle-topk=1",
       "--speculative-num-draft-tokens=4", "--max-running-requests=512", "--mem-fraction-static=0.75"]
TAIL = ["--tp", "8", "--enable-multimodal", "--device", "cuda", "--host", "127.0.0.1", "--port", "11000"]  # DEFAULT_URL_FOR_TEST (test_utils.py:265), as the weekly runs print it
NEM_SRC = ("sgl-project/sglang test/registered/e2e/models_large/test_nvidia_nemotron_3_super_nightly.py:17-44,65-81 "
           "+ python/sglang/test/test_utils.py:767-784,822-824,2558-2564 @31694664 (identical at the cell's other commits)")
KIMI = ["--model-path", "moonshotai/Kimi-K2.5", "--trust-remote-code", "--tool-call-parser=kimi_k2", "--reasoning-parser=kimi_k2",
        "--model-loader-extra-config", '{"enable_multithread_load": true, "num_threads": 64}']
WTAIL = ["--tp", "8", "--enable-multimodal", "--device", "cuda", "--host", "127.0.0.1", "--port", "11000"]
LAUNCH = {
    "nemotron-tp8": (NEM + TAIL, {"SGLANG_ENABLE_ASYNC_ASSERT": False, "SGLANG_WAIT_PORT_TIMEOUT": 120}, NEM_SRC),
    "nemotron-tp8-mtp": (NEM + MTP + TAIL, {"SGLANG_ENABLE_ASYNC_ASSERT": False, "SGLANG_WAIT_PORT_TIMEOUT": 120}, NEM_SRC),
    "kimi-tp8": (KIMI + WTAIL, {"SGLANG_WAIT_PORT_TIMEOUT": 120},
                 "job logs 145882332872:5897 (291fbfcc), 150858268262:32855 (f157ba0e), command= line; env test_utils.py:784"),
    "kimi-tp8-dp8": (KIMI + ["--attn-dp-size=8"] + WTAIL, {"SGLANG_WAIT_PORT_TIMEOUT": 120},
                     "job logs 145882332872:8649 (291fbfcc), 150858268262:35598 (f157ba0e), command= line; env test_utils.py:784"),
    "glm-4.6-tp8": (["--model-path", "zai-org/GLM-4.6", "--tp=8", "--trust-remote-code"] + WTAIL, {"SGLANG_WAIT_PORT_TIMEOUT": 120},
                    "job logs 145882332872:24399 (291fbfcc), 150858268262:50189 (f157ba0e), command= line; env test_utils.py:784"),
    "longcat-tp8-ep8": (["--model-path", "meituan-longcat/LongCat-Flash-Lite-FP8", "--trust-remote-code", "--mem-fraction-static=0.85",
                         "--ep=8"] + WTAIL, {"SGLANG_WAIT_PORT_TIMEOUT": 120},
                        "job logs 145882332872:26618 (291fbfcc), 150858268262:52433 (f157ba0e), command= line; env test_utils.py:784"),
}


# Amendment 3's B200 cells (cells_r4_hw_dev.yaml). The test files are byte-identical at the cells'
# five nightly commits (af80e8ce, 0ebfaa35, c17042d2, 31694664, 7716b0de: git show <c>:<file> | md5);
# the harness adds --tp N, --enable-multimodal, --device cuda, --host, --port as for the H200 cells.
NEM_NVFP4 = ["--model-path", "nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-NVFP4"] + NEM[2:9] + [
    "--model-loader-extra-config", '{"enable_multithread_load": true, "num_threads": 17}']
NEM_B200_SRC = ("sgl-project/sglang test/registered/e2e/models_large/test_nvidia_nemotron_3_super_nightly.py:17-50,100-115 "
                "(registered on 8-gpu-b200) + python/sglang/test/test_utils.py:767-784,822-824,2558-2564 @31694664 (identical at the cell's other commits)")
LAGUNA_SRC = ("sgl-project/sglang test/registered/e2e/models_large/test_laguna_nvfp4_nightly.py:11-65 (registered on 4-gpu-b200; "
              "ModelLaunchSettings without extra_args) + python/sglang/test/test_utils.py:767-784,822-824,2558-2564 @31694664 (identical at the cell's other commits)")
INKLING_SRC = ("sgl-project/sglang test/registered/e2e/models_large/test_inkling_nvfp4_nightly.py:12-31,45-60 (registered on 8-gpu-b200) "
               "+ python/sglang/test/test_utils.py:767-784,822-824,2558-2564 @31694664 (identical at the cell's other commits)")
INKLING = ["--model-path", "thinkingmachines/Inkling-NVFP4", "--tp=8", "--trust-remote-code", "--quantization=modelopt_fp4",
           "--attention-backend=fa4", "--page-size=128", "--fp4-gemm-backend=flashinfer_trtllm",
           "--moe-runner-backend=flashinfer_trtllm_routed", "--enable-torch-symm-mem", "--mamba-radix-cache-strategy=extra_buffer",
           "--mem-fraction-static=0.85", "--swa-full-tokens-ratio=0.1", "--mamba-full-memory-ratio=0.1", "--reasoning-parser=inkling"]
W_B200 = "job logs 145882332932 (291fbfcc), 150858268300 (f157ba0e), weekly-test-8-gpu-b200, command= line; env test_utils.py:784"
ENV_NEM = {"SGLANG_ENABLE_ASYNC_ASSERT": False, "SGLANG_WAIT_PORT_TIMEOUT": 120}
ENV_W = {"SGLANG_WAIT_PORT_TIMEOUT": 120}
LAUNCH.update({
    "b200-nemotron-bf16-tp8": (NEM + TAIL, ENV_NEM, NEM_B200_SRC),
    "b200-nemotron-bf16-tp8-mtp": (NEM + MTP + TAIL, ENV_NEM, NEM_B200_SRC),
    "b200-nemotron-nvfp4-tp8": (NEM_NVFP4 + TAIL, ENV_NEM, NEM_B200_SRC),
    "b200-nemotron-nvfp4-tp8-mtp": (NEM_NVFP4 + MTP + TAIL, ENV_NEM, NEM_B200_SRC),
    "b200-laguna-xs": (["--model-path", "poolside/Laguna-XS-2.1-NVFP4", "--tp", "1", "--enable-multimodal", "--device", "cuda", "--host",
                        "127.0.0.1", "--port", "11000"], ENV_W, LAGUNA_SRC),
    "b200-inkling": (INKLING + TAIL, ENV_W, INKLING_SRC),
    "b200-kimi-tp8": (KIMI + WTAIL, ENV_W, W_B200),
    "b200-kimi-tp8-dp8": (KIMI + ["--attn-dp-size=8"] + WTAIL, ENV_W, W_B200),
    "b200-glm-4.6-tp8": (["--model-path", "zai-org/GLM-4.6", "--tp=8", "--trust-remote-code"] + WTAIL, ENV_W, W_B200),
})


# Round 5: the round-4 held-out roles (dev from round 5, PREREG4 section 2). Nightly GLM-5.2-FP8: the test file
# test/registered/e2e/models_large/test_glm52_fp8.py is byte-identical at af80e8ce, 0ebfaa35, c17042d2, 7716b0de,
# 31694664 and the pin (git show <c>:<file> | shasum), COMMON_ARGS L16-22, MTP_ARGS L24-29, variants L38-57;
# the harness adds the tail as for the other cells (the nightly job log of run 45630467458 prints these exact
# command= lines). Weekly MiniMax-M2.5: the command= lines of jobs 145882332872 (291fbfcc) and 150858268262 (f157ba0e).
GLM52 = ["--model-path", "zai-org/GLM-5.2-FP8", "--trust-remote-code", "--reasoning-parser=glm45", "--tool-call-parser=glm47",
         "--mem-fraction-static=0.8", "--enable-metrics"]
GLM52_SRC = ("sgl-project/sglang test/registered/e2e/models_large/test_glm52_fp8.py:16-57 (identical at the cell's five commits and the pin) "
             "+ python/sglang/test/test_utils.py:767-784,822-824,2558-2564 @31694664; command= line of nightly run 45630467458")
MINIMAX = ["--model-path", "MiniMaxAI/MiniMax-M2.5", "--trust-remote-code", "--ep=8", "--mem-fraction-static=0.85",
           "--reasoning-parser=minimax-append-think"]
LAUNCH.update({
    "glm52-tp8": (GLM52 + WTAIL, ENV_W, GLM52_SRC),
    "glm52-tp8-dp8": (GLM52 + ["--attn-dp-size=8"] + WTAIL, ENV_W, GLM52_SRC),
    "glm52-tp8-dp8-mtp": (GLM52 + ["--attn-dp-size=8"] + MTP[:4] + WTAIL, ENV_W, GLM52_SRC),
    "minimax-tp8-ep8": (MINIMAX + WTAIL, ENV_W, "job logs 145882332872:12724 (291fbfcc), 150858268262:39617 (f157ba0e), command= line; env test_utils.py:784"),
    "minimax-tp8-dp8": (MINIMAX + ["--attn-dp-size=8"] + WTAIL, ENV_W, "job logs 145882332872:15424 (291fbfcc), 150858268262:42258 (f157ba0e), command= line; env test_utils.py:784"),
})


def launch_of(cid):
    if cid.startswith("r4hw-sgl-b200-"):
        m = "-mtp-" in cid
        if "nemotron" in cid:
            return LAUNCH["b200-nemotron-%s-tp8%s" % ("nvfp4" if "nvfp4" in cid else "bf16", "-mtp" if m else "")]
        for k, key in (("laguna-xs", "b200-laguna-xs"), ("inkling", "b200-inkling"), ("glm-4.6", "b200-glm-4.6-tp8")):
            if k in cid:
                return LAUNCH[key]
        if "kimi" in cid:
            return LAUNCH["b200-kimi-tp8-dp8" if "-dp8-" in cid else "b200-kimi-tp8"]
        raise SystemExit(f"no launch for {cid}")
    if "glm-5.2" in cid:
        return LAUNCH["glm52-tp8-dp8-mtp" if "-mtp-" in cid else "glm52-tp8-dp8" if "-dp8-" in cid else "glm52-tp8"]
    if "minimax" in cid:
        return LAUNCH["minimax-tp8-dp8" if "-dp8-" in cid else "minimax-tp8-ep8"]
    if "nemotron" in cid:
        return LAUNCH["nemotron-tp8-mtp" if "-mtp-" in cid else "nemotron-tp8"]
    if "kimi" in cid:
        return LAUNCH["kimi-tp8-dp8" if "-dp8-" in cid else "kimi-tp8"]
    if "glm-4.6" in cid:
        return LAUNCH["glm-4.6-tp8"]
    if "longcat" in cid:
        return LAUNCH["longcat-tp8-ep8"]
    raise SystemExit(f"no launch for {cid}")


def q(s):
    return "'" + str(s).replace("'", "''") + "'"


def block(cid):
    argv, env, src = launch_of(cid)
    out = ["  server_args:", f"    source: {q(src)}", "    argv:"]
    out += [f"    - {q(a)}" for a in argv]
    out.append("    env:")
    out += [f"      {k}: {str(v).lower() if isinstance(v, bool) else v}" for k, v in env.items()]
    return out


def main():
    path = sys.argv[1]
    lines = open(path).read().split("\n")
    out, cid, i = [], None, 0
    while i < len(lines):
        ln = lines[i]
        m = re.match(r"^- id: (r4(?:hw)?-sgl-\S+)$", ln)
        if m:
            cid = m.group(1)
        elif ln.startswith("- id: "):
            cid = None
        if cid and ln == "  server_args:":  # idempotent: drop an old block
            i += 1
            while i < len(lines) and lines[i].startswith("    "):
                i += 1
            continue
        if cid and ln == "  unexpressed:":
            out += block(cid)
        out.append(ln)
        i += 1
    open(path, "w").write("\n".join(out))


if __name__ == "__main__":
    main()
