"""Predictions of KK, sims only, resumable. usage: kkr.py OUT TAG CORE"""
import sys,json,yaml,subprocess,os,concurrent.futures as cf
out,tag,core=sys.argv[1:4]; C=yaml.load(open('kk.yaml'),yaml.CSafeLoader)
done={json.loads(l)['id'] for l in open(out)} if os.path.exists(out) else set(); C=[c for c in C if c['id'] not in done]; C.sort(key=lambda c:c['concurrency'])
def one(c):
    cat=f"/tmp/w/spc/catalog_{'ix' if c['hardware']=='h200' else 'bw'}_{tag}"
    p=subprocess.run(['bash','g1.sh',c['id'],'kk.yaml',cat,core],capture_output=True,text=True)
    try: s=json.loads(p.stdout.splitlines()[0])['sim']
    except Exception: s={'error':p.stderr[-300:]}
    return dict(id=c['id'],core=core,spread=tag,m=s.get('metrics'),e=str(s.get('error') or s.get('skipped') or '')[:300])
with cf.ThreadPoolExecutor(int(os.environ.get('J','3'))) as ex, open(out,'a') as f:
    for r in ex.map(one,C):
        f.write(json.dumps(r,sort_keys=True)+'\n'); f.flush()
print('DONE')
