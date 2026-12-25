"""An EAGLE-3 drafter: one Llama-style decoder layer, kept in its own repository, that reads three of the model's inner states.

Written from vLLM's llama_eagle3.py (commit c1d9eef4). The drafter runs from every start at once (see draft_curve.py)."""
import json
import os

import torch

from draft_curve import Attention
from linear8 import linear
from weights import Table

F = torch.nn.functional


def layers_read(config, layers):
    """Which states of the model the drafter reads: the state that enters layer i. The rule without a setting is vLLM's default."""
    given = config.get('eagle_aux_hidden_state_layer_ids') or (config.get('eagle_config') or {}).get('eagle_aux_hidden_state_layer_ids')
    return tuple(given or (2, layers // 2, layers - 3))


class Drafter:
    def __init__(self, source, exact=False):
        self.config = c = json.load(open(os.path.join(source.folder, 'config.json')))
        assert c['num_hidden_layers'] == 1 and not c.get('rope_scaling') and not c.get('attention_bias'), 'an EAGLE-3 drafter of a kind not covered here'
        assert not c.get('norm_before_fc') and not c.get('norm_before_residual'), 'an EAGLE-3 drafter of a kind not covered here'
        t = source.get([k for k in source.where if not k.startswith(('t2d', 'mask_hidden', 'embed_tokens'))])
        assert 'd2t' not in t, 'a drafter with a vocabulary of its own is not covered here'
        self.eps, self.head_dim = c['rms_norm_eps'], c.get('head_dim') or c['hidden_size'] // c['num_attention_heads']
        self.source, self.unembed = source, t.get('lm_head.weight')  # None: the model's own
        self.unembed = None if self.unembed is None else self.unembed.bfloat16()
        self.scale = {k[:-len('.weight')]: v.float() for k, v in t.items() if v.dim() == 1}
        self.matrix = {k[:-len('.weight')]: linear(v, exact) for k, v in t.items() if v.dim() == 2 and k != 'lm_head.weight'}

    def multiply(self, name, x):
        return self.matrix[name](x.reshape(-1, x.shape[-1])).view(*x.shape[:-1], -1)

    def norm(self, x, name):
        return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + self.eps) * self.scale[name]

    def read_states(self, states):
        """The three states joined into one. Position i holds the state after token i."""
        if self.config.get('fc_norm'):
            states = [self.norm(s, f'fc_norm.{i}') for i, s in enumerate(states)]
        return self.multiply('fc', torch.cat(states, -1))

    def rotate(self, x, position):
        d = self.head_dim
        angle = position[:, None].float() * self.config['rope_theta'] ** (-torch.arange(0, d, 2).float() / d)
        angle = torch.cat([angle, angle], -1)[None, None]
        return x * angle.cos() + torch.cat([-x[..., d // 2:], x[..., :d // 2]], -1) * angle.sin()

    def step(self, embedded, state, depth):
        """One draft step for every start. embedded: the token each reads; state: the joined states, later the drafter's own output.
        Returns the states to score and the states for the next step."""
        n, length, d = *embedded.shape[:2], self.head_dim
        if depth == 1:
            self.attention = Attention()
        x = torch.cat([self.norm(embedded, 'layers.0.input_layernorm'), self.norm(state, 'layers.0.hidden_norm')], -1)
        q, k, v = [self.multiply(f'layers.0.self_attn.{m}_proj', x).view(n, length, -1, d).transpose(1, 2) for m in 'qkv']
        position = torch.arange(length) + depth - 1
        a = self.attention(self.rotate(q, position), self.rotate(k, position), v, depth)
        x = state + self.multiply('layers.0.self_attn.o_proj', a.transpose(1, 2).reshape(n, length, -1))
        h = self.norm(x, 'layers.0.post_attention_layernorm')
        gate, up = [self.multiply(f'layers.0.mlp.{m}_proj', h) for m in ('gate', 'up')]
        x = x + self.multiply('layers.0.mlp.down_proj', F.silu(gate) * up)
        out = self.norm(x, 'norm')
        return out, out if self.config.get('norm_output') else x


def own_table(drafter, ids):
    """The drafter's own embedding table, or None if it reads the model's."""
    return Table(drafter.source, 'embed_tokens.weight', ids) if 'embed_tokens.weight' in drafter.source.where else None


def steps(drafter, table, states):
    """step(tokens, depth) for draft_curve.replay. table: the embedding table the drafter reads (own_table)."""
    joined = drafter.read_states(states)
    memory = dict(state=torch.cat([torch.zeros_like(joined[:, :1]), joined[:, :-1]], 1))  # the state before the token it reads

    def step(tokens, depth):
        out, memory['state'] = drafter.step(table[tokens].float(), memory['state'], depth)
        return out
    return step
