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
TYPES = {'BF16': torch.bfloat16, 'F32': torch.float32, 'F16': torch.float16, 'F8_E4M3': torch.float8_e4m3fn, 'U8': torch.uint8, 'I64': torch.int64,
         'I8': torch.uint8, 'F8_E8M0': torch.uint8}
NEAR = 1 << 18  # tensors closer than this in a file share one request
PART = 1 << 25  # longer requests are split into parts of this size
PATIENCE = 2.5  # seconds before a slow request is sent a second time


def prepare_folder(repository, folder, files=('config.json', 'tokenizer.json', 'tokenizer_config.json', 'model.safetensors.index.json')):
    """Fetches what Source needs beside the weights, at the repository's current revision, and returns that revision. A folder that already
    holds a model keeps its revision."""
    os.makedirs(folder, exist_ok=True)
    note = os.path.join(folder, 'revision.json')
    if os.path.exists(note):
        kept = json.load(open(note))
        assert kept['repository'] == repository, f'{folder} holds {kept["repository"]}'
        return kept['revision']
    answer = requests.get(f'{HUB}api/models/{repository}', timeout=60)
    answer.raise_for_status()
    about = answer.json()
    there = {f['rfilename'] for f in about['siblings']}
    for name in files:
        if name in there:
            got = requests.get(f'{HUB}{repository}/resolve/{about["sha"]}/{name}', timeout=600)
            got.raise_for_status()
            with open(os.path.join(folder, name), 'wb') as f:
                f.write(got.content)
    if 'model.safetensors.index.json' not in there:  # one file, no index: its header names the tensors
        url = f'{HUB}{repository}/resolve/{about["sha"]}/model.safetensors'
        size = struct.unpack('<Q', requests.get(url, headers={'Range': 'bytes=0-7'}, timeout=60).content)[0]
        header = json.loads(requests.get(url, headers={'Range': f'bytes=8-{7 + size}'}, timeout=60).content)
        with open(os.path.join(folder, 'model.safetensors.index.json'), 'w') as f:
            json.dump(dict(weight_map={k: 'model.safetensors' for k in header if k != '__metadata__'}), f)
    with open(note, 'w') as f:
        json.dump(dict(repository=repository, revision=about['sha']), f)
    return about['sha']


class Source:
    """Byte ranges of the files of a repository (or of a local folder). Counts the bytes it hands out."""

    def __init__(self, repository, folder, revision=None):
        """repository: a hub name, or None to read local files. folder: holds config.json, tokenizer.json and the index."""
        self.repository, self.folder, self.revision, self.bytes = repository, folder, revision, 0
        self.lock, self.locks, self.address = threading.Lock(), {}, {}
        self.parts, self.local = cf.ThreadPoolExecutor(64), threading.local()
        self.where = json.load(open(os.path.join(folder, 'model.safetensors.index.json')))['weight_map']
        self.settings = json.load(open(os.path.join(folder, 'config.json')))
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
                url = f'{HUB}{self.repository}/resolve/{self.revision or 'main'}/{name}'
                answer = self.session().get(url, headers={'Range': 'bytes=0-0'}, timeout=60, allow_redirects=False)
                answer.raise_for_status()
                self.address[name] = urllib.parse.urljoin(url, answer.headers.get('Location', url)), time.time()
            return self.address[name][0]

    def range(self, name, start, end):
        with self.lock:
            self.bytes += end - start
        if self.repository is None:
            data = bytearray(end - start)
            with open(os.path.join(self.folder, name), 'rb') as f:
                f.seek(start)
                assert f.readinto(data) == end - start, f'{name} is too short'
            return data
        if end - start <= 2 * PART:
            return bytearray(self.first(name, start, end))
        starts, data = range(start, end, PART), bytearray(end - start)
        asked = [self.parts.submit(self.fetch, name, a, min(a + PART, end)) for a in starts]
        for a in starts:  # a part is dropped once it is copied, so a large table is never in memory twice
            data[a - start:min(a + PART, end) - start] = self.first(name, a, min(a + PART, end), asked.pop(0))
        return data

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
                data = self.range(f, base + start, base + run[-1][1])
                for a, _, k in run:
                    shape = header[k]['shape']
                    one = torch.frombuffer(data, dtype=TYPES[header[k]['dtype']], count=int(np.prod(shape)), offset=a - start).reshape(shape)
                    out[k] = one if len(run) == 1 else one.clone()
        return unpacked(out)

    def rows(self, key, wanted, block=1 << 14):
        """The wanted rows of a table, in rising order, without holding the whole table."""
        name = self.where[key]
        base, header = self.headers[name]
        (start, end), (count, _), kind = header[key]['data_offsets'], header[key]['shape'], TYPES[header[key]['dtype']]
        width, out = (end - start) // count, []
        for first in range(0, count, block):
            inside = wanted[(wanted >= first) & (wanted < first + block)]
            if len(inside):
                data = self.range(name, base + start + first * width, base + start + min(first + block, count) * width)
                out.append(torch.frombuffer(data, dtype=kind).reshape(-1, header[key]['shape'][1])[inside - first])
        return torch.cat(out)


def unpacked(tensors):
    """compressed-tensors' names for NVFP4 (weight_packed, weight_global_scale) under NVIDIA's: its matrix scale divides where weight_scale_2
    multiplies."""
    for k in [k for k in tensors if k.endswith('.weight_packed')]:
        stem = k.removesuffix('_packed')
        tensors[stem] = tensors.pop(k)
        tensors[stem + '_scale_2'] = 1 / tensors.pop(stem + '_global_scale').float()
    return tensors


class Table:
    """An embedding table that holds only the rows of the tokens in ids. table[tokens] works for every token among them."""

    def __init__(self, source, key, ids):
        self.tokens = ids.unique()
        self.rows = source.rows(key, self.tokens)

    def __getitem__(self, tokens):
        return self.rows[torch.searchsorted(self.tokens, tokens.contiguous())]


FP4 = torch.tensor([0, .5, 1, 1.5, 2, 3, 4, 6, -0., -.5, -1, -1.5, -2, -3, -4, -6])
PAIRS = torch.stack([torch.stack([FP4[b & 15], FP4[b >> 4]]) for b in range(256)])  # two 4-bit weights per byte, low half first


def dense(tensors, name):
    """A published matrix, quantized or not, as 32-bit values."""
    w = tensors[name + '.weight']
    if name + '.scale' in tensors and w.dtype == torch.uint8:  # DeepSeek's 4-bit format: one exponent per 32 values
        rows, columns = w.shape
        return (PAIRS[w.int()].view(rows, -1, 32) * torch.exp2(tensors[name + '.scale'].float() - 127)[:, :, None]).view(rows, 2 * columns)
    if w.dtype == torch.uint8:  # NVFP4: 4-bit values, one scale per 16 of them, one per matrix
        rows, columns = w.shape
        scale = tensors[name + '.weight_scale'].float() * tensors[name + '.weight_scale_2'].float()
        return (PAIRS[w.int()].view(rows, -1, 16) * scale[:, :, None]).view(rows, 2 * columns)
    scale = next((tensors[name + n] for n in ('.weight_scale_inv', '.weight_scale', '.scale') if name + n in tensors), None)
    if scale is None:
        return w.float()
    scale = torch.exp2(scale.float() - 127) if scale.dtype == torch.uint8 else scale.float()  # MXFP8 stores the exponent only
    scale = scale.view(scale.shape[0], -1) if scale.numel() > 1 else scale.view(1, 1)
    (rows, columns), (r, c) = w.shape, scale.shape
    return (w.float().view(r, rows // r, c, columns // c) * scale[:, None, :, None]).view(rows, columns)


def half(tensors, name):
    """The same matrix as 16-bit values and one factor kept apart; much faster than dense() on 4-bit weights."""
    w = tensors[name + '.weight']
    if name + '.scale' in tensors and w.dtype == torch.uint8:
        return nvfp4_to_half(w, torch.exp2(tensors[name + '.scale'].float() - 127).bfloat16().repeat_interleave(2, 1)), 1.0
    if w.dtype != torch.uint8 or tensors[name + '.weight_scale_2'].numel() > 1:
        return dense(tensors, name).bfloat16(), 1.0
    return nvfp4_to_half(w, tensors[name + '.weight_scale'].bfloat16()), tensors[name + '.weight_scale_2'].item()
