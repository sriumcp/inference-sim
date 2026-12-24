import os; src=open(os.path.join(os.path.dirname(os.path.abspath(__file__)),'trt4.py')).read().split("for pat,K,bpw in")[0]; exec(src)
def fe(d,sku,K):
    F=list(feats(d,sku,K,2)); share=1/d.moe_ep_size.values; I=np.ceil(d.inter_size/d.moe_tp_size).values
    F[-1]=d.num_tokens.values*d.topk.values*share*(d.hidden_size.values*6+I*2*2)/8e12; return F
pat='unquantizedfusedmoe_flashinfer_trtllm'
d=load('b200_sxm','0.25.0',pat); d=d[(d.latency>0)]; y=d.latency.values/1e3
for K in (16,32,64):
    F=fe(d,'b200_sxm',K); r=least_squares(lambda p:np.log(pred(p,F)/y),np.log([4,5,4,50]),loss='soft_l1',f_scale=.05,bounds=(np.log([.1,.5,1,.5]),np.log([60,300,8,20000])))
    e=np.log(pred(r.x,F)/y); P=np.exp(r.x); print(K,P.round(3),'Fixed clocks',P[0]*1965,len(y),'med %.3f bias %.3f'%(np.median(abs(e)),np.median(e)))
    for s in ('b300_sxm','gb200','gb300'):
        q=load(s,'0.25.0',pat); 
        if len(q): print(s,np.median(abs(np.log(pred(r.x,fe(q,s,K))*1e3/q.latency.values))).round(3))
