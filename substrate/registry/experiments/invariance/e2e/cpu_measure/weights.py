"""Published model weights, read tensor by tensor from a local folder or straight from the Hugging Face hub, and turned into numbers."""
import concurrent.futures as cf
import json
import os
import struct
import threading
import time
import urllib.parse

import numpy as np
import requests
import torch
import urllib3

from linear8 import nvfp4_to_half

HUB = 'https://huggingface.co/'
TYPES = {'BF16': torch.bfloat16, 'F32': torch.float32, 'F16': torch.float16, 'F8_E4M3': torch.float8_e4m3fn, 'U8': torch.uint8, 'I64': torch.int64}
NEAR = 1 << 18  # tensors closer than this in a file share one request
PART = 1 << 25  # longer requests are split into parts of this size
PATIENCE = 2.5  # seconds before a slow request is sent a second time


class Source:
    """Byte ranges of the files of a repository (or of a local folder). Counts the bytes it hands out."""

    def __init__(self, repository, folder):
        """repository: a hub name, or None to read local files. folder: holds config.json, tokenizer.json and the index."""
        self.repository, self.folder, self.bytes = repository, folder, 0
        self.lock, self.locks, self.address = threading.Lock(), {}, {}
        self.parts, self.local = cf.ThreadPoolExecutor(64), threading.local()
        self.where = json.load(open(os.path.join(folder, 'model.safetensors.index.json')))['weight_map']
        self.headers = {}
        with cf.ThreadPoolExecutor(8) as pool:
            for name, value in zip(files := sorted(set(self.where.values())), pool.map(self.read_header, files)):
                self.headers[name] = value
        for f in files:  # an index may leave out the scales of quantized tensors
            for key in self.headers[f][1]:
                if key != '__metadata__':
                    self.where.setdefault(key, f)

    def session(self):
        """One connection per thread, kept open: a new one for every tensor costs a handshake and a slow start each time."""
        if not hasattr(self.local, 'session'):
            self.local.session = requests.Session()
            self.local.session.headers['User-Agent'] = 'python'
        return self.local.session

    def signed(self, name, renew):
        """The hub answers with a signed address for each file. Asking once per file, not once per tensor, avoids its rate limit."""
        with self.lock:
            lock = self.locks.setdefault(name, threading.Lock())
        with lock:
            if renew or name not in self.address or time.time() - self.address[name][1] > 1800:
                url = f'{HUB}{self.repository}/resolve/main/{name}'
                answer = self.session().get(url, headers={'Range': 'bytes=0-0'}, timeout=60, allow_redirects=False)
                answer.raise_for_status()
                self.address[name] = urllib.parse.urljoin(url, answer.headers.get('Location', url)), time.time()
            return self.address[name][0]

    def range(self, name, start, end):
        with self.lock:
            self.bytes += end - start
        if self.repository is None:
            with open(os.path.join(self.folder, name), 'rb') as f:
                f.seek(start)
                return f.read(end - start)
        if end - start <= 2 * PART:
            return self.first(name, start, end)
        asked = [self.parts.submit(self.fetch, name, a, min(a + PART, end)) for a in range(start, end, PART)]
        return b''.join(self.first(name, a, min(a + PART, end), f) for a, f in zip(range(start, end, PART), asked))

    def first(self, name, start, end, asked=None):
        """Now and then one connection stalls for many seconds and a whole layer waits for it. After PATIENCE seconds the same bytes are
        asked for again, and the first answer counts."""
        asked = {asked or self.parts.submit(self.fetch, name, start, end)}
        done, _ = cf.wait(asked, timeout=PATIENCE)
        if not done:
            asked.add(self.parts.submit(self.fetch, name, start, end))
            done, _ = cf.wait(asked, return_when=cf.FIRST_COMPLETED)
        return done.pop().result()

    def fetch(self, name, start, end):
        for attempt in range(9):
            try:
                headers = {'Range': f'bytes={start}-{end - 1}', 'Accept-Encoding': 'identity'}
                with self.session().get(self.signed(name, attempt > 1), headers=headers, timeout=60, stream=True) as answer:
                    answer.raise_for_status()
                    data = answer.raw.read(end - start) if answer.status_code == 206 else b''
                if len(data) == end - start:
                    return data
                error = IOError(f'{name}: short read')
            except (OSError, requests.RequestException, urllib3.exceptions.HTTPError) as e:
                error = e
            time.sleep(3 * attempt + 1)
        raise error

    def read_header(self, name):
        cache = os.path.join(self.folder, 'headers', name + '.json')
        if self.repository and os.path.exists(cache):
            return tuple(json.load(open(cache)))
        size = struct.unpack('<Q', self.range(name, 0, 8))[0]
        header = 8 + size, json.loads(self.range(name, 8, 8 + size))
        if self.repository:
            os.makedirs(os.path.dirname(cache), exist_ok=True)
            json.dump(header, open(cache, 'w'))
        return header

    def get(self, keys):
        """Tensors by name, as stored."""
        out = {}
        for f in sorted({self.where[k] for k in keys}):
            base, header = self.headers[f]
            spans, runs = sorted((*header[k]['data_offsets'], k) for k in keys if self.where[k] == f), []
            for span in spans:
                if runs and span[0] - runs[-1][-1][1] <= NEAR:
                    runs[-1].append(span)
                else:
                    runs.append([span])
            for run in runs:
                start = run[0][0]
                data = bytearray(self.range(f, base + start, base + run[-1][1]))
                for a, _, k in run:
                    shape = header[k]['shape']
                    out[k] = torch.frombuffer(data, dtype=TYPES[header[k]['dtype']], count=int(np.prod(shape)), offset=a - start).reshape(shape).clone()
        return out


FP4 = torch.tensor([0, .5, 1, 1.5, 2, 3, 4, 6, -0., -.5, -1, -1.5, -2, -3, -4, -6])
PAIRS = torch.stack([torch.stack([FP4[b & 15], FP4[b >> 4]]) for b in range(256)])  # two 4-bit weights per byte, low half first


def dense(tensors, name):
    """A published matrix, quantized or not, as 32-bit values."""
    w = tensors[name + '.weight']
    if w.dtype == torch.uint8:  # NVFP4: 4-bit values, one scale per 16 of them, one per matrix
        rows, columns = w.shape
        scale = tensors[name + '.weight_scale'].float() * tensors[name + '.weight_scale_2'].float()
        return (PAIRS[w.int()].view(rows, -1, 16) * scale[:, :, None]).view(rows, 2 * columns)
    scale = tensors.get(name + '.weight_scale_inv', tensors.get(name + '.weight_scale'))
    if scale is None:
        return w.float()
    scale = torch.exp2(scale.float() - 127) if scale.dtype == torch.uint8 else scale.float()  # MXFP8 stores the exponent only
    scale = scale.view(scale.shape[0], -1) if scale.numel() > 1 else scale.view(1, 1)
    (rows, columns), (r, c) = w.shape, scale.shape
    return (w.float().view(r, rows // r, c, columns // c) * scale[:, None, :, None]).view(rows, columns)


def half(tensors, name):
    """The same matrix as 16-bit values and one factor kept apart; much faster than dense() on 4-bit weights."""
    w = tensors[name + '.weight']
    if w.dtype != torch.uint8 or tensors[name + '.weight_scale_2'].numel() > 1:
        return dense(tensors, name).bfloat16(), 1.0
    return nvfp4_to_half(w, tensors[name + '.weight_scale'].bfloat16()), tensors[name + '.weight_scale_2'].item()
