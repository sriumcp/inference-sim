"""Per-kernel resource facts read from the sm_90 cubins shipped inside Linux x86_64 wheels.

The facts are those only the compiler decides: registers per thread, static shared memory, launch bounds,
cluster shape, stack frame, barrier count. They are read from data and nothing is executed. Run the script with
an isolated interpreter (`python -I`). The wheels' bytes are treated as untrusted input: no code from them is
imported, loaded or run.

Pipeline (each layer reads the one before it):

1. Host ELF64 (the wheel's .so). Section headers are read per the System V gABI. The fatbin is the payload of
   `.nv_fatbin`.
2. Fatbin container. Nothing NVIDIA publishes documents its layout. It is the reverse-engineered layout of:
   - VivekPanyam/cudaparsers@0d2a9b4b29c620551fad0020ef38d61f07c2ff3c src/fatbin.rs, the FatbinHeader and
     FatbinData structs:
     - header: u32 magic 0xBA55ED50, u16 version, u16 header_size, u64 fat_size;
     - entry: u16 kind (1 = PTX, 2 = ELF), u16 version, u32 header_size, u32 padded_payload_size, u32 _,
       u32 payload_size, u32 _, u32 _, u32 sm_version, u32 bit_width, u32 _, u64 flags, u64 _,
       u64 uncompressed_size;
   - n-eiling/cuda-fatbin-decompression fatbin-decompress.c, the same layout and its LZ4 payload compression;
   - jiegec/fatbinary fatbinary.ksy, the same layout.
   A non-zero uncompressed_size marks a compressed payload. Recent toolkits use zstd for it; it is recognised
   by the zstd frame magic 28 b5 2f fd (RFC 8878 section 3.1.1) and is LZ4 block format otherwise.
   Several fatbin frames sit back to back in one section, so the reader scans for the magic.
3. Cubin, an ELF64 with machine EM_CUDA (190). Per entry kernel `K`:
   - registers: EIATTR_REGCOUNT in the global `.nv.info`, keyed by the kernel's symbol index;
   - static shared memory: sh_size of the NOBITS section `.nv.shared.K`;
   - per-kernel attributes: the `.nv.info.K` records.
   The record encoding is a u8 format, a u8 attribute, then either a u16 inline value (formats 1-3) or a u16
   size plus that many bytes (format 4, EIFMT_SVAL). It and the attribute codes 0x00-0x40 come from
   VivekPanyam/cudaparsers@0d2a9b4b src/cubin.rs (NVInfoFormat, NVInfoAttribute, checked there against
   cuobjdump). Codes above 0x40 are kept as raw hex, so no name for them is asserted.

What is NOT recorded in a cubin, so not read here:
- ptxas spill counts. ptxas -v prints them; the ELF does not store them. FRAME_SIZE > 0, a local-memory stack
  frame, is the recorded upper bound: spills or local arrays.
- the min-CTAs-per-SM operand of __launch_bounds__ (.minnctapersm). ptxas folds it into the register cap, so
  only its effect is visible: MAXREG_COUNT, if emitted, and the register count.
- whether ptxas serialised wgmma. That needs a Hopper SASS decoder for the HGMMA/WARPGROUP.DEPBAR encodings,
  and this file does not have one, so `wgmma` is always reported as "not decoded".

Usage:
  python -I cubin_facts.py extract <lib.so> [<lib.so> ...] --out <facts.json>
  python -I cubin_facts.py summarize <facts.json> [--grep REGEX]
  python -I cubin_facts.py families <pkg-ver>.json ... --out cubin_facts.yaml   (file stem = package-version)
  python -I cubin_facts.py jit <artifact-dir> ... --run-url URL [--findings f.yaml] --yaml cubin_facts.yaml
      (run-time compiled kernels: replaces the `jit:` section only; see "JIT kernels" below)
"""
import argparse
import json
import mmap
import re
import struct
import sys

FATBIN_MAGIC = 0xBA55ED50
ZSTD_MAGIC = b"\x28\xb5\x2f\xfd"
# Fatbin entry flag 0x100000: set on every entry of a library built only for 9.0a (vllm-fa CMakeLists.txt:257
# FA3_ARCHS "9.0a"; all 192 entries of _vllm_fa3_C carry it). In _C, which is built for both 9.0 and 9.0a, the
# kernels in the entries without it are 384-byte, 24-register stubs (the `#if` arch guard compiled out), and their
# twins in the flagged entries are the real kernels. So the flag is read as "sm_90a". This is an empirical
# reading; no public document defines the bit.
FATBIN_ARCH_SPECIFIC = 0x100000
EM_CUDA = 190
SHT_NOBITS = 8
STT_FUNC = 2

# cudaparsers@0d2a9b4b src/cubin.rs NVInfoAttribute, codes 0x00..0x40 (enum order).
EIATTR = [
    "ERROR", "PAD", "IMAGE_SLOT", "JUMPTABLE_RELOCS", "CTAIDZ_USED", "MAX_THREADS", "IMAGE_OFFSET",
    "IMAGE_SIZE", "TEXTURE_NORMALIZED", "SAMPLER_INIT", "PARAM_CBANK", "SMEM_PARAM_OFFSETS",
    "CBANK_PARAM_OFFSETS", "SYNC_STACK", "TEXID_SAMPID_MAP", "EXTERNS", "REQNTID", "FRAME_SIZE",
    "MIN_STACK_SIZE", "SAMPLER_FORCE_UNNORMALIZED", "BINDLESS_IMAGE_OFFSETS", "BINDLESS_TEXTURE_BANK",
    "BINDLESS_SURFACE_BANK", "KPARAM_INFO", "SMEM_PARAM_SIZE", "CBANK_PARAM_SIZE", "QUERY_NUMATTRIB",
    "MAXREG_COUNT", "EXIT_INSTR_OFFSETS", "S2RCTAID_INSTR_OFFSETS", "CRS_STACK_SIZE", "NEED_CNP_WRAPPER",
    "NEED_CNP_PATCH", "EXPLICIT_CACHING", "ISTYPEP_USED", "MAX_STACK_SIZE", "SUQ_USED",
    "LD_CACHEMOD_INSTR_OFFSETS", "LOAD_CACHE_REQUEST", "ATOM_SYS_INSTR_OFFSETS", "COOP_GROUP_INSTR_OFFSETS",
    "COOP_GROUP_MAX_REGIDS", "SW1850030_WAR", "WMMA_USED", "HAS_PRE_V10_OBJECT", "ATOMF16_EMUL_INSTR_OFFSETS",
    "ATOM16_EMUL_INSTR_REG_MAP", "REGCOUNT", "SW2393858_WAR", "INT_WARP_WIDE_INSTR_OFFSETS", "SHARED_SCRATCH",
    "STATISTICS", "INDIRECT_BRANCH_TARGETS", "SW2861232_WAR", "SW_WAR", "CUDA_API_VERSION", "NUM_MBARRIERS",
    "MBARRIER_INSTR_OFFSETS", "COROUTINE_RESUME_ID_OFFSETS", "SAM_REGION_STACK_SIZE",
    "PER_REG_TARGET_PERF_STATS", "CTA_PER_CLUSTER", "EXPLICIT_CLUSTER", "MAX_CLUSTER_RANK", "INSTR_REG_MAP",
]


def attr_name(code):
    return EIATTR[code] if code < len(EIATTR) else "0x%02x" % code


# ----------------------------------------------------------------------------------------------- ELF64
def elf_sections(buf, base=0):
    """System V gABI ELF64 little-endian section headers -> list of dicts (name resolved via e_shstrndx)."""
    if buf[base:base + 4] != b"\x7fELF" or buf[base + 4] != 2 or buf[base + 5] != 1:
        raise ValueError("not an ELF64 LE image")
    e_machine, = struct.unpack_from("<H", buf, base + 18)
    e_flags, = struct.unpack_from("<I", buf, base + 48)
    e_shoff, = struct.unpack_from("<Q", buf, base + 40)
    e_shentsize, e_shnum, e_shstrndx = struct.unpack_from("<HHH", buf, base + 58)
    secs = []
    for i in range(e_shnum):
        o = base + e_shoff + i * e_shentsize
        nm, typ, flags, _addr, off, size, link, info, _al, ent = struct.unpack_from("<IIQQQQIIQQ", buf, o)
        secs.append(dict(nm=nm, type=typ, flags=flags, offset=off, size=size, link=link, info=info, entsize=ent))
    if secs:
        st = secs[e_shstrndx]
        for s in secs:
            a = base + st["offset"] + s["nm"]
            s["name"] = bytes(buf[a:buf.find(b"\0", a)]).decode("latin-1")
    return dict(machine=e_machine, flags=e_flags, sections=secs, ident_abi=buf[base + 7], abiver=buf[base + 8])


# ----------------------------------------------------------------------------------------------- fatbin
def fatbin_entries(buf, start, end):
    """Yield (entry_header_dict, payload_bytes) for each entry of every fatbin frame in buf[start:end]."""
    pos = start
    magic = struct.pack("<I", FATBIN_MAGIC)
    while True:
        pos = buf.find(magic, pos, end)
        if pos < 0:
            return
        _m, ver, hsize, fat_size = struct.unpack_from("<IHHQ", buf, pos)
        if ver != 1 or hsize < 16:
            pos += 4
            continue
        p, stop = pos + hsize, pos + hsize + fat_size
        while p + 64 <= stop:
            (kind, ever, ehs, padded, _u0, psize, _u1, _u2, sm, bw, _u3, flags, _u4,
             usize) = struct.unpack_from("<HHIIIIIIIIIQQQ", buf, p)
            if ehs < 64 or kind == 0:
                break
            body = p + ehs
            hdr = dict(kind=kind, version=ever, sm=sm, flags=flags, padded=padded, psize=psize, usize=usize)
            yield hdr, (body, padded, psize, usize)
            p = body + padded
        pos = max(stop, pos + 4)


def payload(buf, body, padded, psize, usize):
    raw = bytes(buf[body:body + (psize if usize else padded)])
    if not usize:
        return raw
    if raw[:4] == ZSTD_MAGIC:
        import zstandard
        return zstandard.ZstdDecompressor().decompress(raw, max_output_size=usize)
    import lz4.block
    return lz4.block.decompress(raw, uncompressed_size=usize)


# ----------------------------------------------------------------------------------------------- cubin
def nv_info_records(data):
    out, i = [], 0
    while i + 4 <= len(data):
        fmt, code, v = struct.unpack_from("<BBH", data, i)
        if fmt == 4:
            out.append((code, bytes(data[i + 4:i + 4 + v])))
            i += 4 + v
        elif fmt in (1, 2, 3):
            out.append((code, v))
            i += 4
        else:
            break
    return out


def u32s(b):
    return list(struct.unpack_from("<%dI" % (len(b) // 4), b)) if isinstance(b, bytes) else b


def cubin_kernels(cub):
    """Per entry kernel facts of one cubin (bytes)."""
    e = elf_sections(cub)
    secs = e["sections"]
    by = {s["name"]: s for s in secs}
    symtab = next((s for s in secs if s["name"] == ".symtab"), None)
    syms = []
    if symtab:
        strs = secs[symtab["link"]]
        for k in range(symtab["size"] // 24):
            st_name, st_info, _o, shndx, val, size = struct.unpack_from("<IBBHQQ", cub, symtab["offset"] + 24 * k)
            a = strs["offset"] + st_name
            syms.append(dict(name=cub[a:cub.find(b"\0", a)].decode("latin-1"), info=st_info, shndx=shndx))
    glob = {}  # sym index -> {attr: value}
    if ".nv.info" in by:
        s = by[".nv.info"]
        for code, val in nv_info_records(cub[s["offset"]:s["offset"] + s["size"]]):
            if isinstance(val, bytes) and len(val) >= 8:
                w = u32s(val)
                glob.setdefault(w[0], {})[attr_name(code)] = w[1]
    kernels = []
    for s in secs:
        if not s["name"].startswith(".nv.info."):
            continue
        k = s["name"][len(".nv.info."):]
        text = by.get(".text." + k)
        recs = nv_info_records(cub[s["offset"]:s["offset"] + s["size"]])
        attrs = {}
        for code, val in recs:
            attrs.setdefault(attr_name(code), []).append(val)
        sidx = next((i for i, y in enumerate(syms) if y["name"] == k), None)
        g = glob.get(sidx, {})
        rec = dict(name=k)
        # EIATTR_REGCOUNT is authoritative. Older cubin ABIs also packed the count into .text sh_info >> 24;
        # the CUDA 13 cubins here (ELF ABI version 8) keep only the symbol index there (>> 24 == 0).
        rec["regs"] = g.get("REGCOUNT")
        rec["regs_text_shinfo"] = ((text["info"] >> 24) or None) if text else None
        rec["frame_size"] = g.get("FRAME_SIZE")
        rec["min_stack"] = g.get("MIN_STACK_SIZE")
        rec["max_stack"] = g.get("MAX_STACK_SIZE")
        sh = by.get(".nv.shared." + k)
        rec["static_smem"] = sh["size"] if sh else 0
        rec["text_bytes"] = text["size"] if text else None

        def sval(nm):
            v = attrs.get(nm)
            return u32s(v[0]) if v and isinstance(v[0], bytes) else (v[0] if v else None)

        rec["max_threads"] = sval("MAX_THREADS")          # __launch_bounds__ / .maxntid (x, y, z)
        rec["reqntid"] = sval("REQNTID")                  # .reqntid
        rec["maxreg"] = sval("MAXREG_COUNT")              # .maxnreg / launch_bounds-derived cap
        rec["cta_per_cluster"] = sval("CTA_PER_CLUSTER")  # __cluster_dims__ / .reqnctapercluster
        rec["explicit_cluster"] = "EXPLICIT_CLUSTER" in attrs
        rec["max_cluster_rank"] = sval("MAX_CLUSTER_RANK")
        rec["num_mbarriers"] = sval("NUM_MBARRIERS")
        pc = sval("PARAM_CBANK")
        rec["param_bytes"] = (pc[1] >> 16) if isinstance(pc, list) and len(pc) >= 2 else sval("CBANK_PARAM_SIZE")
        rec["other_attrs"] = sorted(a for a in attrs if a.startswith("0x"))
        rec["wgmma"] = "not decoded"
        kernels.append(rec)
    return e, kernels


def extract(path, want_sm=(90,)):
    with open(path, "rb") as f:
        buf = mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ)
    e = elf_sections(buf)
    out = dict(path=path, cubins=[], ptx_entries=[], entry_count=0)
    if e["machine"] == EM_CUDA:  # a bare .cubin (flashinfer-cubin ships these)
        cub = bytes(buf)
        ce, ks = cubin_kernels(cub)
        sm = ((ce["flags"] >> 8) & 0xFF) if ce["abiver"] >= 8 else (ce["flags"] & 0xFF)
        if sm in want_sm:
            out["cubins"].append(dict(sm=sm, fatbin_flags=None, elf_flags=ce["flags"], abiver=ce["abiver"],
                                      kernels=ks))
        out["entry_count"] = 1
        return out
    for s in e["sections"]:
        if s["name"] not in (".nv_fatbin", "__nv_relfatbin"):
            continue
        for hdr, loc in fatbin_entries(buf, s["offset"], s["offset"] + s["size"]):
            out["entry_count"] += 1
            if hdr["kind"] == 1:
                out["ptx_entries"].append(hdr["sm"])
                continue
            if hdr["kind"] != 2 or hdr["sm"] not in want_sm:
                continue
            cub = payload(buf, *loc)
            if cub[:4] != b"\x7fELF":
                continue
            ce, ks = cubin_kernels(cub)
            out["cubins"].append(dict(sm=hdr["sm"], fatbin_flags=hdr["flags"], elf_flags=ce["flags"],
                                      abiver=ce["abiver"], arch_specific=bool(hdr["flags"] & FATBIN_ARCH_SPECIFIC),
                                      kernels=ks))
    out["ptx_entries"] = sorted(set(out["ptx_entries"]))
    return out


def demangle(n):
    try:
        import cxxfilt
        return cxxfilt.demangle(n)
    except Exception:
        return n

# =============================================================================================== families
# Everything below maps the raw per-kernel facts to the families the lowering prices, and pairs them with the
# source that fixes structure. Source pins (most authoritative first: the commit that ran, then the fork that
# vLLM pins):
#   vLLM wheel -> vllm-project/flash-attention, GIT_TAG in vllm@<tag>:cmake/external_projects/vllm_flash_attn.cmake
#     v0.24.0 -> 803020a8fa15, v0.25.0 -> 2c839c337423, v0.30.0 -> 506341a143fc
#   sglang-kernel 0.4.4 -> sgl-project/sgl-attn@65c54cc5, 0.4.7 -> @f89bc230 (audit/audit_dense.json `sgl_kernel`)
SOURCES = {
    "vllm-0.24.0": "vllm-project/flash-attention@803020a8fa15407871341d41eba4919ade2ee1ee",
    "vllm-0.25.0": "vllm-project/flash-attention@2c839c33742309ec41e620bf837495ec9926c56e",
    "vllm-0.30.0": "vllm-project/flash-attention@506341a143fcabd4bb79052a7605ada727d6b3f5",
    "sglang-kernel-0.4.4": "sgl-project/sgl-attn@65c54cc5",
    "sglang-kernel-0.4.7": "sgl-project/sgl-attn@f89bc230",
}
PROVENANCE = {
    "vllm-0.24.0": ("https://files.pythonhosted.org/packages/00/33/3f0abda52acff437a471cf3a2bf204213eb4102975b2677512cd76f2b45e/vllm-0.24.0-cp38-abi3-manylinux_2_28_x86_64.whl",
                    "2d2831aeba311292250df0132dbc4d8e9f42c654536eaec48e6fe58acb1822cf"),
    "vllm-0.25.0": ("https://files.pythonhosted.org/packages/37/38/f5ff54b04d61f86acf35ceb2db3af69d04c44e17984d0c43c5430b49de10/vllm-0.25.0-cp38-abi3-manylinux_2_28_x86_64.whl",
                    "c82e96b01af2142ef398ca92f1e9c5f4ffc119f2cc09fe68ea28865323532f0c"),
    "vllm-0.30.0": ("https://files.pythonhosted.org/packages/1a/25/f5087a8f382e197a73672768b389d020b9d92e38371c3b0fc6dd883bbb34/vllm-0.30.0-cp38-abi3-manylinux_2_28_x86_64.whl",
                    "ef52ee58c410ead0b8afb190838fa4cbcb52075596f67862a03859d984966ac4"),
    "sglang-kernel-0.4.4": ("https://files.pythonhosted.org/packages/67/e5/8dc15d1281649f281b212f79ca4589bfcdb174745b2331cc88ba19716c72/sglang_kernel-0.4.4-cp310-abi3-manylinux2014_x86_64.whl",
                            "558bc7035e3c0a795e8c3eca3cc29e189c7d29f1db2471a0a71b9156a8ee7fa1"),
    "sglang-kernel-0.4.7": ("https://files.pythonhosted.org/packages/63/db/45fcc5dc66de8e8f2e63c908b30bc309f20086d6b063a1aaa813c6dc478f/sglang_kernel-0.4.7-cp310-abi3-manylinux2014_x86_64.whl",
                            "666f39de214a1558c5a98f43e6562e1032d8d08823b61f6a307830882f3241ce"),
    "flashinfer-jit-cache-0.6.12": ("https://github.com/flashinfer-ai/flashinfer/releases/download/v0.6.12/flashinfer_jit_cache-0.6.12+cu130-cp39-abi3-manylinux_2_28_x86_64.whl",
                                    "c7800a4d43bf53f0e11df627f249c13fc1e28b4a39e6ca2f237a01969ba16292"),
    "flashinfer-jit-cache-0.6.18": ("https://github.com/flashinfer-ai/flashinfer/releases/download/v0.6.18/flashinfer_jit_cache-0.6.18+cu130-cp39-abi3-manylinux_2_28_x86_64.whl",
                                    "428a47a554ade93c30a818e142b781df58582bf056bab94611fb4c906cc366bf"),
}

# FA3 sm90 mainloop template (vllm-fa@2c839c33:hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:31-33): Stages, Cluster,
# TileShape<kBlockM,kBlockN,kHeadDim>, kHeadDimV, Element, ElementAccum, Arch, then 12 bools (Is_causal, Is_local,
# Has_softcap, Varlen, PagedKVNonTMA, AppendKV, HasQv, MmaPV_is_RS, IntraWGOverlap, PackGQA, Split, V_colmajor),
# ElementSAux, kBlockH. sgl-attn@65c54cc5/f89bc230 (same file :31-33) adds OnlyQv after HasQv (13 bools) and
# Has_sparse_mask after ElementSink.
FA3_RX = re.compile(r"CollectiveMainloopFwdSm90<(\d+), cute::tuple<cute::C<\d+>, cute::C<\d+>, cute::C<\d+>>, "
                    r"cute::tuple<cute::C<(\d+)>, cute::C<(\d+)>, cute::C<(\d+)>>, (\d+), ([\w:]+), float, "
                    r"cutlass::arch::Sm90, ((?:(?:true|false), ){12,13})")
FA3_FLAGS = ("causal local softcap varlen paged_nontma appendkv hasqv mmapv_rs intrawg_overlap packgqa split "
             "v_colmajor").split()


def _elem(t):
    t = t.split("::")[-1]
    return {"float_e4m3_t": "e4m3", "bfloat16_t": "bf16", "half_t": "fp16"}.get(t, t)


def fa3_parse(dm):
    m = FA3_RX.search(dm)
    if not m:
        return None
    st, bm, bn, d, dv, el, flags = m.groups()
    bl = [x == "true" for x in flags.strip(", ").split(", ")]
    if len(bl) == 13:          # sgl-attn: drop OnlyQv
        bl = bl[:7] + bl[8:]
    return dict(stages=int(st), BM=int(bm), BN=int(bn), d=int(d), dv=int(dv), elem=_elem(el), **dict(zip(FA3_FLAGS, bl)))


def fa3_reg_budget(nwg, paged_nontma, varlen, is_fp8, dv_pv):
    """Per-thread registers after setmaxnreg (vllm-fa@{803020a8,2c839c33,506341a1}:hopper/flash_fwd_kernel_sm90.h
    :85-87; sgl-attn@{65c54cc5,f89bc230} same file :88-89 has no ExtraProducerRegsForVarlen term)."""
    extra = varlen and not is_fp8 and dv_pv in (128, 192)
    if nwg == 1:
        return 256
    if nwg == 2:
        return 240 if (not paged_nontma and not extra) else 232
    return 160


def fa3_live_regs(BM, BN, dv, elem, two_level):
    """Source-side lower bound on the live fp32/packed registers per consumer thread inside fwd_step (no
    addresses, indices or softmax state): O accumulator BM/NWG(=64) x dv over 128 threads = dv/2;
    the two-level backup (vllm-fa hopper/utils.h:238-251, fp8 and !zero_init only) doubles it; S accumulator
    64 x BN / 128 = BN/2; P kept in registers for the RS PV gemm (MmaPV_is_RS) = 64 x BN x elem bytes / 128 / 4."""
    o = dv / 2.0
    return int(o * (2 if two_level else 1) + BN / 2.0 + BN * (1 if elem == "e4m3" else 2) / 8.0)


def _q(v):
    v = sorted(v)
    return dict(min=v[0], median=v[len(v) // 2], max=v[-1], nonzero=round(sum(1 for x in v if x) / len(v), 2))


def _occ_regs_threads(threads, regs):
    """CTAs/SM allowed by registers, warps and the 32-CTA limit only (occupancy.py; smem passed as 0 because
    the dynamic size is a launch argument, not in the cubin)."""
    try:
        import occupancy
    except ImportError:
        sys.path.insert(0, __import__("os").path.dirname(__file__))
        import occupancy
    r = occupancy.max_active_blocks_per_sm(int(threads), int(regs))
    return int(r["blocks"])


def live_kernels(facts):
    """Yield (lib, cubin, kernel), dropping the non-arch-specific copy of a kernel that also has an sm_90a copy in
    the same library. The device runs the 90a copy; the plain copy is the compiled-out arch-guard stub."""
    for r in facts:
        a_names = {k["name"] for c in r["cubins"] if c.get("arch_specific") for k in c["kernels"]}
        for c in r["cubins"]:
            for k in c["kernels"]:
                if not c.get("arch_specific") and k["name"] in a_names:
                    continue
                yield r, c, k


def fa3_family(pkg, facts):
    rows = {}
    two_level = pkg.startswith("vllm")      # FLASHATTENTION_DISABLE_FP8_TWO_LEVEL_ACCUMULATION is not defined in
    for r, c, k in live_kernels(facts):     # vllm-fa@2c839c33:CMakeLists.txt:290-310; sgl-attn has no such code
        f = fa3_parse(k["demangled"])
        if not f:
            continue
        key = (f["elem"], f["d"], f["dv"], f["BM"], f["BN"], f["mmapv_rs"], f["intrawg_overlap"])
        rows.setdefault(key, []).append((k, f))
    out = []
    for key in sorted(rows):
        el, d, dv, BM, BN, rs, ovl = key
        ks = rows[key]
        k0, f0 = ks[0]
        thr = k0["max_threads"][0]
        nwg = max(BM // 64, 1)
        tl = two_level and el == "e4m3"
        budget = sorted({fa3_reg_budget(nwg, f["paged_nontma"], f["varlen"], el == "e4m3", dv) for _, f in ks})
        out.append(dict(
            elem=el, hdim=d, hdim_v=dv, kBlockM=BM, kBlockN=BN, mma_wgs=nwg, mmapv_rs=rs, intrawg_overlap=ovl,
            instantiations=len(ks), stages=sorted({f["stages"] for _, f in ks}),
            threads=thr, launch_regs=sorted({k["regs"] for k, _ in ks}), maxreg=sorted({k["maxreg"] for k, _ in ks}),
            ctas_per_sm_regs_bound=_occ_regs_threads(thr, max(k["regs"] for k, _ in ks)),
            consumer_regs_setmaxnreg=budget, two_level_fp8=tl,
            live_acc_regs_lower_bound=fa3_live_regs(BM, BN, dv, el, tl),
            frame_bytes=_q([k["frame_size"] or 0 for k, _ in ks]),
            frame_bytes_tma_nosplit_nosoftcap=(lambda v: _q(v) if v else None)(
                [k["frame_size"] or 0 for k, f in ks if not (f["paged_nontma"] or f["split"] or f["softcap"])]),
            mbarriers=sorted({k["num_mbarriers"] for k, _ in ks}),
            static_smem=sorted({k["static_smem"] for k, _ in ks})))
    return out


def _base(dm):
    s = re.sub(r"^(void|std::enable_if<.*?>::type) ", "", dm)
    o, dep = "", 0
    for ch in s:
        if ch in "<(":
            if dep == 0:
                o += ch
            dep += 1
        elif ch in ">)":
            dep -= 1
        elif dep == 0:
            o += ch
    return o.rstrip("<(")


FI_KEY = r"LIB:dtype_kv_(\w+?)_dtype_o.*head_dim_qk_(\d+)"
NAMED = {   # family -> (library substring, kernel-name regex)
    "fa3_combine": ("fa3_C|flash_ops", r"flash::FlashAttnFwdCombine<"),
    "vllm_custom_allreduce": ("_C_stable|vllm_comm", r"vllm::cross_device_reduce_[12]stage<"),
    "flashinfer_trtllm_allreduce_fusion": ("trtllm_comm", r"trtllm_allreduce_fusion::allreduce_fusion_kernel_(oneshot_lamport|twoshot_sync)<"),
    "vllm_per_token_group_quant": ("_C_stable", r"^void per_token_group_quant_8bit(_packed_register)?_kernel<"),
    "vllm_dynamic_per_token_fp8_quant": ("_C_stable", r"vllm::dynamic_per_token_scaled_fp8_quant_kernel"),
    "vllm_scaled_fp8_quant": ("_C_stable", r"vllm::scaled_fp8_quant_kernel_strided"),
    "vllm_act_and_mul": ("_C_stable", r"vllm::act_and_mul_kernel<"),
    "vllm_silu_and_mul_per_block_quant": ("_C_stable", r"vllm::silu_and_mul_per_block_quant_kernel<"),
    "vllm_rms_norm_quant": ("_C_stable", r"vllm::(rms_norm_dynamic_per_token_quant|rms_norm_per_block_quant|rms_norm_static_fp8_quant|fused_add_rms_norm_static_fp8_quant)_kernel<"),
    "vllm_reshape_and_cache_flash": ("_C_stable", r"vllm::reshape_and_cache_flash_kernel<"),
    "vllm_marlin_dense": ("_C_stable", r"marlin::Marlin<"),
    "vllm_moe_wna16_cuda": ("_moe_C", r"moe_wna16_gemm_kernel<"),
    "vllm_c3x_sm90_fp8_scaled_mm": ("_C_stable", r"cutlass::device_kernel<vllm::cutlass_3x_gemm_sm90_fp8<cutlass::float_e4m3_t, cutlass::bfloat16_t, vllm::c3x::ScaledEpilogue,",
                                    r"cutlass::gemm::(Kernel\w+).*?ScaledEpilogue, cute::tuple<cute::C<(\d+)>, cute::C<(\d+)>, cute::C<(\d+)>>, cute::tuple<cute::C<(\d+)>, cute::C<(\d+)>"),
    "vllm_cutlass_sm90_gemm_other": ("_C_stable", r"cutlass::device_kernel<cutlass::gemm::kernel::GemmUniversal<.*KernelTmaWarpSpecialized"),
    "vllm_cutlass_moe_sm90_grouped": ("_C_stable", r"cutlass::device_kernel<cutlass::gemm::kernel::GemmUniversal<cutlass::gemm::GroupProblemShape"),
    "sgl_cutlass_sm90_gemm": ("common_ops", r"cutlass::device_kernel<.*KernelTmaWarpSpecialized",
                              r"cutlass::gemm::(Kernel\w+)"),
    "sgl_per_token_group_quant": ("common_ops", r"per_token_group_quant_8bit_kernel<"),
    "sgl_custom_allreduce": ("common_ops", r"cross_device_reduce_[12]stage<"),
    "flashinfer_fused_moe_sm90_grouped": ("fused_moe_90", r"cutlass::device_kernel<.*(Sm90|KernelTmaWarpSpecialized|GroupProblemShape)",
                                          r"cutlass::gemm::(Kernel\w+)"),
    "flashinfer_fp8_blockscale_moe_gemm": ("fused_moe_90", r"fp8_blockscale_gemm::cooperative_1x128_by_128x128_fp8_gemm_kernel<"),
    "flashinfer_trtllm_scale_1x128": ("fused_moe_90", r"fp8_blockscale_gemm::scale_1x128_kernel<"),
    "flashinfer_prefill_sm90": ("prefill.*_sm90", r"flashinfer::", FI_KEY),
    "flashinfer_prefill_fa2": ("prefill_with_kv_cache(?!.*_sm90)", r"flashinfer::(BatchPrefillWith(Paged|Ragged)KVCacheKernel|PrefillWithKVCacheKernel)<", FI_KEY),
    "flashinfer_decode": ("decode_with_kv_cache", r"flashinfer::BatchDecodeWithPagedKVCacheKernel<", FI_KEY),
}


def named_family(pkg, facts, lib_rx, name_rx, key_rx=None):
    lr, nr = re.compile(lib_rx), re.compile(name_rx)
    ks = []
    for r, c, k in live_kernels(facts):
        lib = r["path"].rsplit("/", 2)[-2] + "/" + r["path"].rsplit("/", 1)[-1]
        if lr.search(lib) and nr.search(k["demangled"]):
            ks.append((lib, k))
    if not ks:
        return None
    if key_rx:
        kr, groups = re.compile(key_rx), {}
        on_lib = key_rx.startswith("LIB:")
        kr = re.compile(key_rx[4:]) if on_lib else kr
        for lib, k in ks:
            m = kr.search(lib if on_lib else k["demangled"])
            g = " ".join(x for x in m.groups() if x) if m else "other"
            if on_lib:
                g += " " + _base(k["demangled"]).split("::")[-1]
            groups.setdefault(g, []).append((lib, k))
        return {g: Flow(_facts_summary(v)) for g, v in sorted(groups.items())}
    return Flow(_facts_summary(ks))


def _facts_summary(ks):
    regs = [k["regs"] for _, k in ks]
    thr = sorted({tuple(k["max_threads"]) if k["max_threads"] else None for _, k in ks}, key=str)
    out = dict(instantiations=len(ks), libs=sorted({lib.split("/")[-1] for lib, _ in ks}),
               regs=_q(regs), launch_bounds_max_threads=[list(t) if t else "none (launch-time block)" for t in thr],
               maxreg=sorted({k["maxreg"] for _, k in ks}, key=str), frame_bytes=_q([k["frame_size"] or 0 for _, k in ks]),
               static_smem=sorted({k["static_smem"] for _, k in ks}),
               cluster=sorted({str(k["cta_per_cluster"]) for _, k in ks}),
               mbarriers=sorted({str(k["num_mbarriers"]) for _, k in ks}))
    if thr and all(thr) and len(thr) == 1:
        out["ctas_per_sm_regs_bound_at_max_regs"] = _occ_regs_threads(thr[0][0], max(regs))
    out.pop("libs", None)
    return out


class Flow(dict):
    """Rendered as one flow-style YAML line."""


def _dedupe(per_pkg):
    """Replace an entry identical to an earlier package's (same family) by `same_as: <pkg>`."""
    seen, out = [], {}
    for pkg, v in per_pkg.items():
        twin = next((q for q, w in seen if w == v), None)
        out[pkg] = {"same_as": twin} if twin else v
        seen.append((pkg, v))
    return out


def families(paths):
    import os
    doc = dict(provenance={}, fa3_fwd={}, kernels={})
    for p in paths:
        pkg = os.path.basename(p)[:-5]
        facts = json.load(open(p))
        url, sha = PROVENANCE.get(pkg, (None, None))
        libs = {}
        for r in facts:
            nm = os.path.basename(r["path"])
            if nm.startswith(("batch_prefill", "batch_decode")):
                nm = "jit_cache/" + nm.split("_dtype")[0] + "_*.so"
            e = libs.setdefault(nm, Flow(files=0, sm90_cubins=0, sm90_kernels=0, ptx=set()))
            e["files"] += 1
            e["sm90_cubins"] += len(r["cubins"])
            e["sm90_kernels"] += sum(len(c["kernels"]) for c in r["cubins"])
            e["ptx"] |= set(r["ptx_entries"])
        for e in libs.values():
            e["ptx"] = sorted(e["ptx"])
        doc["provenance"][pkg] = dict(url=url, sha256=sha, attention_source=SOURCES.get(pkg), libs=libs)
        f = fa3_family(pkg, facts)
        if f:
            doc["fa3_fwd"][pkg] = dict(source=SOURCES.get(pkg), rows=[Flow(x) for x in f])
        for fam, spec in NAMED.items():
            v = named_family(pkg, facts, *spec)
            if v:
                doc["kernels"].setdefault(fam, {})[pkg] = v
    seen = []
    for pkg, v in list(doc["fa3_fwd"].items()):
        twin = next((q for q, w in seen if w == v["rows"]), None)
        if twin:
            doc["fa3_fwd"][pkg] = {"source": v["source"], "rows_same_as": twin}
        seen.append((pkg, v["rows"]))
    doc["kernels"] = {k: _dedupe(v) for k, v in doc["kernels"].items()}
    return doc


HEADER = {
    "schema": {
        "what": "per-kernel facts the compiler decides, read from the sm_90/sm_90a cubins inside the shipped Linux x86_64 wheels "
                "(lowering/cubin_facts.py extract -> families). Nothing in a wheel is executed.",
        "fields": {
            "regs / launch_regs": "EIATTR_REGCOUNT: registers per thread at launch. For warp-specialised kernels "
                                  "(FA3, CUTLASS sm90) the consumer WGs then raise it with setmaxnreg; see consumer_regs_setmaxnreg (source).",
            "launch_bounds_max_threads": "EIATTR_MAX_THREADS, i.e. __launch_bounds__ maxThreads. 'none' means no launch bounds were given; the block size is set at launch.",
            "maxreg": "EIATTR_MAXREG_COUNT, the cap ptxas used. 65536/maxThreads (rounded down to 8) for minBlocks=1; 255 means no cap.",
            "frame_bytes": "EIATTR_FRAME_SIZE: per-thread local-memory stack frame. It is the only spill evidence a cubin keeps "
                           "(ptxas -v spill counts are not stored), and it also counts local arrays.",
            "static_smem": ".nv.shared.<kernel> sh_size. CUDA 13 cubins report 1024 for kernels whose source has only extern "
                           "(dynamic) shared memory; occupancy.py adds the 1 KB reservation itself, so check for double counting before "
                           "you feed this in as sharedSizeBytes. The dynamic size is a launch argument and is not in the cubin.",
            "ctas_per_sm_regs_bound": "occupancy.max_active_blocks_per_sm(threads, regs) with smem = 0, an upper bound.",
            "cluster": "EIATTR_CTA_PER_CLUSTER. Always absent here: CUTLASS and FA3 set clusters at launch (cudaLaunchKernelEx).",
            "wgmma": "not decoded. There is no reliable Hopper SASS decoder here, so this says nothing about whether ptxas serialised wgmma.",
            "min_ctas_per_sm": "not recorded in cubins (.minnctapersm only shapes maxreg).",
            "same_as": "the facts equal an earlier package's.",
        },
        "selection": "Only kernels the device runs are counted. If a kernel exists in both a plain sm_90 cubin and an sm_90a cubin "
                     "(fatbin flag 0x100000) of the same library, the plain copy is a 384-byte, 24-register arch-guard stub and is dropped.",
        "caveat_sglang_kernel_0.4.4": "flash_ops.abi3.so has two sm_90a copies of 2724 FA3 symbols, with different frame sizes. "
                                      "Both are counted. Which copy is dispatched depends on host code that was not read.",
    },
    "findings": [
        {"family": "FA3 fwd, vLLM fp8 KV (vllm-fa 803020a8 / 2c839c33 / 506341a1; identical facts in all three wheels)",
         "binary": "On the TMA path with no split or softcap, frame_bytes are: e4m3 hd128 (128x192) 88-96, hd192/dv192 (128x96) 104 (hd192/dv128: 48), "
                   "hd256 128x64 336, hd256 128x128 472-480. bf16 at the same hdims is <= 40. sgl-attn e4m3 hd256 128x128 is 56. "
                   "All of them launch with 384 threads at 168 regs, 1 CTA/SM.",
         "source": "Two-level fp8 accumulation (vllm-fa@2c839c33:hopper/utils.h:238-251; FLASHATTENTION_DISABLE_FP8_TWO_LEVEL_ACCUMULATION "
                   "is not set, CMakeLists.txt:290-310) keeps a second O fragment live. The consumer budget is 240 "
                   "(flash_fwd_kernel_sm90.h:86-87). Live lower bound = dv (O plus backup) + BN/2 (S) + BN/8 (P): hd128 248, "
                   "hd192 252, hd256 296/336, all > 240. bf16 and sgl-attn stay <= 208.",
         "disagreement": "breadth/lower_attention.py fa3_main_and_tail prices the fp8 penalty only as a wgmma-serialisation chain "
                         "(guessed=1). The binary does not decide serialisation (not decoded). It does show spills exactly where "
                         "the register arithmetic predicts them, growing with hdim the way the measured fp8/bf16 ratio does "
                         "(1.04/1.12/1.32/1.64, LOWER_attention.md R3).",
         "implication": "Add a local-memory term per KV block of about 2 x max(0, live - budget) x 4 B x 256 consumer threads. At "
                        "hd256 BN128 that is >= 96 regs, about 196 KB, against 64 KB of K+V smem. Keep guessed=1 for the "
                        "serialisation part. occ=1 (fa_core) is confirmed."},
        {"family": "FA3 one-warpgroup tiles (kBlockM 64)", "binary": "256 threads, 255 regs. Frame is 0 in vLLM in both dtypes. In sgl-attn it is mostly 0 "
                   "(14% of bf16 hd128 64x128 variants reach 704 B)",
         "implication": "vLLM's one-WG tiles do not spill, so a register-spill reason does not support the one-WG fp8 ilp=1 rule."},
        {"family": "fa3_combine", "binary": "256 threads, 46-56 regs: the register bound is 4 CTAs/SM",
         "lowering": "lower_attention.py:345 occ=4", "verdict": "agrees (smem not checked)"},
        {"family": "vLLM / sgl custom all-reduce", "binary": "__launch_bounds__(512,1), 26-103 regs, 64 B frame (128 B in v0.30)",
         "lowering": "lower_comm_misc.py:204,207 occ=1", "verdict": "agrees (grid <= 36 makes occupancy moot)"},
        {"family": "vLLM moe_wna16_gemm (CUDA)", "binary": "29-32 regs, frame 272-304 B, no launch bounds",
         "source": "float res[64] local array (vllm@v0.25.0:csrc/libtorch_stable/moe/moe_wna16.cu:90); blockDim = BLOCK_SIZE_N (:240)",
         "lowering": "lower_moe.py:1182 occ_of(thr, smem, regs=128)",
         "disagreement": "the code assumes 128 regs; the binary has <= 32. The accumulators live in local memory (L1), "
                         "a cost u_cc does not price.",
         "implication": "regs do not limit occupancy (threads and smem do); add per-MAC local-memory traffic."},
        {"family": "vLLM c3x FP8 scaled_mm (cutlass 4.4.2 / 4.7.1)",
         "binary": "Pingpong and Cooperative FP8FastAccum: 384 thr, 168 launch regs. Plain WS FP8FastAccum (M <= 64, swap_ab): 256 thr, "
                   "34 regs (64x16x256) and 58 regs (64x64x256), no reg cap. The same holds in v0.24/0.25/0.30 and sgl-kernel.",
         "lowering": "descriptors/cutlass_sm90_KernelTmaWarpSpecializedFP8FastAccum.yaml:41 'undeterminable'",
         "verdict": "now determined: 34/58. Regs never bind, so smem sets ctas_per_sm=1 as the descriptor says. "
                    "launch_bounds (384,1)/(256,1) are confirmed."},
        {"family": "quant / activation kernels",
         "binary": "vLLM per_token_group_quant 24-48 regs; sgl-kernel per_token_group_quant 26-43; dynamic_per_token_fp8 31-32; "
                   "scaled_fp8 24-32; act_and_mul <= 32",
         "lowering": "lower_comm_misc.py:988,993 per_token_group_quant occ=8; :901 vllm_dyn_per_token occ=8",
         "disagreement": "With 256-thread CTAs, 8 CTAs/SM needs <= 32 regs. The 43-48-reg variants give 5, the 34-reg ones 6. "
                         "dyn_per_token (32 regs) gives 8, which agrees."},
        {"family": "vLLM MoE Marlin (marlin_moe_wna16::Marlin)",
         "binary": "there is no sm_90 SASS in _moe_C: only sm80/sm89 cubins plus compute_80 PTX "
                   "(vllm@v0.25.0:CMakeLists.txt:555-577, archs '8.0+PTX')",
         "implication": "on H200 the driver JIT-compiles the PTX at load, so the registers are not in any shipped binary. Dense "
                        "marlin::Marlin does have sm90 SASS: 90-255 regs, 32% of instantiations with frames up to 208 B."},
        {"family": "JIT-only (no shipped cubin)",
         "kernels": "Triton (vLLM unified attention, SGLang extend attention, fused_moe, triton quant), DeepGEMM sm90 JIT "
                    "(flashinfer-cubin 0.6.12 ships only sm100 DeepGEMM cubins), sgl JIT per_token_quant",
         "implication": "Triton hd256 (2.6-3.3x under): the ptxas register and spill report for _fwd_kernel (BM64/BN64, 8 warps, "
                        "num_stages 1) stays compiler-only. The ptxas that Triton bundles runs on Linux only."},
        {"family": "FlashInfer (reference only: breadth/ has no FlashInfer attention consumer)",
         "binary": "FA2-style prefill: 128 thr, hd256 238-255 regs (at the cap), e4m3 hd128 median 254-255. sm90 prefill: 384 thr at 168 "
                   "regs, hd64 512 thr at 128. Decode: 48-79 regs."},
    ],
}


# ----------------------------------------------------------------------------------------------- JIT kernels (CI compile)
# Kernels compiled at run time (Triton, DeepGEMM JIT) are in no wheel. The exp/kernel-compile branch of the fork
# compiles them for sm_90a on a CPU-only GitHub runner, through each project's own launch code at the commit that ran,
# and uploads per launch: kernel.cubin, ptxas_v.log (ptxas -v with the compiler's own flags), kernel.ptx, kernel.sass
# (cuobjdump -sass) and launch.json. `jit` reads that artifact (untrusted data: parsed, never executed).
_PTXAS_FN = re.compile(r"(?:Compiling entry function|Function properties for) '?([A-Za-z0-9_$]+)'?")
_PTXAS_USED = re.compile(r"Used (\d+) registers(?:, used (\d+) barriers)?(?:, (\d+) bytes cumulative stack size)?"
                         r"(?:, (\d+) bytes smem)?")
_PTXAS_FRAME = re.compile(r"(\d+) bytes stack frame, (\d+) bytes spill stores, (\d+) bytes spill loads")
_SASS = re.compile(r"/\*([0-9a-f]{4,})\*/\s+(@!?U?P[T0-9]+\s+)?([A-Z][A-Za-z0-9_.]*)\s*([^;]*);")
_LABEL = re.compile(r"^\s*(\.L_x_\d+):")
_MMA = ("HGMMA", "QGMMA", "IGMMA", "BGMMA", "HMMA", "IMMA", "QMMA", "DMMA")


def ptxas_log(text):
    """ptxas -v: per entry function registers, barriers, stack frame, spill stores/loads (bytes)."""
    out, cur, entry = {}, None, None
    for ln in text.splitlines():
        m = _PTXAS_FN.search(ln)
        if m:
            cur = m.group(1)
            if "Compiling entry function" in ln:
                entry = cur
            out.setdefault(cur, {})
            continue
        if cur is None:
            continue
        m = _PTXAS_FRAME.search(ln)
        if m:
            out[cur].update(stack_frame=int(m.group(1)), spill_stores=int(m.group(2)), spill_loads=int(m.group(3)))
        m = _PTXAS_USED.search(ln)
        if m:
            out[cur].update(regs=int(m.group(1)), barriers=int(m.group(2) or 0))
    warn = [ln.strip() for ln in text.splitlines() if "Local memory used" in ln or "warning" in ln.lower()]
    return out, entry, warn


_PIPES = (
    ("wgmma", ("HGMMA", "QGMMA", "IGMMA", "BGMMA")),
    ("mma_sync", ("HMMA", "IMMA", "QMMA", "DMMA")),
    ("fp32", ("FFMA", "FMUL", "FADD", "FMNMX", "FSEL", "FSETP", "FSET", "FCHK", "FSWZADD")),
    ("fp16x2", ("HFMA2", "HMUL2", "HADD2", "HMNMX2", "HSETP2", "HSET2")),
    ("imad", ("IMAD",)),
    ("int_alu", ("IADD3", "LOP3", "SHF", "ISETP", "LEA", "IMNMX", "SEL", "PRMT", "IABS", "BMSK", "FLO", "POPC",
                 "SGXT", "BREV", "IDP", "VIADD", "VIMNMX", "PLOP3", "P2R", "R2P", "CSET", "CSETP")),
    ("uniform", ("UIADD3", "ULOP3", "USHF", "UISETP", "ULEA", "UIMAD", "USEL", "UPRMT", "UMOV", "UPLOP3", "USGXT",
                 "UFLO", "UPOPC", "UBMSK", "R2UR", "S2UR", "UR2R", "VOTEU", "USETMAXREG")),
    ("mufu", ("MUFU",)),
    ("convert", ("F2F", "F2I", "I2F", "F2FP", "I2FP", "F2IP", "FRND", "I2I", "I2IP")),
    ("move", ("MOV", "SHFL", "S2R", "CS2R", "LDC", "ULDC", "MOVM")),
    ("ldg", ("LDG",)), ("stg", ("STG",)), ("lds", ("LDS", "LDSM")), ("sts", ("STS", "STSM")),
    ("ldgsts", ("LDGSTS", "LDGDEPBAR")), ("tma", ("UTMALDG", "UTMASTG", "UTMAPF", "UBLKCP", "UTMACCTL", "UTMACMDFLUSH")),
    ("local", ("LDL", "STL")), ("atomic", ("ATOM", "ATOMS", "ATOMG", "RED", "REDUX")),
    ("sync", ("BAR", "SYNCS", "WARPGROUP", "DEPBAR", "MEMBAR", "WARPSYNC", "BSSY", "BSYNC", "NANOSLEEP", "ERRBAR",
              "CCTL", "FENCE", "ELECT")),
    ("branch", ("BRA", "EXIT", "RET", "CALL", "BRX", "JMP", "NOP", "YIELD", "WARPSYNC", "VOTE", "MATCH")),
)
_PIPE_OF = {op: p for p, ops in _PIPES for op in ops}
_SASS_FUN = re.compile(r"^\s*Function : (\S+)")


def _sass_ins(text):
    """[(addr, opcode, args)] of one function's SASS (cuobjdump: numeric branch targets; nvdisasm: .L_x_ labels)."""
    ins, labels, pending = [], {}, []
    for ln in text.splitlines():
        lm = _LABEL.match(ln)
        if lm:
            pending.append(lm.group(1))
            continue
        m = _SASS.search(ln)
        if not m:
            continue
        addr = int(m.group(1), 16)
        for p in pending:
            labels[p] = addr
        pending = []
        ins.append((addr, m.group(3), m.group(4)))
    return ins, labels


def _pipe_hist(ops):
    h = {}
    for o in ops:
        b = o.split(".")[0]
        p = _PIPE_OF.get(b, "other")
        h[p] = h.get(p, 0) + 1
    return {k: h[k] for k in [p for p, _ in _PIPES] + ["other"] if h.get(k)}


def _wait_pattern(body):
    """wgmma issue/wait order inside a span: G<n> = n wgmma, A = WARPGROUP.ARRIVE, W<k> = WARPGROUP.DEPBAR.LE k
    (wait until <= k wgmma groups in flight), C = HGMMA/QGMMA that commits a group (gsb0 operand)."""
    toks = []
    for _a, op, args in body:
        b = op.split(".")[0]
        if b in ("HGMMA", "QGMMA", "IGMMA", "BGMMA"):
            if toks and toks[-1][0] == "G":
                toks[-1] = ("G", toks[-1][1] + 1)
            else:
                toks.append(("G", 1))
        elif op.startswith("WARPGROUP.DEPBAR"):
            m = re.search(r"0x([0-9a-f]+)", args)
            toks.append(("W", int(m.group(1), 16) if m else -1))
        elif op.startswith("WARPGROUP.ARRIVE"):
            toks.append(("A", 0))
    words = [t + (str(n) if t != "A" else "") for t, n in toks]
    for per in range(1, len(words) // 2 + 1):  # a repeated unit -> "(unit) xN"
        if len(words) % per == 0 and words == words[:per] * (len(words) // per):
            return "(%s) x%d" % (" ".join(words[:per]), len(words) // per)
    txt = " ".join(words)
    return txt if len(txt) <= 240 else txt[:240] + " ..."


def _waits(ops):
    """Blocking on-chip waits in a span: CTA barriers (BAR.SYNC), wgmma drains (WARPGROUP.DEPBAR) and mbarrier phase
    waits (SYNCS.PHASECHK, the TMA full/empty barriers of warp-specialised kernels). A cp.async wait (DEPBAR.LE SB0)
    is a memory wait, not counted."""
    return dict(bar_sync=sum(1 for o in ops if o.startswith("BAR.SYNC")),
                wgmma_drain=sum(1 for o in ops if o.startswith("WARPGROUP.DEPBAR")),
                mbarrier_wait=sum(1 for o in ops if o.startswith("SYNCS.PHASECHK")))


def sass_profile(text):
    """Per function: whole-kernel opcode/pipe counts and the main loop. The main loop is the innermost
    backward-branch span holding tensor-core instructions; a kernel without tensor-core loops uses the innermost
    span with the most global/shared/TMA loads (None: straight-line code)."""
    ins, labels = _sass_ins(text)
    base = lambda op: op.split(".")[0]
    full = {}
    for _, op, _a in ins:
        full[base(op)] = full.get(base(op), 0) + 1
    loops = []
    for i, (addr, op, args) in enumerate(ins):
        if base(op) != "BRA":
            continue
        t = re.search(r"\(\s*(\.L_x_\d+)\s*\)|(\.L_x_\d+)|\b(0x[0-9a-f]+)\b", args)
        if not t:
            continue
        lo = labels.get(t.group(1) or t.group(2)) if (t.group(1) or t.group(2)) else int(t.group(3), 16)
        if lo is None or lo > addr:
            continue
        body = [x for x in ins if lo <= x[0] <= addr]
        nm = sum(1 for x in body if base(x[1]) in _MMA)
        nl = sum(1 for x in body if _PIPE_OF.get(base(x[1])) in ("ldg", "lds", "ldgsts", "tma"))
        loops.append(dict(lo=lo, hi=addr, body=body, mma=nm, loads=nl))
    loop = None
    if loops:
        if max(l["mma"] for l in loops):
            # the innermost loop holding tensor-core ops (the k / KV-block loop; outer persistent-tile loops also
            # hold the epilogue)
            loop = min((l for l in loops if l["mma"]), key=lambda l: l["hi"] - l["lo"])
        else:
            best = max(l["loads"] for l in loops)
            if best:
                loop = min((l for l in loops if l["loads"] == best), key=lambda l: l["hi"] - l["lo"])
    def summ(body):
        ops = [x[1] for x in body]
        hist = {}
        for o in ops:
            hist[base(o)] = hist.get(base(o), 0) + 1
        return dict(instructions=len(ops), pipes=_pipe_hist(ops),
                    top=sorted(hist.items(), key=lambda kv: -kv[1])[:12],
                    mma_shapes=sorted({o for o in ops if base(o) in _MMA}),
                    wgmma_waits=_wait_pattern(body) or None,
                    ldl_stl=[hist.get("LDL", 0), hist.get("STL", 0)], waits=_waits(ops))
    res = dict(whole=summ(ins), loops_found=len(loops))
    if loop:
        res["main_loop"] = dict(summ(loop["body"]), selected_by=("tensor-core ops" if loop["mma"] else "loads"),
                                span=[hex(loop["lo"]), hex(loop["hi"])])
    tl = [l for l in loops if any(_PIPE_OF.get(base(x[1])) == "tma" for x in l["body"])]
    if tl and loop and loop["mma"]:  # warp-specialised: the producer's TMA loop, when it is not the MMA loop
        nt = lambda l: sum(1 for x in l["body"] if _PIPE_OF.get(base(x[1])) == "tma")
        best = max(nt(l) for l in tl)
        pl = min((l for l in tl if nt(l) == best), key=lambda l: l["hi"] - l["lo"])
        if pl is not loop:
            res["producer_loop"] = dict(summ(pl["body"]), span=[hex(pl["lo"]), hex(pl["hi"])])
    return full, res


def sass_mix(text):
    """Back-compat for `jit`: whole-kernel opcode histogram and the main-loop summary (see sass_profile)."""
    full, res = sass_profile(text)
    ml = res.get("main_loop")
    if not ml:
        return full, None
    return full, dict(instructions=ml["instructions"], mma=sum(v for k, v in ml["pipes"].items() if k in ("wgmma", "mma_sync")),
                      hist=dict(ml["top"]), mma_shapes=ml["mma_shapes"], pipes=ml["pipes"],
                      wgmma_waits=ml["wgmma_waits"], ldl_stl=ml["ldl_stl"], waits=ml["waits"])


def ptx_mix(text):
    waits = {}
    for n in re.findall(r"wgmma\.wait_group\.sync\.aligned\s+(\d+)", text):
        waits[int(n)] = waits.get(int(n), 0) + 1
    return dict(wgmma_mma_async=len(re.findall(r"wgmma\.mma_async", text)),
                wgmma_wait_group=dict(sorted(waits.items())),
                wgmma_fence=len(re.findall(r"wgmma\.fence", text)),
                mma_sync=len(re.findall(r"\bmma\.sync", text)),
                ld_local=len(re.findall(r"\bld\.local", text)), st_local=len(re.findall(r"\bst\.local", text)))


def mma_kind(full):
    w = {k: v for k, v in full.items() if k in ("HGMMA", "QGMMA", "IGMMA", "BGMMA")}
    s = {k: v for k, v in full.items() if k in ("HMMA", "IMMA", "QMMA", "DMMA")}
    if w and not s:
        return "wgmma (" + ", ".join("%s x%d" % kv for kv in sorted(w.items())) + ")"
    if s and not w:
        return "mma.sync (" + ", ".join("%s x%d" % kv for kv in sorted(s.items())) + ")"
    if w and s:
        return "mixed (" + ", ".join("%s x%d" % kv for kv in sorted({**w, **s}.items())) + ")"
    return "none (CUDA cores only)"


def _sha(path):
    import hashlib
    return hashlib.sha256(open(path, "rb").read()).hexdigest()


def jit_entries(artifact_dirs, run_url):
    """One entry per compiled launch found under the artifact dirs (each holding <label>/launch.json + files)."""
    import os
    try:
        import occupancy
    except ImportError:
        sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
        import occupancy
    rows = []
    for top in artifact_dirs:
        idx_sources = {}
        for root, _dirs, files in os.walk(top):
            for f in files:
                if f.startswith("index-") and f.endswith(".json"):
                    idx_sources.update(json.load(open(os.path.join(root, f))).get("sources", {}))
        for root, _dirs, files in sorted(os.walk(top)):
            if "launch.json" not in files or "kernel.cubin" not in files:
                continue
            rec = json.load(open(os.path.join(root, "launch.json")))
            cub = os.path.join(root, "kernel.cubin")
            _e, ks = cubin_kernels(open(cub, "rb").read())
            ks = [k for k in ks if k["text_bytes"]]
            log = open(os.path.join(root, "ptxas_v.log")).read() if "ptxas_v.log" in files else ""
            plog, entry, warn = ptxas_log(log)
            full, loop = sass_mix(open(os.path.join(root, "kernel.sass")).read()) if "kernel.sass" in files else ({}, None)
            pm = ptx_mix(open(os.path.join(root, "kernel.ptx")).read()) if "kernel.ptx" in files else {}
            k = max(ks, key=lambda x: x["text_bytes"]) if ks else {}
            pl = plog.get(entry) or (plog.get(k.get("name")) if k else None) or (next(iter(plog.values())) if plog else {})
            md = rec.get("metadata") or {}
            cfg = rec.get("config") or rec.get("meta", {}).get("config") or {}
            if "num_warps" in md:
                threads = int(md["num_warps"]) * 32 * int(md.get("num_ctas", 1) or 1)
                dyn = int(md.get("shared", 0) or 0)
                compiler = "triton " + rec.get("triton", "")
            else:  # DeepGEMM: 128 TMA + 128/256 math threads, dynamic smem = the heuristic's smem_size
                threads = int(cfg.get("threads") or 128 + (128 if cfg.get("block_m", 0) <= 64 else 256))
                dyn = int(cfg.get("smem_bytes", 0) or 0)
                compiler = " ".join(rec.get("nvcc", []))
            regs = k.get("regs") or pl.get("regs")
            st_smem = k.get("static_smem", 0)
            occ = occupancy.max_active_blocks_per_sm(threads, regs, st_smem, dyn) if regs else None
            meta = rec.get("meta", {})
            cex = {kk.strip("()").strip(",").strip(): vv for kk, vv in (rec.get("constexprs") or {}).items()}
            argn = None
            src_files = {s: h for s, h in idx_sources.items()}
            shape = meta.get("shape") or {kk: cfg.get(kk) for kk in ("M", "N", "K") if kk in cfg}
            row = dict(
                label=rec["label"], family=meta.get("family") or rec.get("family"),
                engine=meta.get("engine"), kernel=rec.get("kernel") or (k.get("name") if k else None),
                source=meta.get("launch") or rec.get("deepgemm_ref") or rec.get("flashinfer_ref"), compiler=compiler,
                shape=Flow(shape) if isinstance(shape, dict) else shape,
                config=Flow({kk: vv for kk, vv in {**cfg, **(meta.get("autotune_config") or {})}.items()
                             if not isinstance(vv, (dict, list))}),
                threads=threads, regs=regs, regs_ptxas=pl.get("regs"),
                spill_stores=pl.get("spill_stores"), spill_loads=pl.get("spill_loads"),
                stack_frame=pl.get("stack_frame"), frame_cubin=k.get("frame_size"),
                smem_static=st_smem, smem_dynamic=dyn, barriers=pl.get("barriers"),
                ctas_per_sm=int(occ["blocks"]) if occ else None,
                ctas_per_sm_limit=Flow(regs=int(occ["limit_regs"]), smem=int(occ["limit_smem"]),
                                       warps=int(occ["limit_warps"])) if occ else None,
                mma_kind=mma_kind(full),
                ptx=Flow(pm) if pm else None,
                mma_loop=Flow(instructions=loop["instructions"], mma=loop["mma"],
                              pipes=Flow(loop["pipes"]), ops=Flow(sorted(loop["hist"].items(), key=lambda kv: -kv[1])[:14]),
                              mma_shapes=loop["mma_shapes"], wgmma_waits=loop["wgmma_waits"],
                              ldl_stl=loop["ldl_stl"], waits=Flow(loop["waits"])) if loop else None,
                sass_ldl_stl=[full.get("LDL", 0), full.get("STL", 0)],
                ptxas_warnings=warn[:3] or None,
                cubin_sha256=_sha(cub), ptxas_rerun_identical=rec.get("ptxas_rerun_identical"),
                run=run_url)
            rows.append({kk: vv for kk, vv in row.items() if vv is not None})
    return rows, idx_sources


def jit_section(artifact_dirs, run_url, findings):
    """artifact_dirs: paths, each optionally `path::run-url` (artifacts from several workflow runs)."""
    rows, sources = [], {}
    for d in artifact_dirs:
        d, _, url = d.partition("::")
        r, s = jit_entries([d], url or run_url)
        rows += r
        sources.update(s)
    fams = {}
    for r in rows:
        fams.setdefault(r.get("family") or "other", []).append(r)
    return {"jit": dict(
        schema=dict(
            what="per-launch facts of kernels compiled at run time (Triton, DeepGEMM JIT), which no wheel ships. Compiled for "
                 "sm_90a on a CPU-only GitHub runner through each project's own launch code at the commit that ran "
                 "(fork branch exp/kernel-compile, kernel_compile/); parsed here with `cubin_facts.py jit`.",
            fields={"regs": "EIATTR_REGCOUNT of the cubin (regs_ptxas: ptxas -v; they agree)",
                    "spill_stores / spill_loads / stack_frame": "ptxas -v, bytes per thread",
                    "smem_dynamic": "Triton metadata.shared (the launcher's dynamic smem) or DeepGEMM's heuristic smem_size",
                    "ctas_per_sm": "occupancy.max_active_blocks_per_sm(threads, regs, smem_static, smem_dynamic)",
                    "mma_kind": "tensor-core SASS opcodes (HGMMA/QGMMA = wgmma bf16/fp8; HMMA = mma.sync)",
                    "ptx": "PTX counts: wgmma.mma_async, wgmma.wait_group N (N = groups left in flight), mma.sync, local ld/st",
                    "mma_loop": "the innermost SASS loop with the most tensor-core instructions: its length and top opcodes",
                    "source": "repo@commit:path and the launch function that set constexprs, warps and stages",
                    "run": "the workflow run that produced the cubin; cubin_sha256 identifies the artifact file"},
            sources={k: v for k, v in sorted(sources.items())}),
        findings=findings,
        kernels={f: v for f, v in sorted(fams.items())})}


def _short(dm):
    """A readable key for one instantiation: FA3 template fields, else the kernel's own template head."""
    f = fa3_parse(dm)
    if f:
        return Flow({k: v for k, v in f.items() if v not in (False,)})
    return dm[:220]


def _loop_flow(ml):
    if not ml:
        return None
    return Flow(instructions=ml["instructions"], pipes=Flow(ml["pipes"]), mma_shapes=ml["mma_shapes"],
                wgmma_waits=ml["wgmma_waits"], ldl_stl=ml["ldl_stl"], top=Flow(ml["top"][:10]))


def sass_entries(top):
    """out/sass/<pkg>/<key>/NN.{sass,json} written by the fork's kernel_compile/sass_shipped.py (parsed only)."""
    import os
    out = {}
    for root, _dirs, files in sorted(os.walk(top)):
        for f in sorted(files):
            if not (f.endswith(".json") and f[:-5].isdigit()):
                continue
            rec = json.load(open(os.path.join(root, f)))
            sp = os.path.join(root, f[:-5] + ".sass")
            if not os.path.exists(sp):
                continue
            full, res = sass_profile(open(sp).read())
            fx = rec.get("facts") or {}
            row = dict(kernel=_short(rec["demangled"]), lib=rec["lib"].split("/")[-1], regs=fx.get("regs"),
                       frame_bytes=fx.get("frame_size"), static_smem=fx.get("static_smem"),
                       max_threads=fx.get("max_threads"), maxreg=fx.get("maxreg"),
                       mma_kind=mma_kind(full), whole_ldl_stl=[full.get("LDL", 0), full.get("STL", 0)],
                       whole_pipes=Flow(res["whole"]["pipes"]),
                       main_loop=_loop_flow(res.get("main_loop")),
                       main_loop_selected_by=(res.get("main_loop") or {}).get("selected_by"),
                       producer_loop=_loop_flow(res.get("producer_loop")),
                       cubin_sha256=rec.get("cubin_sha256"))
            pk = out.setdefault(rec["pkg"], {}).setdefault(rec["key"], dict(
                wheel=Flow(url=rec["wheel_url"], sha256=rec["wheel_sha256"]), candidates=rec.get("candidates"),
                dumped=0, instantiations=[]))
            pk["dumped"] += 1
            pk["instantiations"].append({k: v for k, v in row.items() if v is not None})
    return out


def sass_section(tops, run_url, findings):
    pk = {}
    for t in tops:
        t, _, url = t.partition("::")
        for p, ks in sass_entries(t).items():
            for v in ks.values():
                v["run"] = url or run_url
            pk.setdefault(p, {}).update(ks)
    return {"sass": dict(
        schema=dict(
            what="SASS instruction mix of shipped wheel kernels, per instantiation, from cuobjdump 13.0 -sass of the sm_90 "
                 "cubins inside each sha256-checked wheel (fork branch exp/kernel-compile, kernel_compile/sass_shipped.py: "
                 "up to N instantiations per kernel, evenly spread over the sorted demangled names). JIT kernels carry "
                 "the same counts in jit: (mma_loop).",
            fields={"main_loop": "innermost backward-branch span with the most tensor-core ops (else the most loads): one "
                                 "iteration's instruction count and per-pipe counts",
                    "pipes": "wgmma = HGMMA/QGMMA/IGMMA; mma_sync = HMMA/IMMA/QMMA; fp32 = FFMA/FMUL/FADD/FMNMX/FSEL/FSETP; "
                             "imad; int_alu = IADD3/LOP3/SHF/ISETP/LEA/SEL/PRMT...; uniform = U* and R2UR/S2UR; mufu; "
                             "convert = F2F/F2I/I2F/F2FP/I2FP; move = MOV/SHFL/S2R/CS2R/LDC; ldg; stg; lds (LDS/LDSM); "
                             "sts; ldgsts (cp.async + LDGDEPBAR); tma (UTMALDG/UTMASTG/UBLKCP); local (LDL/STL); "
                             "atomic; sync (BAR/SYNCS/WARPGROUP/DEPBAR/MEMBAR); branch",
                    "wgmma_waits": "issue order in the loop: A = WARPGROUP.ARRIVE (wgmma.fence), G<n> = n wgmma, "
                                   "W<k> = WARPGROUP.DEPBAR.LE k (wait until <= k groups in flight; W0 = fully drained)",
                    "producer_loop": "warp-specialised kernels: the TMA loop, when it is not the MMA loop",
                    "regs / frame_bytes / static_smem / max_threads / maxreg": "the cubin's EIATTR records"},
            run=run_url),
        findings=findings,
        packages={p: v for p, v in sorted(pk.items())})}


def write_section(yaml_path, key, section):
    """Replace (or append) one top-level section of cubin_facts.yaml, leaving the rest byte-identical."""
    import yaml

    class D(yaml.SafeDumper):
        pass
    D.add_representer(Flow, lambda d, v: d.represent_mapping("tag:yaml.org,2002:map", dict(v), flow_style=True))
    lines = open(yaml_path).read().splitlines(keepends=True)
    start = next((i for i, ln in enumerate(lines) if ln.startswith(key + ":")), None)
    if start is not None:
        end = next((i for i in range(start + 1, len(lines)) if lines[i][:1] not in (" ", "\n", "-", "#") and lines[i].strip()), len(lines))
        lines = lines[:start] + lines[end:]
    out = "".join(lines)
    if not out.endswith("\n"):
        out += "\n"
    open(yaml_path, "w").write(out + yaml.dump(section, Dumper=D, sort_keys=False, width=200, default_flow_style=None))


def jit_add(yaml_path, artifact_dirs, run_url, findings):
    """Append the launches of new artifact dirs (and findings) to the existing jit: section as text, leaving every
    existing line byte-identical (a full `jit` regeneration needs every earlier artifact dir)."""
    import yaml

    class D(yaml.SafeDumper):
        pass
    D.add_representer(Flow, lambda d, v: d.represent_mapping("tag:yaml.org,2002:map", dict(v), flow_style=True))
    rows, _s = jit_entries(artifact_dirs, run_url)
    fams = {}
    for r in rows:
        fams.setdefault(r.get("family") or "other", []).append(r)
    ind = lambda txt, n: "".join(" " * n + ln + "\n" for ln in txt.rstrip("\n").split("\n"))
    lines = open(yaml_path).read().splitlines(keepends=True)
    st = next(i for i, ln in enumerate(lines) if ln.startswith("jit:"))
    end = next((i for i in range(st + 1, len(lines)) if lines[i][:1] not in (" ", "\n", "-", "#") and lines[i].strip()), len(lines))
    kern = next(i for i in range(st, end) if lines[i].startswith("  kernels:"))
    fam_txt = "".join(ind(yaml.dump({f: v}, Dumper=D, sort_keys=False, width=200, default_flow_style=None), 4)
                      for f, v in sorted(fams.items()))
    fnd_txt = ind(yaml.dump(findings, Dumper=D, sort_keys=False, width=200, default_flow_style=None), 2) if findings else ""
    lines = lines[:kern] + [fnd_txt] + lines[kern:end] + [fam_txt] + lines[end:]
    open(yaml_path, "w").write("".join(lines))
    return sum(len(v) for v in fams.values())


def write_jit(yaml_path, section):
    write_section(yaml_path, "jit", section)


def main():
    ap = argparse.ArgumentParser()
    sp = ap.add_subparsers(dest="cmd", required=True)
    a = sp.add_parser("extract")
    a.add_argument("libs", nargs="+")
    a.add_argument("--out", required=True)
    a.add_argument("--sm", default="90")
    b = sp.add_parser("summarize")
    b.add_argument("facts")
    b.add_argument("--grep", default="")
    c = sp.add_parser("families")
    c.add_argument("facts", nargs="+")
    c.add_argument("--out", required=True)
    j = sp.add_parser("jit")
    j.add_argument("artifacts", nargs="+", help="downloaded workflow artifact dirs (untrusted; parsed only)")
    j.add_argument("--run-url", required=True)
    j.add_argument("--findings", help="YAML list of findings to carry in the section")
    j.add_argument("--yaml", required=True, help="cubin_facts.yaml to update in place (jit: section only)")
    ja = sp.add_parser("jit-add")
    ja.add_argument("artifacts", nargs="+", help="downloaded workflow artifact dirs (untrusted; parsed only)")
    ja.add_argument("--run-url", required=True)
    ja.add_argument("--findings", help="YAML list of findings to append")
    ja.add_argument("--yaml", required=True, help="cubin_facts.yaml to update in place (jit: section, appended)")
    sa = sp.add_parser("sass")
    sa.add_argument("artifacts", nargs="+", help="downloaded kernels-sass artifact dirs (untrusted; parsed only)")
    sa.add_argument("--run-url", required=True)
    sa.add_argument("--findings", help="YAML list of findings to carry in the section")
    sa.add_argument("--yaml", required=True, help="cubin_facts.yaml to update in place (sass: section only)")
    args = ap.parse_args()
    if args.cmd == "sass":
        import yaml
        fnd = yaml.safe_load(open(args.findings)) if args.findings else []
        write_section(args.yaml, "sass", sass_section(args.artifacts, args.run_url, fnd))
        return
    if args.cmd == "jit-add":
        import yaml
        fnd = yaml.safe_load(open(args.findings)) if args.findings else []
        print("jit-add:", jit_add(args.yaml, args.artifacts, args.run_url, fnd), "launches", file=sys.stderr)
        return
    if args.cmd == "jit":
        import yaml
        fnd = yaml.safe_load(open(args.findings)) if args.findings else []
        write_jit(args.yaml, jit_section(args.artifacts, args.run_url, fnd))
        return
    if args.cmd == "families":
        import yaml

        class D(yaml.SafeDumper):
            pass
        D.add_representer(Flow, lambda d, v: d.represent_mapping("tag:yaml.org,2002:map", dict(v), flow_style=True))
        doc = families(args.facts)
        doc = dict(HEADER, **doc)
        keep = ""
        try:  # the jit: and sass: sections come from `jit` / `sass`, not from wheels: carry them over unchanged
            old = open(args.out).read().splitlines(keepends=True)
            st = next((i for i, ln in enumerate(old) if ln.startswith(("jit:", "sass:"))), None)
            keep = "".join(old[st:]) if st is not None else ""
        except OSError:
            pass
        with open(args.out, "w") as f:
            f.write("# Generated by lowering/cubin_facts.py families (do not edit by hand; edit FINDINGS in the script).\n")
            yaml.dump(doc, f, Dumper=D, sort_keys=False, width=200, default_flow_style=None)
            f.write(keep)
        return
    if args.cmd == "extract":
        res = []
        for p in args.libs:
            r = extract(p, tuple(int(x) for x in args.sm.split(",")))
            for c in r["cubins"]:
                for k in c["kernels"]:
                    k["demangled"] = demangle(k["name"])
            n = sum(len(c["kernels"]) for c in r["cubins"])
            print(f"{p}: fatbin entries {r['entry_count']}, sm{args.sm} cubins {len(r['cubins'])}, kernels {n}",
                  file=sys.stderr)
            res.append(r)
        with open(args.out, "w") as f:
            json.dump(res, f)
    else:
        rx = re.compile(args.grep) if args.grep else None
        for r in json.load(open(args.facts)):
            for c in r["cubins"]:
                for k in c["kernels"]:
                    if rx and not rx.search(k["demangled"]):
                        continue
                    print(k["regs"], k["static_smem"], k["max_threads"], k["frame_size"], k["cta_per_cluster"],
                          k["demangled"][:200])


if __name__ == "__main__":
    main()
