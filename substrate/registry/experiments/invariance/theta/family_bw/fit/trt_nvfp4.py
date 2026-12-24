import os; src=open(os.path.join(os.path.dirname(os.path.abspath(__file__)),'trt4.py')).read().split("for pat,K,bpw in")[0]; exec(src)
def fe(d,sku):
    F=list(feats(d,sku,64,.5625)); share=1/d.moe_ep_size.values; I=np.ceil(d.inter_size/d.moe_tp_size).values
    F[-1]=d.num_tokens.values*d.topk.values*share*(d.hidden_size.values*6+I*2*.5625)/8e12; return F
pat='nvfp4moe_flashinfer_trtllm.*mono'
d=load('b200_sxm','0.25.0',pat); d=d[(d.latency>0)]; y=d.latency.values/1e3; F=fe(d,'b200_sxm')
r=least_squares(lambda p:np.log(pred(p,F)/y),np.log([4,5,4,50]),loss='soft_l1',f_scale=.05,bounds=(np.log([.1,.5,1,.5]),np.log([60,300,8,20000])))
e=np.log(pred(r.x,F)/y); P=np.exp(r.x); print(P.round(3),'Fixed clocks',P[0]*1965,'med %.3f bias %.3f'%(np.median(abs(e)),np.median(e)))
m=(d.hidden_size==3072)&(d.inter_size==1536)
d=d.assign(e=e); print(d[m].pivot_table(index='num_tokens',columns='moe_tp_size',values='e').round(2).to_string()); print(r.jac.T@r.jac)
for s in ('b300_sxm','gb200','gb300'):
    q=load(s,'0.25.0',pat); print(s,np.median(abs(np.log(pred(r.x,fe(q,s))*1e3/q.latency.values))).round(3))
