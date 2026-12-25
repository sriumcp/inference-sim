"""Measures, on a CPU and from the published weights, two inputs of the simulator that code does not show:

  measure.py expert-use   how unevenly a mixture-of-experts model uses its experts (the catalog's routing_spread)
  measure.py accept-rate  how many drafted tokens the model's built-in draft layer gets accepted; for a mixture-of-experts model the same
                          pass also gives expert use

No GPU and no timing enter. --folder holds config.json, tokenizer.json, tokenizer_config.json and model.safetensors.index.json; the
weights are read from the hub if --repo is given, else from the folder. --texts has one JSON object per line: "prompt" and "answer". A
model that fits in memory writes its own answers, so only "prompt" is read. A large model reads the given answers; for the accept rate
they must be the model's own, because text by another model gives a wrong rate. A run over a large model resumes where it stopped."""
import argparse
import ctypes
import json
import os
import time

import numpy as np
import torch


def arguments(description):
    a = argparse.ArgumentParser(description=description, formatter_class=argparse.RawDescriptionHelpFormatter)
    a.add_argument('what', choices=['expert-use', 'accept-rate'])
    a.add_argument('--repo', help='name on the Hugging Face hub')
    a.add_argument('--folder', required=True)
    a.add_argument('--texts', required=True)
    a.add_argument('--full-precision', action='store_true', help='32-bit arithmetic, which some recurrent layers need')
    return a.parse_args()


def prepare():
    torch.set_grad_enabled(False)
    try:  # return freed memory at once: the experts of a layer come and go
        for option, value in ((-8, 2), (-3, 1 << 20), (-1, 1 << 20)):
            ctypes.CDLL('libc.so.6').mallopt(option, value)
    except (OSError, AttributeError):
        pass


def has_experts(folder):
    c = json.load(open(os.path.join(folder, 'config.json')))
    c = c.get('text_config', c)
    return any(c.get(k) for k in ('n_routed_experts', 'num_local_experts', 'num_experts'))


def run(a, name, **validation):
    """Measures and writes <folder>/<name>.json. validation is empty except in validate.py."""
    begin, out = time.time(), os.path.join(a.folder, name)
    say = lambda *words: print(f'{time.time() - begin:.0f}s', *words, flush=True)
    if has_experts(a.folder):
        import expert_use
        from tokenizers import Tokenizer
        from weights import Source
        source = Source(a.repo, a.folder)
        ids, start = expert_use.read_texts(a.texts, Tokenizer.from_file(os.path.join(a.folder, 'tokenizer.json')))
        result, done = expert_use.measure(source, ids, start, a.what == 'accept-rate', half_precision=not a.full_precision, save=out + '.state.pt',
                                          report=lambda layer, n: say(f'layer {layer}', f'experts fetched {n}'), **validation)
        np.save(out + '.picks.npy', done.picks)
        result['gigabytes_read'] = source.bytes / 1e9
    else:
        assert a.what == 'accept-rate', 'the model has no experts'
        import accept_rate
        result, answers, steps = accept_rate.measure(a.folder, [json.loads(line)['prompt'] for line in open(a.texts)], exact=a.full_precision, report=say, **validation)
        json.dump(dict(answers=answers, steps=steps), open(out + '.answers.json', 'w'))
    result['seconds'] = time.time() - begin
    json.dump(result, open(out + '.json', 'w'), indent=1)
    return result


if __name__ == '__main__':
    prepare()
    a = arguments(__doc__)
    print(json.dumps(run(a, a.what), indent=1))
