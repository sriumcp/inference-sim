"""Accept rate at every draft length, by replaying text that the model wrote itself.

A server at token s drafts K tokens, keeps those the model agrees with, adds one token of the model's own, and drafts again from there. If
the text is the model's own, all of this can be replayed without generating anything: the draft layer runs from every token of the text at
once, and drafted token i counts as accepted if the text goes on with it. One pass gives every draft length up to K.

- Greedy drafts (vLLM's default). The text goes on with the drafted token exactly as often as verification accepts it: with the model's
  probability of that token for sampled text, and when it is the model's first choice for greedy text.
- Sampled drafts, for sampled text. The text's token x is accepted with probability min(1, q(x)/p(x)), where p is the model's probability
  and q the draft layer's. Averaged over x this is the sum of min(p, q), the accept rate of rejection sampling.

In both cases what follows an accepted token is the text itself, so later draft steps read the text, never a guess."""
import numpy as np
import torch

LONGEST = 8  # draft length measured
OWN_LOSS, OWN_SHARE = .3, .7  # text counts as the model's own up to this median loss and from this share of tokens it would pick itself


def depth_mask(length, depth):
    """Which keys a draft step may see. Keys: first those of the verified tokens 0..length-1, then for each earlier step of the drafts one
    key per start, then this step's own. The draft that starts at s sees verified tokens up to s and its own steps."""
    start = torch.arange(length)
    own = torch.eye(length, dtype=torch.bool)
    return torch.cat([start[None] <= start[:, None]] + [own] * (depth - 1), 1)


class Attention:
    """Attention of one draft layer that runs from every start at once; keeps the keys and values of the earlier steps."""

    def __init__(self):
        self.keys, self.values = [], []

    def __call__(self, q, k, v, depth):
        """q, k, v: texts x heads x tokens x values, rotated. Several heads may share a key."""
        self.keys.append(k)
        self.values.append(v)
        mask, out = depth_mask(q.shape[2], depth), []
        for text in range(len(q)):  # one at a time: the keys of all texts, repeated for every head, would not fit in memory
            keys, values = [torch.cat([y[text] for y in z], 1).repeat_interleave(q.shape[1] // k.shape[1], 0) for z in (self.keys, self.values)]
            out.append(torch.nn.functional.scaled_dot_product_attention(q[text], keys, values, attn_mask=mask))
        return torch.stack(out)


def ahead(ids, steps):
    """The token `steps` further on; past the end, any token (those drafts are never counted)."""
    return ids[:, (torch.arange(ids.shape[1]) + steps).clamp(max=ids.shape[1] - 1)]


def score(state, unembed, token, block=256):
    """For each row of state: the best token, and the log probability of the given token. Products are taken in 16 bits, which is fast but
    makes ties, so the best few are scored again in 32."""
    best, chance = [], []
    for i in range(0, len(state), block):
        s, t = state[i:i + block], token[i:i + block]
        rough = (s.bfloat16() @ unembed.T).float()
        few = torch.cat([rough.topk(min(16, rough.shape[1]), -1).indices, t[:, None]], 1)
        exact = torch.einsum('nd,nkd->nk', s, unembed[few].float())
        rough.scatter_(1, few, exact)
        best.append(few[:, :-1].gather(1, exact[:, :-1].argmax(-1, keepdim=True))[:, 0])
        chance.append(exact[:, -1] - rough.logsumexp(-1))
    return torch.cat(best), torch.cat(chance)


def replay(step, final, unembed, ids, start, longest=LONGEST, draft_unembed=None):
    """step(tokens, depth) runs one draft step for every start and returns the states to score. final: the model's own last states.
    start: where each answer begins. Returns arrays texts x length x depth, `greedy` (0 or 1) and `sampled` (a probability): the chance
    that drafted token number depth of the draft that has read token s is accepted; NaN where the text does not reach."""
    texts, length = ids.shape
    own_best, own_chance = torch.zeros_like(ids), torch.full(ids.shape, float('nan'))  # at i: about token i, from the state at i-1
    counted = torch.arange(length)[None] >= torch.as_tensor(start)[:, None]
    where = counted[:, 1:]
    b, c = score(final[:, :-1][where], unembed, ids[:, 1:][where])
    own_best[:, 1:][where] = b
    own_chance[:, 1:][where] = c
    greedy = np.full((texts, length, longest), np.nan, np.float32)
    sampled = greedy.copy()
    for depth in range(1, longest + 1):
        state = step(ahead(ids, depth - 1), depth)
        where = counted & (torch.arange(length)[None] + depth < length)
        next_token = ahead(ids, depth)
        guess, chance = score(state[where], unembed if draft_unembed is None else draft_unembed, next_token[where])
        greedy[..., depth - 1][where.numpy()] = (guess == next_token[where]).float().numpy()
        ratio = (chance - ahead(own_chance, depth)[where]).clamp(max=0).exp()
        sampled[..., depth - 1][where.numpy()] = ratio.float().numpy()
        del state  # as large as a layer's input; the next step needs the room
    match = (own_best == ids)[counted].float().mean()
    return greedy, sampled, dict(median_loss=float(-own_chance[counted].nanmedian()), share_of_text_the_model_would_write=float(match))


def walk(accept, first, draft):
    """Expected tokens and steps of a server that drafts `draft` tokens per step over one text. accept: length x depth. The walk starts at
    token `first` and ends where a full draft no longer fits in the text."""
    last = len(accept) - draft - 1
    reach = np.zeros(len(accept) + 1)
    reach[first] = 1
    steps = tokens = 0.0
    for s in range(first, last + 1):
        if reach[s] == 0:
            continue
        going = reach[s]
        steps += going
        for i in range(draft + 1):
            stop = going * (1 - accept[s, i]) if i < draft else going
            tokens += stop * (i + 1)
            reach[s + i + 1] += stop
            going -= stop
    return tokens, steps


def curve(accept, start, draws=2000):
    """Tokens per step at each draft length, with a 95% interval from resampling the texts, and the share of steps that accept at least 1, 2, ...
    drafted tokens; tokens per step is one more than their sum."""
    rng, out = np.random.default_rng(0), []
    again = rng.integers(0, len(accept), (draws, len(accept)))
    for draft in range(1, accept[0].shape[1] + 1):
        tokens, steps = np.array([walk(a, s, draft) for a, s in zip(accept, start)]).T
        spread = tokens[again].sum(1) / steps[again].sum(1)
        out.append(dict(draft_tokens=draft, tokens_per_step=float(tokens.sum() / steps.sum()),
                        interval_95=[float(v) for v in np.percentile(spread, [2.5, 97.5])],
                        accepted_up_to=np.cumprod(by_position(accept, start, draft)).tolist()))
    return out


def by_position(accept, start, draft):
    """Accept rate of drafted token 1, 2, ... given that the ones before it were accepted, along the same walk as `walk`."""
    seen, kept = np.zeros(draft), np.zeros(draft)
    for a, first in zip(accept, start):
        reach = np.zeros(len(a) + 1)
        reach[first] = 1
        for s in range(first, len(a) - draft):
            going = reach[s]
            for i in range(draft):
                seen[i] += going
                kept[i] += going * a[s, i]
                reach[s + i + 1] += going * (1 - a[s, i])
                going *= a[s, i]
            reach[s + draft + 1] += going
    return (kept / seen).tolist()


def summary(greedy, sampled, own, start):
    """greedy, sampled: one array length x depth per text."""
    last = greedy[0].shape[1]
    return dict(greedy_drafts=curve(greedy, start), sampled_drafts=curve(sampled, start), greedy_accept_rate_by_position=by_position(greedy, start, last),
                texts=len(greedy), tokens=int(sum(len(g) - s for g, s in zip(greedy, start))), **own,
                own_text=own['median_loss'] <= OWN_LOSS and own['share_of_text_the_model_would_write'] >= OWN_SHARE)
