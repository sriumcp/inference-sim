"""sm_90 code of triton_kernels v3.5.1's Hopper MXFP4 k-loop (_matmul_ogs.py:262-346, the HOPPER_VALUE path).
Every launch argument is marked a multiple of 16, as triton_kernels' own launches of gpt-oss (hidden 2880, inter 5760) make them.
usage: python triton_ogs_kloop.py <site dir with triton 3.5> <triton_kernels dir> <out dir>"""
import sys
sys.path.insert(0,sys.argv[1]); sys.path.insert(0,sys.argv[2])
import triton, triton.language as tl
from triton_kernels.tensor_details.layout_details.hopper_value import mxfp4_to_bf16_triton
from triton_kernels.tensor_details.layout_details.hopper_scale import unswizzle_mxfp4_scale_hopper
from triton.backends.compiler import GPUTarget
from triton.compiler import ASTSource
@triton.jit
def kern(X, W, S, Y, G, K, sx, sw, ss, sy, BM: tl.constexpr, BN: tl.constexpr, BK: tl.constexpr):
    pid=tl.program_id(0)
    om=tl.load(G+pid*BM+tl.arange(0,BM)); on=tl.arange(0,BN); ok=tl.arange(0,BK)
    XP=X+om[:,None]*sx+ok[None,:]
    WP=W+tl.arange(0,2*BK)[:,None]+tl.arange(0,BN//4)[None,:]*sw
    SP=S+tl.arange(0,BK)[None,:]+tl.arange(0,BN//32)[:,None]*ss
    acc=tl.zeros((BM,BN),dtype=tl.float32)
    for k in range(K,0,-BK):
        x=tl.load(XP,mask=(ok<k)[None,:],other=0.0)
        w=tl.load(WP)
        s=unswizzle_mxfp4_scale_hopper(tl.load(SP),mx_axis=1,num_warps=tl.extra.cuda.num_warps())
        w=mxfp4_to_bf16_triton(w.trans(),s,1)
        acc=tl.dot(w,x.trans(),acc.trans()).trans()
        XP+=BK; WP+=2*BK; SP+=BK
    tl.store(Y+om[:,None]*sy+on[None,:],acc.to(tl.bfloat16))
sig={'X':'*bf16','W':'*u8','S':'*u8','Y':'*bf16','G':'*i32','K':'i32','sx':'i32','sw':'i32','ss':'i32','sy':'i32'}
for BM in(16,32,64,128):
    r=triton.compile(ASTSource(fn=kern,signature={**sig,'BM':'constexpr','BN':'constexpr','BK':'constexpr'},constexprs={'BM':BM,'BN':256,'BK':128},attrs={(i,):[['tt.divisibility',16]] for i in (0,1,2,3,4,5,6,7,8,9)}),target=GPUTarget('cuda',90,32),options={'num_warps':8,'num_stages':3})
    open(sys.argv[3]+'/%d.cubin'%BM,'wb').write(r.asm['cubin']); print(BM,r.asm['ptx'].count('wgmma.mma'),r.asm['ptx'].count(' mma.sync'))
