"""FlashInfer's CUTLASS NVFP4 linear (trtform.FP4LinearCutlass). No table times it under its own name: it is TensorRT-LLM's
CUTLASS block-scaled GEMM (gemm_perf torch_flow rows, nvfp4, TensorRT-LLM 1.3.0rc29), quantization included. Fitted on B200,
checked on the other GPUs. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_rows import *
from scipy.optimize import least_squares
def g(s,v):
    d=pd.read_parquet(D+f'{s}/gemm/{v}/gemm_perf.parquet'); d=d[(d.gemm_dtype=='nvfp4')&(d.latency>0)]; d=d.groupby(['m','n','k']).latency.median().reset_index(); d['us']=d.latency*1e3
    return d.query('n>=256 and k>=512 and k<=16384 and n<=20480 and m<=32768')
def pr(d,s,p,tm,tn):
    m,n,k=[d[c].values.astype(float) for c in 'mnk']
    w=np.ceil(np.ceil(m/tm)*np.ceil(n/tn)/SM[s])
    A=w*(p[1]*np.ceil(k/128)+p[2])/CLK*1e6
    B=((m+n)*k*.5625+m*n*2)*p[3]/(BW[s]*ETA)/1e6
    return p[0]+(A**P+B**P)**(1/P)
R={}
for s in BW:
    for v in('trtllm/1.3.0rc29','trtllm/1.3.0rc20'):
        try: R[s,v]=g(s,v)
        except Exception as e: print(s,v,str(e)[:60])
d=R['b200_sxm','trtllm/1.3.0rc29']
for tm,tn in((128,64),(128,128),(256,128),(128,256)):
    x0=[7,143,600,.34]
    r=least_squares(lambda q:np.log(pr(d,'b200_sxm',q,tm,tn)/d.us),x0,loss='soft_l1',f_scale=.1,x_scale=x0,bounds=(0,np.inf)); p=r.x
    print('tile',tm,tn,p.round(3),'trips %.1f'%((p[0]-1.9637-.75677)/.15857))
    for (s,v),q in R.items():
        e=100*np.log(pr(q,s,p,tm,tn)/q.us); print('  ',s,v,len(q),'med %.1f bias %+.1f'%(e.abs().median(),e.median()),'|m<=256 %+.1f, 512-2048 %+.1f, 4096+ %+.1f'%tuple(e[q.m.between(*w)].median() for w in((1,256),(512,2048),(4096,99999))))
