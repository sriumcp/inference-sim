"""TRT-LLM routed experts on Blackwell: tile rule and tile grid read from FlashInfer source; learn clocks per MMA step."""
import pandas as pd,numpy as np,glob,sys
import os; B=os.environ['AIS_DATA'].rstrip('/')+'/'  # AISimulate 8ae6b658 src/aisimulate_core/systems/data
SM={'b200_sxm':(148,1.965e9),'b300_sxm':(148,1.92e9),'gb200':(152,1.965e9),'gb300':(152,1.92e9)}
def load(sku,v,pat):
    d=pd.read_parquet(f'{B}{sku}/moe/vllm/{v}/moe_perf.parquet'); d=d[d.kernel_source.str.contains(pat)&(d.distribution=='balanced')].copy()
    d['E']=d.num_experts
    return d
def grid(d,sku,K,below=True):
    sm,f=SM[sku]; T=d.num_tokens.values.astype(float); k=d.topk.values; E=(d.num_experts/d.moe_ep_size).values
    I=np.ceil(d.inter_size.values/d.moe_tp_size.values); H=d.hidden_size.values
    a=T*k/d.num_experts.values; T=T/d.moe_ep_size.values; tiles=np.array([8,16,32,64,128]); cov=np.minimum(np.searchsorted(tiles,a*d.moe_ep_size.values),4); ti=np.maximum(cov-1,0) if below else cov
    n=tiles[ti]; act=np.minimum(E,np.maximum(T*k,1)); per=np.ceil(np.maximum(a,1)/n); nt=act*per
    c1=np.ceil(2*I/128); c2=np.ceil(H/128); s1=np.ceil(H/K); s2=np.ceil(I/K)
    return n,nt,(nt*(c1*s1))/sm/f,(nt*(c2*s2))/sm/f,nt*c1/sm,nt*c2/sm
if __name__=='__main__':
    for pat,K in [('mxfp4_bf16.*mono',16),('fp8moe_flashinfer_trtllm.*mono',32),('mxfp4_mxfp8',32)]:
      for sku in SM:
        try: d=load(sku,'0.25.0',pat)
        except Exception as e: print(sku,'none'); continue
        if len(d)==0: continue
        n,nt,g1,g2,w1,w2=grid(d,sku,K); y=d.latency.values/1e3
        big=(w1>3)&(w2>3); r=(y-20e-6)/(g1+g2)
        print(pat,sku,len(d),{int(t):(np.round(np.percentile(r[big&(n==t)],[10,50,90]),0).tolist(),int((big&(n==t)).sum())) for t in np.unique(n) if (big&(n==t)).any()},'floor us',np.round(np.percentile(y[(w1<.2)]*1e6,[10,50,90]),1) if (w1<.2).any() else '')
