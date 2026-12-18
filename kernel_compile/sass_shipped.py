"""SASS of shipped (wheel) kernels: download each wheel, check its sha256, pull the sm_90 cubins that hold the
named kernels out of the wheel's fatbins (cubin_facts.py's own parser, fetched at a pinned commit), and dump
their SASS with cuobjdump. Writes out/<pkg>/<key>/<n>.{sass,json}.

usage: python sass_shipped.py <cubin_facts.py> <cuobjdump> <outdir>
"""
import hashlib, importlib.util, json, os, re, subprocess, sys, urllib.request, zipfile

CF, CUOBJDUMP, OUT = sys.argv[1], sys.argv[2], sys.argv[3]
spec = importlib.util.spec_from_file_location("cubin_facts", CF)
cf = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cf)

E4 = r"cutlass::float_e4m3_t"
FA3 = r"CollectiveMainloopFwdSm90<\d+, cute::tuple<cute::C<\d+>, cute::C<\d+>, cute::C<\d+>>, cute::tuple<cute::C<\d+>, cute::C<\d+>, cute::C<%d>>, %d, " + E4
VLLM_KERNELS = {
    "fa3_fp8_hd128": (r"_vllm_fa3_C", FA3 % (128, 128), None, 16),
    "fa3_fp8_hd256": (r"_vllm_fa3_C", FA3 % (256, 256), None, 16),
    "flashmla_main": (r"_flashmla(_extension)?_C\.", r"(?i)mla|sparse|decode|prefill", r"(?i)combine", 40),
    "flashmla_combine": (r"_flashmla(_extension)?_C\.", r"(?i)combine", None, 8),
}
# FlashMLA as TensorRT-LLM builds it, and the DSA indexer/top-k kernels (TRT-LLM@v1.3.0rc29 _torch/attention/backends/
# sparse): the same FlashMLA names as vLLM's build, searched in every library of the wheel.
MLA_BODY = r"(flash_?mla|splitkv_mla|mla_combine|sparse_attn|sm90::(decode|prefill)|smxx::|flash_fwd_.*mla)"
MLA_RX = r"(?i)" + MLA_BODY
TRT_KERNELS = {
    "trt_mamba2_conv_token_major": (r"\.so", r"causal_conv1d_channellast_fwd", None, 8),
    "trt_flashmla_main": (r"\.so", MLA_RX, r"(?i)combine", 40),
    "trt_flashmla_combine": (r"\.so", r"(?i)(?=.*combine).*" + MLA_BODY, None, 8),
    "trt_dsa_indexer_topk": (r"\.so", r"(?i)(indexer|mqa_logits|topk_?(prefill|decode)|topKPerRow|top_k_per_row)", None, 24),
}
FI_KERNELS = {
    # fp8 x fp8 grouped GEMM (CollectiveMma on MainloopSm90ArrayTmaGmmaWarpSpecialized, the per-tensor fp8 path);
    # the mixed-input (w4a8) and blockwise mainloops are other paths
    "fi_moe_grouped_fp8": (r"fused_moe_90\.so", r"CollectiveMma<cutlass::gemm::MainloopSm90ArrayTmaGmmaWarpSpecialized(FP8FastAccum)?<"
                           r".*" + E4 + r".*" + E4, r"MixedInput|Blockwise", 16),
    "fi_moe_grouped_bf16": (r"fused_moe_90\.so", r"KernelPtrArrayTmaWarpSpecialized.*cutlass::bfloat16_t", E4, 8),
}
# SGLang absorbed-MLA (fa3 backend, both phases): FA3 with q=q_rope (d 64), qv=q_nope (dv 512) -> LargeHeadDimV tile
# 64x64 (sgl-attn hopper/tile_size.h), from sglang-kernel's flash_ops.
SGL_KERNELS = {
    "sgl_fa3_mla_absorbed_d64_dv512": (r"flash_ops", r"CollectiveMainloopFwdSm90<\d+, cute::tuple<cute::C<\d+>, "
                                       r"cute::C<\d+>, cute::C<\d+>>, cute::tuple<cute::C<64>, cute::C<64>, cute::C<64>>, 512, ",
                                       None, 24),
}
PKGS = [
    dict(pkg="sglang-kernel-0.4.4", url=cf.PROVENANCE["sglang-kernel-0.4.4"][0], sha256=cf.PROVENANCE["sglang-kernel-0.4.4"][1],
         kernels=SGL_KERNELS),
    dict(pkg="sglang-kernel-0.4.7", url=cf.PROVENANCE["sglang-kernel-0.4.7"][0], sha256=cf.PROVENANCE["sglang-kernel-0.4.7"][1],
         kernels=SGL_KERNELS),
    dict(pkg="vllm-0.24.0", url=cf.PROVENANCE["vllm-0.24.0"][0], sha256=cf.PROVENANCE["vllm-0.24.0"][1], kernels=VLLM_KERNELS),
    dict(pkg="vllm-0.25.0", url=cf.PROVENANCE["vllm-0.25.0"][0], sha256=cf.PROVENANCE["vllm-0.25.0"][1], kernels=VLLM_KERNELS),
    dict(pkg="vllm-0.30.0", url=cf.PROVENANCE["vllm-0.30.0"][0], sha256=cf.PROVENANCE["vllm-0.30.0"][1], kernels=VLLM_KERNELS),
    dict(pkg="flashinfer-jit-cache-0.6.12", url=cf.PROVENANCE["flashinfer-jit-cache-0.6.12"][0],
         sha256=cf.PROVENANCE["flashinfer-jit-cache-0.6.12"][1], kernels=FI_KERNELS),
    dict(pkg="flashinfer-jit-cache-0.6.18", url=cf.PROVENANCE["flashinfer-jit-cache-0.6.18"][0],
         sha256=cf.PROVENANCE["flashinfer-jit-cache-0.6.18"][1], kernels=FI_KERNELS),
    # ATen copy_ fp8 -> bf16: out dtype bf16 dispatches direct_copy_kernel_cuda -> gpu_kernel with dynamic casting
    # (unrolled_elementwise_kernel, LoadWithCast/StoreWithCast) (pytorch@v2.11.0 Copy.cu:203-241, CUDALoops.cuh)
    dict(pkg="torch-2.11.0", pypi=("torch", "2.11.0", r"cp312-cp312-manylinux_2_28_x86_64\.whl$"), kernels={
        "kv_pool_cast_fp8_bf16": (r"libtorch_cuda\.so", r"unrolled_elementwise_kernel<.*direct_copy_kernel_cuda.*BFloat16.*LoadWithCast",
                                  None, 8)}),
    dict(pkg="tensorrt_llm-1.3.0rc29", pypi=("tensorrt-llm", "1.3.0rc29", r"cp312-cp312-manylinux_2_28_x86_64\.whl$"),
         kernels=TRT_KERNELS),
]


def pypi_file(name, ver, rx):
    for base in ("https://pypi.org/pypi/%s/%s/json" % (name, ver),):
        try:
            d = json.load(urllib.request.urlopen(base, timeout=60))
            for f in d["urls"]:
                if re.search(rx, f["filename"]):
                    return f["url"], f["digests"]["sha256"]
        except Exception as e:
            print("pypi json", name, ver, e, file=sys.stderr)
    html = urllib.request.urlopen("https://pypi.nvidia.com/%s/" % name, timeout=60).read().decode()
    for href in re.findall(r'href="([^"]+)"', html):
        fn = href.split("/")[-1].split("#")[0]
        if ver in fn and re.search(rx, fn):
            url = urllib.parse.urljoin("https://pypi.nvidia.com/%s/" % name, href.split("#")[0])
            sha = (re.search(r"sha256=([0-9a-f]{64})", href) or [None, None])[1]
            return url, sha
    raise SystemExit("no wheel for %s %s" % (name, ver))


def fetch(url, sha, dest):
    h = hashlib.sha256()
    with urllib.request.urlopen(url, timeout=600) as r, open(dest, "wb") as f:
        while True:
            b = r.read(1 << 22)
            if not b:
                break
            h.update(b)
            f.write(b)
    got = h.hexdigest()
    if sha and got != sha:
        raise SystemExit("sha256 mismatch for %s: %s != %s" % (url, got, sha))
    return got


def demangle_all(names):
    """binutils c++filt, one name per line (the python cxxfilt binding gave up on some long cutlass names)."""
    if not names:
        return []
    r = subprocess.run(["c++filt", "--no-recurse-limit"], input="\n".join(names) + "\n", capture_output=True, text=True)
    out = r.stdout.split("\n")[:len(names)]
    if len(out) != len(names):
        return names
    # GNU c++filt writes nested template closers as "> >"; the patterns use the ">>" form
    fix = lambda t: re.sub(r"> (?=>)", ">", t)
    return [fix(fix(t)) for t in out]


def split_sass(text):
    funs, cur, buf = {}, None, []
    for ln in text.splitlines(keepends=True):
        m = re.match(r"^\s*Function : (\S+)", ln)
        if m:
            if cur:
                funs[cur] = "".join(buf)
            cur, buf = m.group(1), [ln]
        elif cur:
            buf.append(ln)
    if cur:
        funs[cur] = "".join(buf)
    return funs


def spread(items, cap):
    if len(items) <= cap:
        return items
    return [items[round(i * (len(items) - 1) / (cap - 1))] for i in range(cap)]


def main():
    os.makedirs(OUT, exist_ok=True)
    index = []
    only = set(os.environ.get("KC_SASS_PKGS", "").split(",")) - {""}
    for p in PKGS:
        if only and p["pkg"] not in only:
            continue
        if "pypi" in p:
            p["url"], p["sha256"] = pypi_file(*p["pypi"])
        whl = os.path.join(OUT, "_wheel.whl")
        got = fetch(p["url"], p["sha256"], whl)
        print(p["pkg"], p["url"], got, flush=True)
        z = zipfile.ZipFile(whl)
        libs = sorted({n for n in z.namelist() if n.endswith(".so") or ".so." in n})
        cands = {k: [] for k in p["kernels"]}
        tmp = os.path.join(OUT, "_lib")
        for lib in libs:
            ks_here = {k: v for k, v in p["kernels"].items() if re.search(v[0], lib)}
            if not ks_here:
                continue
            with z.open(lib) as src, open(tmp, "wb") as dst:
                while True:
                    b = src.read(1 << 22)
                    if not b:
                        break
                    dst.write(b)
            try:
                import mmap
                with open(tmp, "rb") as f:
                    buf = mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ)
                e = cf.elf_sections(buf)
            except Exception as ex:
                print("skip", lib, ex, file=sys.stderr)
                continue
            ci = 0
            for s in e["sections"]:
                if s["name"] not in (".nv_fatbin", "__nv_relfatbin"):
                    continue
                for hdr, loc in cf.fatbin_entries(buf, s["offset"], s["offset"] + s["size"]):
                    if hdr["kind"] != 2 or hdr["sm"] != 90:
                        continue
                    cub = cf.payload(buf, *loc)
                    if cub[:4] != b"\x7fELF":
                        continue
                    ci += 1
                    _ce, kern = cf.cubin_kernels(cub)
                    kern = [k for k in kern if k.get("text_bytes")]
                    dms = demangle_all([k["name"] for k in kern])
                    saved = None
                    for k, dm in zip(kern, dms):
                        for key, (_lr, inc, exc, _cap) in ks_here.items():
                            if re.search(inc, dm) and not (exc and re.search(exc, dm)):
                                if saved is None:
                                    d = os.path.join(OUT, p["pkg"], "_cubins")
                                    os.makedirs(d, exist_ok=True)
                                    saved = os.path.join(d, "%s.%d.cubin" % (os.path.basename(lib), ci))
                                    open(saved, "wb").write(cub)
                                cands[key].append(dict(lib=lib, cubin=saved, name=k["name"], demangled=dm,
                                                       facts={kk: k.get(kk) for kk in ("regs", "static_smem", "max_threads",
                                                                                     "frame_size", "maxreg", "text_bytes")}))
            del buf
            os.remove(tmp)
        os.remove(whl)
        for key, lst in cands.items():
            lst.sort(key=lambda c: c["demangled"])
            os.makedirs(os.path.join(OUT, p["pkg"]), exist_ok=True)
            json.dump([dict(lib=c["lib"], name=c["name"], demangled=c["demangled"], **c["facts"]) for c in lst],
                      open(os.path.join(OUT, p["pkg"], "candidates-%s.json" % key), "w"), indent=0)
            chosen = spread(lst, p["kernels"][key][3])
            d = os.path.join(OUT, p["pkg"], key)
            os.makedirs(d, exist_ok=True)
            dumps = {}
            for i, c in enumerate(chosen):
                if c["cubin"] not in dumps:
                    r = subprocess.run([CUOBJDUMP, "-sass", c["cubin"]], capture_output=True, text=True)
                    dumps[c["cubin"]] = split_sass(r.stdout)
                txt = dumps[c["cubin"]].get(c["name"])
                if txt is None:
                    print("no SASS for", c["name"][:120], file=sys.stderr)
                    continue
                open(os.path.join(d, "%02d.sass" % i), "w").write(txt)
                c.update(pkg=p["pkg"], key=key, wheel_url=p["url"], wheel_sha256=got, candidates=len(lst),
                         cubin_sha256=hashlib.sha256(open(c["cubin"], "rb").read()).hexdigest())
                c["cubin"] = os.path.relpath(c["cubin"], OUT)
                json.dump(c, open(os.path.join(d, "%02d.json" % i), "w"), indent=1)
                index.append(dict(pkg=p["pkg"], key=key, file=os.path.join(p["pkg"], key, "%02d" % i)))
            print(p["pkg"], key, "candidates", len(lst), "dumped", len(chosen), flush=True)
    json.dump(index, open(os.path.join(OUT, "index-sass.json"), "w"), indent=1)
    missing = [(p["pkg"], k) for p in PKGS if not only or p["pkg"] in only for k in p["kernels"] if not any(i["pkg"] == p["pkg"] and i["key"] == k for i in index)]
    print("missing:", missing)


if __name__ == "__main__":
    import urllib.parse  # noqa: F401
    main()
