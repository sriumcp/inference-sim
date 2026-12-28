"""SM clocks of compiled code, from a kernel's nvdisasm listing (nvdisasm -c -hex). No GPU is used.

A warp issues in order, each instruction after the wait count the assembler wrote into it, and an instruction that names a
scoreboard waits until the instruction that set it has finished. chain() is that time for one warp alone; together() is the clocks
one scheduler needs for one of the warps it runs side by side, where instructions of one kind share a unit at the rate the CUDA C++
Best Practices Guide publishes (Table 5, compute capability 10.0). A read of global memory comes from L2 the first time and from L1
after it. Imported by msa_warps.py and fast_topk.py.
"""
import re

RATE = {'F2FP': 16, 'HADD2': 64, 'HFMA2': 64, 'HMUL2': 64, 'PRMT': 64, 'LOP3': 64, 'SHF': 64, 'IMAD': 64, 'MUFU': 16, 'SHFL': 32,
        'I2FP': 64, 'I2F': 64, 'F2F': 64, 'F2I': 16, 'POPC': 16, 'FLO': 16, 'LEA': 64}  # lanes a clock and SM; all others 128
UNIT = {'LDS', 'LDC', 'LDCU', 'LDTM', 'MUFU', 'SHFL', 'S2R', 'S2UR', 'LDSM', 'LDL'}  # results that take a unit's latency
L2, L1, UNIT_CLOCKS = 314., 34., 20.


def kind(text):
    return re.sub(r'^@!?U?P\w+\s+', '', text).split()[0]


def control(word):
    c = word >> 41
    return max(c & 15, 1), (c >> 5) & 7, (c >> 8) & 7, (c >> 11) & 63  # wait count, scoreboards set by result and by reads, waited on


def listing(path, function=0):
    """The instructions (text, control word) of one function of a listing, and where its labels stand among them."""
    text = re.split(r'(?=\n\s*\.section\s+\.text\.)', open(path).read())[1:][function]
    out, labels = [], {}
    for line in text.splitlines():
        if m := re.match(r'\s*\.?(L_x_\d+):', line):
            labels[m[1]] = len(out)
        elif m := re.match(r'\s*/\*([0-9a-f]+)\*/\s+(.*?);\s*/\* 0x([0-9a-f]+) \*/', line):
            out.append([m[2].strip(), None])
        elif (m := re.match(r'\s*/\* 0x([0-9a-f]+) \*/', line)) and out and out[-1][1] is None:
            out[-1][1] = int(m[1], 16)
    return out, labels


def rate(name, unit):
    if unit == 'IMAD' and any(z in name for z in ('MOV', 'IMAD.U32', 'SHL')):
        return 128
    return RATE.get(unit, 128)


def width(name):
    for tag, n in (('.U8', 1), ('.S8', 1), ('.U16', 2), ('.S16', 2), ('.64', 8), ('.128', 16)):
        if tag in name:
            return n
    return 4


def chain(code):
    """Clocks of one warp alone. Four reads of one byte share a line's first read, so one in four comes from L2."""
    t, board, free, reads = 0., [0.] * 6, {}, {}
    for text, word in code:
        name = kind(text)
        unit = name.split('.')[0]
        wait, sets, frees, needs = control(word)
        t = max([t] + [board[b] for b in range(6) if needs >> b & 1])
        if unit in ('MUFU', 'SHFL', 'HADD2', 'HFMA2', 'HMUL2'):
            t = max(t, free.get(unit, 0))
            free[unit] = t + 128. / RATE[unit]
        delay = UNIT_CLOCKS if unit in UNIT else 0.
        if unit == 'LDG':
            w = width(name)
            k = reads[w] = reads.get(w, -1) + 1
            delay = L2 if k % max(4 // w, 1) == 0 else L1
        if sets < 6:
            board[sets] = max(board[sets], t + delay)
        if frees < 6:
            board[frees] = max(board[frees], t)
        t += wait
    return t


def together(code, warps, passes=8):
    """Clocks a scheduler needs for one warp's pass over code when it runs warps of them, passes times each."""
    dec = [(kind(i), kind(i).split('.')[0], control(w)) for i, w in code]
    n = len(dec)
    at, pc = [i * 37. for i in range(warps)], [0] * warps
    board, last, free, issue, marks = [[0.] * 6 for _ in range(warps)], [0.] * warps, {}, 0., []
    while min(pc) < n * passes:
        best = None
        for w in range(warps):
            if pc[w] >= n * passes:
                continue
            name, unit, ctl = dec[pc[w] % n]
            t = max([at[w], issue, free.get(unit, 0)] + [board[w][b] for b in range(6) if ctl[3] >> b & 1])
            if best is None or (t, last[w]) < best[:2]:
                best = (t, last[w], w, name, unit, ctl)
        t, _, w, name, unit, (wait, sets, _, _) = best
        issue, last[w] = t + 1, t
        if (r := rate(name, unit)) < 128:
            free[unit] = t + 128. / r
        delay = L2 if unit == 'LDG' else UNIT_CLOCKS if unit in UNIT else 0.
        if sets < 6:
            board[w][sets] = max(board[w][sets], t + delay)
        at[w] = t + wait
        pc[w] += 1
        if pc[w] % n == 0:
            marks.append(at[w])
    if passes < 3:
        return max(at) / (warps * passes)
    return (max(marks) - sorted(marks)[warps - 1]) / (warps * (passes - 1))
