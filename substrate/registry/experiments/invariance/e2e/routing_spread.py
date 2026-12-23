"""Expert-use statistics of gpt-oss-120b on CPU: streams the published weights layer by layer, runs a small batch,
records which experts each token picks. usage: route.py <workdir>. No timing, no GPU."""
import json,sys,struct,urllib.request,concurrent.futures as cf,numpy as np,torch,time,os,math
torch.set_grad_enabled(False); W=sys.argv[1]; U='https://huggingface.co/openai/gpt-oss-120b/resolve/main/'
wm=json.load(open(W+'/model.safetensors.index.json'))['weight_map']; HD={}
def rng(f,a,b,tries=6):
    for t in range(tries):
        try:
            r=urllib.request.Request(U+f,headers={'Range':f'bytes={a}-{b-1}','User-Agent':'python'}); d=urllib.request.urlopen(r,timeout=120).read()
            if len(d)==b-a: return d
        except Exception as e: err=e; time.sleep(2*t+1)
    raise err
def head(f):
    if f not in HD:
        n=struct.unpack('<Q',rng(f,0,8))[0]; HD[f]=(8+n,json.loads(rng(f,8,8+n)))
    return HD[f]
DT={'BF16':torch.bfloat16,'U8':torch.uint8,'F32':torch.float32,'F16':torch.float16}
def get(names):
    P=[]; 
    for k in names:
        o,h=head(wm[k]); a,b=h[k]['data_offsets']; S=32<<20; buf=bytearray(b-a); P+= [(k,wm[k],o+a,s,min(s+S,b-a),buf) for s in range(0,b-a,S)]
    def one(p): p[5][p[3]:p[4]]=rng(p[1],p[2]+p[3],p[2]+p[4])
    with cf.ThreadPoolExecutor(12) as ex: list(ex.map(one,P))
    out={}
    for k,f,_,_,_,buf in P: h=head(f)[1][k]; out[k]=torch.frombuffer(buf,dtype=DT[h['dtype']]).reshape(h['shape'])
    return out
C=json.load(open(W+'/config.json')); H,E,K=2880,128,4
ids=torch.tensor(np.load(sys.argv[2]).astype(np.int64)); N,L=ids.shape; PL=int(sys.argv[3])  # token ids, prompt length
VAL=torch.tensor([0,.5,1,1.5,2,3,4,6,-0.,-.5,-1,-1.5,-2,-3,-4,-6])
def mx(b,s):  # blocks [out,nb,16], scales [out,nb]
    x=torch.stack([b&15,b>>4],-1).reshape(*b.shape[:-1],32).long(); return (VAL[x]*torch.exp2(s.float()-127)[...,None]).reshape(b.shape[0],-1)
rms=lambda x,w: x*torch.rsqrt(x.pow(2).mean(-1,keepdim=True)+1e-5)*w.float()
# yarn
d=64; base=C['rope_theta']; fac=32.; om=4096
inv=1/base**(torch.arange(0,d,2).float()/d); fr=lambda r: d*math.log(om/(r*2*math.pi))/(2*math.log(base))
lo,hi=max(fr(32.),0),min(fr(1.),d-1); ramp=((torch.arange(d//2).float()-lo)/(hi-lo)).clamp(0,1); inv=inv/fac*ramp+inv*(1-ramp); ms=.1*math.log(fac)+1
t=torch.arange(L).float()[:,None]*inv; cs,sn=t.cos()*ms,t.sin()*ms; cs=torch.cat([cs,cs],-1); sn=torch.cat([sn,sn],-1)
rot=lambda x: x*cs+torch.cat([-x[...,32:],x[...,:32]],-1)*sn
e=get(['model.embed_tokens.weight'])['model.embed_tokens.weight']; x=e[ids].float(); del e
pos=torch.arange(L); full=pos[:,None]>=pos[None]; slid=full&(pos[:,None]-pos[None]<128)
picks=np.zeros((36,N,L,K),np.int16); st=0
if os.path.exists(W+'/state.pt'): z=torch.load(W+'/state.pt'); x,picks,st=z['x'],z['p'].numpy(),z['l']
for l in range(st,36):
    t0=time.time(); p=f'model.layers.{l}.'; w={k[len(p):]:v for k,v in get([k for k in wm if k.startswith(p)]).items()}; t1=time.time()
    lin=lambda n,y: y@w[n+'.weight'].float().T+w[n+'.bias'].float()
    h=rms(x,w['input_layernorm.weight']); B=h.shape[0]
    q=rot(lin('self_attn.q_proj',h).view(B,L,64,64).transpose(1,2)); k=rot(lin('self_attn.k_proj',h).view(B,L,8,64).transpose(1,2)); v=lin('self_attn.v_proj',h).view(B,L,8,64).transpose(1,2)
    k=k.repeat_interleave(8,1); v=v.repeat_interleave(8,1)
    a=torch.nn.functional.scaled_dot_product_attention(q,k,v,attn_mask=slid if C['layer_types'][l][0]=='s' else full)
    x=x+lin('self_attn.o_proj',a.transpose(1,2).reshape(B,L,-1))
    h=rms(x,w['post_attention_layernorm.weight']).view(-1,H); lg=lin('mlp.router',h); tv,ti=lg.topk(K,-1); sc=tv.softmax(-1); picks[l]=ti.view(B,L,K).numpy()
    o=torch.zeros_like(h); m='mlp.experts.'
    for ex in ti.unique().tolist():
        r,c=(ti==ex).nonzero(as_tuple=True); y=h[r]
        u=y@mx(w[m+'gate_up_proj_blocks'][ex],w[m+'gate_up_proj_scales'][ex]).T+w[m+'gate_up_proj_bias'][ex].float()
        gt,up=u[:,::2].clamp(max=7.),u[:,1::2].clamp(-7.,7.); z=gt*torch.sigmoid(gt)*(up+1)
        o.index_add_(0,r,(z@mx(w[m+'down_proj_blocks'][ex],w[m+'down_proj_scales'][ex]).T+w[m+'down_proj_bias'][ex].float())*sc[r,c][:,None])
    x=x+o.view(B,L,H); torch.save(dict(x=x,p=torch.from_numpy(picks.copy()),l=l+1),W+'/state.tmp'); os.replace(W+'/state.tmp',W+'/state.pt'); np.save(W+'/picks.npy',picks)
    print(l,'fetch %.0f run %.0f'%(t1-t0,time.time()-t1),'experts used',len(np.unique(picks[l,:,:PL])),len(np.unique(picks[l,:,PL:])),flush=True)
w=get(['model.norm.weight','lm_head.weight']); h=rms(x,w['model.norm.weight']); 
for n,a,b in(('prompt',0,PL-1),('continuation',PL-1,L-1)):
    lp=torch.stack([-(hh[a:b]@w['lm_head.weight'].float().T).log_softmax(-1).gather(1,y[a+1:b+1,None]).mean() for hh,y in zip(h,ids)]); print(n,'loss',lp.mean().item())
