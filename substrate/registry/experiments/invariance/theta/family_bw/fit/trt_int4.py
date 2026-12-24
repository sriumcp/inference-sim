"""TRT-LLM experts over int4 weights with one bf16 scale per 32 elements and bf16 activations (vLLM TrtLlmMxint4ExpertsMonolithic,
v0.23.0 on): fitted on B200 rows of AISimulate's sglang 0.5.21 moe_perf (int4_wo, commit 8ae6b658), checked on the other GPUs."""
import os; src=open(os.path.join(os.path.dirname(os.path.abspath(__file__)),'trt4.py')).read().split("for pat,K,bpw in")[0]; exec(src)
import pandas as pd
def rows(sku):
    d=pd.read_parquet(os.path.join(os.environ['AIS_DATA'],sku,'moe/sglang/0.5.21/moe_perf.parquet')); return d[(d.moe_dtype=='int4_wo')&(d.kernel_source=='sglang_flashinfer_trtllm_moe')&(d.latency>0)&(d.distribution=='balanced')&(d.moe_ep_size==1)]
for K in (64,):
    d=rows('b200_sxm'); y=d.latency.values/1e3; F=feats(d,'b200_sxm',K,.5625)
    r=least_squares(lambda p:np.log(pred(p,F)/y),np.log([6,K*2.3,2.7,1100,1]),loss='soft_l1',f_scale=.05,bounds=(np.log([.1,.5,1,.5,.05]),np.log([60,600,8,20000,8])))
    print(K,np.exp(r.x).round(3),'Fixed',np.exp(r.x[0])*1965)
    for s in SM:
        try: q=rows(s)
        except Exception as e: print(s,str(e)[:60]); continue
        e=np.log(pred(r.x,feats(q,s,K,.5625))*1e3/q.latency.values); print('  ',s,len(q),'med %.3f p90 %.3f bias %+.3f'%(np.median(abs(e)),np.percentile(abs(e),90),np.median(e)))
