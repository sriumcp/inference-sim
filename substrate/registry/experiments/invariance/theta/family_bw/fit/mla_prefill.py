"""TRT-LLM latent prefill attention (trtform.LatentPrefill): fitted on B200 and B300. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_prefill_rows import *
def pc2(d,s,p,add=True):
    b,h,m=d.batch_size.values,d.num_heads.values,d.isl.values.astype(float)
    f8=(d.kv_cache_dtype=='fp8').values
    sc=m*m/2*1.048+m/2*p[3]; A=b*h*sc*(p[1]+p[2]/U[s])/SM[s]/CLK*1e6+b*h*p[6]/SM[s]/CLK*1e6
    B=b*m*h*(192+192+128+128)*2*p[4]/(BW[s]*ETA)/1e6
    return p[0]+p[5]*LAT*np.maximum(np.log2(m/64),0)+(A+B if add else (A**P+B**P)**(1/P))
R={s:rc(s) for s in BW}
R={s:d[d.kv_cache_dtype=='bfloat16'] for s,d in R.items()}
w=lambda d:1
for add in (True,False):
    x0=[11,.0313,.0639,145.2,1.5,10,500]
    f=lambda q:np.concatenate([np.log(pc2(R[s],s,q,add)/R[s].us) for s in('b200_sxm','b300_sxm')])
    r=least_squares(f,x0,loss='soft_l1',f_scale=.1,x_scale=np.abs(x0),bounds=([0]*7,np.inf)); p=r.x; print(add,r.cost,p.round(4))
    for s,d in R.items():
        e=100*np.log(pc2(d,s,p,add)/d.us); g=d.isl.between(512,9000)&d.num_heads.between(8,32)
        print(s,'med %.1f p90 %.1f bias %+.1f| serving %.1f %+.1f'%(e.abs().median(),e.abs().quantile(.9),e.median(),e[g].abs().median(),e[g].median()))
    d=R['b200_sxm'].copy(); d['e']=100*np.log(pc2(d,'b200_sxm',p,add)/d.us)
    print(d.pivot_table(index='num_heads',columns='isl',values='e',aggfunc='median').round(0).to_string()); print(d.pivot_table(index='isl',columns='batch_size',values='e',aggfunc='median').round(0).to_string())
