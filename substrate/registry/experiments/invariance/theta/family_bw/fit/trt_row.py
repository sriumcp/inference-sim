"""TRT-LLM routed experts on Blackwell whose step grows with the tile's token rows: SM clocks per launch, clocks per
depth step and token row, and HBM traffic over the token rows' bytes. Fitted on B200 balanced rows of vllm 0.25.0
moe_perf (AISimulate 8ae6b658); the other three GPUs and SGLang's rows are predicted with the same numbers. The FP8 rows
hold two kernels, one quantization scale per block and one per tensor, which need a fit each."""
import os,sys; H=os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0,H)
exec(open(H+'/trt4.py').read().split("for pat,K,bpw in")[0].replace("__file__","H+'/x'")); EP1=True
KIND={'fp8, scale per block':('vllm_fp8moe_flashinfer_trtllm.*mono',32,1.0,4.,'fp8_block'),'fp8, scale per tensor':('vllm_modeloptfp8moe_flashinfer_trtllm.*mono',32,1.0,4.,None),
 'nvfp4':('nvfp4moe_flashinfer_trtllm.*mono',64,.5625,1.125,'nvfp4'),'bf16':('unquantizedfusedmoe_flashinfer_trtllm',32,2.0,4.,'bfloat16')}
ok=lambda d:d[(d.latency>0)&(d.num_experts>=128)&(d.topk>=4)&(d.moe_ep_size==1)&(d.inter_size/d.moe_tp_size>=64)]
def sgl(s,q):
    d=pd.read_parquet(f'{B}{s}/moe/sglang/0.5.21/moe_perf.parquet'); d=d[(d.kernel_source=='sglang_flashinfer_trtllm_moe')&(d.moe_dtype==q)&(d.distribution=='balanced')].copy(); d['E']=d.num_experts; return ok(d)
def fe(d,s,K,bpw,inter):
    F=list(feats(d,s,K,bpw)); F[-1]=d.num_tokens.values*d.topk.values*(d.hidden_size.values*6+np.ceil(d.inter_size/d.moe_tp_size).values*inter)/8e12; return F
def pred(p,F):
    fl,c,io=np.exp(p); n,r1,r2,s1,s2,D1,D2,Z=F
    def g(r,s,D):
        A=r*s*c*n; X=D/ETA; M=np.maximum(np.maximum(A,X),1e-30); return M*((A/M)**PP+(X/M)**PP)**(1/PP)+TL+CW*np.maximum(1,np.ceil(r*1.965e9-1e-9))
    return fl/1.965e9+TL+CW+g(r1,s1,D1)+g(r2,s2,D2)+Z*io/ETA+TL+CW
if __name__=='__main__':
  for name,(pat,K,bpw,inter,q) in KIND.items():
    A=(K,bpw,inter); d=ok(load('b200_sxm','0.25.0',pat)); y=d.latency.values/1e3; F=fe(d,'b200_sxm',*A)
    r=least_squares(lambda p:np.log(pred(p,F)/y),np.log([15000,1.5,.6]),loss='soft_l1',f_scale=.05,bounds=(np.log([10,.01,.01]),np.log([1e5,50,5]))); print(name,'fixed %.0f row %.3f io %.3f'%tuple(np.exp(r.x)))
    for s in SM:
        o=[]
        for w in('vllm','sglang'):
            try: z=ok(load(s,'0.25.0',pat)) if w=='vllm' else sgl(s,q) if q else []
            except Exception as e: z=[]
            if len(z): e=np.log(pred(r.x,fe(z,s,*A))*1e3/z.latency.values); o.append('%s %d rows %.1f%% bias %+.1f%%'%(w,len(z),100*np.median(abs(e)),100*np.median(e)))
        print('  ',s,'; '.join(o))
