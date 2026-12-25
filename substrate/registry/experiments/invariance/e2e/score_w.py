"""score_w.py OUT.json CACHE.json CELLS.yaml RESULT.csv: the declared outcomes of set W (PREREG4 amendment WW): score_u.py with AISimulate beside. Written before the speeds were read."""
import sys,json,yaml,numpy as np,pandas as pd
out,cache,cells,res=sys.argv[1:]; K={'median_ttft_ms':'ttft','median_itl_ms':'itl','median_tpot_ms':'tpot','output_tput_per_gpu':'tput'}; M=json.load(open(cache))
C={c['id']:c for c in yaml.load(open(cells),yaml.CSafeLoader)}; R=[]
for r in json.load(open(out)):
    c=C[r['id']]; x=[M[str(i)] for i in c['measured']['records'] if str(i) in M]; e=r.get('err',{})
    R.append(dict(sim=r['sims'],id=r['id'],hardware=c['hardware'],engine=c['engine'],version=c['version'],model=c['model'],tp=c['tp'],dp=c['dp'],ep=c['enable_expert_parallel'],isl=c['isl'],osl=c['osl'],concurrency=c['concurrency'],spec=int(bool(c.get('accept_length'))),refused=int('refused' in r),mt=x[0].get('output_tput_per_gpu') if x else np.nan,mp=1e3*x[0]['median_tpot'] if x and x[0].get('median_tpot') else np.nan,**{v:e.get(k,np.nan) for k,v in K.items()}))
D=pd.DataFrame(R); D.drop(columns=['mt','mp']).to_csv(res,index=False); k=list(K.values()); med=lambda d:(100*d[k].abs().median()).round(1).tolist()
D['g']=D[['hardware','engine','version','model','tp','dp']].astype(str).agg('|'.join,axis=1); T,B,A=(D[(D.sim==s)&(D.refused==0)].set_index('id') for s in('tripod','blis','aisimulate'))
print('refused',{s:sorted(D[(D.sim==s)&(D.refused==1)].id) for s in('tripod','blis')},'aisimulate',int(((D.sim=='aisimulate')&(D.refused==1)).sum()))
def boot(d,n=4000):
    q=[np.flatnonzero(d.g.to_numpy()==u) for u in d.g.unique()]; r=np.random.default_rng(0)
    for _ in range(n): yield np.concatenate([q[t] for t in r.integers(0,len(q),len(q))])
def one(n,d):
    X=d[k].abs().to_numpy(); z=np.percentile([np.nanmedian(X[j],0) for j in boot(d,1000)],[2.5,97.5],0)*100; print(f'{n:34}{len(d):5} {d.g.nunique():4}',med(d),'signed',(100*d[k].median()).round(1).tolist(),'CI',z.T.round(1).tolist())
for n,S in(('Tripod',T),('BLIS',B),('AISimulate',A)):
    if len(S): one(n+' all',S)
    fam=S.model.str.extract(r'^(gpt-oss|minimax-m2.5|minimax-m3|kimi|deepseek-v4|deepseek-r1|qwen3.5|glm-5|llama)')[0]; print('   median of model medians',(100*S[k].abs().groupby(fam).median().median()).round(1).tolist())
    for c in('hardware','engine','spec','model'):
        for v,d in S.groupby(c): one(f'{n} {c} {v}',d)
    t=S.tput; print('   throughput beyond 20%: high',(t>.2).sum(),'low',(t<-.2).sum())
def pair(n,P,Q):
    i=P.index.intersection(Q.index); X,Y=P.loc[i,k].abs().to_numpy(),Q.loc[i,k].abs().to_numpy(); Z=[np.nanmedian(X[j],0)-np.nanmedian(Y[j],0) for j in boot(P.loc[i])]
    print('paired',n,len(i),med(P.loc[i]),med(Q.loc[i]),'difference',(100*np.percentile(Z,[2.5,97.5],0)).T.round(1).tolist())
pair('Tripod-BLIS',T,B)
if len(A): pair('Tripod-AISimulate',T,A); pair('BLIS-AISimulate',B,A)
i=T.index.intersection(B.index); x=T.loc[i].copy()
for n,S in(('Tripod',T),('BLIS',B)): x[n+'p']=x.mp*(1+S.tpot.loc[i]); x[n+'t']=x.mt*(1+S.tput.loc[i])
Q={n:[0,0,0] for n in('Tripod','BLIS')}
for g,q in x.dropna(subset=['mt','mp']).groupby(['model','hardware','isl','osl','engine','version']):
    if len(q)<4: continue
    for L in(10,15,20,30,50):
        ok=q[q.mp<=L]
        if not len(ok): continue
        for n in Q:
            f=q[q[n+'p']<=L]; Q[n][0]+=1
            if len(f): p=f.loc[f[n+'t'].idxmax()]; Q[n][1]+=p.mp>L; Q[n][2]+=p.mp<=L and p.mt>=.95*ok.mt.max()
for n,(a,b,c) in Q.items(): print(n,'choices',a,'over limit',b,f'{100*b/a:.0f}%','good',c,f'{100*c/a:.0f}%')
