"""The latent-attention decode rows and the one-form prediction the other mla_*.py scripts share. AIS_DATA names AISimulate's systems/data directory (commit 8ae6b658)."""
import os
import pandas as pd,numpy as np,sys
D=os.path.join(os.environ['AIS_DATA'],'')
ETA=.980193613; LAT=.158573; P=1.653744; BW={'b200_sxm':7.7,'b300_sxm':7.7,'gb200':8.,'gb300':8.}; SM={'b200_sxm':148,'b300_sxm':148,'gb200':152,'gb300':152}
CLK=75e12/(148*256)
def rows(s,fr,v):
    d=pd.read_parquet(D+f'{s}/mla/{fr}/{v}/generation_mla_perf.parquet')
    d=d.groupby(['kv_cache_dtype','num_heads','batch_size','step']).latency.agg(['median','min','max','size']).reset_index(); d['us']=d['median']*1e3
    d['k']=d.step+1; return d
def pred(d,s,p,dims=576):
    f8=d.kv_cache_dtype=='fp8'; r=np.where(f8,p[4]*1,p[3]*2)
    by=d.batch_size*d.k*dims*r
    B=by/(BW[s]*ETA)/1e6; A=d.batch_size*(p[1]+p[2]*d.num_heads)/SM[s]/CLK*1e6
    return p[0]+(A**P+B**P)**(1/P)
if __name__=='__main__':
    import glob
    from scipy.optimize import least_squares
    base=None
    for s,fr,v in [('b200_sxm','trtllm','1.3.0rc29'),('b200_sxm','sglang','0.5.21'),('b300_sxm','sglang','0.5.21'),('gb200','sglang','0.5.21'),('gb300','sglang','0.5.21')]:
        try: d=rows(s,fr,v)
        except Exception as e: print(s,fr,str(e)[:80]); continue
        for nm,p in (('gqa transfer',[2.3+40.1*LAT,2196,56.3,1.072,1.162]),('fit',base)):
            if p is None:
                f=lambda q:np.log(pred(d,s,q)/d.us); p=least_squares(f,[8,2196,100,1.07,1.16],loss='soft_l1',f_scale=.1,x_scale=[8,2000,100,1,1]).x; base=p; print(p.round(3))
            e=np.log(pred(d,s,p)/d.us); print(s,fr,nm,len(d),'med %.1f p90 %.1f bias %+.1f'%(100*e.abs().median(),100*e.abs().quantile(.9),100*e.median()))
        if s=='b200_sxm':
            d['e']=100*np.log(pred(d,s,base)/d.us); print(d.pivot_table(index='num_heads',columns='batch_size',values='e',aggfunc='median').round(0).to_string()); print(d.pivot_table(index='k',columns='batch_size',values='e',aggfunc='median').round(0).to_string())
    print(rows('b200_sxm','sglang','0.5.21').query("num_heads in(1,8,16,128) and batch_size in(1,16,256) and k in (1024,8192) and kv_cache_dtype=='bfloat16'")[['num_heads','batch_size','k','us','min','max','size']].to_string())
