import json,re,numpy as np,collections
R={r['id']:r for r in json.load(open('rows.json'))}
I={}
for l in open('/tmp/w/simn/substrate/kernel/layered/facts/marlin_moe.go'):
    m=re.match(r'\t\{(\w+), (\d+), (\d+), (\d+), (\d+)\}:\s+([\d.]+)',l)
    if m: I[(m[1]=='true',*map(int,m.groups()[1:5]))]=float(m[6])
C=collections.defaultdict(list)
for f in('v.log','s.log'):
    cur=None
    for l in open(f):
        if l.startswith('ROW '): cur=l.split(' ',1)[1].strip()
        elif l.startswith('MD '): C[cur].append([float(x) for x in l.split()[1:]])
clk=1.98e9 if 0 else 1.83e9
D=[]
for i,L in C.items():
    r=R[i]; mx='mxfp4' in r['harness']; xi=xm=hb=ser=tr=0
    for bsm,tn,tk,w,bps,U,TC,hbm,sc,st,ss,dep,kt in L:
        thr=int(w)*32; tm=max(1,int(bsm)//16); rows=8 if bsm==8 else 16*tm
        flops=2*rows*64*16  # one warp slice: rows x 64 columns x 16 deep
        nsl=TC/flops        # warp slices of the busiest CTA
        nsl*= bps/4 if U>132*(bps-1) else 1/4*max(1,np.ceil(U/132))
        xi+=nsl*I[(mx,thr,int(tn),int(tk),int(bsm))]; xm+=nsl*(4 if bsm==8 else 8*tm); hb+=hbm; ser+=sc; tr+=st+dep
    D.append((r['harness'],int(L[0][0]),r['ms']*1e-3,xi/clk,xm/clk,hb/4.8e12,ser/clk,tr/clk,len(L)))
json.dump(D,open('reg.json','w')); print(len(D),collections.Counter(d[-1] for d in D))
for h in sorted({d[0] for d in D}):
  for bs in(8,16,32,48,64):
    S=[d for d in D if d[0]==h and d[1]==bs]; X=np.array([d[2:8] for d in S]); 
    big=X[:,1]>np.quantile(X[:,1],.5); Y=X[big]
    # slope of time vs issue time among the larger half
    A=np.c_[Y[:,1],Y[:,3],np.ones(len(Y))*1e-6]/Y[:,:1]; c=np.linalg.lstsq(A,np.ones(len(Y)),rcond=None)[0]
    print(h,bs,len(S),'t/issue med %.2f'%np.median(Y[:,0]/Y[:,1]),'cycles per slice slope*issue: slope %.2f hbm %.2f const_us %.0f'%tuple(c),'mma/issue %.3f'%np.median(Y[:,2]/Y[:,1]),'hbm/t %.2f'%np.median(Y[:,3]/Y[:,0]))
