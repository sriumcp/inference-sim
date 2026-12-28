"""Two warps of one scheduler, from different warp groups, through a compiled matmul_ogs loop: the clocks a pass takes when they
share the issue slot, the barriers and the tensor core. usage: import; loop(listing) reads a `nvdisasm -c -hex` listing."""
import re
from warp_clocks import *
def loop(path):
    c,l=listing(path); best=None
    for i,(t,w) in enumerate(c):
        m=re.search(r'BRA.*?L_x_(\d+)',t)
        if m and l.get('L_x_'+m[1],1e9)<i:
            a=l['L_x_'+m[1]]; n=sum('HGMMA' in x for x,_ in c[a:i+1])
            if best is None or n>best[2]: best=(a,i+1,n)
    return c,best
def sim(L,prod,passes=6,warps=2,wg=2):
    """two warps of one scheduler, one of each warpgroup; barriers and tensor core shared"""
    dec=[(x,kind(x),kind(x).split('.')[0],control(w)) for x,w in L]; n=len(dec); N=n*passes
    at=[0.,3.][:warps]; pc=[0]*warps; board=[[0.]*6 for _ in range(warps)]; free={}; issue=0.; core=0.; groups=[[] for _ in range(warps)]; last=[0.]*warps; arrive={}; bars=[0]*warps; marks=[]; pend=[[] for _ in range(warps)]
    while min(pc)<N:
        best=None
        for w in range(warps):
            if pc[w]>=N: continue
            x,k,u,ctl=dec[pc[w]%n]
            t=max([at[w],issue,free.get(u,0)]+[board[w][b] for b in range(6) if ctl[3]>>b&1])
            if 'WARPGROUP.DEPBAR' in x:
                le=int(x.split(',')[1],16); g=groups[w]
                if len(g)>le: t=max(t,g[-1-le])
            if u=='BAR':
                key=bars[w]
                if len(arrive.get(key,{}))+(w not in arrive.get(key,{}))<warps:
                    if w not in arrive.setdefault(key,{}): arrive[key][w]=t
                    continue
                arrive.setdefault(key,{}).setdefault(w,t); t=max(arrive[key].values()) if t<=max(arrive[key].values()) else t
            if best is None or (t,last[w])<best[:2]: best=(t,last[w],w,k,u,ctl,x)
        t,_,w,k,u,(wait,sets,_,_),x=best
        issue,last[w]=t+1,t
        if (r:=rate(k,u))<128: free[u]=t+128./r
        delay=L2 if u=='LDG' else UNIT_CLOCKS if u in UNIT else 0.
        if u=='LDGSTS' or 'LDGDEPBAR' in k: delay=0.
        if sets<6: board[w][sets]=max(board[w][sets],t+delay)
        if u=='HGMMA':
            core=max(core,t)+prod; pend[w]=core
            if 'gsb0' in x: groups[w].append(core)
        if u=='BAR': bars[w]+=1
        at[w]=t+wait; pc[w]+=1
        if pc[w]%n==0 and w==0: marks.append(at[w])
    return (marks[-1]-marks[1])/(len(marks)-2)
if __name__=='__main__':   # python warp_pair.py <token rows of the block> <listing>
    import sys
    bm=int(sys.argv[1]); c,(a,b,_)=loop(sys.argv[2]); L=c[a:b]; print(bm,'no products %.0f'%sim(L,0),'published %.0f'%sim(L,max(13,bm/2)))
