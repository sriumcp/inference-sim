import io,contextlib,sys
with contextlib.redirect_stdout(io.StringIO()): exec(open('att3.py').read())
PP,ETA=float(sys.argv[1]),float(sys.argv[2])
def pre3(s,sel=None):
    F0,y,d=pre(s)
    if sel is not None: y=y[sel(d)]; d=d[sel(d)]
    n=d.isl.values.astype(float); H=d.num_heads.values; q=H*d.head_dim.values*1.; k=d.num_key_value_heads.values*d.head_dim.values*1.; b=d.batch_size.values; W=d.window_size.values; S=SM[s]
    def F(p):
        w=W+p[1]; area=np.where((W>0)&(w<n),np.minimum(n*w-w*w/2,n*n/2*p[2]+n*p[1]/2),n*n/2*p[2]+n*p[1]/2)
        sc=b*H*area*p[3]/S/1965.; hb=b*n*(4*q+4*k)*p[4]/(BW*ETA)/1e6; c=sc+hb
        return TL+CW+p[0]*LAT+(c**PP+hb**PP)**(1/PP)
    return F,y,d
sub=lambda d:(np.arange(len(d))%4==0)
F,y,d=pre3('b200_sxm',sub); p=fit(F,y,[57,120,1.165,.0788,4.]); print('trips, tile, causal, clocks/score, io',p.round(4))
for s in SM:
    F,y,d=pre3(s); e=np.log(F(p)/y); rep(s,e); w=(d.window_size>0).values; rep('  window',e[w])
F,y,d=pre3('b200_sxm'); g=((d.num_heads==64)&(d.num_key_value_heads==8)&(d.head_dim==64)&(d.kv_cache_dtype=='bfloat16')).values; e=np.log(F(p)/y); w=(d.window_size>0).values; rep('oss win',e[g&w]); rep('oss full',e[g&~w])
