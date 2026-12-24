import io,contextlib,sys
sys.path.insert(0,'.')
import os
src=open('att3.py').read().replace("sys.path.insert(0,'/tmp/w/x')","pass")
with contextlib.redirect_stdout(io.StringIO()): exec(src)
PP,ETA=1.65374,.9802
CK={'b200_sxm':1965.,'b300_sxm':1920.,'gb200':1965.,'gb300':1920.}
def P(s,sel=1):
    F0,y,d=pre(s); y=y[::sel]; d=d[::sel]
    n=d.isl.values.astype(float); H=d.num_heads.values; hd=d.head_dim.values; q=H*hd*1.; k=d.num_key_value_heads.values*hd*1.; b=d.batch_size.values; W=d.window_size.values; S=SM[s]; u=2. if '300' in s else 1.
    def F(p):
        w=W+p[1]; area=np.where((W>0)&(w<n),np.minimum(n*w-w*w/2,n*n/2*p[2]+n*p[1]/2),n*n/2*p[2]+n*p[1]/2)
        cl=p[3]*(1+0*u) if len(p)==5 else (p[3]+p[5]/u)
        c=b*H*area*cl/S/CK[s]; hb=b*n*(4*q+4*k)*p[4]/(BW*ETA)/1e6; c=c+hb
        return TL+CW+p[0]*LAT+(c**PP+hb**PP)**(1/PP)
    return F,y,d
F,y,d=P('b200_sxm',4); p5=fit(F,y,[57,120,1.165,.0788,4.])
A=[P(s,4) for s in('b200_sxm','b300_sxm')]
p7=fit(lambda p:np.concatenate([F(p) for F,_,_ in A]),np.concatenate([a[1] for a in A]),[57,110,1.1,.03,3.55,.04])
print('old',p5.round(4)); print('new',p7.round(4))
for s in SM:
    F,y,d=P(s); w=d.window_size.values>0
    for n,p in(('old',p5),('new',p7)):
        e=np.log(F(p)/y); rep(s+' '+n,e); L=(y>200); rep('   >200us',e[L])
