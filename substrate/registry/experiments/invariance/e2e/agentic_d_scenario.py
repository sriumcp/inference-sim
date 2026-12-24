"""genc.py: BLIS scenarios of set D (agentic SGLang runs whose records state the simulated acceptance length and the client command)."""
import json,os,re,shlex,yaml,collections
D=os.path.expanduser('~/.cache/blis-invariance/e2e/inferencex/agentic_sealed/reproduce/'); I=json.load(open('d_ids.json')); os.makedirs('sd',exist_ok=True)
DROP={'model_path','served_model_name','host','port','nccl_port','enable_metrics','reasoning_parser','tool_call_parser','watchdog_timeout','tokenizer_path','revision','speculative_draft_model_revision','random_seed','weight_loader_prefetch_checkpoints','weight_loader_prefetch_num_threads','tensor_parallel_size','expert_parallel_size','data_parallel_size','model_loader_extra_config','enable_cache_report'}
UNMOD={'enable_symm_mem','cuda_graph_bs_decode','bf16_gemm_backend','flashinfer_allreduce_fusion_backend','fp4_gemm_runner_backend'}; ND={}; U={}; L=[]; R={}; ex=collections.Counter()
for n,x in I.items():
    l=json.load(open(D+n+'.json'))['logs']; w=[s for s in (l.get('launch') or {}).get('steps') or [] if s['kind']=='worker']; m=re.search(r'SGLANG_SIMULATE_ACC_LEN=([\d.]+)',json.dumps(l)); b=l.get('benchmark_command')
    if not(m and b and w): ex[x['model'],x['hardware'],x['precision'],x['image'].split(':')[1][:22]]+=1; continue
    c=w[0]['command']; c=c[c.index('-m sglang.launch_server')+23:].split('\n')[0]; t=shlex.split(c); e={}; i=0
    while i<len(t):
        k=t[i][2:].replace('-','_'); v=True
        a=[]
        while i+1<len(t) and not t[i+1].startswith('--'): a.append(yaml.safe_load(t[i+1])); i+=1
        i+=1; v=a[0] if a else True
        e[{'fp4_gemm_backend':'fp4_gemm_runner_backend','fp8_gemm_backend':'fp8_gemm_runner_backend','cuda_graph_max_bs':'cuda_graph_max_bs_decode','cuda_graph_bs':'cuda_graph_bs_decode'}.get(k,k)]=a if k.startswith('cuda_graph_bs') else v   # list-valued; SGLang keeps the short names as aliases
    tp,ep=e.get('tensor_parallel_size',1),e.get('expert_parallel_size',1); nm=l['engine']['engine_args']['args']['served_model_name']
    mod=('glm-5.3-flash-nvfp4' if 'NVFP4' in nm else 'glm-5.3-flash') if 'GLM-5.3-Flash' in nm else 'qwen3.5-397b-a17b-'+('nvfp4-v2' if nm.endswith('V2') else 'nvfp4' if 'NVFP4' in nm else 'fp8')
    if e.get('linear_attn_prefill_backend') or e.get('mamba_max_states_per_path'): ex['recurrent-state settings']+=1; continue
    if e.get('dcp_size',1)>1: ex['decode context parallel']+=1; continue
    if e.get('enable_linear_replayssm_spec'): ex['replayssm']+=1; continue
    [ND.__setitem__(k,ND.get(k,0)+1) for k in e if k in UNMOD]; e={k:v for k,v in e.items() if k not in DROP|UNMOD}; ds=re.search(r'--public-dataset (\S+)',b)[1]
    s=dict(kind='Scenario',name='X',model=mod,engine=dict(kind='sglang'),cluster=dict(hardware={'gb200':'gb200-nvl72','gb300':'gb300'}.get(x['hardware'],x['hardware']),nodes=1,gpus_per_node=4 if x['hardware'][:2]=='gb' else 8),coefficients=['cost-model-primitives','cost-model-collectives','cost-model-host-overheads','cost-model-attention','cost-model-recurrent','cost-model-memory','cost-model-fabric'])
    p=dict(kind='Deployment',name='X',pools=[dict(role='colocated',nodes=1,parallel=dict(tp=tp,pp=1,dp=1,**({'enable_expert_parallel':True} if ep>1 else {})),engine=e)])
    key=json.dumps([s,p,x['conc'],m[1],ds],sort_keys=True)
    if key not in U:
        U[key]=n; s['name']=p['name']='ag'+n; open(f'sd/ag{n}.yaml','w').write(yaml.safe_dump_all([s,p],sort_keys=False)); L.append((n,x['conc'],float(m[1]),x['hardware'],ds))
    R[n]=U[key]
json.dump(L,open('listd.json','w')); json.dump(R,open('repd.json','w'))
print('records',len(R),'replays',len(L)); print(ex); print(collections.Counter((z[3],z[4],z[2]) for z in L)); print(open(f'sd/ag{L[-1][0]}.yaml').read())
print('unmodelled settings left out',ND)
