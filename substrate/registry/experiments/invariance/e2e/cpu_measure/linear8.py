"""Matrix products on a CPU: 8-bit on the AMX matrix unit where there is one, otherwise PyTorch in the weights' own precision."""
import ctypes
import functools
import os
import subprocess
import tempfile

import torch

SOURCE = os.path.join(os.path.dirname(os.path.abspath(__file__)), 'linear8.cpp')


@functools.cache
def library():
    """The compiled kernel, or None if this machine cannot build or run it."""
    out = os.path.join(tempfile.mkdtemp(prefix='linear8-'), 'linear8.so')
    build = ['g++', '-O3', '-march=sapphirerapids', '-fopenmp', '-shared', '-fPIC', SOURCE, '-o', out]
    try:
        subprocess.run(build, check=True, capture_output=True)
        lib = ctypes.CDLL(out)
    except (OSError, subprocess.CalledProcessError):
        return None
    return lib if lib.linear8_available() else None


def address(t):
    return ctypes.c_void_p(t.data_ptr())


class Linear8:
    """x -> x W^T with W in 8 bits. W has a multiple of 32 rows and a multiple of 64 columns."""

    def __init__(self, weight):
        weight = weight.to(torch.bfloat16).contiguous()
        self.outputs, self.inputs = weight.shape
        assert self.outputs % 32 == 0 and self.inputs % 64 == 0, tuple(weight.shape)
        store = torch.empty(self.outputs * self.inputs + 64, dtype=torch.int8)
        self.q = store[-store.data_ptr() % 64:][:self.outputs * self.inputs]
        self.scale = torch.empty(self.outputs * -(-self.inputs // 256))
        library().linear8_pack(address(weight), ctypes.c_long(self.outputs), ctypes.c_long(self.inputs), address(self.q),
                               address(self.scale), torch.get_num_threads())

    def __call__(self, x):
        x = x.float().contiguous()
        y = torch.empty(len(x), self.outputs)
        library().linear8_multiply(address(x), ctypes.c_long(len(x)), ctypes.c_long(self.inputs), address(self.q), address(self.scale),
                                   ctypes.c_long(self.outputs), address(y), torch.get_num_threads())
        return y


VALUES = torch.tensor([0, .5, 1, 1.5, 2, 3, 4, 6, -0., -.5, -1, -1.5, -2, -3, -4, -6])


def nvfp4_to_half(w, scale):
    """A 4-bit NVFP4 matrix (two values per byte, one 16-bit scale per 16 values) as 16-bit values."""
    rows, columns = w.shape
    if library() is None:
        pairs = torch.stack([VALUES[(w & 15).int()], VALUES[(w >> 4).int()]], -1).view(rows, -1, 16)
        return (pairs * scale.float()[:, :, None]).view(rows, 2 * columns).bfloat16()
    out, w, scale = torch.empty(rows, 2 * columns, dtype=torch.bfloat16), w.contiguous(), scale.contiguous()
    library().nvfp4_decode(address(w), address(scale), ctypes.c_long(rows), ctypes.c_long(columns), address(out))
    return out


def linear(weight, exact=False):
    """A function x -> x W^T: the 8-bit kernel if it fits and exact is not asked for, else PyTorch."""
    if not exact and weight.shape[0] % 32 == 0 and weight.shape[1] % 64 == 0 and library() is not None:
        return Linear8(weight)
    weight = weight.float() if exact else weight
    return lambda x: torch.nn.functional.linear(x.to(weight.dtype), weight).float()
