"""Longer continuations: 8 GuideLLM synthetic prompts (256 tokens), 1024 sampled tokens each at temperature 1, end-of-text ignored as the benchmark does."""
import json,urllib.request,numpy as np,concurrent.futures as cf,sys,time
sys.path.insert(0,'/tmp/w/fk/x'); from faker import Faker
from tokenizers import Tokenizer
tk=Tokenizer.from_file('/tmp/w/oss/tokenizer.json'); LP,LN,N=256,1024,8
f=Faker(); f.seed_instance(42); P=[tk.encode(f'1 {i} '+f.text(max_nb_chars=LP*8),add_special_tokens=False).ids[:LP] for i in range(N)]; t0=time.time()
def one(a):
    i,p=a; r=urllib.request.Request('http://127.0.0.1:8099/completion',json.dumps(dict(prompt=p,n_predict=LN,temperature=1.0,top_k=0,top_p=1.0,min_p=0.0,seed=i,ignore_eos=True,return_tokens=True,cache_prompt=False)).encode(),{'Content-Type':'application/json'})
    d=json.load(urllib.request.urlopen(r,timeout=9000)); print('%.0f'%(time.time()-t0),len(d['tokens']),flush=True); return p+d['tokens']
with cf.ThreadPoolExecutor(12) as ex: R=list(ex.map(one,enumerate(P)))
np.save('cont1k.npy',np.array([r[:LP+LN] for r in R]))
for r in R[:4]: print(repr(tk.decode(r[-60:]))[:220])
print('DONE')
