"""Inductor codegen of vLLM's dynamic per-token fp8 activation quant (QuantFP8.forward_native, the CUTLASS fp8
scaled-mm path), on a CPU-only runner.

vLLM compiles forward_native with torch.compile(dynamic=True, backend="inductor", options={"graph_partition": False})
(custom_op.py maybe_compile; model_executor/utils.py maybe_disable_graph_partition), torch defaults otherwise
(no max_autotune, no coordinate descent). The first call fixes the configs: the GEMM collector runs its shapes in
descending order, so the hint is M=32768, K=65536.

Steps: mock the CUDA device queries with H200 values; trace QuantFP8 (bundled from the vLLM commit) with a fake
CUDA input; let Inductor generate code; capture every Triton kernel source (AsyncCompile.triton) instead of
launching; then build each kernel's own CachingAutotuner from that source and compile every candidate config with
Inductor's own _precompile_config (triton.compile for sm_90a), and run Inductor's own _dynamic_scale_rblock with
each binary's register count from ptxas (what a device load would report). The benchmark that picks one config at
first launch needs a GPU and is not run.

usage: python inductor_quant.py <vllm-version-label> <vllm-commit> [M K]
"""
import importlib.util, inspect, json, os, re, sys, types

LABEL, COMMIT = sys.argv[1], sys.argv[2]
M, K = (int(sys.argv[3]), int(sys.argv[4])) if len(sys.argv) > 4 else (32768, 65536)

import torch  # noqa: E402

# ---------------------------------------------------------------- H200 device (CUDA driver attributes of an H200 SXM)
PROPS = types.SimpleNamespace(
    name="NVIDIA H200", major=9, minor=0, multi_processor_count=132, total_memory=150754820096,
    regs_per_multiprocessor=65536, max_threads_per_multi_processor=2048, max_threads_per_block=1024, warp_size=32,
    shared_memory_per_block=49152, shared_memory_per_block_optin=232448, shared_memory_per_multiprocessor=233472,
    L2_cache_size=52428800, is_integrated=False, is_multi_gpu_board=False, uuid="GPU-0", gcnArchName="NONE",
    pci_bus_id=0, pci_device_id=0, pci_domain_id=0, clock_rate=1980000, memory_clock_rate=3201000,
    memory_bus_width=6144, type="cuda")
MOCKS = dict(
    is_available=lambda: True, device_count=lambda: 1, current_device=lambda: 0, set_device=lambda d: None,
    get_device_properties=lambda d=None: PROPS, get_device_capability=lambda d=None: (9, 0),
    get_device_name=lambda d=None: PROPS.name, is_initialized=lambda: True, _lazy_init=lambda: None,
    is_bf16_supported=lambda *a, **k: True, synchronize=lambda *a, **k: None,
    _exchange_device=lambda d: 0, _maybe_exchange_device=lambda d: 0, memory_allocated=lambda *a, **k: 0)
for k, v in MOCKS.items():
    setattr(torch.cuda, k, v)
torch.cuda.get_rng_state = lambda *a, **k: torch.zeros(16, dtype=torch.uint8)
torch.cuda.set_rng_state = lambda *a, **k: None
for k, v in dict(_cuda_getDeviceCount=lambda: 1, _cuda_getDevice=lambda: 0, _cuda_setDevice=lambda d: None,
                 _cuda_exchangeDevice=lambda d: 0, _cuda_maybeExchangeDevice=lambda d: 0,
                 _cuda_isInBadFork=lambda: False, _cuda_getCurrentRawStream=lambda d=0: 0).items():
    setattr(torch._C, k, v)
from torch._dynamo import device_interface as DI  # noqa: E402
for k in ("is_available", "device_count", "current_device", "set_device", "get_device_properties",
          "synchronize", "exchange_device", "maybe_exchange_device", "memory_allocated", "is_bf16_supported"):
    src = MOCKS.get(k) or MOCKS.get("_" + k)
    if src is not None and hasattr(DI.CudaInterface, k):
        setattr(DI.CudaInterface, k, staticmethod(src))
DI.CudaInterface.get_compute_capability = staticmethod(lambda d=None: 90)
DI.CudaInterface.Worker.get_device_properties = staticmethod(lambda d=None: PROPS)
DI.CudaInterface.Worker.current_device = staticmethod(lambda: 0)
DI.CudaInterface.Worker.set_device = staticmethod(lambda d: None)
import torch._subclasses.fake_tensor as FT  # noqa: E402
FT.init_gpu_context = lambda *a, **k: None
from torch._inductor.runtime import triton_helpers  # noqa: E402
triton_helpers.set_driver_to_gpu = lambda: None
import triton  # noqa: E402
from triton.backends.compiler import GPUTarget  # noqa: E402


class _NoGPUDriver:
    """triton.runtime.driver.active without libcuda: the H200 target for codegen hashing and compile."""

    def get_current_target(self):
        return GPUTarget("cuda", 90, 32)

    def get_current_device(self):
        return 0

    def set_current_device(self, d):
        pass

    def get_current_stream(self, d=None):
        return 0

    def get_device_interface(self):
        return torch.cuda

    def get_active_torch_device(self):
        return torch.device("cuda", 0)

    def is_active(self):
        return True


triton.runtime.driver.set_active(_NoGPUDriver())

import torch._inductor.config as IC  # noqa: E402
import importlib as _il  # noqa: E402
# The pattern libraries (attention fusion, pad_mm, misc) are registered once from example tensors made on the
# graph's device, which needs a real CUDA allocator; register them from CPU examples instead. None of them can
# match this graph (a row amax + scale + cast: no matmul, no attention), so the generated kernel is unaffected.
for _m in ("torch._inductor.fx_passes.joint_graph", "torch._inductor.fx_passes.post_grad"):
    try:
        _mod = _il.import_module(_m)
        if hasattr(_mod, "lazy_init"):
            _orig = _mod.lazy_init
            _mod.lazy_init = (lambda o: (lambda *a, **k: o(torch.device("cpu")) if a or k else o()))(_orig)
    except Exception as _e:
        print("pattern init patch skipped", _m, _e)
IC.compile_threads = 1
IC.use_static_cuda_launcher = False   # keep triton's CompiledKernel (the static launcher loads the cubin on a GPU)
for knob in ("max_autotune", "max_autotune_pointwise", "coordinate_descent_tuning"):
    print("inductor default", knob, getattr(IC, knob, None))

import harness as H  # noqa: E402
OUT = os.path.join(H.OUT, "inductor-" + LABEL)
os.makedirs(OUT, exist_ok=True)


class CustomOpStub:
    """vLLM CustomOp: QuantFP8 is disabled (custom_ops=['none']), so dispatch_forward -> maybe_compile(forward_native);
    this stub keeps only the constructor and register()."""

    def __init__(self, *a, **k):
        pass

    @classmethod
    def register(cls, name):
        return lambda c: c


H.CustomOpStub = CustomOpStub
H.Q_PLATFORM = H.Env(fp8_dtype=lambda: torch.float8_e4m3fn, is_fp8_fnuz=lambda: False, is_rocm=lambda: False,
                     is_cuda=lambda: True)
OVR = {
    "CustomOp": H.Src("__kc__.CustomOpStub"),
    "current_platform": H.Src("__kc__.Q_PLATFORM"),
    "rocm_aiter_ops": H.Src("__kc__.Env(is_linear_fp8_enabled=lambda: False)"),
    "is_deep_gemm_e8m0_used": H.Src("lambda: False"),
    "is_deep_gemm_supported": H.Src("lambda: True"),
}
B = H.Bundler("vllm", COMMIT, OVR, follow=("vllm.model_executor.layers.quantization.utils.quant_utils",))
qmod = B.load("vllm/model_executor/layers/quantization/input_quant_fp8.py", ["QuantFP8"])
qu = sys.modules[[m for m in sys.modules if m.startswith("kcb_") and hasattr(sys.modules[m], "GroupShape")][0]]
# FP8ScaledMMLinearKernel: QuantFP8(static=False, act_q_group_shape=PER_TOKEN, num_token_padding=get_output_padding())
# and CutlassFP8ScaledMMLinearKernel.get_output_padding() is None (ScaledMMLinearKernel.py:186-187).
quant = qmod.QuantFP8(False, qu.GroupShape.PER_TOKEN, num_token_padding=None)

# ---------------------------------------------------------------- capture instead of compile-and-load
from torch._inductor import async_compile as AC  # noqa: E402
import torch._inductor.codecache as CC  # noqa: E402
KSRC, MODS = {}, []


class _NoLaunch:
    def __init__(self, name):
        self.name = name

    def run(self, *a, **k):
        raise RuntimeError("no GPU: " + self.name)

    __call__ = run


def _triton(self, kernel_name, source_code, device_str="cuda", *a, **k):
    KSRC[kernel_name] = source_code
    return _NoLaunch(kernel_name)


AC.AsyncCompile.triton = _triton
_load = CC.PyCodeCache.load_by_key_path.__func__


def _load_by_key_path(cls, key, path, *a, **k):
    MODS.append(path)
    return _load(cls, key, path, *a, **k)


CC.PyCodeCache.load_by_key_path = classmethod(_load_by_key_path)


class Compiled(Exception):
    pass


def backend(gm, example_inputs):
    """= backend='inductor', options={'graph_partition': False}: compile_fx(gm, inputs, config_patches=options).
    Dynamo's own fake inputs (placeholder example values) are passed so no real CUDA tensor is needed."""
    import torch._guards as G
    from torch._inductor.compile_fx import compile_fx
    ex = [n.meta["example_value"] for n in gm.graph.nodes if n.op == "placeholder"]
    fm = next(t.fake_mode for t in ex if isinstance(t, torch.Tensor))
    G.TracingContext.get().fake_mode = fm
    open(os.path.join(OUT, "dynamo_graph.txt"), "w").write(gm.print_readable(print_output=False))
    compile_fx(gm, ex, config_patches={"graph_partition": False})
    raise Compiled()


mode = FT.FakeTensorMode()
with mode:
    x = torch.empty(M, K, dtype=torch.bfloat16, device="cuda")
fn = torch.compile(quant.forward_native, dynamic=True, backend=backend)
try:
    fn(x)
    raise SystemExit("compile returned without reaching the backend")
except Exception as e:
    chain, ok = e, False
    while chain is not None:
        if isinstance(chain, Compiled):
            ok = True
            break
        chain = chain.__cause__ or chain.__context__
    if not ok:
        raise
for p in MODS:
    open(os.path.join(OUT, "wrapper_" + os.path.basename(p)), "w").write(open(p).read())
print("kernels:", list(KSRC))

# ---------------------------------------------------------------- candidates: Inductor's own autotuner, per kernel
from torch._inductor.runtime import triton_heuristics as TH  # noqa: E402


def where(obj):
    f = inspect.getsourcefile(obj)
    _src, ln = inspect.getsourcelines(obj)
    return "%s:%d" % (f.split("site-packages/")[-1], ln)


def ptxas_facts(d):
    t = open(os.path.join(d, "ptxas_v.log")).read()
    m = re.search(r"Used (\d+) registers", t)
    f = re.search(r"(\d+) bytes stack frame, (\d+) bytes spill stores, (\d+) bytes spill loads", t)
    return dict(regs=int(m.group(1)) if m else None, stack_frame=int(f.group(1)) if f else None,
                spill_stores=int(f.group(2)) if f else None, spill_loads=int(f.group(3)) if f else None)


summary = dict(label=LABEL, vllm_commit=COMMIT, torch=torch.__version__, hint=dict(M=M, K=K),
               compile=dict(dynamic=True, backend="inductor", options={"graph_partition": False},
                            max_autotune=IC.max_autotune, coordinate_descent_tuning=IC.coordinate_descent_tuning),
               selection_rule=dict(
                   candidates=where(TH._reduction_configs), reduction=where(TH.reduction),
                   scale_rblock=where(TH.CachingAutotuner._dynamic_scale_rblock),
                   bench=where(TH.CachingAutotuner.bench),
                   benchmark_all=where(TH.CachingAutotuner.benchmark_all_configs),
                   pick=where(TH.CachingAutotuner.autotune_to_one_config),
                   text="every candidate is compiled; _dynamic_scale_rblock adds a copy with the largest R*_BLOCK halved "
                        "for each candidate whose ptxas regs > regs_per_SM/threads_per_SM (32) and whose grid exceeds "
                        "max(65536 // (regs*32*num_warps), 1) * 132 CTAs; at the first launch bench() times each "
                        "launcher (inf if n_spills > 16 registers' worth of local memory) and "
                        "autotune_to_one_config keeps min(timings): a pure benchmark, so the pick is not knowable "
                        "without a GPU."),
               kernels=[])
for kname, src in KSRC.items():
    d = os.path.join(OUT, kname)
    os.makedirs(d, exist_ok=True)
    path = os.path.join(d, "kernel_source.py")
    open(path, "w").write(src)
    spec = importlib.util.spec_from_file_location("ind_" + kname, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    at = getattr(mod, kname)
    kinfo = dict(kernel=kname, heuristic=str(getattr(at, "heuristic_type", None)),
                 size_hints=dict(at.size_hints) if isinstance(at.size_hints, dict) else at.size_hints,
                 reduction_hint=str(at.inductor_meta.get("reduction_hint")),
                 persistent=bool(at.inductor_meta.get("persistent_reduction")),
                 candidates_as_generated=[dict(c.kwargs, num_warps=c.num_warps, num_stages=c.num_stages)
                                          for c in at.configs], compiled=[])
    at._precompile_worker()

    def record(res, origin):
        cfg = res.config
        tag = "_".join("%s%s" % (k, v) for k, v in sorted(cfg.kwargs.items())) + "_w%d_s%d" % (cfg.num_warps, cfg.num_stages)
        b = res.kernel
        md = b.metadata
        rec = dict(label="inductor-%s/%s/%s" % (LABEL, kname, tag), kernel=kname,
                   meta=dict(family="inductor_fp8_quant", engine="vllm", launch="QuantFP8.forward_native",
                             autotune_config=dict(cfg.kwargs, num_warps=cfg.num_warps, num_stages=cfg.num_stages),
                             origin=origin, hint=dict(M=M, K=K)),
                   triton=__import__("triton").__version__, torch=torch.__version__,
                   options=dict(enable_fp_fusion=getattr(md, "enable_fp_fusion", True)))
        H._save(b, rec)
        f = ptxas_facts(os.path.join(H.OUT, re.sub(r"[^A-Za-z0-9_.=-]+", "_", rec["label"])))
        b.n_regs, b.n_spills = f["regs"], (f["stack_frame"] or 0) // 4   # driver: LOCAL_SIZE_BYTES / 4
        kinfo["compiled"].append(dict(config=rec["meta"]["autotune_config"], origin=origin, **f,
                                      n_spills_as_inductor_sees=b.n_spills,
                                      shared=getattr(md, "shared", None)))

    for r in at.compile_results:
        record(r, "candidate")
    n0 = len(at.compile_results)
    at._make_launchers = lambda: None
    at._dynamic_scale_rblock()
    for r in at.compile_results[n0:]:
        record(r, "dynamic_scale_rblock")
    summary["kernels"].append(kinfo)
json.dump(summary, open(os.path.join(OUT, "summary.json"), "w"), indent=1, default=str)
print(json.dumps(summary, indent=1, default=str))
