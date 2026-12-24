"""An MXFP8 linear (trtform.MXFP8Linear). No public table times FlashInfer's CuTe DSL MXFP8 linear, so its form is the NVFP4
one of the same launcher (nvfp4_linear.py) with the clocks of the fp8 tensor-core instruction, fitted on DeepGEMM's block-FP8
rows. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_rows import *
from scipy.optimize import least_squares
TRIPS=1.9637+.75677+29.9*.15857
def rows(s,v):
    d=pd.read_parquet(D+f'{s}/gemm/vllm/{v}/gemm_perf.parquet'); d=d[d.gemm_dtype=='fp8_block'].groupby(['m','n','k']).latency.median().reset_index()
    d['us']=d.latency*1e3; return d.query('n>=256 and k>=512 and k<=16384 and n<=20480 and m%4==0') # DeepGEMM pads any other row count
def price(d,s,p):
    m,n,k=[d[c].values.astype(float) for c in 'mnk']
    w=np.ceil(np.ceil(m/128)*np.ceil(n/64)/SM[s]); A=w*(np.ceil(k/128)*p[0]+p[1])/CLK*1e6
    B=((m+n)*k*33/32+m*n*2)*p[2]/(BW[s]*ETA)/1e6
    return TRIPS+(A**P+B**P)**(1/P)
if __name__=='__main__':
    R={s:rows(s,'0.25.0') for s in BW}; d=R['b200_sxm']; x0=[286,600,.34]
    p=least_squares(lambda q:np.log(price(d,'b200_sxm',q)/d.us),x0,loss='soft_l1',f_scale=.1,x_scale=x0,bounds=(0,np.inf)).x; print(p.round(3))
    for s,q in R.items():
        e=100*np.log(price(q,s,p)/q.us); print(s,len(q),'med %.1f p90 %.1f bias %+.1f'%(e.abs().median(),e.abs().quantile(.9),e.median()))
