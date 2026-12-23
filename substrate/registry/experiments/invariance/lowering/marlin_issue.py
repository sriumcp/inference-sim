"""Issued instructions per 16-deep k-slice of vLLM's Marlin MoE kernels (PREREG4 amendment P).

Input: the sm_90 SASS listings of marlin_moe_wna16::Marlin instantiations (ptxas -arch=sm_90 on the
compute_80 PTX of the wheel's _moe_C library, then nvdisasm -c), one file per instantiation, named
<weight>_<template arguments joined by _>.cubin.sass. Output: one line per instantiation.
Usage: python -I marlin_issue.py <listing dir>
"""
import sys,re,glob,os
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cubin_facts as C
rows=[]
for f in glob.glob(os.path.join(sys.argv[1], '*.sass')):
    n=os.path.basename(f)[:-12].split('_'); w=n[0]; k=n[1:]
    thr,tmb,tnb,tkb,m8=[int(x) for x in k[4:9]]
    ins,_=C._sass_ins(open(f).read()); idx=[i for i,x in enumerate(ins) if x[1].startswith('HMMA')]
    # steady state: from the 25% to the 75% mma, scaled -> per k2 block (8 blocks in the unrolled loop)
    nm=len(idx); a,b=idx[nm//8],idx[nm-nm//8]   # drops first and last k2
    body=[x[1] for x in ins[a:b]]; blocks=6.0
    h=C._pipe_hist(body); el=32*blocks
    alu=sum(h.get(p,0) for p in('fp32','fp16x2','imad','int_alu','convert','move','mufu','uniform'))
    rows.append((w,m8,tmb,thr,tnb,tkb,nm,len(body)/blocks,alu/el,(h.get('lds',0)+h.get('ldgsts',0)+h.get('sts',0)+h.get('ldg',0))/blocks,{p:round(v/blocks,1) for p,v in h.items()}))
for r in sorted(rows,key=lambda r:(r[0],-r[1],r[2:6])): print(r[0],'m8' if r[1] else 'm%d'%(16*r[2]),r[3:7],'instr/k2 %.0f alu/elem %.2f mem %.1f'%r[7:10],r[10])
