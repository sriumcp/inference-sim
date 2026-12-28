"""SM clocks of SGLang's Triton expert kernel (fused_moe_kernel) on compute capability 9.0, read from its compiled code: what
trtform.FusedBlocks holds. No GPU is used.

The release's own launcher (layers/moe/moe_runner/triton_utils/fused_moe_triton_kernels.py invoke_fused_moe_kernel) runs on CPU
tensors, so Triton specializes the kernel on the arguments as the engine's launch does; the driver is replaced by one that compiles
and keeps the code. A step is what one more pass of the k-loop adds to a warp that finds its tiles in L1; the ends are the code
before and after the loop, whose first reads come from L2. Each tile is compiled at the stage counts the tuned files give it.

Usage: python triton_fused_kloop.py <SGLang checkout>/python <new output directory> [compute capability, 90]
With SGLang v0.5.12, torch 2.11.0 and triton 3.6.0. Prints a Go literal a tile: clocks of the up and of the down product.
"""
import collections
import importlib.util
import os
import re
import subprocess
import sys
import types

import torch
import triton
from triton.backends.compiler import GPUTarget
from triton.runtime import driver

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import warp_clocks  # noqa: E402

SGLANG, OUT, CC = sys.argv[1], sys.argv[2], int(sys.argv[3]) if len(sys.argv) > 3 else 90
BIN = os.path.join(os.path.dirname(triton.__file__), "backends/nvidia/bin")
warp_clocks.L2, warp_clocks.L1 = 389.0, 36.0  # clocks at 1,980 MHz of the family's round trip (h200-r12m lat), and of an L1 hit
HIDDEN, INTER, TOKENS, TOPK, GROUP = 4096, 512, 4, 8, 128
# (BLOCK_SIZE_M, _N, _K): the (num_warps, num_stages) the tuned files give it (moe_runner/triton_utils/configs/*/E=*_fp8_w8a8.json).
TILES = {
    (16, 32, 128): [(4, 5)], (16, 64, 128): [(4, 2), (4, 3), (4, 4), (4, 5)], (16, 128, 128): [(4, 2), (4, 3), (4, 4), (4, 5)],
    (16, 128, 256): [(4, 3)], (16, 256, 64): [(4, 3)], (16, 256, 128): [(4, 2)], (32, 64, 128): [(4, 3)],
    (32, 128, 128): [(4, 2), (4, 3), (4, 5)], (64, 32, 128): [(4, 3)], (64, 64, 128): [(4, 3), (4, 4)],
    (64, 128, 128): [(4, 3), (4, 4)], (128, 64, 128): [(4, 3), (4, 4)], (128, 128, 128): [(8, 4)],
}


class CPUDriver:
    """The interface triton.runtime.driver asks of a backend, over no device."""

    def get_current_device(self):
        return 0

    def set_current_device(self, device):
        pass

    def get_current_stream(self, device):
        return 0

    def get_current_target(self):
        return GPUTarget("cuda", CC, 32)

    def get_device_interface(self):
        return torch.cpu


compiled = []


def compile_only(self, *args, grid, warmup=False, **kw):
    """JITFunction.run without the launch: the binder's specialization, then the compiler."""
    kw["debug"], kw["instrumentation_mode"] = False, triton.knobs.compilation.instrumentation_mode
    _, _, target, backend, binder = self.device_caches[0]
    options, signature, constants, attrs = self._pack_args(backend, kw, *binder(*args, **kw))
    k = self.compile(self.ASTSource(self, signature, constants, attrs), target=target, options=options.__dict__)
    path = os.path.join(OUT, f"{len(compiled):02d}.cubin")
    with open(path, "wb") as f:
        f.write(k.asm["cubin"])
    with open(path + ".sass", "w") as f:
        subprocess.run([os.path.join(BIN, "nvdisasm"), "-c", "-hex", path], stdout=f, stderr=subprocess.DEVNULL, check=True)
    compiled.append(path + ".sass")
    return k


def stub(name, **attributes):
    parts = name.split(".")
    for i in range(1, len(parts) + 1):
        parent = ".".join(parts[:i])
        if parent not in sys.modules:
            sys.modules[parent] = types.ModuleType(parent)
            sys.modules[parent].__path__ = []
    sys.modules[name].__dict__.update(attributes)


def quantized(a, group):
    return a.to(torch.float8_e4m3fn), torch.zeros(a.shape[0], -(-a.shape[1] // group))


def launcher():
    """The release's launcher module, its imports of the engine stubbed."""
    no = lambda *a, **k: False  # noqa: E731
    stub("sglang.srt.batch_invariant_ops", is_batch_invariant_mode_enabled=no)
    stub("sglang.srt.layers.moe.utils", get_moe_padding_size=lambda aligned: 0)
    stub("sglang.srt.layers.quantization.fp8_kernel", per_token_group_quant_fp8=quantized, scaled_fp8_quant=None,
         sglang_per_token_group_quant_fp8=quantized)
    stub("sglang.srt.layers.quantization.int8_kernel", per_token_group_quant_int8=None, per_token_quant_int8=None,
         sglang_per_token_group_quant_int8=None)
    names = "cpu_has_amx_support get_bool_env_var is_cpu is_hip is_xpu is_mps is_npu is_musa".split()
    stub("sglang.srt.utils", is_cuda=lambda: True, is_sm90_supported=lambda *a: CC == 90, **{n: no for n in names})
    path = os.path.join(SGLANG, "sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_kernels.py")
    spec = importlib.util.spec_from_file_location("fused_moe_triton_kernels", path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


def products(module, tile, warps, stages):
    """Launch both products of a small step."""
    m, n, k = tile
    config = dict(BLOCK_SIZE_M=m, BLOCK_SIZE_N=n, BLOCK_SIZE_K=k, GROUP_SIZE_M=32, num_warps=warps, num_stages=stages)
    pairs = TOKENS * TOPK
    ids, weights = torch.zeros(TOKENS, TOPK, dtype=torch.int32), torch.zeros(TOKENS, TOPK)
    order, experts = torch.zeros(pairs * m, dtype=torch.int32), torch.zeros(pairs, dtype=torch.int32)
    padded = torch.zeros(1, dtype=torch.int32)
    bf16 = torch.bfloat16
    for out, deep, a, c, weigh, k_of_a in (
            (2 * INTER, HIDDEN, torch.zeros(TOKENS, HIDDEN, dtype=bf16), torch.zeros(TOKENS, TOPK, 2 * INTER, dtype=bf16), False, TOPK),
            (HIDDEN, INTER, torch.zeros(pairs, INTER, dtype=bf16), torch.zeros(TOKENS, TOPK, HIDDEN, dtype=bf16), True, 1)):
        b, scale = torch.zeros(2, out, deep, dtype=torch.float8_e4m3fn), torch.zeros(2, -(-out // GROUP), -(-deep // GROUP))
        module.invoke_fused_moe_kernel(
            a, b, None, c, None, scale, None, weights, ids, order, experts, padded, weigh, k_of_a, config,
            compute_type=triton.language.bfloat16, use_fp8_w8a8=True, use_int8_w8a8=False, use_int8_w8a16=False,
            use_int4_w4a16=False, per_channel_quant=False, block_shape=[GROUP, GROUP], filter_expert=False)


def loop(code, labels):
    """The longest loop that holds a tensor instruction, as the bounds of its instructions."""
    best = None
    for i, (text, _) in enumerate(code):
        m = re.search(r"BRA.*?(L_x_\d+)", text)
        if m and labels.get(m[1], len(code)) < i:
            a = labels[m[1]]
            if any(re.search(r"GMMA|\b[QH]?MMA\b", t) for t, _ in code[a:i + 1]) and (best is None or i - a > best[1] - best[0]):
                best = (a, i)
    return best


def cached(code):
    """The clocks of code whose reads all find L1."""
    l2, warp_clocks.L2 = warp_clocks.L2, warp_clocks.L1
    clocks = warp_clocks.chain(code)
    warp_clocks.L2 = l2
    return clocks


def main():
    os.makedirs(OUT)
    (driver if hasattr(driver, "set_active") else driver.driver).set_active(CPUDriver())
    triton.runtime.jit.JITFunction.run = compile_only
    module = launcher()
    for tile, settings in TILES.items():
        clocks = collections.defaultdict(list)
        for warps, stages in settings:
            first = len(compiled)
            products(module, tile, warps, stages)
            for product, path in enumerate(compiled[first:]):
                code, labels = warp_clocks.listing(path)
                a, b = loop(code, labels)
                body = code[a:b + 1]
                clocks[product].append(((cached(body * 6) - cached(body * 3)) / 3,
                                        warp_clocks.chain(code[:a]) + warp_clocks.chain(code[b + 1:])))
        mean = lambda p, i: round(sum(c[i] for c in clocks[p]) / len(clocks[p]))  # noqa: E731
        print("{%d, %d, %d}: {Step: [2]float64{%d, %d}, Ends: [2]float64{%d, %d}}," %
              (*tile, mean(0, 0), mean(1, 0), mean(0, 1), mean(1, 1)), flush=True)


if __name__ == "__main__":
    main()
