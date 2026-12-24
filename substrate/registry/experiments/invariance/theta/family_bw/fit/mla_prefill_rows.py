"""The latent-attention prefill rows. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_rows import *
from scipy.optimize import least_squares
def rc(s,fr='sglang',v='0.5.21'):
    d=pd.read_parquet(D+f'{s}/mla/{fr}/{v}/context_mla_perf.parquet')
    d=d.groupby(['mla_dtype','kv_cache_dtype','num_heads','batch_size','isl']).latency.median().reset_index(); d['us']=d.latency*1e3; return d
U={'b200_sxm':1,'b300_sxm':2,'gb200':1,'gb300':2}
def pc(d,s,p):
    b,h,m=d.batch_size.values,d.num_heads.values,d.isl.values.astype(float)
    sc=m*m/2*p[3]+m/2*p[4]; A=b*h*sc*(p[1]+p[2]/U[s])/SM[s]/CLK*1e6
    A=np.where(m==1,0,A)
    B=b*m*h*(192+192+128+128)*2*p[5]/(BW[s]*ETA)/1e6
    return p[0]+A+B
if __name__=='__main__':
    x0=[2.3+55.1*LAT,.0313,.0639,1.048,145.2,3.24]
    for s in BW:
        d=rc(s); e=100*np.log(pc(d,s,x0)/d.us); print(s,len(d),'transfer med %.1f bias %+.1f'%(e.abs().median(),e.median()), d.groupby(['mla_dtype','kv_cache_dtype']).size().to_dict())
        if s=='b200_sxm':
            d['e']=e
            print(d.pivot_table(index='num_heads',columns='isl',values='e',aggfunc='median').round(0).to_string()); print(d.pivot_table(index='isl',columns='batch_size',values='e',aggfunc='median').round(0).to_string())
            q=d[(d.kv_cache_dtype=='bfloat16')&d.num_heads.isin([8,16,128])]; print(q.pivot_table(index=['num_heads','isl'],columns='batch_size',values='us').round(0).to_string())
