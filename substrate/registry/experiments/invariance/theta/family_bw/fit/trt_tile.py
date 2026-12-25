"""TRT-LLM routed experts on Blackwell, fp8 and nvfp4 weights: SM clocks a depth step takes by the token rows of the work
tile. Fitted on B200 balanced rows of vllm 0.25.0 moe_perf for the shapes served models have (128 experts or more, top-k 4
or more, hidden 3072 or more, tensor parallel up to 16); B300, GB200 and GB300 are predicted with the same numbers."""
import os,sys; H=os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0,H)
src=open(os.path.join(H,'trt4.py')).read().split("for pat,K,bpw in")[0]; exec(src)
EP1=True
KIND={'fp8':('fp8moe_flashinfer_trtllm.*mono',32,1.0,4.0),'nvfp4':('nvfp4moe_flashinfer_trtllm.*mono',64,.5625,1.125)}
def rows(sku,pat):
    d=load(sku,'0.25.0',pat); return d[(d.latency>0)&(d.num_experts>=128)&(d.hidden_size>=3072)&(d.topk>=4)&(d.moe_tp_size<=16)]
def fe(d,sku,K,bpw,inter):
    F=list(feats(d,sku,K,bpw)); I=np.ceil(d.inter_size/d.moe_tp_size).values
    F[-1]=d.num_tokens.values*d.topk.values*(d.hidden_size.values*6+I*inter)/8e12; return F
def pred(p,F):  # floor us; clocks a step at 8, 16, 32 and 64 or more rows; clocks a CTA; HBM traffic over the token rows' and the weights' bytes
    fl,c8,c16,c32,c64,x,io,wr=np.exp(p); n,r1,r2,s1,s2,D1,D2,Z=F; f=1.965e9; c=np.select([n<=8,n<=16,n<=32],[c8,c16,c32],c64)
    def g(r,s,D):
        A=r*(s*c+x); B=D*wr/ETA; M=np.maximum(np.maximum(A,B),1e-30); w=np.maximum(1,np.ceil(r*f-1e-9))
        return M*((A/M)**PP+(B/M)**PP)**(1/PP)+TL+CW*w
    return fl*1e-6+TL+CW+g(r1,s1,D1)+g(r2,s2,D2)+Z*io/ETA+TL+CW
if __name__=='__main__':
  for name,(pat,K,bpw,inter) in KIND.items():
    d=rows('b200_sxm',pat); y=d.latency.values/1e3; F=fe(d,'b200_sxm',K,bpw,inter); best=None
    for c in (5,15,40):
      for x in (5,300,2000):
        r=least_squares(lambda p:np.log(pred(p,F)/y),np.log([5,c,c*1.3,c*1.6,c*3,x,.1,1.05]),loss='soft_l1',f_scale=.05,bounds=(np.log([.1,.3,.3,.3,.3,.5,.001,.5]),np.log([40,500,500,900,2000,30000,5,1.6])))
        if best is None or r.cost<best.cost: best=r
    P=np.exp(best.x); print(name,'steps',P[1:5].round(2),'cta %.2f fixed %.0f io %.3f weights %.3f'%(P[5],P[0]*1965,P[6],P[7]))
    for s in SM:
        q=rows(s,pat); e=np.log(pred(best.x,fe(q,s,K,bpw,inter))*1e3/q.latency.values); print('  ',s,len(q),'median %.1f%% bias %+.1f%%'%(100*np.median(abs(e)),100*np.median(e)))
