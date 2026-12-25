"""Declared outcomes VV1 and VV2 (PREREG4 amendment UU). Written before the speeds were read.
score_v.py v1 NIGHTLY.csv GROUPS.json OUT.csv LABEL=SIMS.jsonl...   (vLLM nightly, one value a setup = median over its builds)
score_v.py v2 LIST.json[,LIST.json] OUT.csv SIMS.jsonl[,SIMS.jsonl]  (agentic GLM-5.3-Flash)"""
import sys,json,csv,urllib.request,urllib.parse,collections,numpy as np
def get(u): r=json.loads(urllib.request.urlopen(urllib.request.Request(u,headers={'User-Agent':'setup-survey/1.0'}),timeout=300).read()); return r if isinstance(r,list) else r.get('rows',r.get('data',[]))
mode=sys.argv[1]
if mode=='v1':
    _,_,night,grp,out,*sims=sys.argv
    want=collections.defaultdict(set)
    for r in csv.DictReader(open(night)):
        if r['tripod_check']=='accepted': want[r['model']].add((r['ingested_at_utc'],r['gpu'],r['image'],r['concurrency'],r['tp'],r['precision']))
    G=json.load(open(grp)); SH={'openai/gpt-oss-120b':'gpt-oss-120b','MiniMaxAI/MiniMax-M2.5':'minimax-m2.5','moonshotai/Kimi-K2.5':'kimi-k2.5','Qwen/Qwen3.5-397B-A17B-FP8':'qwen3.5-397b-a17b-fp8','RedHatAI/gemma-4-31B-it-FP8-dynamic':'gemma-4-31b-it-fp8-dynamic','nvidia/MiniMax-M3-NVFP4':'minimax-m3-nvfp4'}
    T=collections.defaultdict(list); n=0; K=[('ttft','median_ttft',1e3,'median_ttft_ms'),('itl','median_itl',1e3,'median_itl_ms'),('tpot','median_tpot',1e3,'median_tpot_ms'),('tput','output_tput_per_gpu',1,'output_tput_per_gpu')]
    for m,w in want.items():
        for x in get('https://ci.vllm.ai/api/perf?model='+urllib.parse.quote(m,safe='')):
            if (x['date'][:19],x['device'],x['image'],x['conc'],x['tp'],x['precision']) in w and (x['isl'],x['osl'])==('8192','1024'):
                n+=1; T[(SH[m],x['device'],x['image'].split(':')[-1][:8])].append([float(x[k])*u for _,k,u,_ in K])
    print('rows',n,'of',sum(map(len,want.values())),'builds',len(T)); W=[]
    for s in sims:
        lab,f=s.split('=',1); P={}
        for l in open(f):
            d=json.loads(l); P[str(d['id'])]=d
        E=[]
        for rep in G:
            q=P[rep]['sim']['metrics']; b=[(k[2],np.median(v,0)) for k,v in T.items() if rep.startswith(f'ci-{k[0]}-{k[1]}-')]
            p=np.array([q[k[3]] for k in K]); e=np.array([p/v-1 for _,v in b]); E.append(np.median(e,0)); W+=[[lab,rep,c,*(p/v-1).round(4)] for c,v in b]
            print(lab,rep,len(b),(100*np.median(e,0)).round(1),'spread of builds',(100*np.std([v for _,v in b],0)/np.mean([v for _,v in b],0)).round(1))
        print(lab,'VV1 abs',(100*np.median(np.abs(E),0)).round(1),'signed',(100*np.median(E,0)).round(1))
    csv.writer(open(out,'w')).writerows([['sim','setup','build','ttft','itl','tpot','tput'],*W])
else:
    _,_,lists,out,sims=sys.argv; L={str(x[0]):x for f in lists.split(',') for x in json.load(open(f))}; P={}
    for f in sims.split(','):
        for l in open(f):
            d=json.loads(l); P[str(d['id'])]=d
    M={str(x['id']):x['metrics'] for x in get('https://inferencex.semianalysis.com/api/v1/benchmarks/history?model=GLM-5.3-Flash&benchmarkType=agentic_traces') if str(x['id']) in L}
    K=[('ttft','ttft_p50_ms','median_ttft',1e3),('tpot','tpot_p50_ms','median_tpot',1e3),('interactivity','interactivity_p50','median_intvty',1),('e2e','e2e_p50_ms','median_e2el',1e3),('tput','output_tok_s_per_gpu','output_tput_per_gpu',1)]; R=[]
    for i,x in L.items():
        q=P.get(i,{}).get('metrics')
        if not q or i not in M: print('missing',i,bool(q),i in M); continue
        R.append([i,x[3],x[1]]+[q[a]/(M[i][b]*u)-1 for _,a,b,u in K])
    A=np.array([r[3:] for r in R])*100; h=np.array([r[1] for r in R]); print([k[0] for k in K])
    for g in [*sorted(set(h)),'all']: E=A[(h==g)|(g=='all')]; print(g,len(E),'abs',np.median(abs(E),0).round(1),'signed',np.median(E,0).round(1))
    csv.writer(open(out,'w')).writerows([['id','hardware','concurrency',*[k[0] for k in K]],*[[*r[:3],*np.round(r[3:],4)] for r in R]])
