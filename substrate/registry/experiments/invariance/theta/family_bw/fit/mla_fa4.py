"""FlashAttention 4 latent prefill (trtform.LatentPrefillFA4), from the difference of two module tables. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_prefill_rows import *
a=pd.read_parquet(D+'b200_sxm/mla/vllm/0.25.0/mla_context_module_perf.parquet'); k=['num_heads','batch_size','isl']
q=a[(a.gemm_type=='bfloat16')&(a.kv_cache_dtype=='fp8')]
fa=q[q.kernel_source=='FLASH_ATTN'].groupby(k).latency.median()*1e3; tr=q[q.kernel_source=='TRTLLM_RAGGED'].groupby(k).latency.median()*1e3
c=rc('b200_sxm'); kb=c[c.kv_cache_dtype=='bfloat16'].set_index(k).us; kf=c[c.kv_cache_dtype=='fp8'].set_index(k).us
j=pd.concat([fa,tr,kb,kf],axis=1,keys=['modfa','modtrt','kbf','kf8']).dropna().reset_index()
j['implied']=j.modfa-j.modtrt+j.kf8; j['r_fa_trtbf']=j.implied/j.kbf; j['tok']=j.batch_size*j.isl
print(j[j.num_heads.isin([8,16,32,128])&j.isl.isin([128,512,1536,3072,8192,16384])].round(2).to_string())
print('=====')
from scipy.optimize import least_squares
a=a[a.kv_cache_dtype=='fp8']; m=a[a.kernel_source!='FLASHINFER_MLA'].pivot_table(index=['gemm_type']+k,columns='kernel_source',values='latency',aggfunc='median').reset_index().dropna()
m=m.merge(kf.rename('kf8').reset_index(),on=k); m=m[m.isl>1]
b,h,L=m.batch_size.values,m.num_heads.values,m.isl.values.astype(float); y=(m.FLASH_ATTN-m.TRTLLM_RAGGED).values*1e3+m.kf8.values; sig=.01*m.FLASH_ATTN.values*1e3+2
def fa_t(p): 
    return p[0]+18.88*LAT*np.maximum(np.log2(L/64),0)+(b*h*(L*L/2*1.048+L/2*p[2])*p[1]+b*h*p[3])/148/CLK*1e6
def f(p): return (fa_t(p)-p[4]-p[5]*b*h*L/1e6-p[6]*b*L/1e3-y)/sig
r=least_squares(f,[11,.1,400,3000,5,100,1],loss='soft_l1',bounds=(0,np.inf),x_scale=[10,.1,400,3000,5,100,1]); print(r.x.round(4)); p=r.x
m['fa']=fa_t(p); m['res']=f(p); m['rel']=100*(fa_t(p)-p[4]-p[5]*b*h*L/1e6-p[6]*b*L/1e3-y)/(m.FLASH_ATTN*1e3)
print('module residual pct: med',m.rel.abs().median(), m.groupby('gemm_type').rel.median().to_dict()); print(m[m.num_heads.between(8,32)].pivot_table(index='isl',columns='batch_size',values='rel').round(1).to_string())
