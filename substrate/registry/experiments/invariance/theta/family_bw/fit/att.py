import os,sys,pandas as pd,numpy as np
from scipy.optimize import least_squares
B=os.environ.get('AIS_DATA','/tmp/w/ais/r/python/aisimulate/src/aisimulate_core/systems/data').rstrip('/')+'/'
SM={'b200_sxm':148,'b300_sxm':148,'gb200':152,'gb300':152}; f=1.965e9
def load(s,v='0.25.0'):
    d=pd.read_parquet(f'{B}{s}/attention/vllm/{v}/generation_attention_perf.parquet'); d=d[d.kernel_source.str.contains('trtllm')].copy()
    d['ctx']=d.isl+d.step; d=d[(d.window_size==0)&(d.num_key_value_heads<=d.num_heads)]; return d
def X(d,s):
    b=d.batch_size.values; q=d.num_heads.values; k=d.num_key_value_heads.values; h=d.head_dim.values; c=np.maximum(d.ctx.values,1); w=np.where(d.kv_cache_dtype=='fp8',1,2)
    return dict(S=SM[s],b=b,q=q,k=k,h=h,c=c,w=w,by=2.*b*k*h*c*w,fl=4.*b*q*h*c)
if __name__=='__main__':
    d=load('b200_sxm'); x=X(d,'b200_sxm'); y=d.latency.values/1e3; big=y>40e-6
    r=x['by']/(y-8e-6)/1e12; g=x['fl']/(y-8e-6)/1e12
    t=pd.DataFrame(dict(q=x['q'],k=x['k'],h=x['h'],w=x['w'],TBs=r,TF=g,b=x['b']))[big]
    print(t.groupby(['w','h','q','k']).agg(TBs=('TBs','median'),lo=('TBs','min'),hi=('TBs','max'),TF=('TF','median'),n=('b','size')).round(2).to_string()[:3800])
    p=pd.read_parquet(f'{B}b200_sxm/attention/vllm/0.25.0/context_attention_perf.parquet'); p=p[p.kernel_source.str.contains('trtllmprefill')&(p.batch_size==1)&(p.window_size==0)&(p.kv_cache_dtype=='bfloat16')&(p.head_dim==64)&(p.num_heads==64)]
    print(p.assign(l=p.latency*1e3).pivot_table(index='isl',columns=['num_key_value_heads'],values='l').round(0).to_string())
