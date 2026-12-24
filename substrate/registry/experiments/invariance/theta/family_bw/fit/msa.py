"""MiniMax-M3's block-sparse attention on vLLM (trtform.BlockSparseTriton, BlockSparseBuffer): the decode and prefill of msa_generation_module_perf and
msa_context_module_perf, less the module's two NVFP4 linears (the form of nvfp4_linear.py fitted on the same release's gemm_perf).
vllm 0.24.0 scores and selects a decode's blocks in Triton; 0.30.0 scores in CuTe DSL and selects over one 8192-block buffer.
Usage: msa.py <release>. Fitted on B200, checked on the other GPUs. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from mla_rows import *
from scipy.optimize import least_squares
LAUNCH=2.7205; LAT=.15857; V=sys.argv[1] if len(sys.argv)>1 else '0.24.0'; Q=[143,592.7,.336]
def rows(s,k):
    d=pd.read_parquet(D+f'{s}/msa/vllm/{V}/msa_{k}_module_perf.parquet')
    
    if k=='generation' and V!='0.24.0': d['step']=d.step.astype(int)-1 # that release counts the new token
    d=d[(d.gemm_type=='nvfp4')&(d.num_heads>=8)&(d.num_heads<=64)]
    d=d.groupby(['num_heads','batch_size','isl','step','kv_cache_dtype','gemm_type']).latency.median().reset_index(); d['us']=d.latency*1e3; return d
def pn(*a): return sum(np.maximum(x,0)**P for x in a)**(1/P)
def fp4(m,n,k,s):
    w=np.ceil(np.ceil(m/128)*np.ceil(n/64)/SM[s]); A=w*(np.ceil(k/128)*Q[0]+Q[1])/CLK*1e6
    return LAUNCH+29.9*LAT+pn(A,((m+n)*k*.5625+m*n*2)*Q[2]/(BW[s]*ETA)/1e6)
def linears(d,s,m):
    H=d.num_heads.values; kv=np.maximum(H/16,1); return fp4(m,(H+3*kv+1)*128,6144,s)+fp4(m,6144,H*128,s)
def decode(d,s,p):
    B=d.batch_size.values.astype(float); H=d.num_heads.values; kv=np.maximum(H/16,1); L=d.step.values+1.
    sm=lambda x:x/SM[s]/CLK*1e6; hbm=lambda x:x/(BW[s]*ETA)/1e6; K=np.minimum(np.ceil(L/128),16)*128
    by=np.where(d.kv_cache_dtype=='fp8',256,512)*kv
    return p[0]+hbm(B*L*256*p[1])+sm(B*kv*p[2])+pn(sm(B*(p[3]+K*H*p[4])),hbm(B*np.minimum(L,2048)*by))
def prefill(d,s,p):
    B,n,c=[d[x].values.astype(float) for x in('batch_size','isl','step')]; T=B*n; H=d.num_heads.values; kv=np.maximum(H/16,1)
    tri=lambda a,b:(b*(b+1)-a*(a+1))/2; cut=np.maximum(c,np.minimum(2048,c+n)); sm=lambda x:x/SM[s]/CLK*1e6
    pairs,read=B*tri(c,c+n),B*(tri(c,cut)+(c+n-cut)*2048)
    return p[0]+sm(pairs*kv*p[1])+sm(T*(p[2]+kv*p[3]))+sm(B*p[4])+sm(read*H*p[5]+T*H*p[6])
def fit_linear():
    d=pd.read_parquet(D+f'b200_sxm/gemm/vllm/{V}/gemm_perf.parquet'); d=d[d.gemm_dtype=='nvfp4'].groupby(['m','n','k']).latency.median().reset_index().query('256<=n<=20480 and 512<=k<=16384')
    m,n,k=[d[c].values.astype(float) for c in 'mnk']
    def e(q): Q[:]=list(q); return np.log(fp4(m,n,k,'b200_sxm')/(d.latency.values*1e3))
    Q[:]=list(least_squares(e,[143,592.7,.336],loss='soft_l1',f_scale=.1,x_scale=[143,592.7,.336],bounds=(0,np.inf)).x); print('linear',np.round(Q,3),'med %.1f'%(100*np.median(abs(e(Q)))))
if __name__=='__main__':
    fit_linear()
    for k,f,x0 in(('generation',decode,[12,1.1,5000,1000,2]),('context',prefill,[45,.2,1000,1000,1e5,.1,300])):
        R={s:rows(s,k) for s in BW}
        if k=='context': R={s:d[(d.isl>=16)&(d.batch_size*d.isl>=64)&(d.batch_size*d.isl<=32768)] for s,d in R.items()}
        m=lambda d:(d.batch_size*(d.isl if k=='context' else 1)).values
        e=lambda q,s:np.log((f(R[s],s,q)+linears(R[s],s,m(R[s])))/R[s].us)
        p=least_squares(e,x0,args=('b200_sxm',),loss='soft_l1',f_scale=.05,x_scale=x0,bounds=(0,np.inf)).x; print(k,p.round(4))
        for s in BW:
            x=100*e(p,s); print('  ',s,len(x),'med %.1f p90 %.1f bias %+.1f'%(x.abs().median(),x.abs().quantile(.9),x.median()),x.groupby(R[s].num_heads).median().round(1).to_dict())
