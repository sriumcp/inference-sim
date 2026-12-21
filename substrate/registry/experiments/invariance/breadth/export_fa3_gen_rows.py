"""Export AISimulate's H200 vLLM FA3 bf16 decode rows (vllm 0.24.0, 0.25.0: 64-token KV pages, as at the
pin) as CSV ver,b,step,hq,hkv,d,window,ms for the Go diagnostic TestFA3DecodeRowsDiagnostic
(the vLLM engine fa3 package, krows_test.go; BLIS_FA3_ROWS=<csv>). Dev rows only."""
import pandas as pd, sys
import os
base=os.path.expanduser('~/.cache/blis-invariance/aisim-src/repo/python/aisimulate/src/aisimulate_core/systems/data/h200_sxm/attention/vllm/')
out=[]
for v in ['0.24.0','0.25.0']:
    df=pd.read_parquet(base+v+'/generation_attention_perf.parquet')
    d=df[(df.kernel_source=='vllm_flash_attn_fa3')&(df.kv_cache_dtype=='bfloat16')&(df.attn_dtype=='bfloat16')]
    d=d.assign(ver=v)
    out.append(d[['ver','batch_size','step','num_heads','num_key_value_heads','head_dim','window_size','latency']])
pd.concat(out).to_csv(sys.argv[1],index=False,header=False)
print(sum(len(x) for x in out))
