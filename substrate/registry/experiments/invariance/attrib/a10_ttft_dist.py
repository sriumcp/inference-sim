import json,sys,statistics as st
def pct(xs,p):
    xs=sorted(xs); k=(len(xs)-1)*p/100; f=int(k); c=min(f+1,len(xs)-1); return xs[f]+(xs[c]-xs[f])*(k-f)
d=json.load(open(sys.argv[1]))
by={}
for r in d['request_rows']:
    by.setdefault(r['phase'],[]).append(r)
for ph,rs in sorted(by.items()):
    t=[r['ttft_us']/1e3 for r in rs]; sd=[r.get('scheduling_delay_us',0)/1e3 for r in rs]
    print(ph, len(rs), 'ttft med %.1f mean %.1f p90 %.1f p99 %.1f max %.1f | sched med %.1f p99 %.1f' % (st.median(t),st.mean(t),pct(t,90),pct(t,99),max(t),st.median(sd),pct(sd,99)))
