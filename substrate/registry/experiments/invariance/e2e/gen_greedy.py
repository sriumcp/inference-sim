"""Greedy continuations, 1024 tokens, of 8 of InferenceX's random-dataset prompts (the prompts of /tmp/w/ll/gen.py), end-of-text ignored."""
import json,urllib.request,numpy as np,concurrent.futures as cf,time
LP,LN,N=256,1024,8; P=np.load('/tmp/w/ll/cont.npy')[:N,:LP].tolist(); t0=time.time()
def one(p):
    r=urllib.request.Request('http://127.0.0.1:8099/completion',json.dumps(dict(prompt=p,n_predict=LN,temperature=0,ignore_eos=True,return_tokens=True,cache_prompt=False)).encode(),{'Content-Type':'application/json'})
    d=json.load(urllib.request.urlopen(r,timeout=9000)); print('%.0f'%(time.time()-t0),len(d['tokens']),flush=True); return p+d['tokens']
with cf.ThreadPoolExecutor(8) as ex: R=list(ex.map(one,P))
np.save('greedy1k.npy',np.array([r[:LP+LN] for r in R])); print('DONE')
