"""Sparse latent attention over chosen rows and its top-k (trtform.Sparse, trtform.TopK): one set for the Blackwell GPUs. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os
import pandas as pd,numpy as np
from scipy.optimize import lsq_linear
R=os.path.join(os.environ['AIS_DATA'],'')
CLK=1.965e3; SM={'b200_sxm':148,'b300_sxm':148,'gb200':152,'gb300':152}
def rate(g):  # us per GMAC for big bf16 gemm, by N,K near
    d=pd.read_parquet(R+g+'/gemm/sglang/0.5.14/gemm_perf.parquet'); d=d[(d.gemm_dtype=='bfloat16')&(d.m==8192)]
    d=d.assign(r=d.latency*1e3/(d.m*d.n*d.k/1e9)); return d

import pandas as pd,numpy as np
import os
def terms(b,isl,st,k=2048):
    # requests b, new isl, prefix st: tokens, sum of min(ctx,k), pairs, rows>k and their lengths
    p=np.arange(st+1,st+isl+1,dtype=float); T=b*isl
    long=p>k
    return T,b*np.minimum(p,k).sum(),b*p.sum(),b*long.sum(),b*p[long].sum()
if __name__=='__main__':
  for g in('b200_sxm','b300_sxm','gb200','gb300'):
    for v in('0.5.14','0.5.21'):
        f=R+g+'/sparse_attention/sglang/'+v+'/'
        if not os.path.exists(f+'glm5_mqa_logits_module_perf.parquet'): print(g,v,'no kernel tables', os.path.exists(f) and os.listdir(f)); continue
        q=pd.read_parquet(f+'glm5_mqa_logits_module_perf.parquet'); t=pd.read_parquet(f+'glm5_topk_module_perf.parquet')
        for nm,d in(('mqa',q),('topk flat',t[t.score_mode=='flat']),('topk last',t[t.score_mode=='top_last'])):
            r=np.array([(*terms(b,i,s),l*1e3) for b,i,s,l in zip(d.batch_size,d.isl,d.step,d.latency) if b*i>=512])
            r=r[r[:,5]>3]
            if nm=='mqa': A=np.c_[np.ones(len(r)),r[:,2]]
            else: r=r[r[:,3]>0]; A=np.c_[np.ones(len(r)),r[:,3],r[:,4]]
            y=r[:,5]; c=np.linalg.lstsq(A/y[:,None],np.ones(len(y)),rcond=None)[0]; e=abs(A@c/y-1)
            print(g,v,nm,len(y),'fit',c, 'SMclk',(c[1:]*1.965e3*SM[g]).round(3),'med %.1f p90 %.1f'%(100*np.median(e),100*np.quantile(e,.9)))
    d=[]
    for v in('0.5.14','0.5.21'):
        p=R+g+'/sparse_attention/sglang/'+v+'/dsa_context_module_perf.parquet'
        if os.path.exists(p): d=pd.read_parquet(p); print(g,v,d[d.kernel_source.str.contains('trtllm')&(d.kv_cache_dtype=='fp8')].groupby(['model','kernel_source']).size().to_dict())
