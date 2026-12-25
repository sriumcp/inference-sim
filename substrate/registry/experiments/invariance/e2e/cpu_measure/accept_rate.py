"""Accept rate of a model's built-in draft layer, for a model that fits in memory, on a CPU.

One run does what a serving engine does: greedy speculative decoding with one drafted token, many answers at a time. It writes the
model's own answers and counts accepted drafts as it goes. Answers stop at 256 tokens; the rest of an answer is taken to advance at the
rate of the second half of what was measured, because the accept rate falls over an answer and then levels off.

Models: Qwen2-style dense decoders with one draft layer under model.mtp_layers.0 (MiMo-7B)."""
import json
import os

import numpy as np
import torch
from safetensors import safe_open

import draft_curve
from linear8 import linear

F = torch.nn.functional
MEASURED, LIMIT = 256, 1024  # tokens written per answer; answer length that the result stands for
HALF = torch.bfloat16


def scaled_norm(x, weight, eps):
    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight


class Model:
    """The decoder and its draft layer, with a cache of keys and values addressed by (layer, text, position)."""

    def __init__(self, folder, exact=False):
        self.config = c = json.load(open(os.path.join(folder, 'config.json')))
        self.hidden, self.heads, self.groups = c['hidden_size'], c['num_attention_heads'], c['num_key_value_heads']
        self.head_dim = c.get('head_dim') or self.hidden // self.heads
        self.layers, self.eps, self.exact = c['num_hidden_layers'], c['rms_norm_eps'], exact
        index = json.load(open(os.path.join(folder, 'model.safetensors.index.json')))['weight_map']
        files = {f: safe_open(os.path.join(folder, f), 'pt') for f in set(index.values())}
        get = lambda name: files[index[name]].get_tensor(name)
        self.embedding = get('model.embed_tokens.weight').clone()
        self.scores = get('lm_head.weight').bfloat16()
        self.unembed = linear(self.scores, exact)
        self.norm = get('model.norm.weight').float()
        draft = 'model.mtp_layers.0.'
        self.blocks = [self.read_block(get, f'model.layers.{i}.') for i in range(self.layers)] + [self.read_block(get, draft)]
        self.draft_norms = [get(f'{draft}{n}_layernorm.weight').float() for n in ('hidden', 'token', 'final')]
        self.draft_project = linear(get(draft + 'input_proj.weight'), exact)

    def read_block(self, get, prefix):
        block = {n: linear(get(f'{prefix}mlp.{n}_proj.weight'), self.exact) for n in ('gate', 'up', 'down')}
        block |= {n: linear(get(f'{prefix}self_attn.{n}_proj.weight'), self.exact) for n in 'qkvo'}
        block |= {n + '_bias': get(f'{prefix}self_attn.{n}_proj.bias').float() for n in 'qkv'}
        block['before_attention'] = get(prefix + 'input_layernorm.weight').float()
        block['before_mlp'] = get(prefix + 'post_attention_layernorm.weight').float()
        return block

    def allocate(self, texts, length):
        d = self.head_dim
        frequency = self.config['rope_theta'] ** (-torch.arange(0, d, 2).float() / d)
        angle = torch.arange(length)[:, None].float() * frequency
        angle = torch.cat([angle, angle], -1)
        self.cos, self.sin = angle.cos(), angle.sin()
        self.texts = texts
        self.dtype = torch.float32 if self.exact else HALF
        self.keys = torch.zeros(self.layers + 1, texts, self.groups, length, d, dtype=self.dtype)
        self.values = torch.zeros_like(self.keys)

    def rotate(self, x, position):
        half = self.head_dim // 2
        turned = torch.cat([-x[..., half:], x[..., :half]], -1)
        return x * self.cos[position][:, None] + turned * self.sin[position][:, None]

    def block(self, layer, x, position, text):
        """Rows of x are tokens; position and text say where each belongs. A row sees its own text up to its own position, so what a
        rejected draft left in the cache is overwritten before anything reads it."""
        w, d, share = self.blocks[layer], self.head_dim, self.heads // self.groups
        h = scaled_norm(x, w['before_attention'], self.eps)
        q, k, v = [w[n](h) + w[n + '_bias'] for n in 'qkv']
        q = self.rotate(q.view(-1, self.heads, d), position).to(self.dtype)
        self.keys[layer][text, :, position] = self.rotate(k.view(-1, self.groups, d), position).to(self.dtype)
        self.values[layer][text, :, position] = v.view(-1, self.groups, d).to(self.dtype)
        rows = len(x) // self.texts
        if len(x) == rows * self.texts and torch.equal(text, torch.arange(self.texts).repeat_interleave(rows)):
            n, g, seen = self.texts, self.groups, int(position.max()) + 1
            q = q.view(n, rows, g, share, d).transpose(1, 2).reshape(n * g, 1, rows * share, d)
            keys, values = [z[layer][:, :, :seen].reshape(n * g, 1, seen, d) for z in (self.keys, self.values)]
            mask = (torch.arange(seen) <= position[:, None]).view(n, 1, rows, 1, seen).expand(n, g, rows, share, seen)
            a = F.scaled_dot_product_attention(q, keys, values, attn_mask=mask.reshape(n * g, 1, rows * share, seen))
            a = a.float().view(n, g, rows, share, d).transpose(1, 2).reshape(len(x), -1)
        else:  # prompts of different lengths, one after another
            parts, at = [], 0
            for t, n in zip(*(z.tolist() for z in torch.unique_consecutive(text, return_counts=True))):
                keys, values = [z[layer][t][:, :n].repeat_interleave(share, 0)[None] for z in (self.keys, self.values)]
                a = F.scaled_dot_product_attention(q[at:at + n].transpose(0, 1)[None], keys, values, is_causal=True)
                parts.append(a[0].float().transpose(0, 1).reshape(n, -1))
                at += n
            a = torch.cat(parts)
        x = x + w['o'](a)
        h = scaled_norm(x, w['before_mlp'], self.eps)
        return x + w['down'](F.silu(w['gate'](h)) * w['up'](h))

    def main(self, token, position, text):
        x = self.embedding[token].float()
        for layer in range(self.layers):
            x = self.block(layer, x, position, text)
        return x, scaled_norm(x, self.norm, self.eps)

    def draft(self, token, state, position, text):
        """The draft layer at position i reads token i and the model's state at i-1; it guesses token i+1. Position 0 has no state."""
        hidden, embedded, final = self.draft_norms
        a, b = scaled_norm(state, hidden, self.eps), scaled_norm(self.embedding[token].float(), embedded, self.eps)
        first = position == 0
        a[first] = b[first] = 0
        x = self.block(self.layers, self.draft_project(torch.cat([a, b], -1)), position, text)
        return scaled_norm(x, final, self.eps)

    def draft_steps(self, state):
        """step(tokens, depth) for draft_curve.replay over one text. state: what the draft layer reads, after each token."""
        w, d, attention = self.blocks[self.layers], self.head_dim, draft_curve.Attention()
        hidden, embedded, final = self.draft_norms
        memory = dict(state=torch.cat([torch.zeros(1, self.hidden), state[:-1]]))

        def step(tokens, depth):
            a, b = scaled_norm(memory['state'], hidden, self.eps), scaled_norm(self.embedding[tokens[0]].float(), embedded, self.eps)
            if depth == 1:
                a[0] = b[0] = 0
            x, position = self.draft_project(torch.cat([a, b], -1)), torch.arange(len(a)) + depth - 1
            h = scaled_norm(x, w['before_attention'], self.eps)
            q, k, v = [(w[n](h) + w[n + '_bias']).view(len(x), -1, d) for n in 'qkv']
            q, k, v = [z.to(self.dtype).transpose(0, 1)[None] for z in (self.rotate(q, position), self.rotate(k, position), v)]
            x = x + w['o'](attention(q, k, v, depth)[0].float().transpose(0, 1).reshape(len(x), -1))
            h = scaled_norm(x, w['before_mlp'], self.eps)
            x = x + w['down'](F.silu(w['gate'](h)) * w['up'](h))
            memory['state'] = scaled_norm(x, final, self.eps)
            return memory['state'][None]
        return step

    def top(self, state):
        return self.unembed(state).argmax(-1)


def decode(model, prompts, answer_tokens, stop=(), before_norm=False, report=lambda *_: None):
    """Greedy speculative decoding of all prompts at once. Returns the answers and, for each, one (answer length, accepted) per step.
    before_norm: the draft layer gets the model's state before the final norm (vLLM) instead of after it (SGLang)."""
    prompts = [torch.as_tensor(p) for p in prompts]
    n, stop = len(prompts), set(stop)
    length = torch.tensor([len(p) for p in prompts])
    model.allocate(n, int(length.max()) + answer_tokens + 4)
    pick = lambda pair: pair[0] if before_norm else pair[1]
    text = torch.repeat_interleave(torch.arange(n), length)
    position = torch.cat([torch.arange(k) for k in length])
    end = length.cumsum(0) - 1
    both = model.main(torch.cat(prompts), position, text)
    state, last = pick(both), model.top(both[1][end])
    model.draft(torch.cat(prompts), torch.cat([torch.zeros(1, model.hidden), state[:-1]]), position, text)
    drafted = model.top(model.draft(last, state[end], length, torch.arange(n)))
    report('prompts', len(text))
    pair = lambda a, b: torch.stack([a, b], 1).reshape(-1)
    rows, at = torch.arange(n).repeat_interleave(2), length.clone()  # at: position of the last token, which the model has not read
    answers, steps = [[t] for t in last.tolist()], [[] for _ in prompts]
    done = torch.tensor([answer_tokens <= 1 or a[-1] in stop for a in answers])
    while not done.all():
        both = model.main(pair(last, drafted), pair(at, at + 1), rows)
        choice = model.top(both[1]).view(n, 2)
        accepted = choice[:, 0] == drafted
        for i in (~done).nonzero()[:, 0].tolist():
            steps[i].append((len(answers[i]), int(accepted[i])))
            for t in choice[i, :1 + int(accepted[i])].tolist():
                if len(answers[i]) < answer_tokens and answers[i][-1] not in stop:
                    answers[i].append(t)
            done[i] = len(answers[i]) >= answer_tokens or answers[i][-1] in stop
        guess = model.draft(pair(choice[:, 0], choice[:, 1]), pick(both), pair(at + 1, at + 2), rows).view(n, 2, -1)
        guess = model.top(guess[torch.arange(n), accepted.long()])
        live = ~done
        last = torch.where(live, choice[torch.arange(n), accepted.long()], last)
        at, drafted = torch.where(live, at + 1 + accepted.long(), at), torch.where(live, guess, drafted)
        report('step', int(done.sum()))
    return answers, steps


def replay(model, prompts, answers, before_norm=False, longest=draft_curve.LONGEST):
    """The accept rate at every draft length on the model's own answers, without writing them again."""
    greedy, sampled, start, own = [], [], [], []
    for p, a in zip(prompts, answers):
        if len(a) <= longest + 1:
            continue
        ids = torch.as_tensor(p + a)
        model.allocate(1, len(ids) + longest)
        both = model.main(ids, torch.arange(len(ids)), torch.zeros(len(ids), dtype=torch.long))
        g, s, o = draft_curve.replay(model.draft_steps(both[0] if before_norm else both[1]), both[1][None], model.scores, ids[None], [len(p)], longest)
        for z, one in ((greedy, g[0]), (sampled, s[0]), (start, len(p)), (own, o)):
            z.append(one)
    return draft_curve.summary(greedy, sampled, {k: float(np.median([o[k] for o in own])) for k in own[0]}, start)


def tokens_per_step(steps, unfinished, measured, limit):
    """Tokens per step over answers of up to `limit` tokens, from answers cut at `measured`. steps: per answer, (length, accepted) pairs.
    unfinished: which answers were cut. What was cut advances at the rate of the second half of the measured part."""
    flat = np.concatenate([np.array(s, float).reshape(-1, 2) for s in steps])
    count, tokens = len(flat), len(flat) + flat[:, 1].sum()
    missing = sum(unfinished) * (limit - measured)
    if missing:
        rate = 1 + flat[flat[:, 0] >= measured / 2][:, 1].mean()
        count, tokens = count + missing / rate, tokens + missing
    return tokens / count


def summarize(answers, steps, measured, limit, stop=(), draws=2000):
    unfinished = [len(a) >= measured and a[-1] not in stop for a in answers]
    rng, n = np.random.default_rng(0), len(answers)
    again = [tokens_per_step([steps[i] for i in s], [unfinished[i] for i in s], measured, limit)
             for s in (rng.integers(0, n, n) for _ in range(draws))]
    low, high = np.percentile(again, [2.5, 97.5])
    return dict(tokens_per_step=tokens_per_step(steps, unfinished, measured, limit), interval_95=[low, high],
                measured_part_alone=tokens_per_step(steps, [False] * n, measured, limit), answers=n, measured_tokens=sum(map(len, answers)))


def measure(folder, questions, measured=MEASURED, limit=LIMIT, exact=False, before_norm=False, report=lambda *_: None):
    """Tokens per step on the model's own answers to the questions. measured = limit writes whole answers; that is for validation only."""
    import jinja2
    from tokenizers import Tokenizer
    template = json.load(open(os.path.join(folder, 'tokenizer_config.json')))['chat_template']
    template = jinja2.Environment(trim_blocks=True, lstrip_blocks=True).from_string(template)
    tokenizer = Tokenizer.from_file(os.path.join(folder, 'tokenizer.json'))
    ask = lambda q: template.render(messages=[dict(role='user', content=q)], add_generation_prompt=True)
    prompts = [tokenizer.encode(ask(q), add_special_tokens=False).ids for q in questions]
    model = Model(folder, exact)
    stop = {model.config['eos_token_id'], model.config.get('bos_token_id')} - {None}
    answers, steps = decode(model, prompts, measured, stop, before_norm, report)
    result = summarize(answers, steps, measured, limit, stop)
    result['accept_rate'] = {'built-in': replay(model, prompts, answers, before_norm)}
    return result, answers, steps
