"""SGLang's Triton block-FP8 linear (trtform.TritonFP8): fitted on B300, checked on GB200 and GB300. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
import numpy as np,pandas as pd
from scipy.optimize import least_squares
D=os.path.join(os.environ['AIS_DATA'],'')
SM={'b200_sxm':148,'b300_sxm':148,'gb200':152,'gb300':152}; CLK=1.92e9
R={}
for s in('b300_sxm','gb200','gb300'):
    a=pd.read_parquet(D+s+'/gemm/sglang/0.5.20/gemm_perf.parquet'); a=a[a.kernel_source=='sglang_triton_w8a8_block_fp8'].astype({'m':float,'n':float,'k':float}); a['us']=a.latency*1e3; R[s]=a[(a.k>=512)&(a.k<=16384)]
f=lambda q,d,s:np.log(pr(d,s,q)/d.us)
def pr(d,s,p):
    m,n,k=d.m.values,d.n.values,d.k.values
    u=np.ceil(m/64)*np.ceil(n/128); st=np.ceil(k/128)
    a=np.minimum(u,SM[s]*p[4]) if len(p)>4 else np.minimum(u,SM[s])
    r=np.maximum(1,u/a)
    return p[0]+st*r*(p[1]+a*192*128/p[2]*1.0+p[3]*np.maximum(a/SM[s]-1,0))/CLK*1e6
for x0 in([5,1100,6000,0.,2.],):
    tr=pd.concat([R['b300_sxm']])
    r=least_squares(lambda q:f(q,tr,'b300_sxm'),x0,loss='soft_l1',f_scale=.1,x_scale=[5,1100,6000,500,1],bounds=([0,0,0,0,1],[99,1e4,1e5,1e4,8])); print(r.x.round(2))
    for s,d in R.items():
        e=100*f(r.x,d,s); print(s,len(d),'med %.1f p90 %.1f bias %.1f'%(e.abs().median(),e.abs().quantile(.9),e.median()), [ '%s %+.1f'%(w,e[d.m.between(*w)].median()) for w in((1,64),(65,512),(1024,4096),(8192,99999))],[ '%d %+.1f'%(w,e[d.n==w].median()) for w in sorted(d.n.unique())],[ '%d %+.1f'%(w,e[d.k==w].median()) for w in sorted(d.k.unique())])
