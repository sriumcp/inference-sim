"""Laws of the CPU measurements, on tiny random models: the fast ways give the answers of the plain computation.
Needs torch, transformers, safetensors, tokenizers. Run: python -m pytest test_cpu_measure.py"""
import json
import os
import shutil

import numpy as np
import pytest
import yaml

torch = pytest.importorskip('torch')
pytest.importorskip('transformers')
save_file = pytest.importorskip('safetensors.torch').save_file

import accept_rate
import draft_curve
import eagle3
import expert_use
import record
import runs
from linear8 import Linear8, library
from weights import Source


@pytest.fixture(autouse=True)
def no_gradients():
    with torch.no_grad():
        yield


def write_model(folder, tensors, config):
    os.makedirs(folder, exist_ok=True)
    save_file({k: v.contiguous() for k, v in tensors.items()}, os.path.join(folder, 'model.safetensors'))
    json.dump(dict(weight_map={k: 'model.safetensors' for k in tensors}), open(os.path.join(folder, 'model.safetensors.index.json'), 'w'))
    json.dump(config, open(os.path.join(folder, 'config.json'), 'w'))
    return str(folder)


# --- accept rate -----------------------------------------------------------------------------------------------------------------

VOCABULARY = 96


def dense_model(folder, seed=0, own=.4, mix=.15):
    """A small decoder with a draft layer that mostly passes its token on, as the decoder does, so that some drafts are accepted and
    some are not. The draft layer's attention is strong enough for its guesses to depend on what its cache holds."""
    c = dict(hidden_size=64, num_attention_heads=4, num_key_value_heads=2, head_dim=16, num_hidden_layers=2, intermediate_size=128, rms_norm_eps=1e-5,
             rope_theta=10000., vocab_size=VOCABULARY, eos_token_id=0)
    g = torch.Generator().manual_seed(seed)
    r = lambda *shape, scale=1.: torch.randn(*shape, generator=g) * scale
    t = {'model.embed_tokens.weight': r(VOCABULARY, 64), 'model.norm.weight': torch.ones(64), 'lm_head.weight': r(VOCABULARY, 64)}
    for p, small in (('model.layers.0.', .1), ('model.layers.1.', .1), ('model.mtp_layers.0.', .1)):
        t |= {p + f'self_attn.{n}_proj.weight': r(64 if n == 'q' else 32, 64, scale=small) for n in 'qkv'}
        t |= {p + f'self_attn.{n}_proj.bias': r(64 if n == 'q' else 32, scale=small) for n in 'qkv'}
        t |= {p + 'self_attn.o_proj.weight': r(64, 64, scale=own if 'mtp' in p else small), p + 'mlp.down_proj.weight': r(64, 128, scale=small)}
        t |= {p + f'mlp.{n}_proj.weight': r(128, 64, scale=small) for n in ('gate', 'up')}
        t |= {p + n + '.weight': torch.ones(64) for n in ('input_layernorm', 'post_attention_layernorm')}
    t |= {f'model.mtp_layers.0.{n}_layernorm.weight': torch.ones(64) for n in ('hidden', 'token', 'final')}
    t['model.mtp_layers.0.input_proj.weight'] = torch.cat([torch.zeros(64, 64), torch.eye(64)], 1) + r(64, 128, scale=mix)
    return write_model(folder, t, c)


def prompts(n=8, seed=1):
    rng = np.random.default_rng(seed)
    return [rng.integers(1, VOCABULARY, rng.integers(4, 12)).tolist() for _ in range(n)]


def plain_greedy(model, prompt, tokens):
    """One token at a time, from scratch every time; no cache and no draft."""
    text = list(prompt)
    for _ in range(tokens):
        model.allocate(1, len(text))
        state = model.main(torch.tensor(text), torch.arange(len(text)), torch.zeros(len(text), dtype=torch.long))[1]
        text.append(int(model.top(state[-1:])[0]))
    return text[len(prompt):]


def test_speculative_run_writes_the_plain_greedy_text(tmp_path):
    model = accept_rate.Model(dense_model(tmp_path), exact=True)
    want = [plain_greedy(model, p, 24) for p in prompts()]
    got, steps = accept_rate.decode(model, prompts(), 24)
    assert got == want
    flags = [accepted for s in steps for _, accepted in s]
    assert 0 < sum(flags) < len(flags), 'the test needs both accepted and rejected drafts'


def test_accepted_drafts_are_those_of_an_offline_replay(tmp_path):
    model = accept_rate.Model(dense_model(tmp_path), exact=True)
    answers, steps = accept_rate.decode(model, prompts(), 32)
    for prompt, answer, log in zip(prompts(), answers, steps):
        text = torch.tensor(prompt + answer)
        model.allocate(1, len(text))
        where, zero = torch.arange(len(text)), torch.zeros(len(text), dtype=torch.long)
        state = model.main(text, where, zero)[1]
        guess = model.top(model.draft(text, torch.cat([torch.zeros(1, 64), state[:-1]]), where, zero))
        choice = model.top(state)
        assert log == [(j, int(guess[len(prompt) + j - 1] == choice[len(prompt) + j - 1])) for j, _ in log]


def test_answers_stop_at_the_asked_length_and_at_the_end_token(tmp_path):
    model = accept_rate.Model(dense_model(tmp_path), exact=True)
    long, _ = accept_rate.decode(model, prompts(), 24)
    short, steps = accept_rate.decode(model, prompts(), 10)
    assert short == [a[:10] for a in long]
    assert all(s[-1][0] < 10 for s in steps)
    end = long[0][6]
    stopped, _ = accept_rate.decode(model, prompts(), 24, stop=[end])
    assert stopped == [a[:a.index(end) + 1] if end in a else a for a in long]


def test_same_input_gives_the_same_result(tmp_path):
    folder = dense_model(tmp_path)
    runs = [accept_rate.decode(accept_rate.Model(folder), prompts(), 24) for _ in range(2)]
    assert runs[0] == runs[1]
    assert accept_rate.summarize(*runs[0], 24, 96) == accept_rate.summarize(*runs[1], 24, 96)


def test_cut_answers_are_extended_at_the_later_rate():
    def log(length):  # accept rate 0.9 in the first 64 tokens and 0.5 afterwards
        rng, at, out = np.random.default_rng(length), 1, []
        while at < length:
            hit = int(rng.random() < (.9 if at < 64 else .5))
            out.append((at, hit))
            at += 1 + hit
        return out
    whole = accept_rate.tokens_per_step([log(1024)] * 1 + [log(1024 + i) for i in range(1, 60)], [False] * 60, 1024, 1024)
    cut = [[s for s in log(1024 + i) if s[0] < 256] for i in range(60)]
    assert accept_rate.tokens_per_step(cut, [True] * 60, 256, 1024) == pytest.approx(whole, abs=.03)
    assert accept_rate.tokens_per_step(cut, [False] * 60, 256, 1024) > whole + .03, 'without the extension short answers read too high'


@pytest.mark.skipif(library() is None, reason='no AMX matrix unit')
@pytest.mark.parametrize('rows', [1, 31, 32, 80])
def test_eight_bit_kernel_is_close_to_the_exact_product(rows):
    g = torch.Generator().manual_seed(rows)
    weight, x = torch.randn(96, 704, generator=g), torch.randn(rows, 704, generator=g)
    exact = x @ weight.bfloat16().float().T
    assert (Linear8(weight)(x) - exact).norm() < .02 * exact.norm()
    x[:, 3] *= 100  # one large input must not cost the columns outside its chunk their precision
    weight[:, :256] = 0
    exact = x @ weight.bfloat16().float().T
    assert (Linear8(weight)(x) - exact).norm() < .02 * exact.norm()


# --- accept rate at every draft length ------------------------------------------------------------------------------------------------


def speculate(model, prompt, tokens, draft):
    """A server in slow motion: drafts one token at a time from scratch, checks them one by one, and returns the text and the tokens that
    each step advanced by. The draft layer sees the states of verified tokens and its own earlier steps."""
    text, moved = list(prompt), []
    whole = lambda t: model.main(torch.tensor(t), torch.arange(len(t)), torch.zeros(len(t), dtype=torch.long))[1]
    model.allocate(1, len(prompt) + tokens + draft + 2)
    text.append(int(model.top(whole(text)[-1:])[0]))
    while len(text) < len(prompt) + tokens:
        state = whole(text[:-1])
        read, states = list(text), torch.cat([torch.zeros(1, 64), state])
        for _ in range(draft):
            where, zero = torch.arange(len(read)), torch.zeros(len(read), dtype=torch.long)
            out = model.draft(torch.tensor(read), states, where, zero)
            read.append(int(model.top(out[-1:])[0]))
            states = torch.cat([states, out[-1:]])
        kept = 0
        while kept < draft and int(model.top(whole(text)[-1:])[0]) == read[len(text)]:
            text.append(read[len(text)])
            kept += 1
        text.append(int(model.top(whole(text)[-1:])[0]))
        moved.append(kept + 1)
    return text[len(prompt):], moved


@pytest.mark.parametrize('draft', [1, 3])
def test_replay_counts_the_steps_of_a_real_run(tmp_path, draft):
    model = accept_rate.Model(dense_model(tmp_path, own=.1, mix=.05), exact=True)
    moves = []
    for prompt in prompts():
        answer, moved = speculate(model, prompt, 40, draft)
        ids = torch.tensor(prompt + answer)
        model.allocate(1, len(ids) + 8)
        state = model.main(ids, torch.arange(len(ids)), torch.zeros(len(ids), dtype=torch.long))[1]
        accept, _, own = draft_curve.replay(model.draft_steps(state), state[None], model.scores, ids[None], [len(prompt)], draft)
        assert own['share_of_text_the_model_would_write'] == 1
        at, replayed = len(prompt), []
        while at + draft < len(ids):
            kept = int(np.cumprod(accept[0, at]).sum())
            replayed.append(kept + 1)
            at += kept + 1
        assert replayed == moved[:len(replayed)] and len(replayed) >= len(moved) - draft - 1
        tokens, steps = draft_curve.walk(accept[0], len(prompt), draft)
        assert (tokens, steps) == (sum(replayed), len(replayed))
        moves += moved
    assert min(moves) == 1 and max(moves) == draft + 1, 'the test needs drafts that fail at once and drafts that succeed'


def test_expected_walk_is_the_mean_of_drawn_walks():
    rng = np.random.default_rng(0)
    accept = rng.random((60, 4))
    tokens = steps = 0
    for _ in range(4000):
        at = 5
        while at <= 60 - 4 - 1:
            kept = 0
            while kept < 4 and rng.random() < accept[at, kept]:
                kept += 1
            tokens, steps, at = tokens + kept + 1, steps + 1, at + kept + 1
    want = draft_curve.walk(accept, 5, 4)
    assert (tokens / 4000, steps / 4000) == pytest.approx(want, rel=.01)


@pytest.mark.parametrize('chance', [0., 1.])
def test_tokens_per_step_at_the_limits(chance):
    found = draft_curve.curve([np.full((100, 8), chance)] * 3, [10] * 3)
    assert [p['tokens_per_step'] for p in found] == pytest.approx([1 + chance * k for k in range(1, 9)])


def test_a_longer_draft_never_advances_less():
    rng = np.random.default_rng(1)
    chain = [np.repeat(rng.random((400, 1)) * .3 + .6, 8, 1) for _ in range(6)]
    found = [p['tokens_per_step'] for p in draft_curve.curve(chain, [0] * 6)]
    assert all(b >= a - .02 for a, b in zip(found, found[1:]))


def test_sampled_drafts_are_accepted_at_the_overlap_of_the_two_distributions():
    """The chance min(1, q/p) of a text drawn from p averages to the sum of min(p, q)."""
    g = torch.Generator().manual_seed(0)
    unembed, state, other = torch.randn(12, 8, generator=g), torch.randn(1, 1, 8, generator=g), torch.randn(1, 1, 8, generator=g)
    unembed = unembed.bfloat16()
    p, q = [(z[0, 0] @ unembed.float().T).softmax(-1) for z in (state, other)]
    n = 40000
    ids = torch.cat([torch.zeros(n, 2, dtype=torch.long), torch.multinomial(p, n, True, generator=g)[:, None]], 1)
    step = lambda tokens, depth: other.expand(n, 3, 8)
    greedy, sampled, _ = draft_curve.replay(step, state.expand(n, 3, 8), unembed, ids, [1] * n, 1)
    assert sampled[:, 1, 0].mean() == pytest.approx(float(torch.minimum(p, q).sum()), abs=.01)
    assert greedy[:, 1, 0].mean() == pytest.approx(float(p[q.argmax()]), abs=.01)




# --- expert use ------------------------------------------------------------------------------------------------------------------

EXPERTS, PICKED = 32, 4


def expert_model(folder, seed=0, indexed=False):
    """transformers' DeepSeek-V3 with random weights, uneven routers and a draft layer, stored under the published names. indexed: GLM-5,
    the same with an index in its attention."""
    from transformers import DeepseekV3Config, DeepseekV3ForCausalLM, GlmMoeDsaConfig, GlmMoeDsaForCausalLM
    torch.manual_seed(seed)
    c = (GlmMoeDsaConfig if indexed else DeepseekV3Config)(vocab_size=128, hidden_size=32, intermediate_size=64, moe_intermediate_size=16, num_hidden_layers=4, num_attention_heads=4, num_key_value_heads=4,
                         n_shared_experts=1, n_routed_experts=EXPERTS, num_experts_per_tok=PICKED, first_k_dense_replace=1, n_group=1, topk_group=1, kv_lora_rank=8,
                         q_lora_rank=16, qk_rope_head_dim=8, v_head_dim=8, qk_nope_head_dim=8, max_position_embeddings=128, attn_implementation='sdpa',
                         **dict(index_topk=64, index_n_heads=2, index_head_dim=8) if indexed else {})
    model = (GlmMoeDsaForCausalLM if indexed else DeepseekV3ForCausalLM)(c).eval()
    for i, layer in enumerate(model.model.layers):
        if i:
            layer.mlp.gate.weight.normal_(0, .3)
            layer.mlp.gate.e_score_correction_bias.copy_(torch.linspace(.3, -.3, EXPERTS)[torch.randperm(EXPERTS)])
    model.save_pretrained(folder)
    from safetensors.torch import load_file
    tensors = load_file(os.path.join(folder, 'model.safetensors'))
    last = 'model.layers.3.'
    draft = {'model.layers.4.' + k[len(last):]: v.clone() for k, v in tensors.items() if k.startswith(last)}
    draft |= {f'model.layers.4.{n}.weight': torch.ones(32) for n in ('enorm', 'hnorm', 'shared_head.norm')}
    draft['model.layers.4.eh_proj.weight'] = torch.randn(32, 64)
    config = c.to_dict() | dict(model_type='glm_moe_dsa' if indexed else 'deepseek_v3')
    return write_model(folder, tensors | draft, config), model


@pytest.fixture(autouse=True)
def draft_layer_runs_on_part_of_the_texts(monkeypatch):
    monkeypatch.setattr(expert_use.Pass, 'drafts_at_once', 4)


def texts(n=6, length=48, seed=2):
    return torch.from_numpy(np.random.default_rng(seed).integers(0, 128, (n, length)))


def test_layer_by_layer_pass_equals_the_whole_model(tmp_path):
    folder, model = expert_model(tmp_path)
    seen = {}
    for i, layer in enumerate(model.model.layers[1:], 1):
        layer.mlp.gate.register_forward_hook(lambda m, a, out, i=i: seen.__setitem__(i, out[2]))
    want = model(texts()).logits
    result, run = expert_use.measure(Source(None, folder), texts(), [24] * 6, shares=[None], half_precision=False)
    assert torch.allclose(run.final_state() @ run.unembed().float().T, want, atol=2e-2 * want.abs().max().item())
    for i, picked in seen.items():
        agree = np.mean([len(set(a) & set(b)) for a, b in zip(run.picks[i].reshape(-1, PICKED).tolist(), picked.tolist())]) / PICKED
        assert agree > .99
    assert result['tracks'][0]['keep'] == 1


def test_a_scale_stored_minus_one_is_read_as_the_model_reads_it(tmp_path):
    """Qwen3.5 stores the scale of every norm minus one. The norms outside the layers, the draft layer's too, must follow."""
    from safetensors.torch import load_file
    from transformers import Qwen3_5MoeForCausalLM, Qwen3_5MoeTextConfig
    torch.manual_seed(0)
    c = Qwen3_5MoeTextConfig(vocab_size=128, hidden_size=32, num_hidden_layers=3, num_attention_heads=4, num_key_value_heads=2, head_dim=8, moe_intermediate_size=16,
                             shared_expert_intermediate_size=16, num_experts=8, num_experts_per_tok=2, layer_types=['full_attention'] * 3, attn_implementation='sdpa')
    model = Qwen3_5MoeForCausalLM(c).eval()
    model.model.norm.weight.normal_(0, .5)
    model.save_pretrained(tmp_path)
    tensors = load_file(tmp_path / 'model.safetensors')
    last = 'model.layers.2.'
    tensors |= {'mtp.layers.0.' + k[len(last):]: v.clone() for k, v in tensors.items() if k.startswith(last)}
    scale = {n: torch.randn(32) * .3 for n in ('pre_fc_norm_embedding', 'pre_fc_norm_hidden', 'norm')}
    tensors |= {f'mtp.{n}.weight': v for n, v in scale.items()} | {'mtp.fc.weight': torch.randn(32, 64)}
    folder, ids = write_model(tmp_path / 'published', tensors, c.to_dict()), texts()
    result, run = expert_use.measure(Source(None, folder), ids, [24] * 6, shares=[None], half_precision=False)
    want = model(ids).logits
    final = run.final_state()
    assert torch.allclose(final @ run.unembed().float().T, want, atol=2e-2 * want.abs().max().item())

    unit = lambda x: x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + c.rms_norm_eps)
    token, state = tensors['model.embed_tokens.weight'][ids].clone(), torch.cat([torch.zeros(6, 1, 32), final[:, :-1]], 1)
    token[:, 0] = 0
    joined = torch.cat([unit(token) * (1 + scale['pre_fc_norm_embedding']), unit(state) * (1 + scale['pre_fc_norm_hidden'])], -1) @ tensors['mtp.fc.weight'].T
    out = model.model.layers[2](joined, position_embeddings=model.model.rotary_emb(joined, torch.arange(48)[None].expand(3, 6, -1)),
                                attention_mask=torch.full((48, 48), float('-inf')).triu(1)[None, None])
    want = unit(out[0] if isinstance(out, tuple) else out) * (1 + scale['norm'])
    assert torch.allclose(run.draft_steps(final)(ids, 1), want, atol=2e-2 * want.abs().max().item())


def test_shortcut_fetches_less_and_stays_close_to_the_full_pass(tmp_path):
    folder, _ = expert_model(tmp_path)
    result, run = expert_use.measure(Source(None, folder), texts(), [24] * 6, shares=[None, expert_use.KEEP])
    full, short = result['tracks']
    first = 1  # nothing was left out before the first layer with experts, so the picks there are the same
    assert np.array_equal(run.picks[first, :6], run.picks[first, 6:])
    assert short['share_of_experts_fetched'] < full['share_of_experts_fetched']
    assert short['distinct_experts'][32] == pytest.approx(full['distinct_experts'][32], rel=.05)
    whole, some = Source(None, folder), Source(None, folder)
    expert_use.measure(whole, texts(), [24] * 6, shares=[None])
    expert_use.measure(some, texts(), [24] * 6)
    assert some.bytes < whole.bytes, 'the default must read fewer bytes than the full pass'


def test_expert_use_takes_the_shortcut_and_the_accept_rate_uses_every_expert(tmp_path):
    folder, _ = expert_model(tmp_path)
    result, _ = expert_use.measure(Source(None, folder), texts(), [24] * 6)
    assert [t['keep'] for t in result['tracks']] == [.9]
    result, _ = expert_use.measure(Source(None, folder), texts(), [24] * 6, accept_rate=True)
    assert [t['keep'] for t in result['tracks']] == [1]
    assert result['accept_rate']['built-in']['tokens'] == 6 * 24


def test_a_stopped_run_resumes_to_the_same_result(tmp_path):
    folder, _ = expert_model(tmp_path)
    want, _ = expert_use.measure(Source(None, folder), texts(), [24] * 6)

    class Stop(Exception):
        pass

    def stop(layer, _):
        if layer == 2:
            raise Stop
    save = str(tmp_path / 'state.pt')
    with pytest.raises(Stop):
        expert_use.measure(Source(None, folder), texts(), [24] * 6, save=save, report=stop)
    layers = []
    got, _ = expert_use.measure(Source(None, folder), texts(), [24] * 6, save=save, report=lambda n, _: layers.append(n))
    assert layers == [3, 4] and got == want


@pytest.mark.parametrize('indexed', [False, True])
def test_every_start_at_once_equals_one_start_alone(tmp_path, indexed):
    """The draft from start s must not notice the rest of the text: cutting the text after what it reads changes nothing."""
    folder, _ = expert_model(tmp_path, indexed=indexed)
    ids = texts(2, 24)

    def drafts(ids, depth):
        run = expert_use.Pass(Source(None, folder), ids, [None], half_precision=False)
        run.run()
        step = run.draft_steps(run.final_state())
        return [step(draft_curve.ahead(ids, d - 1), d) for d in range(1, depth + 1)]
    whole = drafts(ids, 4)
    for s in (3, 9, 15):
        short = drafts(ids[:, :s + 4], 4)
        for d in range(4):
            assert torch.allclose(short[d][:, s], whole[d][:, s], atol=1e-4)
    other = ids.clone()
    other[:, 12] = (other[:, 12] + 1) % 128
    changed = drafts(other, 4)
    for d in range(4):  # start s has read the tokens up to s + d
        assert torch.allclose(changed[d][:, :12 - d], whole[d][:, :12 - d], atol=1e-4) and not torch.allclose(changed[d][:, 12 - d], whole[d][:, 12 - d], atol=1e-4)


def test_a_separate_drafter_reads_the_asked_states_and_only_the_past(tmp_path):
    folder, model = expert_model(tmp_path / 'model')
    g = torch.Generator().manual_seed(4)
    r = lambda *s: torch.randn(*s, generator=g) * .3
    t = {'fc.weight': r(32, 96), 'norm.weight': torch.ones(32), 'lm_head.weight': r(128, 32), 'embed_tokens.weight': r(128, 32)}
    t |= {f'fc_norm.{i}.weight': torch.ones(32) for i in range(3)} | {f'layers.0.{n}.weight': torch.ones(32) for n in ('hidden_norm', 'input_layernorm', 'post_attention_layernorm')}
    t |= {f'layers.0.self_attn.{n}_proj.weight': r(32 if n == 'q' else 16, 64) for n in 'qkv'} | {'layers.0.self_attn.o_proj.weight': r(32, 32)}
    t |= {f'layers.0.mlp.{n}_proj.weight': r(64, 32) for n in ('gate', 'up')} | {'layers.0.mlp.down_proj.weight': r(32, 64)}
    c = dict(hidden_size=32, num_attention_heads=4, num_key_value_heads=2, num_hidden_layers=1, rms_norm_eps=1e-6, rope_theta=10000., fc_norm=True, norm_output=True,
             eagle_aux_hidden_state_layer_ids=[1, 2, 3])
    drafter = Source(None, write_model(tmp_path / 'drafter', t, c))
    ids = texts(2, 24)
    result, run = expert_use.measure(Source(None, folder), ids, [6] * 2, accept_rate=True, half_precision=False, drafters=[drafter])
    assert set(result['accept_rate']) == {'built-in', 'drafter'}
    inner = model(ids, output_hidden_states=True).hidden_states
    for i in (1, 2, 3):
        assert torch.allclose(run.kept[i], inner[i], atol=1e-2 * inner[i].abs().max().item())
    states = [run.kept[i] for i in (1, 2, 3)]

    def drafts(ids, states):
        step = eagle3.steps(d := eagle3.Drafter(drafter, exact=True), eagle3.own_table(d, ids), states)
        return [step(draft_curve.ahead(ids, d - 1), d) for d in range(1, 5)]
    whole = drafts(ids, states)
    for s in (3, 9, 15):
        short = drafts(ids[:, :s + 4], [z[:, :s + 4] for z in states])
        for d in range(4):
            assert torch.allclose(short[d][:, s], whole[d][:, s], atol=1e-4)
    assert not torch.allclose(drafts(ids, states[::-1])[0], whole[0], atol=1e-2)


def test_heaviest_experts_hold_the_asked_share():
    rng = torch.Generator().manual_seed(0)
    picked = torch.stack([torch.randperm(EXPERTS, generator=rng)[:PICKED] for _ in range(200)])
    weight = torch.rand(200, PICKED, generator=rng)
    left, scaled, count = expert_use.keep_heaviest(picked, weight, EXPERTS, .5)
    kept = left >= 0
    assert count == len(left[kept].unique()) < EXPERTS
    assert weight[kept].sum() >= .5 * weight.sum()
    some = kept.any(-1)
    assert torch.allclose(scaled.sum(-1)[some], weight.sum(-1)[some]) and scaled[~some].sum() == 0


@pytest.mark.parametrize('spread', [.3, 1., 5.])
def test_fit_recovers_a_known_spread(spread):
    curve = {n: expert_use.expected_experts(spread, n, 256, 8) for n in expert_use.SIZES}
    assert expert_use.fit_spread(curve, 256, 8) == pytest.approx(spread, rel=.01)


def test_four_bit_weights_decode_to_their_published_values():
    from weights import dense, half
    rng = torch.Generator().manual_seed(0)
    t = {'w.weight': torch.randint(0, 256, (6, 32), dtype=torch.uint8, generator=rng), 'w.weight_scale': torch.rand(6, 4, generator=rng), 'w.weight_scale_2': torch.tensor(.25)}
    value = [0, .5, 1, 1.5, 2, 3, 4, 6, -0., -.5, -1, -1.5, -2, -3, -4, -6]
    want = [[value[int(t['w.weight'][r, c // 2]) >> (4 * (c % 2)) & 15] * float(t['w.weight_scale'][r, c // 16]) * .25 for c in range(64)] for r in range(6)]
    assert torch.allclose(dense(t, 'w'), torch.tensor(want))
    matrix, factor = half(t, 'w')
    assert torch.allclose(matrix.float() * factor, torch.tensor(want), rtol=.02)


def test_the_two_published_names_of_a_four_bit_matrix_read_alike():
    from weights import dense, unpacked
    rng = torch.Generator().manual_seed(1)
    w, scale = torch.randint(0, 256, (6, 32), dtype=torch.uint8, generator=rng), torch.rand(6, 4, generator=rng)
    nvidia = {'w.weight': w, 'w.weight_scale': scale, 'w.weight_scale_2': torch.tensor(.125)}
    compressed = {'w.weight_packed': w, 'w.weight_scale': scale, 'w.weight_global_scale': torch.tensor(8.)}
    assert torch.equal(dense(unpacked(compressed), 'w'), dense(nvidia, 'w'))


def test_a_stalled_request_does_not_hold_up_a_read(tmp_path, monkeypatch):
    import threading
    import weights
    source = Source(None, write_model(tmp_path, {'a': torch.zeros(4)}, {}))
    monkeypatch.setattr(weights, 'PATIENCE', .05)
    release, asked = threading.Event(), []

    def fetch(name, start, end):
        asked.append((name, start, end))
        if len(asked) == 1:
            release.wait(20)
        return b'x' * (end - start)
    monkeypatch.setattr(source, 'fetch', fetch)
    assert source.first('a', 3, 9) == b'x' * 6 and not release.is_set()
    assert asked == [('a', 3, 9)] * 2
    release.set()


def test_one_command_measures_both_kinds_of_model(tmp_path):
    from argparse import Namespace
    from tokenizers import Tokenizer, models, pre_tokenizers
    import measure

    def words(folder, n):  # a tokenizer whose tokens are the words w0, w1, ...
        t = Tokenizer(models.WordLevel({f'w{i}': i for i in range(n)}, unk_token='w0'))
        t.pre_tokenizer = pre_tokenizers.WhitespaceSplit()
        t.save(os.path.join(folder, 'tokenizer.json'))
        json.dump(dict(chat_template="{% for m in messages %}{{ m['content'] }}{% endfor %}"), open(os.path.join(folder, 'tokenizer_config.json'), 'w'))
        rng = np.random.default_rng(3)
        line = lambda k: ' '.join(f'w{i}' for i in rng.integers(1, n, k))
        path = os.path.join(folder, 'texts.jsonl')
        open(path, 'w').write(''.join(json.dumps(dict(prompt=line(k), answer=line(300 if n == 128 else 5))) + '\n' for k in (100, 120, 140)))
        return path
    small, large = str(tmp_path / 'small'), expert_model(tmp_path / 'large')[0]
    dense_model(small)
    ask = lambda what, folder, n: measure.run(Namespace(what=what, repo=None, folder=folder, texts=words(folder, n), full_precision=False, drafter=[], length=360 if what == 'accept-rate' else 240), what)
    alone = ask('accept-rate', small, VOCABULARY)
    assert 1 <= alone['tokens_per_step'] <= 2 and alone['answers'] == 3
    assert set(ask('expert-use', large, 128)) >= {'tracks', 'gigabytes_read'}
    both = ask('accept-rate', large, 128)
    assert len(both['accept_rate']['built-in']['greedy_drafts']) == 8 and both['tracks'][0]['spread'] > 0
    with pytest.raises(AssertionError):
        ask('expert-use', small, VOCABULARY)


# --- record.py: a measurement goes into the catalog and the registry


@pytest.fixture
def small_substrate(tmp_path):
    """The parts of the repository that record.py reads, with three real models."""
    real, copy = record.SUBSTRATE, str(tmp_path / 'substrate')
    for part in ('catalog/scripts', 'registry/scripts', *(f'catalog/models/{m}' for m in ('glm-5', 'glm-5-nvfp4', 'gpt-oss-120b'))):
        shutil.copytree(os.path.join(real, part), os.path.join(copy, part))
    os.makedirs(os.path.join(copy, 'registry/acceptance'))
    return copy


def measured(folder, own_text=True, spread=.5):
    curve = [dict(draft_tokens=k, tokens_per_step=1 + sum(.8 ** i for i in range(1, k + 1)), interval_95=[1., 2.], accepted_up_to=[.8 ** i for i in range(1, k + 1)])
             for k in range(1, 9)]
    path = os.path.join(folder, 'result.json')
    json.dump(dict(tracks=[dict(spread=spread)], answer_tokens=1234, texts_sha256='0' * 64, weights=dict(model=dict(repo='nvidia/GLM-5-NVFP4', revision='a' * 40)),
                   accept_rate={'built-in': dict(greedy_drafts=curve, sampled_drafts=curve, texts=3, tokens=1234, median_loss=.1,
                                                 share_of_text_the_model_would_write=.9, own_text=own_text)}), open(path, 'w'))
    return path


def record_glm(substrate, result, *more):
    record.main(['--result', result, '--model', 'glm-5-nvfp4', '--also', 'glm-5', '--text-source', 'some/texts', '--thinking', 'on', '--category', 'coding',
                 '--date', '2026-12-25', '--substrate', substrate, *more])


def tree(folder):
    return {os.path.join(d, f): open(os.path.join(d, f), 'rb').read() for d, _, files in os.walk(folder) for f in files if '__pycache__' not in d}


def spreads(graph):
    if isinstance(graph, list):
        return [s for g in graph for s in spreads(g)]
    if not isinstance(graph, dict):
        return []
    return ([graph.get('routing_spread')] if graph.get('op') == 'GroupedGEMM' and not graph.get('shared') else []) + [s for g in graph.values() for s in spreads(g)]


def test_a_recorded_measurement_reaches_every_entry_of_the_model_and_no_other(small_substrate, tmp_path):
    before = tree(small_substrate)
    record_glm(small_substrate, measured(tmp_path))
    after = tree(small_substrate)
    changed = {os.path.relpath(p, small_substrate) for p in after if after[p] != before.get(p)}
    assert changed == {'registry/acceptance/cpu-replay.yaml', 'registry/inputs/cpu_measured/glm-5-nvfp4.json',
                       *(f'catalog/models/{m}/{f}.yaml' for m in ('glm-5', 'glm-5-nvfp4') for f in ('graph', 'model'))}
    for m in ('glm-5', 'glm-5-nvfp4'):
        folder = os.path.join(small_substrate, 'catalog/models', m)
        card = yaml.safe_load(open(folder + '/model.yaml'))
        assert set(spreads(yaml.safe_load(open(folder + '/graph.yaml')))) == {card['expert_use']['routing_spread']} == {.5}
        old = yaml.safe_load(before[folder + '/model.yaml'])
        assert {k: v for k, v in card.items() if k != 'expert_use'} == {k: v for k, v in old.items() if k != 'expert_use'}
    profiles = yaml.safe_load(open(os.path.join(small_substrate, 'registry/acceptance/cpu-replay.yaml')))['profiles']
    assert [(p['model'], p['num_spec_tokens'], p['method']) for p in profiles] == [(m, k, how) for m, how in (('glm-5-nvfp4', 'measured'), ('glm-5', 'transferred')) for k in range(1, 9)]
    assert all(abs(1 + sum(p['per_position_rates']) - p['acceptance_length']) < 1e-9 for p in profiles)


def test_recording_twice_changes_nothing(small_substrate, tmp_path):
    record_glm(small_substrate, measured(tmp_path))
    once = tree(small_substrate)
    record_glm(small_substrate, measured(tmp_path))
    assert tree(small_substrate) == once


def test_text_of_another_model_is_refused_and_nothing_is_written(small_substrate, tmp_path):
    before = tree(small_substrate)
    with pytest.raises(AssertionError, match="not the model's own"):
        record_glm(small_substrate, measured(tmp_path, own_text=False))
    assert tree(small_substrate) == before


def test_a_published_accept_rate_wins(small_substrate, tmp_path):
    published = os.path.join(small_substrate, 'registry/acceptance/published.yaml')
    yaml.safe_dump(dict(profiles=[dict(model='glm-5')]), open(published, 'w'))
    record_glm(small_substrate, measured(tmp_path))
    made = yaml.safe_load(open(os.path.join(small_substrate, 'registry/acceptance/cpu-replay.yaml')))
    assert {p['model'] for p in made['profiles']} == {'glm-5-nvfp4'} and any('glm-5.' in c for c in made['caveats'])


def test_sampled_drafts_are_recorded_only_for_text_known_to_be_sampled(small_substrate, tmp_path):
    samplers = lambda: {p['draft_sampler'] for p in yaml.safe_load(open(os.path.join(small_substrate, 'registry/acceptance/cpu-replay.yaml')))['profiles']}
    for more, want in (([], {'greedy'}), (['--temperature', '0'], {'greedy'}), (['--temperature', '0.6'], {'greedy', 'probabilistic'})):
        record_glm(small_substrate, measured(tmp_path), *more)
        assert samplers() == want


def test_a_curve_sums_its_accepted_shares():
    rng = np.random.default_rng(0)
    accept, start = [rng.random((60, 8)) for _ in range(3)], [5, 9, 14]
    for p in draft_curve.curve(accept, start, draws=10):
        assert p['tokens_per_step'] == pytest.approx(1 + sum(p['accepted_up_to'])) and p['accepted_up_to'] == sorted(p['accepted_up_to'], reverse=True)


def test_runs_of_like_tokens_reach_fewer_experts():
    """Tokens that pick at random are worth one each; neighbours that pick the same experts are worth one together."""
    rng = np.random.default_rng(1)
    alone = np.argsort(rng.random((6, 8, 64, 48)), -1)[..., :4]
    pairs = np.repeat(alone[:, :, ::2], 2, axis=2)
    apart, alike = (runs.equivalent_tokens(p, draws=200) for p in (alone, pairs))
    assert all(n == pytest.approx(g, rel=.12) for g, n in apart.items())
    assert all(1 <= alike[g] < .85 * apart[g] for g in alike)
    assert runs.exponent(alike) < runs.exponent(apart) < 1.1
