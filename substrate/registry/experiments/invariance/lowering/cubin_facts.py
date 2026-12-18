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
"""
import argparse
import json
import mmap
import re
import struct
import sys

FATBIN_MAGIC = 0xBA55ED50
ZSTD_MAGIC = b"\x28\xb5\x2f\xfd"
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
                                      abiver=ce["abiver"], kernels=ks))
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


def fa3_family(pkg, facts):
    rows = {}
    two_level = pkg.startswith("vllm")      # FLASHATTENTION_DISABLE_FP8_TWO_LEVEL_ACCUMULATION is not defined in
    for r in facts:                         # vllm-fa@2c839c33:CMakeLists.txt:290-310; sgl-attn has no such code
        for c in r["cubins"]:
            for k in c["kernels"]:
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
            frame_bytes_paged_tma_nosplit_nosoftcap=_q([k["frame_size"] or 0 for k, f in ks
                                                        if not (f["paged_nontma"] or f["split"] or f["softcap"])] or [0]),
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
    "vllm_cutlass_sm90_gemm": ("_C_stable", r"cutlass::device_kernel<cutlass::gemm::kernel::GemmUniversal<.*KernelTmaWarpSpecialized"),
    "vllm_cutlass_moe_sm90_grouped": ("_C_stable", r"cutlass::device_kernel<cutlass::gemm::kernel::GemmUniversal<cutlass::gemm::GroupProblemShape"),
    "sgl_cutlass_sm90_gemm": ("common_ops", r"cutlass::device_kernel<cutlass::gemm::kernel::GemmUniversal<.*KernelTmaWarpSpecialized"),
    "sgl_per_token_group_quant": ("common_ops", r"per_token_group_quant_8bit_kernel<"),
    "sgl_custom_allreduce": ("common_ops", r"cross_device_reduce_[12]stage<"),
    "flashinfer_fused_moe_sm90_grouped": ("fused_moe_90", r"cutlass::device_kernel<.*(Sm90|KernelTmaWarpSpecialized|GroupProblemShape)"),
    "flashinfer_fp8_blockscale_moe_gemm": ("fused_moe_90", r"fp8_blockscale_gemm::cooperative_1x128_by_128x128_fp8_gemm_kernel<"),
    "flashinfer_trtllm_scale_1x128": ("fused_moe_90", r"fp8_blockscale_gemm::scale_1x128_kernel<"),
    "flashinfer_prefill_sm90": ("prefill.*_sm90", r"flashinfer::"),
    "flashinfer_prefill_fa2": ("prefill_with_kv_cache(?!.*_sm90)", r"flashinfer::(BatchPrefillWith(Paged|Ragged)KVCacheKernel|PrefillWithKVCacheKernel)<"),
    "flashinfer_decode": ("decode_with_kv_cache", r"flashinfer::BatchDecodeWithPagedKVCacheKernel<"),
}


def named_family(pkg, facts, lib_rx, name_rx):
    lr, nr = re.compile(lib_rx), re.compile(name_rx)
    ks = []
    for r in facts:
        lib = r["path"].rsplit("/", 2)[-2] + "/" + r["path"].rsplit("/", 1)[-1]
        if not lr.search(lib):
            continue
        for c in r["cubins"]:
            for k in c["kernels"]:
                if nr.search(k["demangled"]):
                    ks.append((lib, k))
    if not ks:
        return None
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
        for fam, (lib_rx, name_rx) in NAMED.items():
            v = named_family(pkg, facts, lib_rx, name_rx)
            if v:
                v.pop("libs", None)
                doc["kernels"].setdefault(fam, {})[pkg] = Flow(v)
    doc["fa3_fwd"] = _dedupe(doc["fa3_fwd"])
    doc["kernels"] = {k: _dedupe(v) for k, v in doc["kernels"].items()}
    return doc


HEADER = {}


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
    args = ap.parse_args()
    if args.cmd == "families":
        import yaml

        class D(yaml.SafeDumper):
            pass
        D.add_representer(Flow, lambda d, v: d.represent_mapping("tag:yaml.org,2002:map", dict(v), flow_style=True))
        doc = families(args.facts)
        doc = dict(HEADER, **doc)
        with open(args.out, "w") as f:
            f.write("# Generated by lowering/cubin_facts.py families (do not edit by hand; edit FINDINGS in the script).\n")
            yaml.dump(doc, f, Dumper=D, sort_keys=False, width=200, default_flow_style=None)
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
