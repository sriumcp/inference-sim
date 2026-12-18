import gzip,re,csv,sys
base=sys.argv[1]
rows=[]
# --- Source 1: accelsim-llm-perf-power simulator stdout (NVBit trace of vLLM Qwen2.5-0.5B layer 12 on H100 PCIe)
src1="github.com/DGK1105/accelsim-llm-perf-power@a3d9ae3 results/qwen25-0.5b__layer12-fixed/simulator_stdout.txt.gz (MIT)"
txt=gzip.open(base+"/accelsim_llm_perf_power/repo/results/qwen25-0.5b__layer12-fixed/simulator_stdout.txt.gz","rt",errors="replace").read()
seq=[]
for m in re.finditer(r"-grid dim = \((\d+),(\d+),(\d+)\)\s*\n-block dim = \((\d+),(\d+),(\d+)\)[^\0]*?launching kernel name: (\S+)",txt):
    seq.append((m.group(7),tuple(map(int,m.group(1,2,3))),tuple(map(int,m.group(4,5,6)))))
# dedupe: stdout may print each kernel once; keep order
print("kernels parsed",len(seq),file=sys.stderr)
# Qwen2.5-0.5B (config.json): hidden 896, intermediate 4864, 14 heads, 2 kv heads, head_dim 64
roles=[("qkv_proj",1152,896,"bias"),("o_proj",896,896,""),("gate_up_proj",9728,896,""),("down_proj",896,4864,"")]
pas=-1; gi=0; M=None
for name,grid,block in seq:
    if "fused_add_rms_norm" in name and (gi==0 or gi==4):
        if gi==4 or pas==-1:
            pas+=1; gi=0; M=grid[0]
    if name.startswith("nvjet"):
        role,N,K,_=roles[gi]; gi+=1
        rows.append(dict(source=src1,gpu="NVIDIA H100 PCIe",cuda_or_torch="vLLM 0.27.1; torch 2.13.0+cu130 (cuBLAS 13.0.x bundled, exact build not recorded)",
            dtype="bf16 in/out, fp32 acc (inferred from model dtype)",layout="TNT (from kernel name); torch F.linear y=x@W^T",
            M=M,N=N,K=K,op=f"Qwen2.5-0.5B layer12 {role} pass{pas} ({'prefill' if pas==0 else 'decode'})",
            kernel=name,grid="x".join(map(str,grid)),block="x".join(map(str,block)),kernel_time_us="",
            shape_provenance="M = grid.x of the preceding vllm fused_add_rms_norm launch (one CTA per token); N,K from model config + GEMM role order in the README table",
            notes="NVBit trace on real H100; times are simulated cycles, not recorded here"))
    if "splitKreduce" in name:
        r=dict(rows[-1]); r["kernel"]=name; r["grid"]="x".join(map(str,grid)); r["block"]="x".join(map(str,block)); r["notes"]="split-K reduction kernel following the GEMM above"; rows.append(r)
# --- Source 2: NVIDIA/TensorRT issue #4955 (cuBLASLt column, Nsight Systems kernel time, mean of 440 kernels)
src2="github.com/NVIDIA/TensorRT/issues/4955 (issue text, 2026-11-25; GitHub ToS, no explicit licence)"
t2=[(1224,2048,2560,19.12,"nvjet_sm90_tst 256x96"),(1224,2048,2048,16.12,"nvjet_sm90_tst 128x160"),(1224,2048,32768,271.82,"nvjet_sm90_tst 192x208"),
    (1224,16384,2048,127.55,"nvjet_sm90_tst 128x160"),(50,1024,2560,4.59,"nvjet_sm90_tst 32x64"),(50,2048,1024,5.46,"nvjet_sm90_tst 24x64"),
    (50,1024,8192,10.75,"nvjet_sm90_tst 64x56"),(50,4096,1024,"7.27 (+1.85 reduce)","nvjet_sm90_tst split-K + splitKreduce")]
for M,K,N,t,k in t2:
    rows.append(dict(source=src2,gpu="NVIDIA H100 96GB (sm_90; reporter's wording)",cuda_or_torch="PyTorch 2.15.0+cu132 (cuBLASLt 13.x bundled, exact build not recorded)",
        dtype="bf16",layout="torch nn.Linear (y=x@W^T, TN in cuBLAS terms)",M=M,N=N,K=K,op="nn.Linear bias=False",kernel=k+" [abbreviated by reporter]",grid="",block="",
        kernel_time_us=t,shape_provenance="stated in issue (M x K x N)",notes="random weights; nsys kernel time mean over 440 kernels; full kernel names not given"))
# --- Source 3: hardware_rounding_error_predictor writeup
src3="github.com/NaciCankaya/hardware_rounding_error_predictor@2d5a644 gpu_rounding_prediction_writeup.md (Apache-2.0)"
rows.append(dict(source=src3,gpu="NVIDIA H100 (SKU not stated)",cuda_or_torch="not recorded",dtype="bf16",layout="TNT (kernel name); F.linear",
    M=100,N=2560,K=9728,op="Qwen3-4B layer20 down_proj, seq=100",kernel="nvjet_sm90_tst_64x104_64x10_4x1_v_bz_splitK_TNT",grid="",block="",kernel_time_us="",
    shape_provenance="stated in writeup",notes="cublasLtMatmulAlgoGetHeuristic top-1: split_k=3, reduction WORKSPACE_OUTTYPE; other 7 Qwen3-4B FFN shapes (M=100..4000) reported split_k=1 without kernel names"))
cols=["source","gpu","cuda_or_torch","dtype","layout","M","N","K","op","kernel","grid","block","kernel_time_us","shape_provenance","notes"]
with open(base+"/cublas_kernel_pairs.csv","w",newline="") as f:
    w=csv.DictWriter(f,fieldnames=cols); w.writeheader(); [w.writerow(r) for r in rows]
print(len(rows))
