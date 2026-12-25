"""Puts one measurement into the catalog and the registry, for every catalog entry of the measured model.

  record.py --result <folder>/accept-rate.json --model glm-5-nvfp4 --also glm-5 --text-source <where the texts come from> \\
            --thinking on --category coding [--temperature 0.6] [--drafter-name <hub name>=<catalog name>] --method mtp

It writes three things, and nothing by hand in any of them afterwards:
  catalog/models/<model>/model.yaml   expert_use: the measured spread, the weights, the text, the tokens counted, the date
  catalog/models/<model>/graph.yaml   the same spread on every routed node, as derive_graph.py puts it there
  registry/inputs/cpu_measured/<model>.json and registry/acceptance/cpu-replay.yaml   the accept rate at every draft length

--model is the entry whose weights were measured; --also names entries of the same model at other precisions. An accept rate is refused if
the text is not the model's own. Afterwards: go test ./substrate/load -run TestEmbeddedSnapshotIsCurrent -update"""
import argparse
import datetime
import json
import os
import re
import subprocess
import sys

import yaml

SUBSTRATE = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), *['..'] * 5))


def arguments(argv):
    a = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    a.add_argument('--result', required=True, help='accept-rate.json or expert-use.json, as measure.py wrote it')
    a.add_argument('--model', required=True)
    a.add_argument('--also', action='append', default=[])
    a.add_argument('--text-source', required=True, help='hub name or URL of the texts, and which of them')
    a.add_argument('--thinking', choices=['on', 'off'])
    a.add_argument('--category', help='kind of traffic, such as coding')
    a.add_argument('--temperature', type=float, help='sampling temperature of the texts; leave it out if it is not known')
    a.add_argument('--method', default='mtp', help="the engine's name for the built-in draft layer")
    a.add_argument('--drafter-name', action='append', default=[], metavar='FOLDER=CATALOG')
    a.add_argument('--date', default=datetime.date.today().isoformat())
    a.add_argument('--keep-expert-use', action='store_true', help='record the accept rate only')
    a.add_argument('--substrate', default=SUBSTRATE, help=argparse.SUPPRESS)
    return a.parse_args(argv)


def with_expert_use(card, use):
    """model.yaml with this expert_use block, replacing an older one; every other byte stays."""
    card = re.sub(r'(?m)^expert_use:\n(?:[ \t]+.*\n?)*', '', card).rstrip('\n') + '\n'
    return card + yaml.safe_dump(dict(expert_use=use), sort_keys=False, width=1000, allow_unicode=True)


def main(argv):
    a = arguments(argv)
    result, models = json.load(open(a.result)), [a.model, *a.also]
    folder = lambda m: os.path.join(a.substrate, 'catalog', 'models', m)
    for m in models:
        assert os.path.isfile(os.path.join(folder(m), 'model.yaml')), f'{m} is not in the catalog'
    checkpoint = lambda name: '{repo}@{revision}'.format(**result['weights'][name]) if result['weights'][name]['repo'] else sys.exit(f'{name} was read from a local folder; its revision is not known')
    weights = checkpoint('model')
    accept = result.get('accept_rate', {})
    for name, m in accept.items():
        assert m['own_text'], f"{name}: the texts are not the model's own (median loss {m['median_loss']:.2f}), so this is no accept rate"
    if result.get('tracks') and not a.keep_expert_use:
        sys.path.insert(0, os.path.join(a.substrate, 'catalog', 'scripts'))
        import derive_graph
        track = result['tracks'][0]
        use = dict(routing_spread=float(f"{track['spread']:.3g}"), weights=weights, text=a.text_source, tokens=result['answer_tokens'], date=datetime.date.fromisoformat(a.date))
        for m in models:
            card, graph = (os.path.join(folder(m), n) for n in ('model.yaml', 'graph.yaml'))
            text = with_expert_use(open(card).read(), use)
            derived = derive_graph.dump(derive_graph.state_routing_spread(yaml.safe_load(open(graph)), use['routing_spread'], m))
            open(card, 'w').write(text)
            open(graph, 'w').write(derived)
            print(f"{m}: routing_spread {use['routing_spread']}")
    if accept:
        assert a.thinking and a.category, 'an accept rate needs --thinking and --category: it holds for no other traffic'
        names, out = dict(n.split('=') for n in a.drafter_name), {}
        for name, m in accept.items():
            entry = dict(speculative_method=a.method if name == 'built-in' else 'eagle3', texts=m['texts'], tokens=m['tokens'],
                         median_loss=round(m['median_loss'], 4), share_of_text_the_model_would_write=round(m['share_of_text_the_model_would_write'], 4),
                         greedy_drafts=m['greedy_drafts'])
            if a.temperature:
                entry['sampled_drafts'] = m['sampled_drafts']
            if name != 'built-in':
                entry['weights'] = checkpoint(name)
            out[names.get(name, name)] = entry
        text = dict(source=a.text_source, sha256=result['texts_sha256'], thinking=a.thinking, category=a.category)
        if a.temperature is not None:
            text['temperature'] = a.temperature
        registry = os.path.join(a.substrate, 'registry')
        os.makedirs(os.path.join(registry, 'inputs', 'cpu_measured'), exist_ok=True)
        with open(os.path.join(registry, 'inputs', 'cpu_measured', a.model + '.json'), 'w') as f:
            json.dump(dict(models=models, weights=weights, date=a.date, text=text, accept_rate=out), f, indent=1)
            f.write('\n')
        subprocess.run([sys.executable, '-I', os.path.join(registry, 'scripts', 'emit_cpu_acceptance_profiles.py')], check=True)
        print('\n'.join(f"{a.model} with {n}: " + ' '.join(f"{p['tokens_per_step']:.2f}" for p in m['greedy_drafts']) for n, m in out.items()))


if __name__ == '__main__':
    main(sys.argv[1:])
