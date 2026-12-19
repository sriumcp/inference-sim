import json,gzip,sys,statistics as S
d=json.load(open(sys.argv[1]))
r3=json.load(gzip.open(sys.argv[2]))
ms=['median_ttft_ms','median_itl_ms','median_tpot_ms','output_tput_per_gpu']
acc={k:{m:[] for m in ms} for k in ['standard','layered','r3hook','r3base']}
for c in d['cells']:
    u=c.get('ungated_err') or {}
    meas=c['measured']
    for core in ['standard','layered']:
        e=(u.get(core) or {})
        for m in ms:
            if e.get(m) is not None: acc[core][m].append(abs(e[m]))
    for k,src in [('r3hook','hook'),('r3base','baseline')]:
        s=r3['sims'][src].get(c['id'])
        if s and meas:
            for m in ms:
                if s['metrics'].get(m) and meas.get(m): acc[k][m].append(abs(s['metrics'][m]/meas[m]-1))
for k,v in acc.items():
    print(f"{k:9s} n={len(v[ms[0]]):3d} "+"  ".join(f"{m.split('_')[1] if m.startswith('median') else 'tput'} {100*S.mean(x):5.1f}%/{100*S.median(x):5.1f}%" for m,x in v.items() if x))
