import json,sys,re
pat=sys.argv[1]
for f in sys.argv[2:]:
    d=json.load(open(f)); a=d["result"]["args"]; g=a["batch"]["groups"][0]
    p=d["metrics"]["profile"]
    ks=[(k["name"],k["count_per_call"],k["us_per_call"],k.get("grid")) for k in p["kernels"] if re.search(pat,k["name"])]
    print("cr%s n%s ctx%s span %.1f |"%(a["compress_ratio"],g["count"],g["ctx"],p["span_us"])," ; ".join("%s x%s %.2f g%s"%(n[:50],c,u,gr) for n,c,u,gr in ks))
