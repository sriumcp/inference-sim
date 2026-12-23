"""family.py: DECLARED_FAMILY.txt. One constant set for all GPUs, per family (fit on B200) or per GPU (fit on the target)."""
import sys,json,glob,re,numpy as np,pandas as pd,torch
from multiprocessing import Pool
B='/tmp/w/simbw/substrate/registry/experiments/invariance/breadth'; sys.path.insert(0,B); import launch
torch.set_num_threads(1); NM=launch.NAMES
T=json.load(open('/tmp/w/sim/substrate/registry/experiments/invariance/breadth/results/breadth-h200_sxm-r11a-physical-safe.json'))['forms']['waves']['theta']; TH=torch.tensor([T[n] for n in NM],dtype=torch.float64)
S={'h200_sxm':(132,989.5,1979,67,4.8,1),'h100_sxm':(132,989.5,1979,67,3.35,1),'b200_sxm':(148,2250,4500,75,7.7,2),'gb200':(152,2500,5000,80,8.0,2),'b300_sxm':(160,2250,4500,75,7.75,2),'gb300':(160,2500,5000,80,8.0,2)}
chip=lambda s:launch.Chip(sms=S[s][0],bf16=S[s][1]*1e12,fp8=S[s][2]*1e12,tf32=(494.7 if S[s][1]<1000 else S[s][1]/2)*1e12,fp32=S[s][3]*1e12,hbm=S[s][4]*1e12)
def shift(s):  # whole-chip constants scale with the SM count, links with the published NVLink rate
    v=torch.zeros(len(NM),dtype=torch.float64)
    for n in('sfu_rate','l2bw'): v[NM.index(n)]=np.log(S[s][0]/132)
    for n in('link_bw','nvls_bw'): v[NM.index(n)]=np.log(S[s][5])
    return v
def load(s):
    F=[];Ls=[];o=0
    for g in 'attention comm_misc gemm linear mla moe sparse'.split():
        f={'h200_sxm':f'/tmp/w/x/h200_sxm-{g}.pkl','h100_sxm':f'/tmp/w/x/h100_sxm-{g}.pkl','b200_sxm':f'/tmp/w/x/{"bw" if g=="gemm" else "tr"}/b200_sxm-{g}.pkl'}.get(s,f'/tmp/w/x/fam/{s}-{g}.pkl')
        d,L=pd.read_pickle(f); L=L.copy(); L['row']+=o; o+=len(d); F.append(d); Ls.append(L)
    d=pd.concat(F,ignore_index=True); return d,launch.compact(pd.concat(Ls,ignore_index=True),len(d))
def price(z,s,C):
    with torch.no_grad(): return np.asarray(launch.row_time_compact(z+shift(s),C,chip(s),'waves'))
def fit(s):
    d,C=load(s); r=np.random.default_rng(0); tr=np.zeros(len(d),bool); t=torch.tensor(d.t.to_numpy(float))
    for _,i in d.groupby('family').indices.items(): tr[r.permutation(i)[:min(60,len(i)//2)]]=True
    p0=price(TH,s,C); tr&=np.isfinite(p0)&(p0>0); u=torch.tensor(np.flatnonzero(tr)); mu=torch.tensor(launch.PRIOR_MU); sd=torch.tensor(launch.PRIOR_SD); sh=shift(s)
    z=torch.zeros(len(mu),dtype=torch.float64,requires_grad=True); opt=torch.optim.Adam([z],.05)
    for k in range(250):
        opt.zero_grad(); p=torch.clamp(launch.row_time_compact(mu+sd*torch.clamp(z,-3,3)+sh,C,chip(s),'waves'),min=1e-12)
        ((torch.log(p)-torch.log(t))[u].abs().sum()+.5*(z**2).sum()).backward(); opt.step()
    return s,(mu+sd*torch.clamp(z.detach(),-3,3)),tr
if __name__=='__main__':
    sk=sys.argv[1:] or ['b200_sxm','b300_sxm','gb200','gb300','h200_sxm','h100_sxm']
    import os
    P='/tmp/w/x/family_'+S[sk[0]][1].__str__()[:4]+'.pt'
    if os.path.exists(P): R=torch.load(P,weights_only=False)
    else:
      with Pool(3) as p: R={s:(th,tr) for s,th,tr in p.map(fit,sk,chunksize=1)}
    torch.save(R,P); out=[]
    for s in sk:
        d,C=load(s); ref='b200_sxm' if S[s][1]>1000 else 'h200_sxm'; Z={'all':TH,'own':R[s][0]}
        if ref in R: Z['family']=R[ref][0]
        q=pd.DataFrame({'fam':d.family,'group':d.group,'held':~R[s][1],'sku':s,**{k:np.abs(price(z,s,C)/d.t-1) for k,z in Z.items()},'bias':np.log(price(Z.get('family',TH),s,C)/d.t)}); out.append(q)
    O=pd.concat(out); O.to_pickle('/tmp/w/x/family_rows.pkl'); H=O[O.held]
    M={s:h.groupby('fam')[['all','family','own','bias']].median() for s,h in H.groupby('sku')}
    for s in sk:
        m=M[s]; ref='b200_sxm' if S[s][1]>1000 else 'h200_sxm'; c=m.index.intersection(M[ref].index); a=m.loc[c]; b=M[ref].loc[c]; r=np.random.default_rng(0)
        ci=lambda x,y:np.percentile([np.median(x[i])-np.median(y[i]) for i in r.integers(0,len(x),(3000,len(x)))],[2.5,97.5]).round(3)
        print(f'{s:9s} families {len(c)} all {a["all"].median():.3f} family {a.family.median():.3f} own {a.own.median():.3f} | {ref} family {b.family.median():.3f} | F1 {a.family.median()<=1.25*b.family.median()} F2 {a.family.median()-a.own.median()<=.02} F3 {ci(a.family.to_numpy(),a["all"].to_numpy())} fam-own {ci(a.family.to_numpy(),a.own.to_numpy())}')
    print('constants, B200 against H200 fit:'); 
    if 'b200_sxm' in R and 'h200_sxm' in R: print({n:round(float(np.exp(R['b200_sxm'][0][i]-R['h200_sxm'][0][i])),2) for i,n in enumerate(NM)})
