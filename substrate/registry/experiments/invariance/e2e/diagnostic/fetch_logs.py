# Fetch full InferenceX server.log for DEV records only (ids from cells_dev.yaml). Saves raw text.
import json, sys, os, urllib.request, urllib.parse, time, hashlib
recs = json.load(open(sys.argv[1])); out = sys.argv[2]
man = open(os.path.join(out, "MANIFEST.jsonl"), "a")
for cid, rid, ok in recs:
    p = os.path.join(out, f"server_{rid}.log")
    if os.path.exists(p): continue
    off, parts = 0, []
    while True:
        q = urllib.parse.urlencode({"id": rid, "file": "server.log", "offset": off, "limit": 262144})
        url = f"https://inferencex.semianalysis.com/api/v1/server-log?{q}"
        req = urllib.request.Request(url, headers={"User-Agent": "generic-client"})
        for a in range(4):
            try:
                body = urllib.request.urlopen(req, timeout=120).read(); break
            except Exception as e:
                time.sleep(5 * (a + 1)); body = None
        if body is None: print("FAIL", rid); break
        d = json.loads(body); parts.append(d["serverLog"])
        nxt = d.get("nextOffset")
        if not nxt or nxt == off or len(d["serverLog"]) == 0: break
        off = nxt
    txt = "".join(parts)
    open(p, "w").write(txt)
    man.write(json.dumps({"id": rid, "cell": cid, "bytes": len(txt.encode()), "sha256": hashlib.sha256(txt.encode()).hexdigest()}) + "\n"); man.flush()
    print(rid, len(txt), flush=True)
