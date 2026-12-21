import json,sys
d=json.load(open(sys.argv[1]))
p=d["metrics"]["profile"]
print({k:v for k,v in p.items() if k not in("kernels","timeline")})
for k in p["kernels"]:
    print("  %-90s n%s %7.2f us grid %s blk %s" % (k["name"][:90],k.get("count_per_call"),k.get("us_per_call"),k.get("grid"),k.get("block")))
print("timeline")
for t in p["timeline"]:
    print("  ",json.dumps(t)[:220])
bm=d["metrics"]["backend_meta"]
print(json.dumps(bm.get("module_calls"))[:1500])
print(json.dumps({k:v for k,v in bm.items() if k not in("module_calls",)})[:2500])
