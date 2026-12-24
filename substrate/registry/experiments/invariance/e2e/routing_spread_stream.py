"""Which experts a mixture-of-experts model picks on the benchmark's own kind of text, on CPU from published weights,
one layer at a time: the layer is transformers' own code; experts are fetched only when picked. No timing.
usage: stream.py <repo> <workdir> <gpt-oss tokenizer> <cont.npy> <prompt len> [max layers]"""
import sys,os; sys.path.insert(0,os.environ.get('TRANSFORMERS',''))
import json,struct,urllib.request,concurrent.futures as cf,numpy as np,torch,time,types
from tokenizers import Tokenizer
from transformers import AutoConfig
torch.set_grad_enabled(False); R,W=sys.argv[1:3]; U=f'https://huggingface.co/{R}/resolve/main/'; L=320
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
DT={'BF16':torch.bfloat16,'F32':torch.float32,'F16':torch.float16,'F8_E4M3':torch.float8_e4m3fn,'U8':torch.uint8}
def cut(h,k,d,o): s=h[k]['shape']; return torch.frombuffer(d,dtype=DT[h[k]['dtype']],count=int(np.prod(s)),offset=o).reshape(s)
def get(ks):  # tensors by name; neighbours in a file share one request
    out={}
    for f in sorted({wm[k] for k in ks}):
        o,h=head(f); run=[]
        def flush():
            if run: a0=run[0][0]; d=bytearray(rng(f,o+a0,o+run[-1][1])); [out.__setitem__(k,cut(h,k,d,a-a0).clone()) for a,b,k in run]; run.clear()
        for a,b,k in sorted((*h[k]['data_offsets'],k) for k in ks if wm[k]==f):
            if run and a-run[-1][1]>262144: flush()
            run.append((a,b,k))
        flush()
    return out
FP4=torch.tensor([0,.5,1,1.5,2,3,4,6,-0.,-.5,-1,-1.5,-2,-3,-4,-6])
PAIR=torch.stack([torch.tensor([FP4[b&15],FP4[b>>4]]) for b in range(256)])  # low nibble first
def dense(d,p):  # published quantized tensor -> real values
    w=d[p+'.weight']
    if w.dtype==torch.uint8:
        r,c=w.shape; s=d[p+'.weight_scale'].float()*d[p+'.weight_scale_2'].float(); return (PAIR[w.int()].view(r,-1,16)*s[:,:,None]).view(r,2*c)
    s=d.get(p+'.weight_scale_inv',d.get(p+'.weight_scale'))
    if s is None: return w.float()
    a,b=w.shape; s=s.float(); s=s.view(s.shape[0],-1) if s.numel()>1 else s.view(1,1); r,c=s.shape; return (w.float().view(r,a//r,c,b//c)*s[:,None,:,None]).view(a,b)
C=AutoConfig.from_pretrained(W); C=getattr(C,'text_config',C); C._attn_implementation='sdpa'; mt=C.model_type
import importlib; name=mt.removesuffix('_text'); M=importlib.import_module(f'transformers.models.{name}.modeling_{name}')
cls=lambda s:[getattr(M,n) for n in dir(M) if n.endswith(s) and getattr(M,n).__module__==M.__name__][0]
Layer=cls('DecoderLayer'); Rot=cls('TextRotaryEmbedding' if any(n.endswith('TextRotaryEmbedding') for n in dir(M)) else 'RotaryEmbedding')
P=next(k for k in wm if k.endswith('layers.0.input_layernorm.weight'))[:-len('layers.0.input_layernorm.weight')]
go=Tokenizer.from_file(sys.argv[3]); tk=Tokenizer.from_file(W+'/tokenizer.json'); X=np.load(sys.argv[4]); PL=int(sys.argv[5]); seq=[]; st0=[]
for r in X:
    p=tk.encode(go.decode(r[:PL].tolist()),add_special_tokens=False).ids; c=tk.encode(go.decode(r[PL:].tolist()),add_special_tokens=False).ids[:160]; seq.append((p+c)[-L:]); st0.append(L-len(c))
assert all(len(s)==L for s in seq); ids=torch.tensor(seq); B=len(seq); NL=C.num_hidden_layers; K=C.num_experts_per_tok
ex=cf.ThreadPoolExecutor(16); picks=np.full((NL,B,L,K),-1,np.int16); st=0; S=W+'/state.pt'
if os.path.exists(S): z=torch.load(S); x,picks,st=z['x'],z['p'].numpy(),z['l']
else: k=P+'embed_tokens.weight'; x=get([k])[k][ids].float()
pos=torch.arange(L)[None].expand(B,-1); rot=Rot(config=C); pe=rot(x,pos[None].expand(3,-1,-1) if 'Text' in Rot.__name__ else pos)
mask=torch.full((L,L),float('-inf')).triu(1)[None,None]
for l in range(st,min(NL,int(sys.argv[6]) if len(sys.argv)>6 else NL)):
    t0=time.time(); p=f'{P}layers.{l}.'; ks=[k for k in wm if k.startswith(p) and '.experts.' not in k and not k.endswith(('_proj.k_scale','_proj.v_scale','input_scale'))]
    w={}; [w.update(z) for z in ex.map(lambda k:get([k]),ks)]
    with torch.device('meta'): m=Layer(C,l)
    stems={k[:-7] for k in ks if k.endswith('.weight')}; sd={k[len(p):]+'.weight':dense(w,k) if w[k+'.weight'].dim()==2 else w[k+'.weight'].float() for k in stems}
    sd.update({k[len(p):]:v.float() for k,v in w.items() if not k.endswith(('.weight','weight_scale','weight_scale_2','weight_scale_inv'))}); del w
    moe=hasattr(m.mlp,'experts'); used=[]
    if moe:
        def experts(self,h,ti,tv):
            picks[l]=ti.reshape(B,L,K).numpy(); o=torch.zeros_like(h); us=ti.unique().tolist(); used.append(len(us))
            def expert(e):
                q=f'{p}mlp.experts.{e}.'; d=get([k for k in EK[e]]); g,u,v=[dense(d,q+n).bfloat16() for n in('gate_proj','up_proj','down_proj')]
                r,c=(ti==e).nonzero(as_tuple=True); y=h[r].bfloat16(); return r,((torch.nn.functional.silu(y@g.T)*(y@u.T))@v.T).float()*tv[r,c][:,None]
            EK={e:[] for e in us}
            for k in wm:
                if k.startswith(p+'mlp.experts.') and not k.endswith('input_scale'):
                    e=int(k.split('.experts.')[1].split('.')[0]); EK.get(e,[]).append(k)
            for k in {wm[z[0]] for z in EK.values()}: head(k)
            torch.set_num_threads(1)
            for r,z in ex.map(expert,us): o.index_add_(0,r,z)
            torch.set_num_threads(4); return o
        m.mlp.experts=torch.nn.Module(); m.mlp.experts.forward=types.MethodType(experts,m.mlp.experts)
    r=m.load_state_dict(sd,strict=False,assign=True); assert not r.missing_keys and not r.unexpected_keys,(r.missing_keys,r.unexpected_keys); del sd
    left=[n for n,b in m.named_buffers() if b.is_meta]; assert not left,left
    m.eval(); linear=getattr(m,'block_type','')=='linear_attention'
    y=m(x,position_embeddings=pe,attention_mask=None if linear else mask,position_ids=pos); x=y[0] if isinstance(y,tuple) else y; del m,y
    torch.save(dict(x=x,p=torch.from_numpy(picks.copy()),l=l+1),W+'/state.tmp'); os.replace(W+'/state.tmp',S); np.save(W+'/picks.npy',picks); np.save(W+'/starts.npy',np.array(st0))
    print(l,'%.0fs'%(time.time()-t0),'used',used,'|x| %.2f'%x.pow(2).mean().sqrt().item(),flush=True)
else:
    if picks[NL-1].min()<0: sys.exit()
nk=P+'norm.weight'
with torch.device('meta'): ml=Layer(C,NL-1)
n=type([z for z in ml.modules() if 'RMSNorm' in type(z).__name__][-1])(C.hidden_size,eps=C.rms_norm_eps); n.weight.data=get([nk])[nk].float(); h=n(x)
lk='lm_head.weight'; lm=get([lk])[lk].float()
for i in range(B): z=-(h[i,st0[i]-1:L-1]@lm.T).log_softmax(-1).gather(1,ids[i,st0[i]:,None])[:,0]; print('nll',round(z.median().item(),2),round(z.mean().item(),2),flush=True)
print('DONE')
