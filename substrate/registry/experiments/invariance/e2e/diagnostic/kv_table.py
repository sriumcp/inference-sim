import json,sys,yaml,re,statistics as st
kv=json.load(open(sys.argv[1])); cells=yaml.safe_load(open(sys.argv[2]))
cells=cells["cells"] if isinstance(cells,dict) else cells
by={}
for r in kv: by.setdefault(r["cell"],[]).append(r)
def med(x): x=[v for v in x if v is not None]; return st.median(x) if x else None
def f(v,p=2): return "-" if v is None else (f"{v:.{p}f}" if isinstance(v,float) else str(v))
out=["| cell | real cudagraph / bs | MoE/attn backend (log) | real KV GiB | BLIS KV GiB | gap GiB | real KV tok | BLIS KV tok | real max KV% | max waiting |","|---|---|---|---|---|---|---|---|---|---|"]
for c in cells:
    i=c["id"]; rs=by.get(i)
    s=c.get("settings",{})
    if not rs:
        out.append(f"| {i} | no server log | - | - | - | - | - | - | - | - |"); continue
    a=med([min(r["avail_kv_gib"]) if r["avail_kv_gib"] else None for r in rs])
    t=med([min(r["kv_tokens"]) if r["kv_tokens"] else None for r in rs])
    b=rs[0]["blis"]; bg=b.get("kv_pool_gib_per_gpu"); bt=b.get("kv_tokens_per_replica")
    be=[re.sub(r"^(Using|Selected) ","",x)[:40] for x in rs[0]["backends"] if "MoE" in x or "attention" in x.lower() or "backend" in x.lower()][:2]
    mk=max([r["max_kv_usage_pct"] or 0 for r in rs]) if any(r.get("stats_lines") for r in rs) else None
    mw=max([r["max_waiting"] or 0 for r in rs]) if any(r.get("stats_lines") for r in rs) else None
    out.append(f"| {i} | {rs[0]['cudagraph_mode']} | {'; '.join(be) or '-'} | {f(a)} | {f(bg)} | {f(bg-a if (a is not None and bg is not None) else None)} | {f(t,0)} | {f(bt)} | {f(mk,1)} | {f(mw)} |")
print("\n".join(out))
