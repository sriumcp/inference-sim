"""The pass over DeepSeek-V4 in the names and formats of DeepSeek's own checkpoint, written from its inference/model.py.

Two simplifications. The sparse-attention index is left out: it keeps 1,024 compressed positions, more than these texts have. Activations are
not rounded to 8 bits, as for every other model here."""
import concurrent.futures as cf
import math

import numpy as np
import torch
from transformers import AutoConfig

import expert_use
from draft_curve import depth_mask
from weights import Table, dense

F = torch.nn.functional
AT_ONCE, QUERIES = 4, 128  # texts and tokens in one attention product


def unit(x, eps):
    return x * torch.rsqrt(x.square().mean(-1, keepdim=True) + eps)


def multiply(x, w):
    return (x.bfloat16() @ w.T).float()


def rotations(d, positions, settings, compressed):
    """The rotary angles as unit complex numbers; layers with compression use their own base and the long-context scaling."""
    base, r = settings['compress_rope_theta' if compressed else 'rope_theta'], settings['rope_scaling']
    f = 1 / (base ** (torch.arange(0, d, 2).float() / d))
    if compressed:
        limit = r['original_max_position_embeddings']
        edge = lambda turns: d * math.log(limit / (turns * 2 * math.pi)) / (2 * math.log(base))
        low, high = max(math.floor(edge(r['beta_fast'])), 0), min(math.ceil(edge(r['beta_slow'])), d - 1)
        smooth = 1 - ((torch.arange(d // 2).float() - low) / (max(high, low + .001) - low)).clamp(0, 1)
        f = f / r['factor'] * (1 - smooth) + f * smooth
    a = positions[:, None].float() * f
    return torch.polar(torch.ones_like(a), a)


def rotate(x, turn, d, back=False):
    """Rotates the last d values. x: texts x tokens (x heads) x values."""
    turn = turn.conj() if back else turn
    turn = turn if x.dim() == 3 else turn[:, None]
    z = torch.view_as_complex(x[..., -d:].float().unflatten(-1, (-1, 2)).contiguous())
    return torch.cat([x[..., :-d].float(), torch.view_as_real(z * turn).flatten(-2)], -1)


class Pass(expert_use.Pass):
    def __init__(self, source, ids, shares, half_precision=True, keep_states=()):
        self.source, self.ids, self.shares, self.half_precision = source, ids, shares, half_precision
        self.kept, self.on_disk, self.prefix = {i: None for i in keep_states}, None, ''
        self.config = c = AutoConfig.from_pretrained(source.folder)
        self.streams, self.previous, self.done, self.fetched, self.ahead = c.hc_mult, None, 0, [], {}
        self.texts, self.length = ids.shape
        self.rows = self.texts * len(shares)
        assert self.length // 4 <= c.index_topk
        self.ratios = source.settings['compress_ratios']
        self.picks = np.full((c.num_hidden_layers + 1, self.rows, self.length, c.num_experts_per_tok), -1, np.int16)
        self.state = self.embedding()[ids].float().repeat(len(shares), 1, 1)[:, :, None].repeat(1, 1, self.streams, 1)
        self.fetching, self.computing = cf.ThreadPoolExecutor(expert_use.FETCHES), cf.ThreadPoolExecutor(expert_use.COMPUTES)

    def embedding(self):
        return Table(self.source, 'embed.weight', self.ids)

    def unembed(self):
        return self.source.get(['head.weight'])['head.weight'].bfloat16()

    def has_draft_layer(self):
        return 'mtp.0.e_proj.weight' in self.source.where

    def read(self, prefix):
        """A layer's tensors beside its experts, as values."""
        names = [k for k in self.source.where if k.startswith(prefix) and '.experts.' not in k and '.indexer.' not in k]
        raw = {}
        for part in self.fetching.map(lambda k: self.source.get([k]), names):
            raw |= part
        out = {}
        for k, v in raw.items():
            if k.endswith('.scale') and k[:-len('scale')] + 'weight' in raw:
                continue
            quantized = k.endswith('.weight') and k[:-len('weight')] + 'scale' in raw
            out[k[len(prefix):]] = dense(raw, k[:-len('.weight')]).bfloat16() if quantized else v
        return out

    def attention(self, x, w, ratio, positions, past=None, mask=None):
        """past: keys of earlier draft steps, extended here; mask: which of them each query sees. Without them, plain attention."""
        c, tokens = self.config, x.shape[1]
        d, eps, window = self.source.settings['qk_rope_head_dim'], c.rms_norm_eps, self.source.settings['sliding_window']
        turn = rotations(d, positions, self.source.settings, ratio > 0)
        q = multiply(unit(multiply(x, w['wq_a.weight']), eps) * w['q_norm.weight'].float(), w['wq_b.weight']).unflatten(-1, (c.num_attention_heads, c.head_dim))
        q = rotate(unit(q, eps), turn, d)
        keys = rotate(unit(multiply(x, w['wkv.weight']), eps) * w['kv_norm.weight'].float(), turn, d)
        i, j = torch.arange(tokens)[:, None], torch.arange(tokens)[None]
        near = (j <= i) & (j > i - window)
        if past is not None:
            past.append(keys)
            keys = torch.cat(past, 1)
            at = torch.cat([torch.arange(tokens) + n for n in range(len(past))])
            near = mask & (at[None] > positions[:, None] - window)
        blocks = tokens // ratio if ratio else 0
        if blocks:
            cut, size = blocks * ratio, c.head_dim
            k = (x[:, :cut].float() @ w['compressor.wkv.weight'].float().T).unflatten(1, (-1, ratio))
            g = (x[:, :cut].float() @ w['compressor.wgate.weight'].float().T).unflatten(1, (-1, ratio)) + w['compressor.ape'].float()
            if ratio == 4:  # each block also reads the one before it
                def overlap(t, fill):
                    o = t.new_full((len(x), blocks, 2 * ratio, size), fill)
                    o[:, :, ratio:] = t[..., size:]
                    o[:, 1:, :ratio] = t[:, :-1, :, :size]
                    return o
                k, g = overlap(k, 0.), overlap(g, float('-inf'))
            k = (k * g.softmax(2)).sum(2)
            keys = torch.cat([keys, rotate(unit(k, eps) * w['compressor.norm.weight'].float(), turn[:cut:ratio], d)], 1)
            near = torch.cat([near, torch.arange(blocks)[None] < (i + 1) // ratio], 1)
        sink, out = w['attn_sink'].float()[None, :, None, None], []
        for some in torch.arange(tokens).split(QUERIES):  # the weights of all heads take gigabytes in the later draft steps
            a = (q[:, some].transpose(1, 2) @ keys[:, None].transpose(-1, -2)) * c.head_dim ** -.5
            a = a.masked_fill_(~near[some], float('-inf'))
            a = torch.cat([a, sink.expand(*a.shape[:3], 1)], -1).softmax(-1)[..., :-1]
            out.append((a @ keys[:, None]).transpose(1, 2))
        o = rotate(torch.cat(out, 1), turn, d, back=True)
        groups = self.source.settings['o_groups']
        o = torch.einsum('bsgd,grd->bsgr', o.reshape(len(x), tokens, groups, -1).bfloat16(), w['wo_a.weight'].bfloat16().view(groups, self.source.settings['o_lora_rank'], -1))
        return multiply(o.float().flatten(2), w['wo_b.weight'])

    def around(self, x, w, part, inner):
        """The hyper-connection around one half of a layer: a weighted sum of the streams goes in, and what comes out is mixed back."""
        n, eps = self.streams, self.config.hc_eps
        scale, base = w[f'hc_{part}_scale'], w[f'hc_{part}_base']
        few = [slice(i, i + AT_ONCE) for i in range(0, len(x), AT_ONCE)]  # the streams of all texts take gigabytes, so x is changed in place
        m = torch.cat([unit(x[t].flatten(2), self.config.rms_norm_eps) @ w[f'hc_{part}_fn'].T for t in few])
        before = torch.sigmoid(m[..., :n] * scale[0] + base[:n]) + eps
        after = 2 * torch.sigmoid(m[..., n:2 * n] * scale[1] + base[n:2 * n])
        k = (m[..., 2 * n:] * scale[2] + base[2 * n:]).unflatten(-1, (n, n)).softmax(-1) + eps
        k = k / (k.sum(-2, keepdim=True) + eps)
        for _ in range(self.source.settings['hc_sinkhorn_iters'] - 1):
            k = k / (k.sum(-1, keepdim=True) + eps)
            k = k / (k.sum(-2, keepdim=True) + eps)
        y = inner(unit(torch.cat([(before[t][..., None] * x[t]).sum(2) for t in few]), self.config.rms_norm_eps) * w[f'{part}_norm.weight'].float())
        for t in few:
            x[t] = after[t][..., None] * y[t][..., None, :] + torch.einsum('bsjk,bsjd->bskd', k[t], x[t])
        return x

    def apply(self, index, prefix, w, x, tokens, ratio, positions, pasts=None, mask=None):
        parts = {k[len('attn.'):]: v for k, v in w.items() if k.startswith('attn.')}

        def attend(h):
            out = []
            size = AT_ONCE if pasts is None else 1  # a draft step also sees the keys of every step before it
            for i in range(0, len(h), size):
                out.append(self.attention(h[i:i + size], parts, ratio, positions, None if pasts is None else pasts.setdefault(i, []), mask))
            return torch.cat(out)

        def feed(h):
            flat, c = h.flatten(0, 1), self.config
            score = F.softplus(flat @ w['ffn.gate.weight'].float().T).sqrt()
            picked = w['ffn.gate.tid2eid'][tokens.flatten()].long() if 'ffn.gate.tid2eid' in w else (score + w['ffn.gate.bias'].float()).topk(c.num_experts_per_tok, -1).indices
            weight = score.gather(1, picked)
            weight = weight / weight.sum(-1, keepdim=True) * c.routed_scaling_factor
            a, b, down = [w[f'ffn.shared_experts.w{n}.weight'] for n in (1, 3, 2)]
            y = self.run_experts(index, prefix, flat, picked, weight)
            for some in torch.arange(len(flat)).split(4096):
                y[some] += multiply(self.activation(multiply(flat[some], a), multiply(flat[some], b)), down)
            return y.view_as(h)
        return self.around(self.around(x, w, 'attn', attend), w, 'ffn', feed)

    def layer(self, index, state):
        prefix = f'layers.{index}.'
        return self.apply(index, prefix, self.read(prefix), state, self.ids.repeat(len(self.shares), 1), self.ratios[index], torch.arange(self.length))

    def joined(self, x, w):
        """The streams joined into one normed state, ready to be scored."""
        eps, out = self.config.rms_norm_eps, []
        for one in x:  # one text at a time: the streams of all texts take gigabytes
            before = torch.sigmoid(unit(one.flatten(1), eps) @ w['hc_head_fn'].T * w['hc_head_scale'] + w['hc_head_base']) + self.config.hc_eps
            out.append(unit((before[..., None] * one).sum(1), eps) * w['norm.weight'].float())
        return torch.stack(out)

    def final_state(self):
        return self.joined(self.state, self.source.get(['hc_head_fn', 'hc_head_scale', 'hc_head_base', 'norm.weight']))

    drafts_at_once = 14  # texts

    def draft_steps_of(self, texts):
        """draft_steps for some of the texts. The streams of the others wait on disk."""
        path = self.source.folder + '/streams.pt'
        if texts.start == 0:
            torch.save(self.state, path)
        self.state = torch.load(path, mmap=True)[texts].clone()
        self.texts = self.rows = len(self.state)
        self.picks = np.full((self.config.num_hidden_layers + 1, self.rows, *self.picks.shape[2:]), -1, np.int16)
        return self.draft_steps(None)

    def draft_steps(self, final):
        """As in the parent. The draft layer reads all streams, before they are joined (vLLM c1d9eef4: deepseek_v4/nvidia/mtp.py)."""
        assert self.shares == [None], 'the accept rate needs every expert'
        c, prefix = self.config, 'mtp.0.'
        w, table = self.read(prefix), self.embedding()
        self.on_disk, self.at_once = self.source.folder + '/draft_experts', 8
        x, pasts, self.state = self.state, {}, None  # the streams of all texts take gigabytes: one copy, changed in place, a text at a time
        for one in x:
            one.copy_(torch.cat([torch.zeros_like(one[:1]), one[:-1]]))

        def step(tokens, depth):
            token = table[tokens].float()
            if depth == 1:
                token[:, 0] = 0
            normed = lambda x, name: unit(x, c.rms_norm_eps) * w[name + '.weight'].float()
            for one, t in zip(x, token):
                one.copy_(multiply(normed(t, 'enorm'), w['e_proj.weight'])[:, None] + multiply(normed(one, 'hnorm'), w['h_proj.weight']))
            self.apply(c.num_hidden_layers, prefix, w, x, tokens, 0, torch.arange(self.length) + depth - 1, pasts, depth_mask(self.length, depth))
            return self.joined(x, w)
        return step
