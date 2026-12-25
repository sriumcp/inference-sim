"""How unevenly a mixture-of-experts model uses its experts, from its published weights, on a CPU.

The model runs one layer at a time on given texts; each layer is transformers' own code, and its weights are read, used and dropped.
Nearly all the time goes into fetching experts, so a layer uses only the smallest set of experts that holds 90% of the router's weight
on these texts. The router's picks are recorded before anything is left out.

The same pass can run the model's built-in draft layer on the last layer's states, which gives the accept rate of one drafted token for
the price of one more layer. It then uses every expert, because leaving some out makes the accept rate too low."""
import concurrent.futures as cf
import ctypes
import importlib
import json
import os
import re
import types
from math import lgamma

import numpy as np
import torch
from transformers import AutoConfig

from weights import Source, dense, half

SIDE = ('_proj.k_scale', '_proj.v_scale', 'input_scale')  # scales of the cache and of activations, not of weights
DRAFT = ('eh_proj', 'enorm', 'hnorm', 'shared_head', 'embed_tokens')  # what a draft layer has beside a decoder layer
RENAMES = [('block_sparse_moe.e_score_correction_bias', 'mlp.gate.e_score_correction_bias'), ('block_sparse_moe.', 'mlp.'),
           ('self_attn.index_', 'self_attn.indexer.'),
           *[('self_attn.' + n, 'self_attn.forget_gate.' + n) for n in ('f_a_proj.', 'f_b_proj.', 'dt_bias', 'A_log')],
           *[(f'hc_{a}_{b}', f'{a}_hc.{b}') for a in ('attn', 'ffn') for b in ('fn', 'base', 'scale')]]
KEEP = .9  # share of the router's weight whose experts are used
FETCHES, COMPUTES, IN_MEMORY = 32, 4, 48  # parallel downloads, parallel experts, experts held at once


def rename(tensors, wanted):
    """Published names to transformers' names, and tensors that transformers stores joined."""
    out = {}
    for k, v in tensors.items():
        for a, b in RENAMES:
            k = k.replace(a, b)
        out[k] = v
    for k in list(wanted):
        joined = re.match(r'(.*)gate_up_proj\.weight$', k)
        parts = [f'{joined[1]}{n}_proj.weight' for n in ('gate', 'up')] if joined else [f'self_attn.{n}_conv1d.weight' for n in 'qkv'] if k == 'self_attn.conv1d.weight' else []
        if k not in out and parts and all(p in out for p in parts):
            out[k] = torch.cat([out.pop(p) for p in parts])
    return out


def keep_heaviest(picked, weight, experts, share):
    """The router's picks and weights with only the smallest set of experts that holds `share` of all router weight; the rest are marked
    -1, and a token's remaining weights are scaled up to their old total. Returns the picks, the weights and the size of the set."""
    total = torch.zeros(experts).index_add_(0, picked.flatten(), weight.float().flatten())
    order = total.sort(descending=True)
    count = min(int((order.values.cumsum(0) < share * total.sum()).sum()) + 1, int((total > 0).sum()))
    kept = torch.zeros(experts, dtype=torch.bool)
    kept[order.indices[:count]] = True
    hit, before = kept[picked], weight.sum(-1, keepdim=True)
    weight = weight * hit
    after = weight.sum(-1, keepdim=True)
    return torch.where(hit, picked, -1), torch.where(after > 0, weight * before / after.clamp_min(1e-9), weight), count


class Pass:
    """One pass over the layers. shares: one track per entry, None for all experts; tracks run side by side on shared downloads."""

    def __init__(self, source, ids, shares, half_precision=True):
        self.source, self.ids, self.shares, self.half_precision = source, ids, shares, half_precision
        config = AutoConfig.from_pretrained(source.folder)
        self.config = c = getattr(config, 'text_config', config)
        c._attn_implementation = 'sdpa'
        name = c.model_type.removesuffix('_text')
        module = importlib.import_module(f'transformers.models.{name}.modeling_{name}')
        own = lambda suffix: [getattr(module, n) for n in dir(module) if n.endswith(suffix) and getattr(module, n).__module__ == module.__name__]
        self.layer_class = own('DecoderLayer')[0]
        self.prefix = next(k for k in source.where if k.endswith('layers.0.input_layernorm.weight'))[:-len('layers.0.input_layernorm.weight')]
        self.streams = getattr(c, 'hc_mult', 0)  # hyper-connections keep several copies of the state
        self.texts, self.length = ids.shape
        self.rows = self.texts * len(shares)
        self.picks = np.full((c.num_hidden_layers + 1, self.rows, self.length, c.num_experts_per_tok), -1, np.int16)
        self.fetched, self.previous, self.done, self.ahead = [], None, 0, {}
        embed = self.prefix + 'embed_tokens.weight'
        self.state = source.get([embed])[embed][ids].float().repeat(len(shares), 1, 1)
        if self.streams:
            self.state = self.state.unsqueeze(2).expand(-1, -1, self.streams, -1).contiguous()
        self.positions = torch.arange(self.length)[None].expand(self.rows, -1)
        self.rotary = None
        if not self.streams:
            multimodal = own('TextRotaryEmbedding')
            rotary = (multimodal or own('RotaryEmbedding'))[0](config=c)
            self.rotary = rotary(self.state, self.positions[None].expand(3, -1, -1) if multimodal else self.positions)
        self.mask = torch.full((self.length, self.length), float('-inf')).triu(1)[None, None]
        self.index_mask = None
        if getattr(c, 'index_topk', 0) or getattr(c, 'index_topk_blocks', 0):  # indexed attention has its own mask
            from transformers.masking_utils import create_compression_mask
            flat = self.state if self.state.dim() == 3 else self.state[:, :, 0]
            mask = create_compression_mask(config=c, inputs_embeds=flat, attention_mask=None, cache=None)
            if getattr(c, 'index_topk', 0):
                self.mask = mask
            else:
                self.index_mask = mask
        self.fetching, self.computing = cf.ThreadPoolExecutor(FETCHES), cf.ThreadPoolExecutor(COMPUTES)

    def activation(self, gate, up):
        limit, kind = getattr(self.config, 'swiglu_limit', None), self.config.model_type
        if limit and kind.startswith(('minimax_m3', 'glm5_next')):
            gate, up = gate.clamp(max=limit), up.clamp(-limit, limit)
        if limit and kind.startswith('minimax_m3'):
            return (up + 1.0) * gate * torch.sigmoid(gate * self.config.swiglu_alpha)
        return torch.nn.functional.silu(gate) * up

    def run_experts(self, index, prefix, h, picked, weight):
        """Stands in for a layer's experts: records the picks, chooses each track's experts, then fetches and applies them."""
        picked, weight = picked.clone(), weight.clone()
        self.picks[index] = picked.reshape(self.rows, self.length, -1).numpy()
        experts = getattr(self.config, 'num_local_experts', None) or getattr(self.config, 'num_experts', None) or self.config.n_routed_experts
        size, counts = self.texts * self.length, []
        for t, share in enumerate(self.shares):
            rows = slice(t * size, t * size + size)
            if share is None:
                counts.append(len(picked[rows].unique()))
            else:
                picked[rows], weight[rows], count = keep_heaviest(picked[rows], weight[rows], experts, share)
                counts.append(count)
        self.fetched.append(counts)
        keys = {e: [] for e in picked.unique().tolist() if e >= 0}
        for k in self.source.where:
            if k.startswith(prefix) and '.experts.' in k and not k.endswith(SIDE):
                keys.get(int(k.split('.experts.')[1].split('.')[0]), []).append(k)

        def apply(e, tensors):
            stem = keys[e][0].split('.experts.')[0] + f'.experts.{e}.'
            names = ('w1', 'w3', 'w2') if stem + 'w1.weight' in tensors else ('gate_proj', 'up_proj', 'down_proj')
            (gate, a), (up, b), (down, c) = [half(tensors, stem + n) for n in names]
            row, column = (picked == e).nonzero(as_tuple=True)
            x = h[row].bfloat16()
            y = self.activation((x @ gate.T).float() * a, (x @ up.T).float() * b).bfloat16()
            return row, (y @ down.T).float() * c * weight[row, column][:, None]

        out, todo, waiting, expert_of = torch.zeros_like(h, dtype=torch.float32), list(keys), set(), {}
        threads = torch.get_num_threads()
        torch.set_num_threads(1)  # each expert runs on one thread
        while todo or waiting:
            while todo and len(waiting) < IN_MEMORY:
                e = todo.pop(0)
                f = self.fetching.submit(self.source.get, keys[e])
                expert_of[f] = e
                waiting.add(f)
            finished, waiting = cf.wait(waiting, return_when=cf.FIRST_COMPLETED)
            for f in finished:
                if f in expert_of:
                    waiting.add(self.computing.submit(apply, expert_of.pop(f), f.result()))
                else:
                    out.index_add_(0, *f.result())
        torch.set_num_threads(threads)
        return out.to(h.dtype)

    def read_ahead(self, index):
        """Starts to fetch what a layer needs beside its experts."""
        prefix = f'{self.prefix}layers.{index}.'
        names = [k for k in self.source.where if k.startswith(prefix) and '.experts.' not in k and not k.endswith(SIDE) and not any(d in k for d in DRAFT)]
        return names, [self.fetching.submit(self.source.get, [k]) for k in names]

    def layer(self, index, state):
        """Runs one published layer on a state. A draft layer (index == number of layers) is a decoder layer of the last kind."""
        c, prefix = self.config, f'{self.prefix}layers.{index}.'
        kind = min(index, c.num_hidden_layers - 1)
        names, parts = self.ahead.pop(index, None) or self.read_ahead(index)
        raw = {}
        for part in parts:
            raw |= part.result()
        if f'{self.prefix}layers.{index + 1}.input_layernorm.weight' in self.source.where:
            self.ahead[index + 1] = self.read_ahead(index + 1)  # arrives while this layer runs
        with torch.device('meta'):
            layer = self.layer_class(c, kind)
        stems = {k[:-len('.weight')] for k in names if k.endswith('.weight')}
        tensors = {k[len(prefix):] + '.weight': dense(raw, k) if raw[k + '.weight'].dim() == 2 else raw[k + '.weight'].float() for k in stems}
        tensors |= {k[len(prefix):]: v.float() for k, v in raw.items() if not k.endswith(('.weight', 'weight_scale', 'weight_scale_2', 'weight_scale_inv'))}
        del raw
        if hasattr(layer.mlp, 'experts'):
            layer.mlp.experts = torch.nn.Module()
            layer.mlp.experts.forward = types.MethodType(lambda _, h, picked, weight: self.run_experts(index, prefix, h, picked, weight), layer.mlp.experts)
            gate = layer.mlp.gate.forward

            def router(*a, **k):  # the router stays in 32 bits, as in serving
                with torch.autocast('cpu', enabled=False):
                    return gate(*[v.float() if v.is_floating_point() else v for v in a], **k)
            layer.mlp.gate.forward = router
        tensors = rename(tensors, layer.state_dict())
        result = layer.load_state_dict(tensors, strict=False, assign=True)
        assert not result.missing_keys and not result.unexpected_keys, result
        left = [n for n, b in layer.named_buffers() if b.is_meta]
        assert not left, left
        del tensors
        layer.eval()
        linear = getattr(layer, 'block_type', '') == 'linear_attention'
        if linear:  # the reference recurrence keeps a state per chunk; only a few texts at a time fit in memory
            whole = layer.self_attn.forward

            def few(hidden_states, **k):
                part = lambda v, i: v[i:i + 4] if torch.is_tensor(v) and v.dim() and len(v) == self.rows else v
                out = [whole(hidden_states=hidden_states[i:i + 4], chunk_size=8, **{n: part(v, i) for n, v in k.items()}) for i in range(0, self.rows, 4)]
                return (torch.cat([v[0] for v in out]), *[None] * (len(out[0]) - 1)) if isinstance(out[0], tuple) else torch.cat(out)
            layer.self_attn.forward = few
        extra = dict(prev_topk_indices=self.previous) if 'prev_topk_indices' in layer.forward.__code__.co_varnames else {}
        indexed = self.index_mask is not None and c.layer_types[kind] == 'indexed_attention'
        mask = None if linear else self.index_mask if indexed else self.mask
        with torch.autocast('cpu', torch.bfloat16, enabled=self.half_precision):
            out = layer(state, **extra, position_embeddings=self.rotary, attention_mask=mask, position_ids=self.positions)
        if isinstance(out, tuple):
            self.previous = out[1] if len(out) > 1 else None
            return out[0].float()
        return out.float()

    def run(self, save=None, report=lambda *_: None):
        if save and os.path.exists(save):
            old = torch.load(save)
            assert old['shares'] == self.shares and torch.equal(old['ids'], self.ids), 'the saved state belongs to another run'
            self.state, self.picks, self.done, self.previous, self.fetched = old['state'], old['picks'].numpy(), old['done'], old['previous'], old['fetched']
        while self.done < self.config.num_hidden_layers:
            self.state = self.layer(self.done, self.state)
            self.done += 1
            if save:
                torch.save(dict(state=self.state, picks=torch.from_numpy(self.picks), done=self.done, previous=self.previous, fetched=self.fetched,
                                shares=self.shares, ids=self.ids), save + '.new')
                os.replace(save + '.new', save)
            release_memory()
            report(self.done, self.fetched[-1] if self.fetched else None)

    def norm(self, x, name):
        return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + self.config.rms_norm_eps) * self.source.get([name])[name].float()

    def final_state(self):
        return self.norm(self.state.mean(2) if self.streams else self.state, self.prefix + 'norm.weight')

    def unembed(self):
        name = next((k for k in self.source.where if k.endswith('lm_head.weight')), self.prefix + 'embed_tokens.weight')
        return self.source.get([name])[name].bfloat16()

    def draft_state(self, final):
        """The draft layer at position i reads token i and the model's state at i-1; its output guesses token i+1."""
        q, embed = f'{self.prefix}layers.{self.config.num_hidden_layers}.', self.prefix + 'embed_tokens.weight'
        token = self.source.get([embed])[embed][self.ids].float().repeat(len(self.shares), 1, 1)
        token[:, 0] = 0
        before = torch.cat([torch.zeros_like(final[:, :1]), final[:, :-1]], 1)
        joined = torch.cat([self.norm(token, q + 'enorm.weight'), self.norm(before, q + 'hnorm.weight')], -1)
        project = self.source.get([k for k in self.source.where if k.startswith(q + 'eh_proj')])
        return self.norm(self.layer(self.config.num_hidden_layers, joined @ dense(project, q + 'eh_proj').T), q + 'shared_head.norm.weight')


def release_memory():
    try:
        ctypes.CDLL('libc.so.6').malloc_trim(0)
    except (OSError, AttributeError):
        pass


def best_token(state, unembed, step=16384):
    """The token with the largest score and that score; the scores are computed in 32 bits, a block of tokens at a time."""
    best = None
    for i in range(0, len(unembed), step):
        value, token = (state @ unembed[i:i + step].float().T).max(-1)
        best = (value, token + i) if best is None else (torch.maximum(best[0], value), torch.where(value > best[0], token + i, best[1]))
    return best[1]


SIZES = [4, 8, 16, 32, 64, 128, 256]  # tokens in a step


def expected_experts(spread, n, experts, k):
    """Distinct experts that n tokens touch if each expert's popularity is Beta(a, a (E/K - 1)) with a = spread."""
    a, b = spread, spread * (experts - k) / k
    return experts * (1 - np.exp(lgamma(b + n) - lgamma(b) + lgamma(a + b) - lgamma(a + b + n)))


def distinct_experts(picks, start, draws=40):
    """Mean number of distinct experts per layer for steps of SIZES tokens drawn from the answers. picks: layers x texts x tokens x k."""
    rng = np.random.default_rng(0)
    answers = np.concatenate([picks[:, t, s:] for t, s in enumerate(start)], 1)
    count = lambda layer, n: np.mean([len(np.unique(layer[rng.choice(len(layer), n, replace=False)])) for _ in range(draws)])
    sizes = [n for n in SIZES if n <= answers.shape[1]]
    return dict(zip(sizes, np.mean([[count(layer, n) for n in sizes] for layer in answers], 0)))


def fit_spread(distinct, experts, k):
    grid = np.exp(np.linspace(np.log(.02), np.log(50), 600))
    return float(min(grid, key=lambda a: sum(abs(np.log(expected_experts(a, n, experts, k) / v)) for n, v in distinct.items())))


def read_texts(path, tokenizer, length=320, answer=160):
    """The last `length` tokens of prompt + answer for each text, with at most `answer` tokens of answer, and where the answer starts."""
    ids, start = [], []
    for line in open(path):
        text = json.loads(line)
        p, a = (tokenizer.encode(text[n], add_special_tokens=False).ids for n in ('prompt', 'answer'))
        a = a[:answer]
        assert len(p) + len(a) >= length and len(a) > 1, 'a text is shorter than --length'
        ids.append((p + a)[-length:])
        start.append(length - len(a))
    return torch.tensor(ids), start


def measure(source, ids, start, accept_rate=False, shares=None, half_precision=True, save=None, report=lambda *_: None):
    """shares is for validation only: it runs several tracks side by side, None standing for every expert."""
    shares = shares or [None if accept_rate else KEEP]
    run = Pass(source, ids, shares, half_precision)
    run.run(save, report)
    experts = getattr(run.config, 'num_local_experts', None) or getattr(run.config, 'num_experts', None) or run.config.n_routed_experts
    k, tracks = run.config.num_experts_per_tok, []
    used = [layer for layer in range(run.config.num_hidden_layers) if run.picks[layer].min() >= 0]
    for t, share in enumerate(shares):
        distinct = distinct_experts(run.picks[used][:, t * run.texts:(t + 1) * run.texts], start)
        tracks.append(dict(keep=share or 1.0, spread=fit_spread(distinct, experts, k), distinct_experts={n: float(v) for n, v in distinct.items()},
                           even_use={n: experts * (1 - (1 - k / experts) ** n) for n in distinct}, share_of_experts_fetched=float(np.mean(run.fetched, 0)[t] / experts)))
    result = dict(tracks=tracks)
    final, unembed = run.final_state(), run.unembed()
    answers = [slice(s - 1, run.length - 1) for s in start] * len(shares)
    ids = ids.repeat(len(shares), 1)
    loss = [torch.nn.functional.cross_entropy((final[i, s] @ unembed.float().T), ids[i, s.start + 1:], reduction='none') for i, s in enumerate(answers)]
    for t, track in enumerate(tracks):  # near zero where the model would write the text itself: the check of the whole forward pass
        track['median_loss'] = float(torch.cat(loss[t * run.texts:(t + 1) * run.texts]).median())
    if accept_rate:
        choice = best_token(final[:run.texts], unembed)
        guess = best_token(run.draft_state(final)[:run.texts], unembed)
        accepted = [(choice[i, s] == guess[i, s]).float() for i, s in enumerate(answers[:run.texts])]
        by_text = np.array([a.mean().item() for a in accepted])
        own = torch.cat([choice[i, s] == ids[i, s.start + 1:] for i, s in enumerate(answers[:run.texts])]).float().mean()
        result['accept_rate'] = dict(rate=float(torch.cat(accepted).mean()), standard_error=float(by_text.std() / len(by_text) ** .5), tokens=sum(map(len, accepted)),
                                     share_of_text_the_model_would_write=float(own))
    return result, run

