"""How unevenly a mixture-of-experts model uses its experts, from its published weights, on a CPU.

The model runs one layer at a time on given texts; each layer is transformers' own code, and its weights are read, used and dropped.
Nearly all the time goes into fetching experts, so a layer uses only the smallest set of experts that holds 90% of the router's weight
on these texts. The router's picks are recorded before anything is left out.

The same pass can run the model's built-in draft layer on the last layer's states, which gives the accept rate of one drafted token for
the price of one more layer. It then uses every expert, because leaving some out makes the accept rate too low."""
import concurrent.futures as cf
import ctypes
import contextlib
import importlib
import inspect
import json
import os
import re
import types
from math import lgamma
import unittest.mock
import zlib

import numpy as np
import torch
from transformers import AutoConfig, DynamicCache

import draft_curve
import eagle3
from draft_curve import depth_mask
from weights import Source, Table, dense, half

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
    at_once, drafts_at_once = IN_MEMORY, 10  # experts held at once, texts in one run of the draft layer

    def __init__(self, source, ids, shares, half_precision=True, keep_states=()):
        """keep_states: layers whose incoming state is kept, for a drafter that reads inner states."""
        self.source, self.ids, self.shares, self.half_precision = source, ids, shares, half_precision
        self.kept, self.on_disk = {i: None for i in keep_states}, None
        config = AutoConfig.from_pretrained(source.folder)
        self.config = c = getattr(config, 'text_config', config)
        c._attn_implementation = 'sdpa'
        name = c.model_type.removesuffix('_text')
        module = importlib.import_module(f'transformers.models.{name}.modeling_{name}')
        own = lambda suffix: [getattr(module, n) for n in dir(module) if n.endswith(suffix) and getattr(module, n).__module__ == module.__name__]
        self.layer_class = own('DecoderLayer')[0]
        with torch.device('meta'):
            self.norm_class = type(self.layer_class(c, 0).input_layernorm)
        self.prefix = next(k for k in source.where if k.endswith('layers.0.input_layernorm.weight'))[:-len('layers.0.input_layernorm.weight')]
        self.streams = getattr(c, 'hc_mult', 0)  # hyper-connections keep several copies of the state
        self.texts, self.length = ids.shape
        self.rows = self.texts * len(shares)
        self.picks = np.full((c.num_hidden_layers + 1, self.rows, self.length, c.num_experts_per_tok), -1, np.int16)
        self.fetched, self.previous, self.done, self.ahead = [], None, 0, {}
        self.state = self.embedding()[ids].float().repeat(len(shares), 1, 1)
        if self.streams:
            self.state = self.state.unsqueeze(2).expand(-1, -1, self.streams, -1).contiguous()
        self.positions = torch.arange(self.length)[None].expand(self.rows, -1)
        self.rotary = None
        if not self.streams:
            self.multimodal = own('TextRotaryEmbedding')
            self.make_rotary = (self.multimodal or own('RotaryEmbedding'))[0](config=c)
            self.rotary = self.make_rotary(self.state, self.positions[None].expand(3, -1, -1) if self.multimodal else self.positions)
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
        if limit and kind.startswith(('minimax_m3', 'glm5_next', 'deepseek_v4')):
            gate, up = gate.clamp(max=limit), up.clamp(-limit, limit)
        if limit and kind.startswith('minimax_m3'):
            return (up + 1.0) * gate * torch.sigmoid(gate * self.config.swiglu_alpha)
        return torch.nn.functional.silu(gate) * up

    def expert(self, e, names):
        if self.on_disk is None:
            return self.source.get(names)
        path = os.path.join(self.on_disk, f'{e}.pt')
        if not os.path.exists(path):
            os.makedirs(self.on_disk, exist_ok=True)
            torch.save(self.source.get(names), path + '.new')
            os.replace(path + '.new', path)
        return torch.load(path)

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
            while todo and len(waiting) < self.at_once:
                e = todo.pop(0)
                f = self.fetching.submit(self.expert, e, keys[e])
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

    def read_ahead(self, prefix):
        """Starts to fetch what a layer needs beside its experts."""
        names = [k for k in self.source.where if k.startswith(prefix) and '.experts.' not in k and not k.endswith(SIDE) and not any(d in k for d in DRAFT)]
        return names, [self.fetching.submit(self.source.get, [k]) for k in names]

    def load(self, index, prefix=None):
        """One published layer, ready to run. A draft layer has its own prefix and is a decoder layer of the last kind with attention."""
        c, draft = self.config, prefix is not None
        prefix = prefix or f'{self.prefix}layers.{index}.'
        kinds = getattr(c, 'layer_types', None) or ['']
        kind = max(i for i, k in enumerate(kinds) if k != 'linear_attention') if draft and len(kinds) > 1 else min(index, c.num_hidden_layers - 1)
        names, parts = self.ahead.pop(index, None) or self.read_ahead(prefix)
        raw = {}
        for part in parts:
            raw |= part.result()
        if not draft and index + 1 < c.num_hidden_layers:
            self.ahead[index + 1] = self.read_ahead(f'{self.prefix}layers.{index + 1}.')  # arrives while this layer runs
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
        return layer.eval(), kind

    def layer(self, index, state):
        c = self.config
        layer, kind = self.load(index)
        linear = getattr(layer, 'block_type', '') == 'linear_attention'
        mixer = layer.linear_attn if hasattr(layer, 'linear_attn') and linear else layer.self_attn
        chunk = dict(chunk_size=8) if linear and 'chunk_size' in inspect.signature(mixer.forward).parameters else {}
        mixer.forward = few_at_a_time(mixer.forward, self.rows, 4 if linear else max(1, 512 // self.config.num_attention_heads), chunk)
        extra = dict(prev_topk_indices=self.previous) if 'prev_topk_indices' in inspect.signature(layer.forward).parameters else {}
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
            self.kept = {i: f'{save}.enters{i}' if i < self.done else None for i in self.kept}
        while self.done < self.config.num_hidden_layers:
            if self.done in self.kept:
                self.kept[self.done] = self.state
                if save:
                    self.kept[self.done] = f'{save}.enters{self.done}'  # read back when a drafter needs it
                    torch.save(self.state, self.kept[self.done])
            self.state = self.layer(self.done, self.state)
            self.done += 1
            if save:
                torch.save(dict(state=self.state, picks=torch.from_numpy(self.picks), done=self.done, previous=self.previous, fetched=self.fetched,
                                shares=self.shares, ids=self.ids), save + '.new')
                os.replace(save + '.new', save)
            release_memory()
            report(self.done, self.fetched[-1] if self.fetched else None)

    def norm(self, x, name):
        """By the model's own class: some models store the scale and some, such as Qwen3.5, the scale minus one."""
        layer = self.norm_class(x.shape[-1], eps=self.config.rms_norm_eps)
        layer.weight = torch.nn.Parameter(self.source.get([name])[name].float(), requires_grad=False)
        return layer(x)

    def embedding(self):
        return Table(self.source, self.prefix + 'embed_tokens.weight', self.ids)

    def has_draft_layer(self):
        return any(k.startswith(('mtp.fc', f'{self.prefix}layers.{self.config.num_hidden_layers}.')) for k in self.source.where)

    def final_state(self):
        return self.norm(self.state.mean(2) if self.streams else self.state, self.prefix + 'norm.weight')

    def unembed(self):
        name = next((k for k in self.source.where if k.endswith('lm_head.weight')), self.prefix + 'embed_tokens.weight')
        return self.source.get([name])[name].bfloat16()

    def draft_steps_of(self, texts, final):
        """draft_steps for some of the texts, in the order of the texts. What the others need waits on disk or is not made yet."""
        self.keep_only(texts)
        self.texts = self.rows = len(self.state)
        self.picks = np.full((len(self.picks), self.rows, *self.picks.shape[2:]), -1, np.int16)
        self.at_once = 8
        return self.draft_steps(final[texts])

    def keep_only(self, texts):
        self.state = torch.zeros(len(range(self.ids.shape[0])[texts]), *self.state.shape[1:2], 1)  # only its shape is read from here on
        if self.positions.dim() == 2:
            self.positions = self.positions[:1].expand(len(self.state), -1)  # the same for every text

    def draft_steps(self, final):
        """step(tokens, depth) for draft_curve.replay, with the model's built-in draft layer. At depth 1 the layer reads a token and the
        model's state before it; at depth d, the d-1 further tokens and its own last output (vLLM c1d9eef4: deepseek_mtp.py, qwen3_5_mtp.py)."""
        assert self.shares == [None] and not self.streams, 'the accept rate needs every expert'
        c = self.config
        if any(k.startswith('mtp.fc') for k in self.source.where):
            prefix, embed_norm, state_norm, join, last_norm = 'mtp.layers.0.', 'mtp.pre_fc_norm_embedding', 'mtp.pre_fc_norm_hidden', 'mtp.fc', 'mtp.norm'
        else:
            prefix = f'{self.prefix}layers.{c.num_hidden_layers}.'
            embed_norm, state_norm, join, last_norm = prefix + 'enorm', prefix + 'hnorm', prefix + 'eh_proj', prefix + 'shared_head.norm'
        self.on_disk = os.path.join(self.source.folder, 'draft_experts')  # every step uses the same experts
        layer, _ = self.load(c.num_hidden_layers, prefix)
        table = self.embedding()
        project = dense(self.source.get([k for k in self.source.where if k.startswith(join + '.')]), join).T
        module = importlib.import_module(type(layer).__module__)
        layer.self_attn.forward = by_parts(layer.self_attn.forward, self.rows, max(1, 128 // c.num_attention_heads))
        before = torch.cat([torch.zeros_like(final[:, :1]), final[:, :-1]], 1)
        memory = dict(state=before)
        mask_of = lambda depth: torch.zeros(self.length, self.length * depth).masked_fill(~depth_mask(self.length, depth), float('-inf'))[None, None]
        indexed = hasattr(getattr(layer, 'self_attn', None), 'indexer')

        def step(tokens, depth):
            token = table[tokens].float()
            if depth == 1:
                token[:, 0] = 0
            x = torch.cat([self.norm(token, embed_norm + '.weight'), self.norm(memory['state'], state_norm + '.weight')], -1) @ project
            positions = self.positions + depth - 1
            mask = mask_of(depth)
            if indexed:  # these texts are shorter than the number of tokens the index keeps, so attention sees them all
                assert self.length + depth <= c.index_topk
                layer.self_attn.indexer = NoIndex()
            rotary = self.make_rotary(self.state, positions[None].expand(3, -1, -1) if self.multimodal else positions)
            masks = dict(build_attention_mask_from_topk=lambda *_, kv_length, **__: mask_of(kv_length // self.length)) if indexed else {}  # for earlier steps too
            with unittest.mock.patch.multiple(module, **masks) if masks else contextlib.nullcontext(), torch.autocast('cpu', torch.bfloat16, enabled=self.half_precision):
                out = layer(x, position_embeddings=rotary, attention_mask=mask, position_ids=positions, cache=DynamicCache())
            out = self.norm((out[0] if isinstance(out, tuple) else out).float(), last_norm + '.weight')
            memory['state'] = out
            return out
        return step


def part(v, i, size, texts, cache=None):
    """Texts i to i + size of an argument that has a value for each text; any other argument as it is."""
    if isinstance(v, (tuple, list)):
        return type(v)(part(x, i, size, texts, cache) for x in v)
    if isinstance(v, DynamicCache):
        return cache
    return v[i:i + size] if torch.is_tensor(v) and v.dim() and len(v) == texts else v


def few_at_a_time(attention, texts, size, fixed):
    """The attention weights, or the recurrence's states, of all texts together would not fit in memory."""
    def forward(hidden_states, **rest):
        out = [attention(hidden_states=hidden_states[i:i + size], **fixed, **{n: part(v, i, size, texts) for n, v in rest.items()}) for i in range(0, texts, size)]
        if not isinstance(out[0], tuple):
            return torch.cat(out)
        return tuple(torch.cat(v) if torch.is_tensor(v[0]) and len(v[0]) == min(size, texts) else None for v in zip(*out))
    return forward


def attention_products(needed, queries=128):
    """The product of a draft step with the keys of all steps, for a few queries at a time; or no product at all."""
    whole = torch.nn.functional.scaled_dot_product_attention

    def some(q, k, v, attn_mask=None, **rest):
        if not needed:
            return q.new_zeros(*q.shape[:-1], v.shape[-1])
        if attn_mask is None:
            return whole(q, k, v, **rest)
        rows = torch.arange(q.shape[-2]).split(queries)
        return torch.cat([whole(q[..., r, :], k, v, attn_mask=attn_mask[..., r, :], **rest) for r in rows], -2)
    return unittest.mock.patch.object(torch.nn.functional, 'scaled_dot_product_attention', some)


def by_parts(attention, texts, size=4):
    """A draft step attends to every step before it. The keys of all steps, heads and texts do not fit in memory, so only the inputs of the
    earlier steps are kept, and the keys are made again for a few texts at a time."""
    steps = []

    def forward(hidden_states, **rest):
        steps.append((hidden_states.bfloat16() if torch.is_autocast_enabled('cpu') else hidden_states, rest))
        out = []
        for i in range(0, texts, size):
            cache = DynamicCache()
            for n_step, (hidden, k) in enumerate(steps, 1):
                with attention_products(needed=n_step == len(steps)):  # an earlier step runs again for its keys alone
                    last = attention(hidden_states=hidden[i:i + size], **{n: part(v, i, size, texts, cache) for n, v in k.items()})
            out.append(last[0] if isinstance(last, tuple) else last)
            del cache
            release_memory()  # the keys of all steps for these texts
        return (torch.cat(out), *[None] * (len(last) - 1)) if isinstance(last, tuple) else torch.cat(out)
    return forward


class NoIndex(torch.nn.Module):
    def forward(self, *_, **__):
        return None


def release_memory():
    try:
        ctypes.CDLL('libc.so.6').malloc_trim(0)
    except (OSError, AttributeError):
        pass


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


def read_texts(path, tokenizer, length=320, answer=160, whole_prompt=False):
    """Token ids of prompt + answer, all of one length, and where each answer starts. Expert use takes the last `length` tokens with at most
    `answer` tokens of answer. The accept rate needs the model's own words in their own context: the whole prompt, then the answer from its
    first token on, cut at `length`."""
    ids, start = [], []
    for line in open(path):
        text = json.loads(line)
        p, a = (tokenizer.encode(text[n], add_special_tokens=False).ids for n in ('prompt', 'answer'))
        if whole_prompt:
            assert len(p) + len(a) >= length and len(p) <= length // 2, 'a prompt is longer than half the length, or a text is shorter than it'
            ids.append((p + a)[:length])
            start.append(len(p))
            continue
        a = a[:answer]
        assert len(p) + len(a) >= length and len(a) > 1, 'a text is shorter than --length'
        ids.append((p + a)[-length:])
        start.append(length - len(a))
    return torch.tensor(ids), start


def measure(source, ids, start, accept_rate=False, shares=None, half_precision=True, save=None, report=lambda *_: None, drafters=()):
    """drafters: Sources of separate draft models; the built-in draft layer is used if the model has one. shares is for validation only: it
    runs several tracks side by side, None standing for every expert."""
    shares = shares or [None if accept_rate else KEEP]
    kind = Pass
    if json.load(open(os.path.join(source.folder, 'config.json'))).get('model_type') == 'deepseek_v4':
        from deepseek_v4 import Pass as kind
    drafters = {os.path.basename(d.folder): d for d in drafters}
    layers = AutoConfig.from_pretrained(source.folder)
    layers = getattr(layers, 'text_config', layers).num_hidden_layers
    reads = {n: eagle3.layers_read(json.load(open(os.path.join(d.folder, 'config.json'))), layers) for n, d in drafters.items()}
    run = kind(source, ids, shares, half_precision, sorted({i for r in reads.values() for i in r}))
    run.run(save, report)
    experts = getattr(run.config, 'num_local_experts', None) or getattr(run.config, 'num_experts', None) or run.config.n_routed_experts
    k, tracks = run.config.num_experts_per_tok, []
    used = [layer for layer in range(run.config.num_hidden_layers) if run.picks[layer].min() >= 0]
    fetched = np.array(run.fetched)
    for t, share in enumerate(shares):
        distinct = distinct_experts(run.picks[used][:, t * run.texts:(t + 1) * run.texts], start)
        tracks.append(dict(keep=share or 1.0, spread=fit_spread(distinct, experts, k), distinct_experts={n: float(v) for n, v in distinct.items()},
                           even_use={n: experts * (1 - (1 - k / experts) ** n) for n in distinct}, share_of_experts_fetched=float(fetched.mean(0)[t] / experts)))
    result = dict(tracks=tracks, answer_tokens=int(run.texts * run.length - sum(start)))
    final, unembed = run.final_state(), run.unembed()
    where = torch.arange(run.length - 1)[None] >= torch.as_tensor(start)[:, None] - 1
    for t, track in enumerate(tracks):  # near zero where the model would write the text itself: the check of the whole forward pass
        _, chance = draft_curve.score(final[t * run.texts:(t + 1) * run.texts, :-1][where], unembed, ids[:, 1:][where])
        track['median_loss'] = float(-chance.median())
    if accept_rate:
        def separate(name):  # read only now: its score table is as large as the model's
            d, states = eagle3.Drafter(drafters[name]), [torch.load(z) if isinstance(z, str) else z for z in (run.kept[i] for i in reads[name])]
            table = eagle3.own_table(d, ids) or run.embedding()
            return in_parts(name, 5, lambda t: eagle3.steps(d, table, [z[t] for z in states]), d.unembed)

        def in_parts(name, size, steps, draft_unembed=None):  # what all draft steps of all texts need would not fit in memory
            parts = [slice(i, i + size) for i in range(0, run.texts, size)]
            weight = [sum(run.length - s for s in start[t]) for t in parts]

            def one(name, t):  # kept on disk, so that a run that is stopped goes on from the next part
                path = f'{save}.{name}.{zlib.crc32(ids.numpy().tobytes()):x}.{t.start}.pt'
                if not save or not os.path.exists(path):
                    done = draft_curve.replay(steps(t), final[t], unembed, ids[t], start[t], draft_unembed=draft_unembed)
                    if not save:
                        return done
                    torch.save(done, path)
                return torch.load(path, weights_only=False)
            greedy, sampled, own = zip(*[one(name, t) for t in parts])
            share = np.average([o['share_of_text_the_model_would_write'] for o in own], weights=weight)
            return np.concatenate(greedy), np.concatenate(sampled), dict(median_loss=tracks[0]['median_loss'], share_of_text_the_model_would_write=float(share))
        result['accept_rate'], ways = {}, {n: lambda n=n: separate(n) for n in drafters}
        if run.has_draft_layer():
            ways['built-in'] = lambda: in_parts('built-in', run.drafts_at_once, lambda t: run.draft_steps_of(t, final))
        assert ways, 'the model has no draft layer of its own and no drafter was given'
        for name, way in ways.items():
            greedy, sampled, own = way()
            result['accept_rate'][name] = draft_curve.summary(greedy, sampled, own, start)
            report(name, None)
            if save:
                np.savez_compressed(f'{save}.{name}.npz', greedy=greedy, sampled=sampled, start=start)
    return result, run
