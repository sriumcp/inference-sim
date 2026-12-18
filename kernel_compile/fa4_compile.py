"""FA4 (CuTe DSL) SM90 forward through its own compile path, without a GPU: flash_attn.cute.interface._flash_attn_fwd
with torch FakeTensorMode inputs, compile_only=True and _arch=90 (the precompile path the interface provides), so the
tile / flag selection is the interface's own. CUTE_DSL_KEEP_PTX/KEEP_CUBIN keep the generated PTX and cubin; ptxas -v
(CUDA 13.0) and cuobjdump -sass run on them afterwards (workflow step).

usage: python fa4_compile.py <label> <outdir>
"""
import os, sys, json, glob, shutil, traceback, types

LABEL, OUT = sys.argv[1], sys.argv[2]
os.makedirs(OUT, exist_ok=True)
os.environ.setdefault("FLASH_ATTENTION_ARCH", "sm_90a")
os.environ["CUTE_DSL_KEEP_PTX"] = "1"
os.environ["CUTE_DSL_KEEP_CUBIN"] = "1"
os.environ.setdefault("CUTE_DSL_ARCH", "sm_90a")

import torch  # noqa: E402

PROPS = types.SimpleNamespace(name="NVIDIA H200", major=9, minor=0, multi_processor_count=132,
                              total_memory=150754820096, regs_per_multiprocessor=65536,
                              max_threads_per_multi_processor=2048, warp_size=32, L2_cache_size=52428800,
                              shared_memory_per_block_optin=232448)
for k, v in dict(is_available=lambda: True, device_count=lambda: 1, current_device=lambda: 0,
                 get_device_properties=lambda d=None: PROPS, get_device_capability=lambda d=None: (9, 0),
                 get_device_name=lambda d=None: PROPS.name, _lazy_init=lambda: None, is_initialized=lambda: True,
                 set_device=lambda d: None).items():
    setattr(torch.cuda, k, v)
import torch._subclasses.fake_tensor as FT  # noqa: E402
FT.init_gpu_context = lambda *a, **k: None

from flash_attn.cute.interface import _flash_attn_fwd  # noqa: E402

# Shapes: decode (sq 1, one CTA per (batch, kv-head) group) and context (causal) at hd 128 and 512 (dv = d).
CASES = []
for d, H, Hkv in ((128, 32, 8), (512, 32, 4)):
    CASES.append(dict(name=f"hd{d}_decode", d=d, H=H, Hkv=Hkv, B=32, sq=1, sk=4096, causal=False))
    CASES.append(dict(name=f"hd{d}_context", d=d, H=H, Hkv=Hkv, B=1, sq=8192, sk=8192, causal=True))
res = []
for c in CASES:
    dump = os.path.join(OUT, f"{LABEL}_{c['name']}")
    os.makedirs(dump, exist_ok=True)
    os.environ["CUTE_DSL_DUMP_DIR"] = dump
    rec = dict(label=f"{LABEL}/{c['name']}", case=c)
    try:
        with FT.FakeTensorMode():
            q = torch.empty(c["B"], c["sq"], c["H"], c["d"], dtype=torch.bfloat16, device="cuda")
            k = torch.empty(c["B"], c["sk"], c["Hkv"], c["d"], dtype=torch.bfloat16, device="cuda")
            v = torch.empty(c["B"], c["sk"], c["Hkv"], c["d"], dtype=torch.bfloat16, device="cuda")
            _flash_attn_fwd(q, k, v, causal=c["causal"], compile_only=True, _arch=90)
        rec["ok"] = True
    except Exception as e:
        rec["ok"] = False
        rec["error"] = "".join(traceback.format_exception(type(e), e, e.__traceback__))[-6000:]
        print("FAILED", c["name"], rec["error"], file=sys.stderr)
    # the DSL writes into CUTE_DSL_DUMP_DIR or the cwd
    for f in glob.glob("*.ptx") + glob.glob("*.cubin") + glob.glob("*.mlir"):
        shutil.move(f, os.path.join(dump, os.path.basename(f)))
    rec["files"] = sorted(os.listdir(dump))
    print(c["name"], rec["ok"], rec["files"][:10], flush=True)
    res.append(rec)
json.dump(res, open(os.path.join(OUT, f"index-{LABEL}.json"), "w"), indent=1)
sys.exit(0 if all(r["ok"] for r in res) else 1)
