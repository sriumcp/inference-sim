"""genb.py: BLIS scenarios of set B (agentic MiniMax-M3.1-Flash) from the logged vLLM launch commands."""
import json,os,re,yaml,sys
import genv
D=genv.D; I=json.load(open('b_ids.json')); os.makedirs('sb',exist_ok=True); out=[]; drop={}
for n,x in I.items():
    d=json.load(open(D+'reproduce/'+n+'.json')); w=[s for s in d['logs']['launch']['steps'] if s['kind']=='worker'][0]; c=w['command']
    if c.startswith('bash'): c=c.replace("'\"'\"'","'"); m=re.search(r'(?:vllm-rs|vllm|vllm_rs\S*)[^\n]*? serve .*?(?=\s+&\s*\n|\n[A-Z]|'+chr(36)+')',c,re.S); c=m[0] if m else sys.exit(n+c[-1500:])
    e,env=genv.cmdline(dict(command=c,env=w.get('env')))
    ex={k:v for k,v in env.items() if k.startswith('VLLM_') and re.search('MINIMAX|TOPP|MONO',k)}
    if 'additional_config' in e or ex: drop[n]=(x['hardware'],x['conc'],e.get('additional_config'),sorted(ex)); continue
    out.append((n,x,e))
print('kept',len(out),'dropped',len(drop)); print(set(map(str,((v[0],v[2],v[3]) for v in drop.values()))))
L=[]
for n,x,e in [z for z in out if z[1]['hardware']!='b300']:
    tp=e.get('tensor_parallel_size',1); sp=dict(e['speculative_config']); al=sp.pop('synthetic_acceptance_length'); [sp.pop(k,None) for k in('rejection_sample_method','draft_sample_method')]; sp['model']='minimax-m3.1-flash-dspark'
    cc=e.pop('compilation_config',None) or {}
    if cc.get('cudagraph_mode'): e['compilation_config']={'cudagraph_mode':cc['cudagraph_mode']}
    if cc.get('cudagraph_capture_sizes'): e['cudagraph_capture_sizes']=cc['cudagraph_capture_sizes']
    sp.pop('attention_backend',None); sp.pop('kv_cache_dtype',None); at=e.pop('attention_config',{}) or {}
    if at.get('indexer_kv_dtype'): e['attention_config']={'indexer_kv_dtype':at['indexer_kv_dtype']}
    e['speculative_config']=sp; e={k:v for k,v in e.items() if k not in genv.DROP and k not in('grpc_port','numa_bind','additional_config')}
    hw={'gb200':'gb200-nvl72','gb300':'gb300-nvl72'}.get(x['hardware'],x['hardware']); g=4 if x['hardware'][:2]=='gb' else 8
    s=dict(kind='Scenario',name='ag'+n,model='minimax-m3.1-flash',engine=dict(kind='vllm'),cluster=dict(hardware=hw,nodes=1,gpus_per_node=g),coefficients=['cost-model-primitives','cost-model-collectives','cost-model-host-overheads','cost-model-attention','cost-model-recurrent','cost-model-memory','cost-model-fabric'])
    p=dict(kind='Deployment',name='ag'+n,pools=[dict(role='colocated',nodes=1,parallel=dict(tp=tp,pp=1,dp=1),engine=e)])
    open(f'sb/ag{n}.yaml','w').write(yaml.safe_dump_all([s,p],sort_keys=False)); L.append((n,x['conc'],al,x['hardware'],re.search(r'nightly-\w{8}|cu135-\w{7}',x['image'])[0]))
json.dump(L,open('listb.json','w')); print(L); print(open(f'sb/ag{L[0][0]}.yaml').read()[-900:])
