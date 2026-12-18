import json,gzip,sys,bisect,collections,csv
f,out,src,gpu,ver=sys.argv[1:6]
d=json.load((gzip.open if f.endswith('.gz') else open)(f,'rt'))
ev=d['traceEvents']
GEMM={'aten::mm','aten::addmm','aten::bmm','aten::baddbmm','aten::_scaled_mm','aten::matmul','aten::linear'}
ops=collections.defaultdict(list)
for e in ev:
    if e.get('cat')=='cpu_op' and e['name'] in GEMM and 'Input Dims' in e.get('args',{}):
        ops[(e['pid'],e['tid'])].append(e)
for v in ops.values(): v.sort(key=lambda e:e['ts'])
launch={}
for e in ev:
    if e.get('cat')=='cuda_runtime' and 'Launch' in e['name']:
        launch[e['args'].get('correlation')]=e
def mnk(op,dims):
    try:
        if op in('aten::mm',): (m,k),(k2,n)=dims[0],dims[1]; return 1,m,n,k
        if op=='aten::addmm': (m,k),(k2,n)=dims[1],dims[2]; return 1,m,n,k
        if op=='aten::bmm': (b,m,k),(b2,k2,n)=dims[0],dims[1]; return b,m,n,k
        if op=='aten::baddbmm': (b,m,k),(b2,k2,n)=dims[1],dims[2]; return b,m,n,k
        if op=='aten::_scaled_mm': (m,k),(k2,n)=dims[0],dims[1]; return 1,m,n,k
    except Exception: return None
agg=collections.defaultdict(list); nomatch=0
for e in ev:
    if e.get('cat')!='kernel': continue
    nm=e['name']
    if not any(s in nm for s in ('gemm','nvjet','xmma','cutlass','splitKreduce','gemv')): continue
    r=launch.get(e['args'].get('correlation'))
    if r is None: nomatch+=1; continue
    cand=ops.get((r['pid'],r['tid']),[])
    i=bisect.bisect_right([c['ts'] for c in cand],r['ts'])
    best=None
    for c in reversed(cand[max(0,i-50):i]):
        if c['ts']<=r['ts']<=c['ts']+c['dur']:
            if best is None or c['dur']<best['dur']: best=c
    if best is None: nomatch+=1; continue
    x=mnk(best['name'],best['args']['Input Dims'])
    if x is None: continue
    a=e['args']
    key=(best['name'],x,tuple(best['args'].get('Input type',[])[:3]),nm,tuple(a.get('grid',[])),tuple(a.get('block',[])),a.get('registers per thread'),a.get('shared memory'))
    agg[key].append(e['dur'])
rows=[]
for (op,(b,m,n,k),ty,nm,g,bl,reg,sm),durs in sorted(agg.items(),key=lambda t:-len(t[1])):
    rows.append(dict(source=src,gpu=gpu,cuda_or_torch=ver,dtype='/'.join(t for t in ty if t),layout='from kernel name (strides not recorded)',
      M=m,N=n,K=k,op=f"{op} batch={b} (n={len(durs)} launches)",kernel=nm,grid='x'.join(map(str,g)),block='x'.join(map(str,bl)),
      kernel_time_us=round(sum(durs)/len(durs),2),shape_provenance='Kineto record_shapes Input Dims of enclosing aten op, linked via launch correlation id',
      notes=f"regs/thread={reg}; smem={sm}B; mean of {len(durs)} kernel durations (profiler trace, no warmup control)"))
cols=["source","gpu","cuda_or_torch","dtype","layout","M","N","K","op","kernel","grid","block","kernel_time_us","shape_provenance","notes"]
with open(out,'a',newline='') as fh:
    w=csv.DictWriter(fh,fieldnames=cols); [w.writerow(r) for r in rows]
print('unique pairs',len(rows),'unmatched gemm kernels',nomatch, file=sys.stderr)
for r in rows[:25]: print(r['op'],r['M'],r['N'],r['K'],r['dtype'],r['kernel'][:90],r['grid'],r['kernel_time_us'])
