"""TRT-LLM latent decode attention (trtform.LatentDecode): fitted on B200, checked on the other GPUs. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_rows import *
from scipy.optimize import least_squares
def tiles(h):
    h=np.asarray(h); return np.where(h<=16,1,np.where(h<=24,1,np.where(h==32,2,np.where(h<=64,1,2))))
def pred2(d,s,p):
    f8=(d.kv_cache_dtype=='fp8').values; h=d.num_heads.values; n=tiles(h); b=d.batch_size.values; k=d.k.values
    r=np.where(f8,p[5],p[4])*np.where(f8,1,2)
    by=b*k*576*r*(1+p[6]*(n-1)); B=by/(BW[s]*ETA)/1e6
    A=b*(p[2]*n+p[3]*h)/SM[s]/CLK*1e6
    return p[0]+p[1]*LAT*np.log2(np.maximum(k,256)/256)+(A**P+B**P)**(1/P)
S='sglang','0.5.21'
R={s:rows(s,*S) for s in BW}
x0=[9,3,3000,50,1.1,1.15,.5]
d=R['b200_sxm']
f=lambda q:np.log(pred2(d,'b200_sxm',q)/d.us)
p=least_squares(f,x0,loss='soft_l1',f_scale=.1,x_scale=np.abs(x0)).x; print(p.round(3))
for s,d in R.items():
    e=100*np.log(pred2(d,s,p)/d.us); g=d.batch_size.between(4,256)&d.k.between(512,12000)
    print(s,len(d),'med %.1f p90 %.1f bias %+.1f | serving %.1f %+.1f'%(e.abs().median(),e.abs().quantile(.9),e.median(),e[g].abs().median(),e[g].median()))
    if s in('b200_sxm','b300_sxm'):
        d['e']=e; print(d.pivot_table(index='num_heads',columns='batch_size',values='e',aggfunc='median').round(0).to_string()); print(d.pivot_table(index='k',columns='batch_size',values='e',aggfunc='median').round(0).to_string())
