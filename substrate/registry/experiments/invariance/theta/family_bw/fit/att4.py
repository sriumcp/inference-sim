"""TRT-LLM decode attention on Blackwell: the heads' waves overlap the cache read, composed with theta's p as every kernel is. Fitted on
B200 rows only (AISimulate, vllm 0.25.0 generation_attention_perf, commit 8ae6b658), at the bandwidth and clock BLIS prices them with."""
import io,contextlib,sys,warnings; warnings.filterwarnings('ignore'); sys.path.insert(0,'/tmp/w/x')
with contextlib.redirect_stdout(io.StringIO()): from att3 import *
ETA,LAT,P,BWS={'':0}.get('',.980193613),.158573,1.653744,{'b200_sxm':7.7,'b300_sxm':7.7,'gb200':8.,'gb300':8.}
ETA=.980193613; CLK=75e12/(148*256)
def D(s): F,y,d=dec(s); return X(d,s),y,d
def F(x,s,add=False):
    f8=x['w']==1; S=x['S']
    def f(p):
        B=x['by']*np.where(f8,p[3],p[2])/(BWS[s]*ETA)/1e6; A=x['b']*(p[1]*x['k']+p[4]*x['q'])/S/CLK*1e6
        return TL+CW+p[0]*LAT+(A+B if add else (A**P+B**P)**(1/P))
    return f
R={s:D(s) for s in BWS}; x,y,d=R['b200_sxm']; p=fit(F(x,'b200_sxm'),y,[40,2000,1.1,1.2,50]); print('trips, clocks per KV-head wave, reads bf16, fp8, clocks per query-head wave',p.round(3))
old=[40.1,5.54*LAT*1e-6*CLK,1.101,1.178,.177*LAT*1e-6*CLK]
for s in BWS:
    x,y,d=R[s]; g=((d.batch_size>=4)&(d.batch_size<=64)&(d.ctx>=512)&(d.ctx<=12000)).values
    for n,e in(('shipped',np.log(F(x,s,True)(old)/y)),('new',np.log(F(x,s)(p)/y))): print(' %-9s %-8s n=%d median %.1f p90 %.1f bias %+.1f | 4-64 requests, 512-12000 tokens: %.1f bias %+.1f'%(s,n,len(e),100*np.median(abs(e)),100*np.percentile(abs(e),90),100*np.median(e),100*np.median(abs(e[g])),100*np.median(e[g])))
