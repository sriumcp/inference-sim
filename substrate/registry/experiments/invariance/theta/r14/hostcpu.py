"""One serving-host CPU question: what does a tensor-metadata or view binding cost relative to an operator dispatch?
The 58 bindings of vLLM's FlashInfer XQA attention forward (attrib/host_counts_l6.json attn.forward_flashinfer_xqa) replayed
in their counted mix, timed on this CPU against the dispatch of one small operator."""
import torch,time,statistics as S
torch.set_num_threads(1)
kv=torch.zeros(4,2,8,32,8); q=torch.zeros(64,12,128); d=q[:4]; out=torch.zeros(64,12,128); i=torch.arange(64)
MIX=[(14,'dtype',lambda:q.dtype),(16,'shape',lambda:q.shape),(6,'stride',lambda:q.stride()),(5,'is_contiguous',lambda:q.is_contiguous()),(3,'device',lambda:q.device),
     (6,'slice',lambda:q[:4]),(3,'view',lambda:q.view(-1)),(1,'permute',lambda:kv.permute(1,0,2,3,4)),(2,'transpose',lambda:q.transpose(0,1)),(3,'unsqueeze',lambda:q.unsqueeze(0)),(1,'split',lambda:torch._VF.split(q,32,0))]
def t(f,n=20000):
    r=[]
    for _ in range(11):
        a=time.perf_counter()
        for _ in range(n): f()
        r.append((time.perf_counter()-a)/n*1e6)
    return S.median(r)
e=t(lambda:None); n=tot=0
for c,k,f in MIX: v=t(f)-e; n+=c; tot+=c*v; print(k,c,round(v,3))
op=t(lambda:torch.add(i,1))-e; ne=t(lambda:d.new_empty(0))-e
print('bindings',n,'mean us',round(tot/n,3),'| add',round(op,2),'new_empty(0)',round(ne,2),'| ratio to add',round(tot/n/op,3))
