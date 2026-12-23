"""change_from_h200.py <metrics json> <old|new> [out.jsonl]: predict a Blackwell cell from the H200 measurement of the same configuration: measured(H200) * sim(cell)/sim(H200)."""
import yaml,json,os,sys,collections,numpy as np
sys.path.insert(0,os.environ['BLIS_E2E_WORK']); import an
E=os.path.dirname(os.path.abspath(__file__))+'/'; B=os.path.expanduser('~/.cache/blis-invariance/e2e/inferencex/')
K={'median_ttft_ms':('median_ttft',1e3),'median_itl_ms':('median_itl',1e3),'median_tpot_ms':('median_tpot',1e3),'output_tput_per_gpu':('output_tput_per_gpu',1)}; OLD=('0.21.0','0.5.12')
C=yaml.safe_load(open(E+'cells_bw.yaml')); MC=json.load(open(B+'bw_sealed/metrics_check.json')); S={}
for f in('bw-standard.jsonl','h200sgl.jsonl','bw-check.jsonl','bw-final12.jsonl'):
    if os.path.exists(os.environ['BLIS_E2E_WORK']+'/b1/'+f):
        for l in open(os.environ['BLIS_E2E_WORK']+'/b1/'+f):
            d=json.loads(l)
            if d.get('core','standard')=='standard' and 'metrics' in d['sim']: S[d['id']]=d['sim']['metrics']
def meas(M,c):
    m={k:[M[str(r)][a]*u for r in c['measured']['records'] if M.get(str(r),{}).get(a)] for k,(a,u) in K.items()}; return {k:float(np.median(v)) for k,v in m.items()} if all(m.values()) else None
si=lambda c:int((c.get('settings')or{}).get('stream_interval',next((x.split('=')[1] for x in (c.get('server_args')or{}).get('argv',[]) if x.startswith('--stream-interval=')),1)))
key=lambda c:(c['model'],c['engine'],c['tp'],c.get('dp') or 1,bool(c.get('enable_expert_parallel')),c['isl'],c['osl'],c['concurrency'])
A=collections.defaultdict(list)
D={c['id']:c for f in('cells_dev.yaml','cells_r5_r4ho_ix_dev.yaml') for c in yaml.safe_load(open(E+f)) if c['id'].startswith('ix-')}
for t in('base','c2','q'):
    for i,c in an.load(t).items():
        if i in D and i in c.get('id',i) and D[i]['hardware']=='h200' and c['err'].get('standard') and all(c['err']['standard'].get(k) is not None for k in K):
            A[key(D[i])].append((D[i]['version'],i,{k:c['measured'][k] for k in K},{k:c['measured'][k]*(1+c['err']['standard'][k]) for k in K},si(D[i]))) if not any(i==x[1] for x in A[key(D[i])]) else 0
for c in C:
    if c['hardware']=='h200' and c['version'] in OLD and c['id'] in S and (m:=meas(MC,c)): A[key(c)].append((c['version'],c['id'],m,S[c['id']],si(c)))
M=json.load(open(sys.argv[1])) if sys.argv[1]!='-' else {}; out=open(sys.argv[3],'w') if len(sys.argv)>3 else None; g=collections.defaultdict(list); n=0
for c in C:
    if c['hardware']=='h200' or (c['version'] in OLD)!=(sys.argv[2]=='old') or c['id'] not in S or key(c) not in A: continue
    a=sorted(A[key(c)],key=lambda x:(str(x[0])!=str(c['version']),str(x[0]),x[1]))[0]; n+=1; s=S[c['id']]; p={k:a[2][k]*s[k]/a[3][k] for k in K}
    itl=a[4]==si(c)
    if out: out.write(json.dumps(dict(id=c['id'],core='change',anchor=a[1],itl_comparable=itl,sim=dict(metrics=p),reuse=a[2]))+'\n')
    if (m:=meas(M,c)):
        for w,q in(('direct',s),('change',p),('reuse',a[2])):
            e=[q[k]/m[k]-1 if k!='median_itl_ms' or itl else np.nan for k in K]; g['ALL',w].append(e); g[c['model']+' '+c['hardware'],w].append(e)
print('matched',n)
for k,v in sorted(g.items()): print('%-42s'%' '.join(k),len(v),np.nanmedian(np.abs(v),0).round(3),np.nanmedian(v,0).round(2))
