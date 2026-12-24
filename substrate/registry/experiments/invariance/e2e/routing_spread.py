"""Which experts gpt-oss-120b picks, on CPU from the published weights, one layer at a time. Attention, norms, router and the experts'
activation are transformers' own modules; only the 4-bit decoding is ours. No timing. usage: route5.py <workdir> name=ids.npy ...
Every text goes through the same pass, so an expert is decoded once per layer. Loss per token is saved for checking."""
import sys,os; sys.path.insert(0,os.environ.get('TRANSFORMERS','.'))
import json,struct,urllib.request,concurrent.futures as cf,numpy as np,torch,time
from transformers import AutoConfig
from transformers.models.gpt_oss import modeling_gpt_oss as M
torch.set_grad_enabled(False); W=sys.argv[1]; U='https://huggingface.co/'+os.environ.get('MODEL','openai/gpt-oss-120b')+'/resolve/main/'
wm=json.load(open(W+'/model.safetensors.index.json'))['weight_map']; HD={}
def rng(f,a,b):
    for t in range(8):
        try:
            d=urllib.request.urlopen(urllib.request.Request(U+f,headers={'Range':f'bytes={a}-{b-1}','User-Agent':'python'}),timeout=120).read()
            if len(d)==b-a: return d
        except Exception as e: err=e; time.sleep(2*t+1)
    raise err
def head(f):
    if f not in HD: n=struct.unpack('<Q',rng(f,0,8))[0]; HD[f]=(8+n,json.loads(rng(f,8,8+n)))
    return HD[f]
DT={'BF16':torch.bfloat16,'U8':torch.uint8}
def get(ks):
    P=[]; out={}
    for k in ks:
        o,h=head(wm[k]); h=h[k]; a,b=h['data_offsets']; buf=bytearray(b-a); out[k]=(buf,h)
        for s in range(0,b-a,1<<25): P.append((wm[k],o+a+s,min(b-a,s+(1<<25))-s,buf,s))
    def one(p): f,a,n,buf,s=p; buf[s:s+n]=rng(f,a,a+n)
    with cf.ThreadPoolExecutor(12) as ex: list(ex.map(one,P))
    return {k:torch.frombuffer(b,dtype=DT[h['dtype']]).reshape(h['shape']) for k,(b,h) in out.items()}
V=torch.tensor([0,.5,1,1.5,2,3,4,6,-0.,-.5,-1,-1.5,-2,-3,-4,-6]); PAIR=torch.stack([torch.stack([V[b&15],V[b>>4]]) for b in range(256)])  # low nibble first
def mx(b,s): return (PAIR[b.int()].flatten(-2)*torch.exp2(s.float()-127)[...,None]).flatten(1).bfloat16()  # 32 values a block, one power-of-two scale
C=AutoConfig.from_pretrained(W); C._attn_implementation='eager'; H,E,K=C.hidden_size,C.num_local_experts,C.num_experts_per_tok; NL=C.num_hidden_layers
T={a.split('=')[0]:torch.tensor(np.load(a.split('=')[1]).astype(np.int64)) for a in sys.argv[2:]}; S=W+'/state5.pt'
if os.path.exists(S): z=torch.load(S); X,PK,st=z['x'],z['p'],z['l']
else: e=get(['model.embed_tokens.weight'])['model.embed_tokens.weight']; X={n:e[i].float() for n,i in T.items()}; del e; PK={n:torch.zeros(NL,*i.shape,K,dtype=torch.int16) for n,i in T.items()}; st=0
Lm=max(i.shape[1] for i in T.values()); r=M.GptOssRotaryEmbedding(C); cs,sn=r(X[next(iter(T))],torch.arange(Lm)[None]); d=torch.arange(Lm)[:,None]-torch.arange(Lm)[None]
MASK={'full_attention':torch.where(d>=0,0.,float('-inf')),'sliding_attention':torch.where((d>=0)&(d<C.sliding_window),0.,float('-inf'))}
act=M.GptOssExperts.__new__(M.GptOssExperts); torch.nn.Module.__init__(act); act.alpha,act.limit=getattr(C,'swiglu_alpha',1.702),C.swiglu_limit
for l in range(st,NL):
    t0=time.time(); p=f'model.layers.{l}.'; w={k[len(p):]:v for k,v in get([k for k in wm if k.startswith(p)]).items()}; t1=time.time()
    at=M.GptOssAttention(C,l).eval(); at.load_state_dict({k[10:]:v.float() for k,v in w.items() if k.startswith('self_attn.')},strict=True)
    n1,n2=[M.GptOssRMSNorm(H,eps=C.rms_norm_eps) for _ in'12']; n1.weight.data=w['input_layernorm.weight'].float(); n2.weight.data=w['post_attention_layernorm.weight'].float()
    ro=M.GptOssTopKRouter(C); ro.weight.data=w['mlp.router.weight'].float(); ro.bias.data=w['mlp.router.bias'].float(); hs=[];sc=[];ti=[]
    for n,x in X.items():
        L=x.shape[1]
        for i in range(len(x)): x[i:i+1]+=at(n1(x[i:i+1]),(cs[:,:L],sn[:,:L]),MASK[C.layer_types[l]][:L,:L][None,None])[0]
        h=n2(x).view(-1,H); _,a,b=ro(h); PK[n][l]=b.view(*x.shape[:2],K).to(torch.int16); hs.append(h); sc.append(a); ti.append(b)
    h=torch.cat(hs); sc=torch.cat(sc); ti=torch.cat(ti); o=torch.zeros_like(h); q='mlp.experts.'; del hs
    for e in ti.unique().tolist():
        r_,c_=(ti==e).nonzero(as_tuple=True); y=h[r_].bfloat16()
        g=(y@mx(w[q+'gate_up_proj_blocks'][e],w[q+'gate_up_proj_scales'][e]).T).float()+w[q+'gate_up_proj_bias'][e].float()
        o.index_add_(0,r_,((act._apply_gate(g).bfloat16()@mx(w[q+'down_proj_blocks'][e],w[q+'down_proj_scales'][e]).T).float()+w[q+'down_proj_bias'][e].float())*sc[r_,c_][:,None])
    i=0
    for n,x in X.items(): m=x.shape[0]*x.shape[1]; x+=o[i:i+m].view_as(x); i+=m
    del w,h,o; torch.save(dict(x=X,p=PK,l=l+1),S+'.tmp'); os.replace(S+'.tmp',S); np.savez(W+'/picks5.npz',**{n:v.numpy() for n,v in PK.items()})
    print(l,'fetch %.0f run %.0f'%(t1-t0,time.time()-t1),flush=True)
w=get(['model.norm.weight','lm_head.weight']); n0=M.GptOssRMSNorm(H,eps=C.rms_norm_eps); n0.weight.data=w['model.norm.weight'].float(); LM=w['lm_head.weight'].bfloat16().T; out={}
for n,x in X.items(): out[n]=torch.stack([-(n0(x[i])[:-1].bfloat16()@LM).float().log_softmax(-1).gather(1,T[n][i,1:,None])[:,0] for i in range(len(x))]).numpy(); print(n,'loss median %.3f mean %.3f'%(np.median(out[n]),out[n].mean()),flush=True)
np.savez(W+'/loss5.npz',**out); print('DONE')
