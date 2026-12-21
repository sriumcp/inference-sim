"""A9b role table + joint regression over both sources: measured median ITL of the gpt-oss dev cells (InferenceX Marlin,
vLLM CI OAI) against each core's per-role step prices (TestDecodeGapReport rows, gpt-oss-120b = Marlin, gpt-oss-120b-oai = the CI
engine). Usage: venv/bin/python attrib/a9b_roles.py <steps.jsonl> (score JSONs at /tmp/go/ix.json, /tmp/go/ci.json)."""
import json,re,numpy as np
R=[json.loads(l) for l in open(__import__('sys').argv[1])]
idx={(r['model'],r['tp'],r['core'],r['b'],r['ctx']):r for r in R}
cells=json.load(open('/tmp/go/ix.json'))['cells']+json.load(open('/tmp/go/ci.json'))['cells']
rows=[]
for c in cells:
    m=re.search(r'tp(\d+)-(\d+)x\d+-c(\d+)',c['id']); tp,isl,b=map(int,m.groups())
    ci=c['source']=='vllm-ci-perf'
    ctx=8704 if ci else {1024:1383,8192:7834}[isl]
    mod='gpt-oss-120b-oai' if ci else 'gpt-oss-120b'
    L=idx[(mod,tp,'layered',b,ctx)]; S=idx[(mod,tp,'standard',b,ctx)]
    ro={k:v[0] for k,v in L['roles_us'].items()}
    dev=sum(ro.values())
    pc=S['per_class_us']
    rows.append(dict(id=c['id'],ci=ci,tp=tp,b=b,meas=c['measured']['median_itl_ms']*1e3,
      Lstep=L['step_us'],Sstep=S['step_us'],
      ex_marlin=0 if ci else ro.get('experts',0), ex_oai=ro.get('experts',0) if ci else 0,
      attn=ro.get('attention',0), Lrest=dev-ro.get('experts',0)-ro.get('attention',0),
      moe=pc.get('grouped_moe',0), Sattn=pc.get('other_attention',0), Srest=S['step_us']-pc.get('grouped_moe',0)-pc.get('other_attention',0)))
print('%-48s %6s %6s %6s | %5s %5s | ratios L/S: experts attn rest'%('cell','meas','L','S','L%','S%'))
for r in rows:
    ex=r['ex_marlin']+r['ex_oai']
    print('%-48s %6.0f %6.0f %6.0f | %+5.0f %+5.0f | %.2f %.2f %.2f'%(r['id'][-40:],r['meas'],r['Lstep'],r['Sstep'],100*(r['Lstep']/r['meas']-1),100*(r['Sstep']/r['meas']-1),ex/max(r['moe'],1),r['attn']/max(r['Sattn'],1),r['Lrest']/max(r['Srest'],1)))
def fit(names,sub):
    X=np.array([[r[n] for n in names] for r in sub]); y=np.array([r['meas'] for r in sub])
    W=1/y; co,*_=np.linalg.lstsq(X*W[:,None],y*W,rcond=None); res=X@co/y-1
    print(' + '.join('%.3f %s'%(a,n) for a,n in zip(co,names)),' mean|res| %.1f%% max %.1f%%'%(100*np.abs(res).mean(),100*np.abs(res).max()))
    return co
sub=[r for r in rows if r['b']<=64 or r['ci']]
print('\nall cells (IX c<=64 + CI):')
for r in sub: r['one']=1000
fit(['ex_marlin','ex_oai','attn','Lrest'],sub)
fit(['ex_marlin','ex_oai','attn','Lrest','one'],sub)
fit(['moe','Sattn','Srest'],sub)
fit(['moe','Sattn','Srest','one'],sub)
