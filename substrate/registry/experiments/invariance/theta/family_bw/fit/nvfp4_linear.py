"""FlashInfer CuTe DSL NVFP4 linear (trtform.FP4Linear): fitted on B200, checked on the other GPUs. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_rows import *
from scipy.optimize import least_squares
import glob
def g(s,v,src):
    d=pd.read_parquet(D+f'{s}/gemm/{v}/gemm_perf.parquet'); d=d[d.gemm_dtype=='nvfp4']; d=d.groupby(['m','n','k']).latency.median().reset_index(); d['us']=d.latency*1e3; return d
def pr(d,s,p):
    m,n,k=[d[c].values.astype(float) for c in 'mnk']
    tm=np.ceil(m/128); tn=np.ceil(n/128); u=tm*tn
    unit=p[1]*k/128+p[2]            # clocks per unit
    A=np.maximum(u/SM[s],1)*unit/CLK*1e6
    B=(m*k*.5625+n*k*.5625+m*n*2)*p[3]/(BW[s]*ETA)/1e6
    return p[0]+(A**P+B**P)**(1/P)
if __name__=='__main__':
    R={}
    for s in BW:
        for v in('vllm/0.25.0','sglang/0.5.14','vllm/0.30.0'):
            try: R[s,v]=g(s,v,None)
            except Exception as e: print(s,v,str(e)[:60])
    d=R['b200_sxm','vllm/0.25.0']; print(sorted(d.m.unique()),sorted(d.n.unique()),sorted(d.k.unique()))
    x0=[9,128,2000,1.]
    r=least_squares(lambda q:np.log(pr(d,'b200_sxm',q)/d.us),x0,loss='soft_l1',f_scale=.1,x_scale=x0,bounds=(0,np.inf)); p=r.x; print(p.round(3))
    for (s,v),d in R.items():
        e=100*np.log(pr(d,s,p)/d.us); print(s,v,len(d),'med %.1f p90 %.1f bias %+.1f'%(e.abs().median(),e.abs().quantile(.9),e.median()))
    d=R['b200_sxm','vllm/0.25.0']; d['e']=100*np.log(pr(d,'b200_sxm',p)/d.us)
    print(d.pivot_table(index='m',columns='n',values='e',aggfunc='median').round(0).to_string()); print(d.pivot_table(index='m',columns='k',values='e',aggfunc='median').round(0).to_string())

R={(s,v):g(s,v,None).query('n>=256 and k>=512 and k<=16384 and n<=20480') for s in BW for v in('vllm/0.25.0','sglang/0.5.14')}
def pr2(d,s,p,tm,tn):
    m,n,k=[d[c].values.astype(float) for c in 'mnk']
    u=np.ceil(m/tm)*np.ceil(n/tn); S=SM[s]*128*128/(tm*tn) if tm*tn>128*128 else SM[s]
    unit=p[1]*k/128+p[2]; wav=np.maximum(np.ceil(u/S),1) if p[4]>=0 else 0
    A=(np.maximum(u/S,1)*(1-p[4])+wav*p[4])*unit/CLK*1e6
    B=(m*k*.5625+n*k*.5625+m*n*2)*p[3]/(BW[s]*ETA)/1e6
    return p[0]+(A**P+B**P)**(1/P)
d=R['b200_sxm','vllm/0.25.0']
for tm,tn in((128,128),(256,128),(128,256),(256,256),(128,64)):
    x0=[9,200,2000,1.,.3]
    r=least_squares(lambda q:np.log(pr2(d,'b200_sxm',q,tm,tn)/d.us),x0,loss='soft_l1',f_scale=.1,x_scale=x0,bounds=(0,[np.inf]*4+[1])); p=r.x; print(tm,tn,p.round(3))
    for (s,v),q in R.items():
        e=100*np.log(pr2(q,s,p,tm,tn)/q.us); print('  ',s,v,len(q),'med %.1f p90 %.1f bias %+.1f'%(e.abs().median(),e.abs().quantile(.9),e.median()), '|m<=256 %+.1f, 512-2048 %+.1f, 4096+ %+.1f'%tuple(e[q.m.between(*w)].median() for w in((1,256),(512,2048),(4096,99999))))
print('=== share 1')
x0=[7,143,600,.34]
q0=lambda q:list(q)+[1.]
r=least_squares(lambda q:np.log(pr2(d,'b200_sxm',q0(q),128,64)/d.us),x0,loss='soft_l1',f_scale=.1,x_scale=x0,bounds=(0,np.inf)); p=q0(r.x); print(np.round(p,3),'trips',(p[0]-1.9637-.75677)/.15857)
for (s,v),q in R.items():
    e=100*np.log(pr2(q,s,p,128,64)/q.us); print('  ',s,v,'med %.1f'%e.abs().median())
