import json,gzip,sys,statistics as S,re,collections
d=json.load(open(sys.argv[1])); r3=json.load(gzip.open(sys.argv[2]))
ms=['median_ttft_ms','median_itl_ms','median_tpot_ms','output_tput_per_gpu']
fam=lambda i: re.sub(r'-(v0\.\d+\.\d+|[0-9a-f]{12}|minimax-m3)-.*','',i)
acc=collections.defaultdict(lambda: collections.defaultdict(list))
fails=collections.Counter()
for c in d['cells']:
    f=fam(c['id']); meas=c.get('measured') or {}
    for kind,key in (('gated','err'),('ungated','ungated_err')):
        for core in ('standard','layered'):
            e=(c.get(key) or {}).get(core) or {}
            if kind=='ungated' and core=='layered' and not e.get('median_itl_ms'): fails[(f,str((c.get('why') or {}).get('layered'))[:80])]+=1
            for m in ms:
                if e.get(m) is not None: acc[(f,kind,core)][m].append(e[m])
        s=r3['sims']['hook'].get(c['id'])
        if s and s.get('metrics') and meas and (kind=='ungated' or (c.get('err') or {}).get('standard',{}).get('median_itl_ms') is not None):
            for m in ms:
                if s['metrics'].get(m) and meas.get(m): acc[(f,kind,'r3')][m].append(s['metrics'][m]/meas[m]-1)
for k in sorted(acc):
    v=acc[k]
    print(f"{k[0]:18s} {k[1]:8s} {k[2]:8s} n={len(v[ms[1]]):2d} "+"  ".join(f"{m.split('_')[1] if m.startswith('median') else 'tput'} {100*S.mean(map(abs,x)):5.1f}% ({100*S.mean(x):+5.1f})" for m,x in v.items() if x))
for k,v in fails.items(): print('layered missing',k,v)
