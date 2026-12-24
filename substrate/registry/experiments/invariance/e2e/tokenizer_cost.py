"""tokenizer_cost.py <natural text file> <name=tokenizer.json> ...: CPU time per prompt token of the two tokenizer
passes a vLLM front end makes over a prompt before its first token goes out, on the benchmark client's text.

Encode: tokenizers' Tokenizer.encode of the prompt. Detokenizer: the first DecodeStream.step, which decodes the
prompt it was given (vllm/v1/engine/detokenizer.py:183-186 at v0.22.0). The client's text is decoded random ids
(InferenceX utils/bench_serving), which costs more per token than ordinary text: the ratio of the two is printed,
because the constant measured on servers (1.40 us per token, one pass, agentic text) was measured on ordinary text.
tokenizers 0.22.2. One core; pin with taskset. No speed of any benchmark is read."""
import statistics as st, sys, time
import numpy as np
from tokenizers import Tokenizer
from tokenizers.decoders import DecodeStream

L, N, R = 8192, 10, 5


def per_token(f, texts):
    out = []
    for x in texts:
        d = []
        for _ in range(R):
            a = time.perf_counter(); e = f(x); d.append(time.perf_counter() - a)
        out.append(1e6 * min(d) / len(e.ids))
    return st.median(out)


doc = open(sys.argv[1], errors='ignore').read()
for arg in sys.argv[2:]:
    name, path = arg.split('=')
    t = Tokenizer.from_file(path); V = t.get_vocab_size(with_added_tokens=False); r = np.random.RandomState(0)
    enc = lambda x: t.encode(x, add_special_tokens=False)
    client, detok = [], []
    for i in range(N):
        x = t.decode(((r.randint(0, V) + i + np.arange(L)) % V).tolist())
        ids = enc(x).ids[:L]; client.append(t.decode(ids)); d = []
        for _ in range(R):
            a = time.perf_counter(); DecodeStream(ids=ids).step(t, ids[5]); d.append(time.perf_counter() - a)
        detok.append(1e6 * min(d) / L)
    c = len(doc) // N
    nat = [doc[i * c:i * c + 4 * L] for i in range(N)]
    a, b, d = per_token(enc, nat), per_token(enc, client), st.median(detok)
    print(f'{name}: natural {a:.2f}, client {b:.2f}, detokenizer {d:.2f} us/token; client/natural {b / a:.2f}, detokenizer/natural {d / a:.2f}', flush=True)
