"""agentic_scenario.py <record id> <dir>: BLIS scenario from a vLLM agentic run's logged launch command."""
import json,sys,yaml,shlex
import os
D=os.path.expanduser('~/.cache/blis-invariance/e2e/inferencex/agentic_sealed/')  # private: reproduce/<id>.json, ids_m3.json
DROP={'model_tag','data_parallel_size_local','data_parallel_start_rank','data_parallel_address','data_parallel_rpc_port','data_parallel_hybrid_lb','master_addr','nnodes','node_rank','safetensors_load_strategy','enable_flashinfer_autotune','trust_remote_code','request_plane','dump_config_to','kv_events_config','dyn_reasoning_parser','dyn_tool_call_parser','kv_cache_metrics','pipeline_parallel_size','host','port','device_ids','default_chat_template_kwargs','enable_auto_tool_choice','reasoning_parser','served_model_name','tool_call_parser','tensor_parallel_size','data_parallel_size','enable_expert_parallel','api_server_count','disable_uvicorn_access_log','enable_prompt_tokens_details','model'}
def cmdline(s):
    w=shlex.split(s['command']); env=dict(v.split('=',1) for v in shlex.split(str(s['env'] or '')) if '=' in v); e={}; i=[k for k,v in enumerate(w) if v.startswith('--')][0]
    while i<len(w):
        k=w[i][2:]; v=[]; i+=1
        if '=' in k: k,z=k.split('=',1); v=[z]
        while i<len(w) and not w[i].startswith('--'): v.append(w[i]); i+=1
        k=k.replace('-','_'); v=True if not v else yaml.safe_load(v[0]) if len(v)==1 else [yaml.safe_load(z) for z in v]
        if k.startswith('no_') and v is True: k,v=k[3:],False
        e[k]=v
    return e,env
def scen(n):
    d=json.load(open(D+'reproduce/'+n+'.json')); x=json.load(open(D+'ids_m3.json'))[n]
    L=d['logs'].get('launch') or {}; W=[s for s in L.get('steps',[]) if s['kind']=='worker']; env={}
    if W: e,env=cmdline(W[0])
    else: e={k:v for k,v in d['logs']['engine']['engine_args']['args'].items()}
    m='minimax-m3-nvfp4' if 'NVFP4' in str(e['served_model_name']) else 'minimax-m3-mxfp8'; tp,dp,ep=e.get('tensor_parallel_size',1),e.get('data_parallel_size',1),e.get('enable_expert_parallel',False)
    sp=e.get('speculative_config'); al=sp.pop('synthetic_acceptance_length',None) if sp else None
    if sp:
        sp.pop('rejection_sample_method',None); sp.pop('draft_sample_method',None); sp['model']='minimax-m3-eagle3-gqa' if 'GQA' in sp['model'] else 'minimax-m3-eagle3'
    cc=e.pop('compilation_config',None) or {}
    if isinstance(cc,dict):
        if cc.get('cudagraph_mode'): e['compilation_config']={'cudagraph_mode':str(cc['cudagraph_mode']).split('.')[-1]}
        if cc.get('cudagraph_capture_sizes'): e['cudagraph_capture_sizes']=cc['cudagraph_capture_sizes']
    if sp: sp.pop('use_local_argmax_reduction',None)
    if 'attention_config' in e: e['attention_config']={k:(v.split('.')[-1].split(':')[0].strip("<'> ") if k=='backend' and isinstance(v,str) else v) for k,v in (e['attention_config'] or {}).items() if v is not None and k in('backend','use_trtllm_attention','indexer_kv_dtype')}
    e={k:v for k,v in e.items() if k not in DROP}; hw={'gb200':'gb200-nvl72'}.get(x['hardware'],x['hardware']); g=4 if x['hardware'][:2]=='gb' else 8
    s=dict(kind='Scenario',name='ag'+n,model=m,engine=dict(kind='vllm'),cluster=dict(hardware=hw,nodes=max(1,tp*dp//g),gpus_per_node=g,**({'fabric':'ib-400g'} if tp*dp>g else {})),coefficients=['cost-model-primitives','cost-model-collectives','cost-model-host-overheads','cost-model-attention','cost-model-recurrent','cost-model-memory','cost-model-fabric'])
    en={k:v for k,v in env.items() if k in('VLLM_FLASHINFER_ALLREDUCE_BACKEND','VLLM_FLOAT32_MATMUL_PRECISION')}
    if 'VLLM_FLASHINFER_ALLREDUCE_BACKEND' in en: NOTE=en
    p=dict(kind='Deployment',name='ag'+n,pools=[dict(role='colocated',nodes=max(1,tp*dp//g),parallel=dict(tp=tp,pp=1,dp=dp,**({'enable_expert_parallel':True} if ep else {})),engine=e)])
    return x,s,p,al
if __name__=='__main__':
    x,s,p,al=scen(sys.argv[1]); f=f'{sys.argv[2]}/ag{sys.argv[1]}.yaml'; open(f,'w').write(yaml.safe_dump_all([s,p],sort_keys=False)); print(f,x['hardware'],x['framework'],x['conc'],al)
