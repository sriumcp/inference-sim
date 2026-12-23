"""TRT-LLM attention on Blackwell: decode = floor + requests + KV bytes; prefill = floor + tokens + score area. Fitted on B200 rows only."""
import sys; sys.path.insert(0,'/tmp/w/x')
from att import *
TL,CW,LAT,PK,BW=1.9637,.75677,.15857,2250.,8.
def fit(F,y,p0):
    r=least_squares(lambda p:np.log(F(np.exp(p))/y),np.log(p0),loss='soft_l1',f_scale=.05); return np.exp(r.x)
def rep(n,e): print('  %-9s n=%5d median %.1f%% p90 %.1f%% bias %+.1f%%'%(n,len(e),100*np.median(abs(e)),100*np.percentile(abs(e),90),100*np.median(e)))
def dec(s,v='0.25.0'):
    d=load(s,v); d=d[(d.ctx>=16)&(d.head_dim<=128)]; x=X(d,s); f8=x['w']==1
    return lambda p:TL+CW+p[0]+p[1]*x['b']*x['k']/x['S']+p[4]*x['b']*x['q']/x['S']+x['by']*np.where(f8,p[3],p[2])/BW/1e6, d.latency.values*1e3, d
F,y,_=dec('b200_sxm'); p=fit(F,y,[6,.5,1.1,1.2,.1]); print('decode: floor_us, us per kv-head wave, bytes factor bf16, fp8, us per q-head wave',p.round(3))
for s in SM: F,y,d=dec(s); rep(s,np.log(F(p)/y))
F,y,d=dec('b200_sxm'); g=(d.num_heads==64)&(d.num_key_value_heads==8)&(d.head_dim==64)&(d.kv_cache_dtype=='bfloat16'); rep('gpt-oss',np.log(F(p)/y)[g.values])
def pre(s,v='0.25.0'):
    d=pd.read_parquet(f'{B}{s}/attention/vllm/{v}/context_attention_perf.parquet'); d=d[d.kernel_source.str.contains('trtllmprefill')&(d.num_key_value_heads<=d.num_heads)&(d.head_dim<=128)&(d.isl<=20000)]
    n=d.isl.values.astype(float); q=d.num_heads.values*d.head_dim.values*1.; k=d.num_key_value_heads.values*d.head_dim.values*1.; b=d.batch_size.values; W=d.window_size.values; S=SM[s]
    def F(p):
        w=W+p[3]; area=np.minimum(np.where((W>0)&(w<n),n*w-w*w/2,1e18),n*n/2*p[4]+n*p[3]/2)
        fl=4*b*q*area/1e6/(PK*S/148); cp=np.maximum(fl*p[1],b*d.num_heads.values*area*p[5]*1e-6*148/S); hb=b*n*(4*q+4*k)*p[2]/BW/1e6
        return TL+CW+p[0]+cp+hb
    return F,d.latency.values*1e3,d
F,y,_=pre('b200_sxm'); pp=fit(F,y,[7,2,1.5,128,1.2,.35]); print('prefill: floor_us, inverse efficiency, bytes factor, window tile, full-area factor, us per million scores',pp.round(3))
for s in SM: F,y,d=pre(s); rep(s,np.log(F(pp)/y))
F,y,d=pre('b200_sxm'); g=((d.num_heads==64)&(d.num_key_value_heads==8)&(d.head_dim==64)&(d.kv_cache_dtype=='bfloat16')).values; rep('gpt-oss',np.log(F(pp)/y)[g])
print(d[g].assign(e=np.log(F(pp)/y)[g].round(2),l=y[g].round(0))[lambda t:t.batch_size==1].pivot_table(index='isl',columns='window_size',values=['e','l']).to_string())
