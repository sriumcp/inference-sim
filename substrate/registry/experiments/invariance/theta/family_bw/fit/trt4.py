import os,sys; sys.path.insert(0,os.path.dirname(os.path.abspath(__file__)))
from trt import *
from scipy.optimize import least_squares
def feats(d,sku,K,bpw):
    sm,f=SM[sku]; n,nt,g1,g2,w1,w2=grid(d,sku,K)
    E=(d.num_experts/d.moe_ep_size).values; act=np.minimum(E,np.maximum(d.num_tokens.values*d.topk.values/d.moe_ep_size.values,1)); I=np.ceil(d.inter_size/d.moe_tp_size).values; H=d.hidden_size.values
    D1=act*2*H*I*bpw/8e12; D2=act*H*I*bpw/8e12
    # launches: ceil of CTAs over SMs, each CTA runs its K steps
    s1=np.ceil(H/K); s2=np.ceil(I/K); r1=np.maximum(w1,1); r2=np.maximum(w2,1)
    share=(d.num_experts/d.moe_ep_size/d.num_experts).values; Z=d.num_tokens.values*d.topk.values*share*(H*6+I*4)/8e12
    return n,r1/f,r2/f,s1,s2,D1,D2,Z
TL,CW,ETA,PP=1.9637e-6,.75677e-6,.9802,1.65374
def pred(p,F):  # the fifth number: HBM traffic over the token rows' bytes; 1 for mxfp4_mxfp8, where it fits at 1.04
    fl,c,q,x,io=np.exp(p); n,r1,r2,s1,s2,D1,D2,Z=F; Z=Z*io; f=1.965e9; m=np.where(n>32,q,1.)
    def g(r,s,D):
        A=r*(s*c*m+x); B=D/ETA; M=np.maximum(np.maximum(A,B),1e-30); w=np.maximum(1,np.ceil(r*f-1e-9))
        return M*((A/M)**PP+(B/M)**PP)**(1/PP)+TL+CW*w
    return fl*1e-6+TL+CW+g(r1,s1,D1)+g(r2,s2,D2)+Z/ETA+TL+CW
P={}
_l=load
def load(*a):
    d=_l(*a); return d[(d.moe_ep_size==1)&(d.inter_size/d.moe_tp_size>=64)] if EP1 else d[d.inter_size/d.moe_tp_size>=64]
EP1=True
for pat,K,bpw in [('mxfp4_bf16.*mono',16,.53125),('fp8moe_flashinfer_trtllm.*mono',32,1.0),('mxfp4_mxfp8',32,.53125)]:
    d=load('b200_sxm','0.25.0',pat); d=d[d.latency>0]; F=feats(d,'b200_sxm',K,bpw); y=d.latency.values/1e3
    r=least_squares(lambda p:np.log(pred(p,F)/y),np.log([8,60,2,1500,1]),loss='soft_l1',f_scale=.05,bounds=(np.log([1,5,1,10,.999 if 'mxfp8' in pat else .01]),np.log([40,300,8,20000,1.001 if 'mxfp8' in pat else 5]))); P[pat]=r.x
    print(pat,'floor_us,clk,x64,ctaclk,io',np.exp(r.x).round(2))
    for sku in SM:
        for v in ('0.25.0',):
            try: d=load(sku,v,pat)
            except Exception: continue
            if len(d)==0: continue
            e=np.log(pred(r.x,feats(d,sku,K,bpw))*1e3/d.latency.values); print('  ',sku,v,len(d),'median %.1f%% p90 %.1f%% bias %.1f%%'%(100*np.median(abs(e)),100*np.percentile(abs(e),90),100*np.median(e)))

    d=load('b200_sxm','0.25.0',pat); F=feats(d,'b200_sxm',K,bpw); d=d.assign(e=np.log(pred(r.x,F)*1e3/d.latency.values),n=F[0],T=pd.cut(d.num_tokens,[0,4,32,256,2048,1e6]))
    print(d.pivot_table(index='T',columns='moe_tp_size',values='e',aggfunc='median').round(2).to_string())

