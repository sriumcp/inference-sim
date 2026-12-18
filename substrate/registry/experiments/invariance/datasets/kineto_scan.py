import json,gzip,sys,collections
for f in sys.argv[1:]:
    op=gzip.open if f.endswith('.gz') else open
    d=json.load(op(f,'rt'))
    ev=d['traceEvents'] if isinstance(d,dict) else d
    dp=d.get('deviceProperties',[{}]) if isinstance(d,dict) else []
    print('==',f.split('/')[-3:], [p.get('name') for p in dp][:1], {k:d.get(k) for k in ('cuda_runtime_version','cuda_driver_version','with_stack')} if isinstance(d,dict) else '')
    k=[e for e in ev if e.get('cat') in ('kernel','Kernel')]
    c=collections.Counter(e['name'][:110] for e in k if any(s in e['name'] for s in ('nvjet','sm90','gemm','xmma','cutlass')))
    print(' kernels',len(k)); [print('  ',n,v) for n,v in c.most_common(12)]
    shp=sum(1 for e in ev if e.get('cat')=='cpu_op' and 'Input Dims' in e.get('args',{}))
    print(' cpu_ops with Input Dims:',shp)
