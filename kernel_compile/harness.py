"""Compile run-time (JIT) Triton kernels for sm_90a without a GPU, through each project's own kernel source.

What it does, per kernel launch described in specs.py:
1. Fetches the source files that define the kernel at the exact repo@commit that ran (raw.githubusercontent.com),
   records their sha256, and extracts the kernel plus everything its body needs (helper @triton.jit functions,
   module constants, imports, recursively across the project's modules) into a standalone module. Autotune
   decorators are removed; their config lists are evaluated from the source and kept, so a spec can compile
   every config or the one the code picks. Heuristics decorators are kept (they are launch logic).
2. Replaces JITFunction.run so that `kernel[grid](...)`, written exactly as the project's launch code writes it,
   runs Triton's own argument binder and specialisation (16-byte divisibility, ==1 constexpr folding) and then
   triton.compile(ASTSource, target=GPUTarget("cuda", 90, 32)) instead of launching.
3. Saves ttgir, ptx, cubin, the ptxas -v log (ptxas re-run with Triton's own flags; the cubin bytes are compared
   with Triton's) and the SASS (cuobjdump -sass), plus a JSON record of the launch.

Tensors are stand-ins with a dtype, shape, strides and a 16-byte-aligned data_ptr: that is all Triton's
specialiser reads. Nothing is launched; no GPU or CUDA driver is needed.
"""
import ast
import hashlib
import importlib
import json
import os
import re
import subprocess
import sys
import traceback
import urllib.request

import triton
from triton.backends.compiler import GPUTarget
from triton.compiler import ASTSource
from triton.compiler.compiler import make_backend
from triton.runtime import jit as tjit

TARGET = GPUTarget("cuda", 90, 32)
OUT = os.environ.get("KC_OUT", os.path.abspath("out"))
WORK = os.environ.get("KC_WORK", os.path.abspath("work"))
SRC_CACHE = os.path.join(WORK, "src")
BUNDLES = os.path.join(WORK, "bundles")
for d in (OUT, SRC_CACHE, BUNDLES):
    os.makedirs(d, exist_ok=True)
sys.path.insert(0, BUNDLES)

REPOS = {
    "vllm": "vllm-project/vllm",
    "sglang": "sgl-project/sglang",
    "trtllm": "NVIDIA/TensorRT-LLM",
}
SOURCES = {}  # "repo@commit:path" -> sha256


# ----------------------------------------------------------------------------------------------- fetch
def fetch(repo, commit, path):
    key = f"{repo}@{commit}:{path}"
    local = os.path.join(SRC_CACHE, repo, commit, path)
    if not os.path.exists(local):
        url = f"https://raw.githubusercontent.com/{REPOS[repo]}/{commit}/{path}"
        os.makedirs(os.path.dirname(local), exist_ok=True)
        with urllib.request.urlopen(url, timeout=60) as r:
            data = r.read()
        with open(local, "wb") as f:
            f.write(data)
    data = open(local, "rb").read()
    SOURCES[key] = hashlib.sha256(data).hexdigest()
    return data.decode()


def exists(repo, commit, path):
    try:
        fetch(repo, commit, path)
        return True
    except Exception:
        return False


# ----------------------------------------------------------------------------------------------- dtypes / tensors
class DType:
    """Stand-in for a torch dtype: Triton's specialiser only uses str(dtype).split('.')[-1] and its hash."""

    def __init__(self, name, itemsize):
        self.name, self.itemsize = name, itemsize

    def __str__(self):
        return "torch." + self.name

    __repr__ = __str__

    def __hash__(self):
        return hash(("kc-dtype", self.name))

    def __eq__(self, o):
        return str(o) == str(self)


bf16, fp16, fp32 = DType("bfloat16", 2), DType("float16", 2), DType("float32", 4)
fp8e4m3, i32, i64, u8, i8 = DType("float8_e4m3fn", 1), DType("int32", 4), DType("int64", 8), DType("uint8", 1), DType("int8", 1)
boolean = DType("bool", 1)


class T:
    """Stand-in tensor: shape, contiguous (or given) strides, dtype, and an aligned data_ptr."""
    _next = 0x7F0000000000

    def __init__(self, shape, dtype, strides=None, ptr=None):
        self.shape = tuple(int(s) for s in shape)
        self.dtype = dtype
        if strides is None:
            st, acc = [], 1
            for s in reversed(self.shape):
                st.append(acc)
                acc *= max(s, 1)
            strides = tuple(reversed(st))
        self._strides = tuple(int(s) for s in strides)
        if ptr is None:
            ptr = T._next
            T._next += 1 << 30
        self._ptr = ptr

    def data_ptr(self):
        return self._ptr

    def stride(self, i=None):
        return self._strides if i is None else self._strides[i]

    def size(self, i=None):
        return self.shape if i is None else self.shape[i]

    @property
    def ndim(self):
        return len(self.shape)

    def dim(self):
        return len(self.shape)

    def numel(self):
        n = 1
        for s in self.shape:
            n *= s
        return n

    def view(self, *shape):
        if len(shape) == 1 and isinstance(shape[0], (tuple, list)):
            shape = tuple(shape[0])
        if -1 in shape:
            known = 1
            for x in shape:
                if x != -1:
                    known *= x
            shape = tuple(self.numel() // known if x == -1 else x for x in shape)
        return T(shape, self.dtype, ptr=self._ptr)

    reshape = view
    is_cuda = True

    @property
    def device(self):
        return _DEV

    def __len__(self):
        return self.shape[0]

    def is_contiguous(self):
        return self._strides == T(self.shape, self.dtype, ptr=0)._strides

    def contiguous(self):
        return self if self.is_contiguous() else T(self.shape, self.dtype)

    def to(self, *a, **k):
        dt = k.get("dtype") or next((x for x in a if isinstance(x, DType) or type(x).__name__ == "dtype"), None)
        return self if dt is None or str(dt) == str(self.dtype) else T(self.shape, dt)

    def new_empty(self, *shape, dtype=None, **k):
        if len(shape) == 1 and isinstance(shape[0], (tuple, list)):
            shape = tuple(shape[0])
        return T(shape, dtype or self.dtype)

    new_zeros = new_empty

    def unsqueeze(self, d):
        d = d % (self.ndim + 1)
        sh = list(self.shape)
        st = list(self._strides)
        sh.insert(d, 1)
        st.insert(d, st[d] * self.shape[d] if d < self.ndim else 1)
        return T(sh, self.dtype, st, ptr=self._ptr)

    def squeeze(self, d=None):
        keep = [i for i in range(self.ndim) if not (self.shape[i] == 1 and (d is None or i == d % self.ndim))]
        return T([self.shape[i] for i in keep], self.dtype, [self._strides[i] for i in keep], ptr=self._ptr)

    def transpose(self, a, b):
        sh, st = list(self.shape), list(self._strides)
        sh[a], sh[b] = sh[b], sh[a]
        st[a], st[b] = st[b], st[a]
        return T(sh, self.dtype, st, ptr=self._ptr)

    def element_size(self):
        return getattr(self.dtype, "itemsize", 2)

    def zero_(self):
        return self

    fill_ = lambda self, *a: self

    def __repr__(self):
        return f"T({self.shape},{self.dtype},{self._strides})"


# ----------------------------------------------------------------------------------------------- bundler
_BUILTINS = set(dir(__import__("builtins")))


def _defined(stmt):
    out = set()
    if isinstance(stmt, (ast.FunctionDef, ast.ClassDef, ast.AsyncFunctionDef)):
        out.add(stmt.name)
    elif isinstance(stmt, (ast.Assign, ast.AnnAssign, ast.AugAssign)):
        tg = stmt.targets if isinstance(stmt, ast.Assign) else [stmt.target]
        for t in tg:
            for n in ast.walk(t):
                if isinstance(n, ast.Name):
                    out.add(n.id)
    elif isinstance(stmt, (ast.Import, ast.ImportFrom)):
        for a in stmt.names:
            out.add((a.asname or a.name).split(".")[0])
    elif isinstance(stmt, (ast.If, ast.Try, ast.With)):
        for field in ("body", "orelse", "finalbody", "handlers"):
            for s in getattr(stmt, field, []) or []:
                if isinstance(s, ast.ExceptHandler):
                    for s2 in s.body:
                        out |= _defined(s2)
                else:
                    out |= _defined(s)
    return out


def _loaded(node):
    return {n.id for n in ast.walk(node) if isinstance(n, ast.Name) and isinstance(n.ctx, ast.Load)}


def _is_autotune(dec):
    f = dec.func if isinstance(dec, ast.Call) else dec
    return isinstance(f, ast.Attribute) and f.attr == "autotune" or isinstance(f, ast.Name) and f.id == "autotune"


class Src(str):
    """An override given as Python source, evaluated inside the bundle (may use __kc__, the harness module)."""


class Unused:
    """Stands for a project name the kernel launch does not reach. Calling it is an error; attributes chain."""

    def __init__(self, name):
        self._n = name

    def __call__(self, *a, **k):
        raise RuntimeError("kc: reached a stubbed name: " + self._n)

    def __getattr__(self, k):
        if k.startswith("__"):
            raise AttributeError(k)
        return Unused(self._n + "." + k)

    def __getitem__(self, k):
        return self

    def __or__(self, o):
        return self

    __ror__ = __or__

    def __bool__(self):
        raise RuntimeError("kc: truth value of a stubbed name: " + self._n)

    def __repr__(self):
        return "Unused(%s)" % self._n


def unused(name):
    return Unused(name)


PROJECT_ROOTS = ("vllm", "sglang", "tensorrt_llm", "sgl_kernel", "flashinfer", "deep_gemm", "aiter")


class Bundler:
    """Extract named top-level objects of a project file, and what they need, into a standalone module.

    follow: module-name prefixes whose files are fetched and bundled when a needed name is imported from them.
    Names imported from other project modules become Unused stubs unless overridden.
    overrides: {name: value or Src(expr)} set in every bundled module after every statement (device queries,
    platform flags, env knobs: the values the GPU run had)."""

    def __init__(self, repo, commit, overrides=None, follow=(), pkg_roots=None):
        self.repo, self.commit = repo, commit
        self.overrides = dict(overrides or {})
        self.follow = tuple(follow)
        self.pkg_roots = pkg_roots or {"vllm": "", "sglang": "python/", "tensorrt_llm": ""}
        self.done = {}
        self.files = []

    def _abs(self, modname, cur_path, level):
        if not level:
            return modname
        root = self.pkg_roots.get(cur_path.split("/")[0], None)
        rel = cur_path[len(self.pkg_roots.get("sglang", "")):] if cur_path.startswith("python/") else cur_path
        parts = os.path.dirname(rel).split("/")
        if level > 1:
            parts = parts[:-(level - 1)]
        return ".".join(parts + ([modname] if modname else []))

    def mod_path(self, absmod):
        root = absmod.split(".")[0]
        if root not in self.pkg_roots:
            return None
        p = self.pkg_roots[root] + absmod.replace(".", "/")
        for c in (p + ".py", p + "/__init__.py"):
            if exists(self.repo, self.commit, c):
                return c
        return None

    def _ovr_fn(self):
        body = ["def __kc_ovr__():", "    g = globals()"]
        for k, v in self.overrides.items():
            body.append("    g[%r] = %s" % (k, str(v) if isinstance(v, Src) else repr(v)))
        return "\n".join(body) + "\n__kc_ovr__()\n"

    def bundle(self, path, names):
        """Write a module holding `names` from repo file `path` and what they need; return its import name."""
        src = fetch(self.repo, self.commit, path)
        tree = ast.parse(src)
        lines = src.splitlines(keepends=True)
        stmts = tree.body
        defs = [(_defined(s), s) for s in stmts]
        need, todo, keep = set(), list(names), set()
        while todo:
            n = todo.pop()
            if n in need:
                continue
            need.add(n)
            if n in self.overrides:
                continue
            for i, (d, s) in enumerate(defs):
                if n in d:
                    keep.add(i)
                    if not isinstance(s, (ast.Import, ast.ImportFrom)):
                        todo.extend(_loaded(s) - d)
        mname = "kcb_" + hashlib.sha1(f"{self.repo}{self.commit}{path}{sorted(need)}".encode()).hexdigest()[:12]
        if mname in self.done:
            return mname
        self.files.append(path)
        out = []
        if any(isinstance(s, ast.ImportFrom) and s.module == "__future__" for s in stmts):
            out.append("from __future__ import annotations\n")
        out.append("# bundled from %s@%s:%s for %s\n" % (self.repo, self.commit, path, sorted(names)))
        out.append("import triton\nimport triton.language as tl\nimport harness as __kc__\n__AUTOTUNE__ = {}\n")
        out.append(self._ovr_fn())
        for i, (d, s) in enumerate(defs):
            if i not in keep:
                continue
            if isinstance(s, ast.ImportFrom) and s.module == "__future__":
                continue
            out.append(self._emit(path, s, d & need, lines))
            out.append("__kc_ovr__()\n")
        with open(os.path.join(BUNDLES, mname + ".py"), "w") as f:
            f.write("".join(out))
        self.done[mname] = path
        return mname

    def _guard(self, code, what):
        body = "".join("    " + ln if ln.strip() else ln for ln in code.splitlines(keepends=True))
        return ("try:\n" + body + ("\n" if not body.endswith("\n") else "") +
                "except Exception as _e:\n    print('kc-bundle: skipped %s:', repr(_e))\n" % what.replace("'", ""))

    def _emit(self, path, s, names, lines):
        if isinstance(s, ast.ImportFrom):
            mod = s.module or ""
            if s.level == 0 and mod.startswith("triton"):
                return ast.unparse(s) + "\n"
            absmod = self._abs(mod, path, s.level)
            root = absmod.split(".")[0]
            if root in PROJECT_ROOTS:
                parts = []
                if absmod.endswith("triton_utils"):
                    for a in s.names:
                        if a.name in ("tl", "triton"):
                            parts.append("%s = %s\n" % (a.asname or a.name, "tl" if a.name == "tl" else "triton"))
                    return "".join(parts)
                want = [a for a in s.names if (a.asname or a.name) in names and (a.asname or a.name) not in self.overrides]
                if not want:
                    return ""
                sub = self.mod_path(absmod) if absmod.startswith(self.follow) and self.follow else None
                if sub is not None:
                    m = self.bundle(sub, [a.name for a in want])
                    return "from %s import %s\n" % (m, ", ".join(a.name + (" as " + a.asname if a.asname else "")
                                                               for a in want))
                return "".join("%s = __kc__.unused(%r)\n" % (a.asname or a.name, absmod + "." + a.name) for a in want)
            return self._guard(ast.unparse(s), ast.unparse(s))
        if isinstance(s, ast.Import):
            parts = []
            for a in s.names:
                if a.name.startswith("triton"):
                    parts.append(ast.unparse(ast.Import(names=[a])) + "\n")
                elif a.name.split(".")[0] in PROJECT_ROOTS:
                    nm = a.asname or a.name.split(".")[0]
                    if nm not in self.overrides:
                        parts.append("%s = __kc__.unused(%r)\n" % (nm, a.name))
                else:
                    parts.append(self._guard(ast.unparse(ast.Import(names=[a])), a.name))
            return "".join(parts)
        if isinstance(s, (ast.FunctionDef, ast.AsyncFunctionDef)):
            tune = next((dec for dec in s.decorator_list if _is_autotune(dec)), None)
            decs = ["@" + ast.unparse(dec) for dec in s.decorator_list if not _is_autotune(dec)]
            body = "".join(lines[s.lineno - 1:s.end_lineno])
            code = "\n".join(decs) + ("\n" if decs else "") + body
            if tune is not None:
                kw = {k.arg: k.value for k in tune.keywords if k.arg}
                cfgs = kw.get("configs") or (tune.args[0] if tune.args else None)
                key = kw.get("key")
                code += ("\ntry:\n    __AUTOTUNE__[%r] = dict(configs=%s, key=%s, src=%r)\n"
                         "    %s = __kc__.AllConfigs(%s, __AUTOTUNE__[%r]['configs'], %r)\nexcept Exception as _e:\n"
                         "    print('kc-bundle: autotune configs not evaluated for %s:', repr(_e))\n") % (
                            s.name, ast.unparse(cfgs) if cfgs is not None else "None",
                            ast.unparse(key) if key is not None else "None", ast.unparse(tune),
                            s.name, s.name, s.name, s.name, s.name)
            return code + "\n"
        seg = "".join(lines[s.lineno - 1:s.end_lineno])
        return self._guard(seg, "stmt@%d" % s.lineno)

    def load(self, path, names):
        m = self.bundle(path, names)
        importlib.invalidate_caches()
        return sys.modules[m] if m in sys.modules else importlib.import_module(m)


# ----------------------------------------------------------------------------------------------- compile-instead-of-launch
_BACKEND = make_backend(TARGET)
CURRENT = {"label": None, "meta": {}}
RESULTS = []
SEEN_LABELS = set()


def _tool(name):
    from triton import knobs
    t = getattr(knobs.nvidia, name, None)
    p = getattr(t, "path", None) if t is not None else None
    if p and os.path.exists(p):
        return p
    base = os.path.join(os.path.dirname(triton.__file__), "backends", "nvidia", "bin", name)
    return base if os.path.exists(base) else name


def _compile_run(self, *args, grid=None, warmup=False, **kwargs):
    from triton import knobs
    kwargs["debug"] = kwargs.get("debug", self.debug) or knobs.runtime.debug
    if hasattr(knobs.compilation, "instrumentation_mode"):
        kwargs["instrumentation_mode"] = knobs.compilation.instrumentation_mode
    binder = tjit.create_function_from_signature(self.signature, self.params, _BACKEND)
    bound_args, specialization, options = binder(*args, **kwargs)
    options, signature, constexprs, attrs = self._pack_args(_BACKEND, kwargs, bound_args, specialization, options)
    src = ASTSource(self, signature, constexprs, attrs)
    kname = getattr(self, "__name__", None) or self.fn.__name__
    label = CURRENT["label"] or kname
    if label in SEEN_LABELS:  # several kernels launched under one label (a host function's chain): one dir each
        label = label + "/" + kname
        n = 2
        while label in SEEN_LABELS:
            label = re.sub(r"#\d+$", "", label) + "#%d" % n
            n += 1
    SEEN_LABELS.add(label)
    rec = dict(label=label, kernel=kname, meta=dict(CURRENT["meta"]), triton=triton.__version__,
               signature={k: str(v) for k, v in signature.items()},
               constexprs={str(k): repr(v) for k, v in constexprs.items()},
               attrs={str(k): v for k, v in attrs.items()},
               options={k: (v if isinstance(v, (int, float, str, bool, type(None))) else repr(v))
                        for k, v in options.__dict__.items()})
    try:
        if callable(grid):
            try:
                g = grid(bound_args)
                rec["grid"] = [int(x) for x in g]
            except Exception as e:  # grid lambdas may read tensor attributes the stand-ins lack
                rec["grid_error"] = repr(e)
        elif grid is not None:
            rec["grid"] = [int(x) for x in grid]
        k = triton.compile(src, target=TARGET, options=options.__dict__)
        _save(k, rec)
    except Exception as e:
        rec["error"] = "".join(traceback.format_exception_only(type(e), e))[-4000:]
        print("COMPILE FAILED", label, rec["error"], file=sys.stderr)
    RESULTS.append(rec)
    return None


def _save(k, rec):
    label = re.sub(r"[^A-Za-z0-9_.=-]+", "_", rec["label"])
    d = os.path.join(OUT, label)
    os.makedirs(d, exist_ok=True)
    asm = k.asm
    for ext in ("ttgir", "ptx"):
        if ext in asm:
            with open(os.path.join(d, "kernel." + ext), "w") as f:
                f.write(asm[ext])
    cub = asm["cubin"]
    with open(os.path.join(d, "kernel.cubin"), "wb") as f:
        f.write(cub)
    rec["cubin_sha256"] = hashlib.sha256(cub).hexdigest()
    md = k.metadata
    md = md._asdict() if hasattr(md, "_asdict") else dict(md.__dict__)
    rec["metadata"] = {kk: (vv if isinstance(vv, (int, float, str, bool, type(None), list)) else repr(vv))
                       for kk, vv in md.items()}
    # ptxas -v with Triton's own flags (third_party/nvidia/backend/compiler.py make_cubin)
    arch = "sm_90a"
    ptx = os.path.join(d, "kernel.ptx")
    redo = os.path.join(d, "ptxas_rerun.cubin")
    fmad = [] if rec["options"].get("enable_fp_fusion", True) else ["--fmad=false"]
    extra = (rec["options"].get("ptx_options") or "").split() if isinstance(rec["options"].get("ptx_options"), str) else []
    cmd = [_tool("ptxas"), "-lineinfo", *fmad, "-v", *extra, f"--gpu-name={arch}", ptx, "-o", redo]
    p = subprocess.run(cmd, capture_output=True, text=True)
    with open(os.path.join(d, "ptxas_v.log"), "w") as f:
        f.write(" ".join(os.path.basename(c) if i == 0 else c for i, c in enumerate(cmd)) + "\n" + p.stdout + p.stderr)
    if os.path.exists(redo):
        rec["ptxas_rerun_identical"] = hashlib.sha256(open(redo, "rb").read()).hexdigest() == rec["cubin_sha256"]
        os.remove(redo)
    s = subprocess.run([_tool("cuobjdump"), "-sass", os.path.join(d, "kernel.cubin")], capture_output=True, text=True)
    with open(os.path.join(d, "kernel.sass"), "w") as f:
        f.write(s.stdout if s.returncode == 0 else ("cuobjdump failed: " + s.stderr))
    with open(os.path.join(d, "launch.json"), "w") as f:
        json.dump(rec, f, indent=1, default=str)


def install():
    tjit.JITFunction.run = _compile_run


class label:
    def __init__(self, name, **meta):
        self.name, self.meta = name, meta

    def __enter__(self):
        CURRENT["label"], CURRENT["meta"] = self.name, self.meta

    def __exit__(self, *a):
        CURRENT["label"], CURRENT["meta"] = None, {}


def configs_of(mod, fname):
    """Autotune configs evaluated from the kernel's own decorator: list of dicts of launch kwargs."""
    at = getattr(mod, "__AUTOTUNE__", {}).get(fname)
    if not at or at.get("configs") is None:
        return None
    out = []
    for c in at["configs"]:
        kw = dict(c.kwargs)
        for opt in ("num_warps", "num_stages", "num_ctas", "maxnreg"):
            v = getattr(c, opt, None)
            if v is not None:
                kw[opt] = v
        out.append(kw)
    return out


def write_index(group):
    with open(os.path.join(OUT, f"index-{group}.json"), "w") as f:
        json.dump(dict(group=group, triton=triton.__version__, sources=SOURCES, launches=RESULTS), f, indent=1,
                  default=str)


# ----------------------------------------------------------------------------------------------- run-time stand-ins
_DT = {"float32": fp32, "float": fp32, "bfloat16": bf16, "float16": fp16, "half": fp16, "int32": i32, "int": i32,
       "int64": i64, "long": i64, "float8_e4m3fn": fp8e4m3, "uint8": u8, "int8": i8, "bool": boolean}


class _Device:
    type, index = "cuda", 0

    def __eq__(self, o):
        return isinstance(o, _Device) or str(o) in ("cuda", "cuda:0")

    def __hash__(self):
        return 0

    def __str__(self):
        return "cuda:0"


_DEV = _Device()


class _Ctx:
    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


class _Cuda:
    def device(self, *a, **k):
        return _Ctx()

    def get_device_capability(self, *a):
        return (9, 0)

    def current_device(self):
        return 0

    def get_device_name(self, *a):
        return "NVIDIA H200"

    def is_available(self):
        return True

    def __getattr__(self, k):
        return Unused("torch.cuda." + k)


class TorchShim:
    """`torch` inside a bundle: allocations return stand-in tensors; dtypes are stand-ins; anything else is the
    real torch (CPU wheel) when installed."""

    def __init__(self):
        try:
            import torch as _t
        except Exception:
            _t = None
        self._t = _t

    cuda = _Cuda()

    def __getattr__(self, k):
        if k in _DT:
            return _DT[k]
        if self._t is None:
            return Unused("torch." + k)
        return getattr(self._t, k)

    @staticmethod
    def _shape(shape):
        return tuple(shape[0]) if len(shape) == 1 and isinstance(shape[0], (tuple, list)) else tuple(shape)

    def empty(self, *shape, dtype=None, **k):
        return T(self._shape(shape), dtype or fp32)

    zeros = ones = empty

    def full(self, shape, value=None, dtype=None, fill_value=None, **k):
        return T(tuple(shape), dtype or fp32)

    def empty_like(self, x, dtype=None, **k):
        return T(x.shape, dtype or x.dtype)

    zeros_like = ones_like = empty_like

    def empty_strided(self, shape, strides, dtype=None, **k):
        return T(shape, dtype or fp32, strides)


class AllConfigs:
    """Replaces an autotuned kernel: kernel[grid](...) compiles every config of the kernel's own autotune list."""

    def __init__(self, fn, configs, name):
        self.fn, self.configs, self.name = fn, configs, name

    def __getitem__(self, grid):
        def call(*a, **kw):
            base, meta = CURRENT["label"], dict(CURRENT["meta"])
            for i, c in enumerate(self.configs):
                ck = dict(c.kwargs)
                for opt in ("num_warps", "num_stages", "num_ctas", "maxnreg"):
                    v = getattr(c, opt, None)
                    if v is not None:
                        ck[opt] = v
                CURRENT["label"] = "%s/%s/cfg%d" % (base or self.name, self.name, i)
                CURRENT["meta"] = dict(meta, autotune_config=ck, autotune_index=i, autotune_count=len(self.configs))
                try:
                    self.fn[grid](*a, **{**kw, **ck})
                finally:
                    CURRENT["label"], CURRENT["meta"] = base, meta
        return call

class _EnvVar:
    def get(self, *a):
        return False

    def __bool__(self):
        return False


class Env:
    """Environment / server-args stand-in: given fields as set; anything else is an unset knob (False)."""

    def __init__(self, **kw):
        self.__dict__.update(kw)

    def __getattr__(self, k):
        if k.startswith("__"):
            raise AttributeError(k)
        return _EnvVar()


class _Cap(tuple):
    def to_int(self):
        return self[0] * 10 + self[1]

    major = property(lambda s: s[0])
    minor = property(lambda s: s[1])


class Platform:
    """H200 (sm_90, CUDA) as vllm.platforms.current_platform reports it."""
    device_name = "cuda"

    def is_cuda(self):
        return True

    def is_cuda_alike(self):
        return True

    def is_rocm(self):
        return False

    def is_xpu(self):
        return False

    def is_cpu(self):
        return False

    def get_device_capability(self, *a):
        return _Cap((9, 0))

    def is_device_capability(self, c, *a):
        return (c.to_int() if hasattr(c, "to_int") else (c[0] * 10 + c[1] if isinstance(c, tuple) else c)) == 90

    def is_device_capability_family(self, c, *a):
        return (c // 10 if isinstance(c, int) else c[0]) == 9

    def has_device_capability(self, c, *a):
        return (c.to_int() if hasattr(c, "to_int") else (c[0] * 10 + c[1] if isinstance(c, tuple) else c)) <= 90

    def is_arch_support_pdl(self):
        return True

    def fp8_dtype(self):
        return fp8e4m3


class Logger:
    def __getattr__(self, k):
        return lambda *a, **kw: None
