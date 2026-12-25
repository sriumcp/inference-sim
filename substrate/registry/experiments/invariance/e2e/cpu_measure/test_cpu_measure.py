"""Laws of the CPU measurements, on tiny random models: the fast ways give the answers of the plain computation.
Needs torch, transformers, safetensors, tokenizers. Run: python -m pytest test_cpu_measure.py"""
import json
import os

import numpy as np
import pytest

torch = pytest.importorskip('torch')
pytest.importorskip('transformers')
save_file = pytest.importorskip('safetensors.torch').save_file

import accept_rate
import expert_use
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


def dense_model(folder, seed=0):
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
        t |= {p + 'self_attn.o_proj.weight': r(64, 64, scale=.4 if 'mtp' in p else small), p + 'mlp.down_proj.weight': r(64, 128, scale=small)}
        t |= {p + f'mlp.{n}_proj.weight': r(128, 64, scale=small) for n in ('gate', 'up')}
        t |= {p + n + '.weight': torch.ones(64) for n in ('input_layernorm', 'post_attention_layernorm')}
    t |= {f'model.mtp_layers.0.{n}_layernorm.weight': torch.ones(64) for n in ('hidden', 'token', 'final')}
    t['model.mtp_layers.0.input_proj.weight'] = torch.cat([torch.zeros(64, 64), torch.eye(64)], 1) + r(64, 128, scale=.15)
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


# --- expert use ------------------------------------------------------------------------------------------------------------------

EXPERTS, PICKED = 32, 4


def expert_model(folder, seed=0):
    """transformers' DeepSeek-V3 with random weights, uneven routers and a draft layer, stored under the published names."""
    from transformers import DeepseekV3Config, DeepseekV3ForCausalLM
    torch.manual_seed(seed)
    c = DeepseekV3Config(vocab_size=128, hidden_size=32, intermediate_size=64, moe_intermediate_size=16, num_hidden_layers=4, num_attention_heads=4, num_key_value_heads=4,
                         n_shared_experts=1, n_routed_experts=EXPERTS, num_experts_per_tok=PICKED, first_k_dense_replace=1, n_group=1, topk_group=1, kv_lora_rank=8,
                         q_lora_rank=16, qk_rope_head_dim=8, v_head_dim=8, qk_nope_head_dim=8, max_position_embeddings=128, attn_implementation='sdpa')
    model = DeepseekV3ForCausalLM(c).eval()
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
    config = c.to_dict() | dict(model_type='deepseek_v3')
    return write_model(folder, tensors | draft, config), model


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
    assert 0 <= result['accept_rate']['rate'] <= 1 and result['accept_rate']['tokens'] == 6 * 24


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
        open(path, 'w').write(''.join(json.dumps(dict(prompt=line(k), answer=line(180))) + '\n' for k in (200, 220, 240)))
        return path
    small, large = str(tmp_path / 'small'), expert_model(tmp_path / 'large')[0]
    dense_model(small)
    ask = lambda what, folder, n: measure.run(Namespace(what=what, repo=None, folder=folder, texts=words(folder, n), full_precision=False), what)
    alone = ask('accept-rate', small, VOCABULARY)
    assert 1 <= alone['tokens_per_step'] <= 2 and alone['answers'] == 3
    assert set(ask('expert-use', large, 128)) >= {'tracks', 'gigabytes_read'}
    both = ask('accept-rate', large, 128)
    assert 0 <= both['accept_rate']['rate'] <= 1 and both['tracks'][0]['spread'] > 0
    with pytest.raises(AssertionError):
        ask('expert-use', small, VOCABULARY)
