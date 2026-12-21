"""DECODE_GAP section 13: list-schedules each DeepSeek-V4 overlap region of one C128 (layer 1) and one C4 (layer 2) decode
layer under SM residency: launch (capture) order per vLLM@3b3ffc97, persistent one-CTA-per-SM kernels needing free SMs,
and a later launch waiting behind an undispatched persistent grid. Inputs diag_b{1,8,64}.txt are the layered core's own
per-launch works (grid, occupancy, theta-priced device time) at exp/r4-dsv4b. Usage: python3 residency_sim.py diag_b1.txt
"""
import re,sys,math
S=132
EXCL={11,12,25,79,81,83,89}  # persistent full-grid, one CTA per SM (fp8 swapAB/DeepGEMM, Marlin, FlashMLA)
def parse(fn):
    ents=[];cur=None
    for l in open(fn):
        m=re.match(r'L(\d+) r(\d+)\s+s(\d) (\S+)\s+(\S+)\s+([\d.]+) us',l)
        if m:
            cur=dict(layer=int(m[1]),reg=int(m[2]),s=int(m[3]),role=m[4],ks=[]);ents.append(cur);continue
        m=re.match(r'\s+k(\d+)\s+tile\[.*?\] grid\s+([\d.]+) occ\s+([\d.]+) units.*dev\s+([\d.]+) us',l)
        if m: cur["ks"].append((int(m[1]),float(m[2]),float(m[3]),float(m[4])))
    return ents
def order(reg_ents, kind):
    # capture order of lanes in the region
    lanes=sorted({e["s"] for e in reg_ents})
    if len(lanes)==1: return lanes
    if kind=="maybe": return [0]+[l for l in lanes if l]          # default first
    if kind=="c4impl": return [1,3,2,0]                          # aux0 (indexer; inner aux2 after), aux1, default
    return [l for l in lanes if l]+[0]                           # aux first
def sim(reg_ents, kind):
    seq=[]
    for ln in order(reg_ents,kind):
        for e in reg_ents:
            if e["s"]==ln:
                for k in e["ks"]: seq.append((ln,)+k)
    lanes={}
    for i,(ln,kid,g,o,t) in enumerate(seq): lanes.setdefault(ln,[]).append(i)
    pred={}
    for ln,ix in lanes.items():
        for a,b in zip(ix,ix[1:]): pred[b]=a
    start={};end={};running=[];t=0.0
    pending=list(range(len(seq)))
    while pending:
        ready=[i for i in pending if (i not in pred or pred[i] in end and end[pred[i]]<=t+1e-9)]
        ready.sort(key=lambda i:((end[pred[i]] if i in pred else 0),i))
        used=sum(min(S,math.ceil(seq[j][2]/seq[j][3])) for j in running if end[j]>t+1e-9)
        progressed=False
        for i in ready:
            ln,kid,g,o,dur=seq[i]
            if kid in EXCL:
                need=min(S,g)
                if used+need>S: break        # head of line: its undispatched grid blocks later launches
            start[i]=t;end[i]=t+dur;running.append(i);pending.remove(i);progressed=True
            used+=min(S,math.ceil(g/o))
        future=[end[j] for j in running if end[j]>t+1e-9]
        if not progressed or not [i for i in pending if i not in pred or pred[i] in end and end[pred[i]]<=t+1e-9]:
            if not future: break
            t=min(future)
    return max(end.values())
def kinds(layer_ents):
    regs={}
    for e in layer_ents: regs.setdefault(e["reg"],[]).append(e)
    c4=any(e["role"]=="sparse_indexer" for e in layer_ents)
    out=[];n=0
    for r,es in sorted(regs.items()):
        lanes={e["s"] for e in es}
        lanesum={l:sum(k[3] for e in es if e["s"]==l for k in e["ks"]) for l in lanes}
        cur=max(lanesum.values()); ser=sum(lanesum.values())
        if len(lanes)>1:
            roles={e["role"] for e in es}
            kind="aux"
            if "compressor" in roles and not c4: kind="maybe"
            if "compressor" in roles and c4: kind="c4impl"
            s=sim(es,kind)
        else: s=cur
        out.append((r,cur,s,ser))
    return out
ents=parse(sys.argv[1])
for L in (1,2):
    res=kinds([e for e in ents if e["layer"]==L])
    dc=sum(s-c for r,c,s,ser in res); cred=sum(ser-c for r,c,s,ser in res)
    print("layer",L,"credit now %.1f us, residency adds back %.1f us"%(cred,dc), [(r,round(c,1),round(s,1),round(ser,1)) for r,c,s,ser in res if ser>c])
