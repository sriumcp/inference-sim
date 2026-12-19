"""Round 10 (ITERATIONS.md): port of NCCL's default collective selection for ONE single-node HGX H200
(sm90, 8 GPUs, 18 NVLink4 links each into the NVSwitch fabric, no NET, no
CollNet, NVLS multicast supported by the driver), at NCCL v2.29.2-1 and
v2.28.9-1 (v2.26.2-1 kept for comparison).

Everything here is derived from the NCCL source (see LOWER_comm_misc.md "Round 10" for file:line
cites). Nothing is fitted to measurements.

choose(ver, op, n, S_bytes, graph=False) -> dict
  ver   : "2.29.2" | "2.28.9" | "2.26.2"
  op    : "all_reduce" | "all_gather" | "reduce_scatter"
  n     : 2, 4 or 8 ranks (one GPU per rank, one node)
  S     : nccl-tests "size" in bytes (AR: buffer; AG: total recv buffer;
          RS: total send buffer); dtype bf16/half (2 B)
  graph : CUDA-graph capture. Selection is identical (no tuner plugin, default
          CTA policy); only the buffer-registration data path differs.
"""
import math
import struct

# ---------------------------------------------------------------- helpers
def f32(x):
    return struct.unpack("f", struct.pack("f", float(x)))[0]

def divup(a, b):
    return (a + b - 1) // b

ALGOS = ["TREE", "RING", "COLLNET_DIRECT", "COLLNET_CHAIN", "NVLS", "NVLS_TREE", "PAT"]
PROTOS = ["LL", "LL128", "SIMPLE"]
TREE, RING, CND, CNC, NVLS, NVLST, PAT = range(7)
LL, LL128, SIMPLE = range(3)

# ---------------------------------------------------------------- constants
WARP = 32
NCCL_STEPS = 8                                   # device.h:24
MAXCHANNELS = 64                                 # device.h:86 (all three tags)
NCCL_MAX_NTHREADS = 640
NCCL_SIMPLE_MAX_NTHREADS = 512
NCCL_LL_MAX_NTHREADS = 512
NCCL_LL128_MAX_NTHREADS = 640
LL_THR, LL128_THR, SIMPLE_THR = 8, 8, 64         # comm.h:42-44
LL_BUFF = 8 * 512 * NCCL_STEPS * 16              # init.cc DEFAULT_LL_BUFFSIZE   = 512 KiB
LL128_BUFF = 120 * 640 * NCCL_STEPS * 8          # DEFAULT_LL128_BUFFSIZE       = 4.6875 MiB
SIMPLE_BUFF = 1 << 22                            # DEFAULT_BUFFSIZE             = 4 MiB
BUFF = [LL_BUFF, LL128_BUFF, SIMPLE_BUFF]
GRAIN = [16, 32 * 8 // 16 * 15 * 8, 512]         # ncclProtoGrainSize: 16 / 1920 / 512
CHUNKSTEPS = NCCL_STEPS // 2                     # ALLREDUCE/ALLGATHER/REDUCESCATTER_CHUNKSTEPS
SLICESTEPS = NCCL_STEPS // 4
NVLS_CHUNKSIZE = 128 * 1024                      # nvls.cc NCCL_NVLS_CHUNKSIZE default
NVLS_NCHANNELS_SM90 = 16                         # nvls.cc:148
PCI_BW = 12.0
SM90_NVLINK_BW = 20.6                            # topo.h:20
NVLINKS_PER_GPU = 18
ELEM = 2                                         # bf16 / half

# tuning.cc constants (identical values for Hopper at 2.26.2/2.28.9/2.29.2)
BASE_LAT = [[6.8, 14.0, 8.4], [6.6, 14.0, 8.4], [0, 0, 0], [0, 0, 0], [0, 0, 0], [0, 0, 0], [8.0, 8.0, 8.0]]
HW_LAT_NVL = [[.6, 1.25, 4.0], [.6, 1.9, 3.4], [0, 0, 3.7], [0, 0, 2.8], [0, 0, 25], [0, 0, 25], [0, 0, 4.0]]
LL_MAX_BW = 141.0          # llMaxBws[Hopper][N1]
PERCH_MAX_RING_LL128 = 36.7
PERCH_MAX_TREE_LL128 = 36.7
PERCH_MAX_TREE = 38.7
NVLS_EFF_HOPPER = 0.85     # 2.28+ only

SM90_SPEED_INTRA = [60.0, 50.0, 40.0, 30.0, 24.0, 20.0, 15.0, 12.0, 11.0, 6.0, 3.0]  # search.cc

TREE_CORR = [
    [1.0, 1.0, 1.0, 1.0, .9, .8, .7, .7, .7, .7, .6, .5, .4, .4, .5, .6, .7, .8, .9, 1.0, 1.0, 1.0, 1.0, 1.0],
    [1.0, 1.0, 1.0, 1.0, 1.0, .9, .8, .8, .8, .7, .6, .6, .6, .6, .6, .6, .8, .9, .9, .9, .9, 1.0, 1.0, 1.0],
    [.9, .9, .9, .9, .9, .9, .9, .8, .7, .6, .6, .5, .5, .5, .5, .6, .7, .8, .7, .7, .8, .9, .9, .9],
]

OPS = {"all_reduce": "AR", "all_gather": "AG", "reduce_scatter": "RS"}
VERSIONS = ("2.29.2", "2.28.9", "2.26.2")


# ---------------------------------------------------------------- graph search (search.cc ncclTopoCompute)
def _link_bw():
    # topo.cc:612: one NVL link GPU<->NVS of count*nvlBw
    return f32(NVLINKS_PER_GPU * SM90_NVLINK_BW)


def ring_graph(n):
    """Ring: every GPU's NVS uplink and downlink carry bwIntra once per channel."""
    L = _link_bw()
    sp = SM90_SPEED_INTRA
    maxBw = totalBw = L
    i = 0
    while (sp[i] > maxBw or sp[i] * 1 > totalBw) and i < len(sp) - 1:
        i += 1
    best_n, best_bw = 0, 0.0
    while True:  # pass 1
        s = sp[i]
        nch = min(MAXCHANNELS // 2, int(math.floor(L / s + 1e-6)))
        if nch * s > best_n * best_bw:
            best_n, best_bw = nch, s
        if best_n * best_bw >= totalBw:
            break
        if i < len(sp) - 1 and (best_n == 0 or sp[i + 1] / best_bw > .49):
            i += 1
            continue
        break
    # ncclTopoDupChannels
    nch, bw = best_n, best_bw
    if bw >= 25.0 and not (bw < 50.0 and nch > 4):
        dup = min(nch * 2, MAXCHANNELS // 2)
        bw = bw / divup(dup, nch)
        nch = dup
    # pass 2: try to raise bw keeping nch channels -> needs nch*s <= L; never succeeds here
    for s in sp:
        if s > bw and nch * s <= L:
            bw = s
            break
    return nch, bw


def tree_graph(n, ring_nch):
    """BALANCED_TREE chain, min=max channels = ring channels."""
    L = _link_bw()
    sp = SM90_SPEED_INTRA
    totalBw = L * n / (n - 1)
    i = 0
    while (sp[i] > L or sp[i] * ring_nch > totalBw) and i < len(sp) - 1:
        i += 1
    while ring_nch * sp[i] > L and i < len(sp) - 1:
        i += 1
    return ring_nch, sp[i]


def nvls_graph(n):
    """NVLS: nChannels = nHeads = min(32, n) forced (search.cc minChannels=maxChannels);
    each GPU's NVS downlink/uplink carries bw per channel plus bw again on its head
    channel (ncclTopoSearchTryNvls mult 2 for the head) -> (n+1)*bw <= L."""
    L = _link_bw()
    sp = SM90_SPEED_INTRA
    nch = min(32, n)
    totalBw = L * n / (n - 1)
    i = 0
    while (sp[i] > L or sp[i] * nch > totalBw) and i < len(sp) - 1:
        i += 1
    while (nch + 1) * sp[i] > L and i < len(sp) - 1:
        i += 1
    bwIntra = sp[i]
    bwInter = bwIntra
    # pass 2 NVLS branch: raise bwInter only, while bwInter < 2*bwIntra
    while i > 0 and bwInter < 2 * bwIntra:
        i -= 1
        bwInter = sp[i]
    return nch, bwIntra, bwInter


def comm_setup(n):
    rn, rbw = ring_graph(n)
    tn, tbw = tree_graph(n, rn)
    vn, vbi, vbe = nvls_graph(n)
    nch = min(tn, rn)                       # init.cc:1243
    comm_nch = min(MAXCHANNELS, nch * 2)    # connect.cc:452 (single node: no further doubling)
    return {
        "ring": (nch, rbw), "tree": (nch, tbw), "nvls": (vn, vbi, vbe),
        "nChannels": comm_nch, "nvlsChannels": NVLS_NCHANNELS_SM90, "nHeads": vn,
    }


# ---------------------------------------------------------------- tuning model (tuning.cc ncclTopoTuneModel)
def tune(ver, coll, n, cs):
    nNodes, ppn = 1, float(n)
    nsteps = 2 * (n - 1) if coll == "AR" else n - 1
    graphs = {RING: cs["ring"], TREE: cs["tree"], NVLS: cs["nvls"][:2]}
    bwInter = {RING: cs["ring"][1], TREE: cs["tree"][1], NVLS: cs["nvls"][2]}
    bws, lats = {}, {}
    for a in (TREE, RING, NVLS):           # CollNet*/NVLS_TREE disabled, PAT disabled (nNodes != nRanks)
        if coll in ("AG", "RS") and a not in (RING, NVLS):
            continue
        for p in (LL, LL128, SIMPLE):
            if a == NVLS and p != SIMPLE:
                continue
            nch, bwIntra = graphs[a]
            bw = f32(bwIntra)
            if a == NVLS:
                if ver == "2.26.2":
                    bw = f32(min(bwIntra, bwInter[a]))
                else:
                    if nch < 2:
                        continue
                    intra = f32(bwIntra * NVLS_EFF_HOPPER * (nch - 1) / nch)
                    intra = f32(intra * 2.0) if coll == "AR" else f32(intra * (ppn - 1) / ppn)
                    bw = f32(min(intra, bwInter[a]))
            busBw = f32(nch * bw)
            if a == RING and p == LL:
                busBw = f32(min(LL_MAX_BW, busBw * .5))
            if a == RING and p == LL128:
                busBw = f32(min(busBw * 0.92, nch * PERCH_MAX_RING_LL128))
            if a == TREE and coll == "AR":
                busBw = f32(min(busBw * .92, nch * PERCH_MAX_TREE))
            if a == TREE and p == LL:
                busBw = f32(min(busBw * 1.0 / 3.8, LL_MAX_BW))
            if a == TREE and p == LL128:
                busBw = f32(min(busBw * 7.0 / 9.0, nch * PERCH_MAX_TREE_LL128))
            # maxTreePattern == BALANCED_TREE here, so no 0.85 Tree penalty
            if not (a != RING and coll in ("AG", "RS")):
                if a == RING:
                    ratio = n / nsteps
                elif a == NVLS:
                    ratio = (5.0 / 6.0) if ver == "2.26.2" else n / nsteps
                else:
                    ratio = .5
                busBw = f32(busBw * ratio)
            lat = BASE_LAT[a][p]
            intraLat = HW_LAT_NVL[a][p]
            if a == RING:
                lat = lat + nsteps * intraLat
            elif a == TREE:
                if coll == "AR":
                    lat = lat + 2 * ((n - 1) * intraLat)
            elif a == NVLS:
                lat = intraLat
            bws[(a, p)] = busBw
            lats[(a, p)] = f32(lat)
    # LL128 default-enabled on sm90: typeInter(PIX)<=PXN, typeIntra(NVL)<=NVB, uniform cc -> enabled
    return bws, lats


def algo_time(coll, a, p, nBytes, bws, lats):
    bw = bws[(a, p)]
    lat = lats[(a, p)]
    if bw == 0:
        return -1.0
    logSize = int(math.floor(math.log2(nBytes >> 6))) if (nBytes >> 6) > 0 else -1
    if a == TREE and coll == "AR" and 0 <= logSize < 23:
        bw = f32(bw * TREE_CORR[p][logSize])
    return f32(lat * 1 + nBytes / f32(1000 * bw))   # numPipeOps = 1 for a lone eager/captured call


# ---------------------------------------------------------------- enqueue.cc
def _sizes(coll, n, S):
    if coll == "AR":
        count, es = S // ELEM, ELEM
        nBytes = S
        traffic = S * 2
        gbpe = ELEM
    elif coll == "AG":
        count, es = S // n, 1                 # collTaskAppend: AG counted in bytes, int8
        nBytes = S
        traffic = count * n
        gbpe = n
    else:
        count, es = S // (n * ELEM), ELEM
        nBytes = S
        traffic = count * es * n
        gbpe = ELEM * n
    return count, es, nBytes, traffic, gbpe


def calc_chunking(coll, a, p, nBytes, n, cs, nChannels=1):
    stepSize = BUFF[p] // NCCL_STEPS
    ring_simple = (p == SIMPLE and a == RING)
    chunkSteps = CHUNKSTEPS if ring_simple else 1
    chunk = stepSize * chunkSteps
    if p == LL:
        chunk //= 2
    if p == LL128:
        chunk = (chunk // 16) * 15
    if a == NVLS:
        chunk = min(chunk, NVLS_CHUNKSIZE)
        conc = nChannels * cs["nHeads"]
        if nBytes < 64 * conc * chunk and chunk > 65536: chunk = 65536
        if nBytes < 8 * conc * chunk and chunk > 32768: chunk = 32768
        if nBytes < 2 * conc * chunk and chunk > 16384: chunk = 16384
    elif a == TREE and p == LL128:
        ppn = float(n)
        st = 1 + 0 + 0.1 * ppn
        while nBytes // (nChannels * chunk) < st * 64 / ppn and chunk > 131072: chunk //= 2
        while nBytes // (nChannels * chunk) < st * 16 / ppn and chunk > 32768: chunk //= 2
    chunk = chunk // GRAIN[p] * GRAIN[p]
    if a == NVLS:
        per_loop = cs["nHeads"]
    elif a == TREE:
        per_loop = 1
    else:
        per_loop = n
    loop = nChannels * per_loop * chunk
    nLoops = divup(nBytes, loop) if nBytes else 0
    return chunk, nLoops


def choose(ver, op, n, S_bytes, graph=False):
    ver = ver.replace("v", "").replace("-1", "")
    assert ver in VERSIONS, ver
    coll = OPS[op]
    cs = comm_setup(n)
    bws, lats = tune(ver, coll, n, cs)
    count, es, nBytes, traffic, gbpe = _sizes(coll, n, S_bytes)

    # updateCollCostTable + topoGetAlgoInfo: strict '<', algo-major then proto order
    best, bt = None, float("inf")
    table = {}
    for (a, p) in sorted(bws):
        t = algo_time(coll, a, p, nBytes, bws, lats)
        table[(ALGOS[a], PROTOS[p])] = t
        if t >= 0 and t < bt:
            best, bt = (a, p), t
    a, p = best

    # channel / thread trimming (topoGetAlgoInfo)
    nc = cs["nChannels"]
    maxThreads = {SIMPLE: NCCL_SIMPLE_MAX_NTHREADS if cs["ring"][0] * cs["ring"][1] > PCI_BW else 256,
                  LL: NCCL_LL_MAX_NTHREADS, LL128: NCCL_LL128_MAX_NTHREADS}
    nt = maxThreads[p] if a in (RING, TREE) else NCCL_MAX_NTHREADS
    thr = {LL: LL_THR, LL128: LL128_THR, SIMPLE: SIMPLE_THR}[p]
    if a == RING and p == LL:
        thr *= n
    if a == NVLS:
        nc = cs["nvlsChannels"]
    else:
        while nBytes < nc * nt * thr and nc >= 2:
            nc -= 1
        while nBytes < nc * nt * thr and nt % 128 == 0:
            nt //= 2
    if p == SIMPLE:
        if a == RING: nt += WARP
        if a == TREE: nt += 4 * WARP
    if nt // WARP < 3: nt = 3 * WARP
    if a == TREE: nt = NCCL_MAX_NTHREADS
    nMaxCh = nc
    # CUDA-graph capture: ncclRegisterCollNvlsBuffers (enqueue.cc PrepareTasks) graph-registers
    # NVLS user buffers (NCCL_GRAPH_REGISTER=1 default; needs nvlsRegSupport = one rank per
    # process) and overrides nMaxChannels AFTER algo selection:
    #   2.28/2.29: DIVUP(4*8, nHeads) for AR/AG, DIVUP(5*8, nHeads) for RS (nvls.cc RegResourcesQuery)
    #   2.26:      4 (AR/AG), 5 (RS)
    if graph and a == NVLS:
        if ver == "2.26.2":
            nMaxCh = 5 if coll == "RS" else 4
        else:
            nMaxCh = divup((5 if coll == "RS" else 4) * 8, cs["nHeads"])

    # scheduleCollTasksToPlan: split over channels in 'cells'
    kind_max = cs["nvlsChannels"] if a == NVLS else cs["nChannels"]
    minTraffic = (32 << 10) if ver == "2.29.2" else (16 << 10)
    tpb = {"AR": 2, "AG": n, "RS": n}[coll]
    task_traffic = traffic * (4 if p == LL else 1)
    tb = max(minTraffic, task_traffic)
    nchk = min(nMaxCh, kind_max)
    if ver == "2.29.2":
        tpc = divup(tb // nchk, 16) * 16
    else:
        tpc = max(minTraffic, tb // nchk)
    if p == LL:
        tpb *= 4
    cellSize = divup(divup(minTraffic, tpb), 16) * 16
    epc = cellSize // es
    cells = divup(count * es, cellSize)
    tpcell = cellSize * tpb
    cpc = min(cells, divup(tpc, tpcell))
    cellsLo = cells if kind_max == 1 else min(cells, divup(tpc, tpcell))
    nMid = (cells - cellsLo) // cpc
    cellsHi = (cells - cellsLo) % cpc
    nCh = (1 if cellsLo else 0) + nMid + (1 if cellsHi else 0)
    if kind_max < nCh:
        nMid = kind_max - 2
        cpc = (cells - cellsLo) // (nMid + 1)
        cellsHi = cpc + (cells - cellsLo) % (nMid + 1)
    if cellsHi == 0 and nMid != 0:
        cellsHi = cpc
        nMid -= 1
    countMid = cpc * epc if nMid else 0
    countLo = cellsLo * epc
    countHi = cellsHi * epc
    excess = cells * epc - count
    if countHi:
        countHi -= excess
    else:
        countLo -= excess
    nCh = (1 if countLo else 0) + nMid + (1 if cellsHi else 0)
    biggest = max(countLo, countMid, countHi)
    chunkBytes, nLoops = calc_chunking(coll, a, p, gbpe * biggest, n, cs, 1)

    # NCCL's own estimate and nccl-tests-style busbw of that estimate
    algbw = bws[(a, p)]
    lat = lats[(a, p)]
    factor = 2 * (n - 1) / n if coll == "AR" else (n - 1) / n
    t = bt
    return {
        "algo": ALGOS[a], "proto": PROTOS[p], "nChannels": nCh, "nMaxChannels": nMaxCh,
        "nThreads": nt, "chunkBytes": chunkBytes, "nLoops": nLoops,
        "channelBytes": gbpe * biggest,
        "latency_us_model": lat, "algbw_model_GBps": algbw,
        "busbw_model_GBps": (S_bytes / 1e3) / t * factor if t > 0 else 0.0,
        "busbw_asymptotic_GBps": algbw * factor,
        "time_model_us": t, "graph_capture": graph, "table": table,
    }


def _fmt(S):
    for u, k in (("MiB", 20), ("KiB", 10)):
        if S >= 1 << k:
            return "%d%s" % (S >> k, u)
    return "%dB" % S


if __name__ == "__main__":
    for ver in ("2.29.2", "2.28.9"):
        print("=" * 100)
        print("NCCL %s  H200 x n single node, bf16, eager (CUDA-graph capture: same choices)" % ver)
        for n in (2, 4, 8):
            cs = comm_setup(n)
            print("-- n=%d  ring graph %dx%.0f GB/s, tree %dx%.0f, NVLS %d heads bwIntra %.0f bwInter %.0f, "
                  "comm nChannels %d, nvlsChannels %d" % (n, cs["ring"][0], cs["ring"][1], cs["tree"][0],
                  cs["tree"][1], cs["nvls"][0], cs["nvls"][1], cs["nvls"][2], cs["nChannels"], cs["nvlsChannels"]))
            for op in ("all_reduce", "all_gather", "reduce_scatter"):
                print("  %-14s %7s %-5s %-6s %4s %4s %8s %6s %9s %9s %9s" % (op, "size", "algo", "proto", "nCh",
                      "nThr", "chunk", "loops", "lat_us", "algbwGB", "t_us"))
                for k in range(8, 30):
                    S = 1 << k
                    r = choose(ver, op, n, S)
                    print("  %-14s %7s %-5s %-6s %4d %4d %8d %6d %9.2f %9.1f %9.2f" % ("", _fmt(S), r["algo"],
                          r["proto"], r["nChannels"], r["nThreads"], r["chunkBytes"], r["nLoops"],
                          r["latency_us_model"], r["algbw_model_GBps"], r["time_model_us"]))
