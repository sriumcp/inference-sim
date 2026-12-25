"""Measures, on a CPU and from the published weights, two inputs of the simulator that code does not show:

  measure.py expert-use   how unevenly a mixture-of-experts model uses its experts (the catalog's routing_spread)
  measure.py accept-rate  how many drafted tokens are accepted, at every draft length from 1 to 8, with the model's built-in draft layer and
                          with every --drafter; for a mixture-of-experts model the same pass also gives expert use

No GPU and no timing enter. --folder is a working folder: config.json, tokenizer.json and the weights' index are fetched into it if --repo is
given and they are missing; the weights are read from the hub, or from the folder without --repo. --texts has one JSON object per line:
"prompt" and "answer". A model that fits in memory writes its own answers, so only "prompt" is read. A large model reads the given answers;
for the accept rate they must be the model's own, because text by another model gives a wrong rate. The result says whether they are
(own_text). A run over a large model resumes where it stopped. record.py puts the result into the model catalog."""
import argparse
import ctypes
import hashlib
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
    a.add_argument('--drafter', action='append', default=[], help='hub name of a separate EAGLE-3 draft model, or a local folder; repeatable')
    a.add_argument('--length', type=int, help='tokens of each text that are read (large models)')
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
        from weights import Source, prepare_folder
        revision = a.repo and prepare_folder(a.repo, a.folder)
        source, drafters = Source(a.repo, a.folder, revision), []
        for d in a.drafter:
            folder = d if os.path.isdir(d) else os.path.join(a.folder, os.path.basename(d))
            drafters.append(Source(None, d) if os.path.isdir(d) else Source(d, folder, prepare_folder(d, folder)))
        whole = a.what == 'accept-rate'
        ids, start = expert_use.read_texts(a.texts, Tokenizer.from_file(os.path.join(a.folder, 'tokenizer.json')), a.length or (640 if whole else 320), whole_prompt=whole)
        result, done = expert_use.measure(source, ids, start, a.what == 'accept-rate', half_precision=not a.full_precision, save=out + '.state.pt',
                                          report=lambda layer, n: say(f'layer {layer}', f'experts fetched {n}'), drafters=drafters, **validation)
        np.save(out + '.picks.npy', done.picks)
        result['gigabytes_read'] = source.bytes / 1e9
        result['weights'] = {name: dict(repo=x.repository, revision=x.revision) for name, x in [('model', source), *((os.path.basename(d.folder), d) for d in drafters)]}
    else:
        assert a.what == 'accept-rate', 'the model has no experts'
        import accept_rate
        result, answers, steps = accept_rate.measure(a.folder, [json.loads(line)['prompt'] for line in open(a.texts)], exact=a.full_precision, report=say, **validation)
        json.dump(dict(answers=answers, steps=steps), open(out + '.answers.json', 'w'))
    result['seconds'] = time.time() - begin
    result['texts_sha256'] = hashlib.sha256(open(a.texts, 'rb').read()).hexdigest()
    json.dump(result, open(out + '.json', 'w'), indent=1)
    return result


if __name__ == '__main__':
    prepare()
    a = arguments(__doc__)
    print(json.dumps(run(a, a.what), indent=1))
