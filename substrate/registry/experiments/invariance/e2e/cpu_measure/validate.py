"""Compares measure.py with the full computation that it stands for. For whoever changes the method, not for measuring a model.

  validate.py expert-use   runs the pass with every expert beside the usual one, on the same downloads
  validate.py accept-rate  also writes whole answers in 32-bit arithmetic (a model that fits in memory; hours)

Arguments as for measure.py."""
import json

import measure

if __name__ == '__main__':
    measure.prepare()
    a = measure.arguments(__doc__)
    if a.what == 'expert-use':
        import expert_use
        full, usual = measure.run(a, 'validate-expert-use', shares=[None, expert_use.KEEP])['tracks']
        n = 32
        print(json.dumps(dict(full=full, usual=usual, change_in_distinct_experts=usual['distinct_experts'][n] / full['distinct_experts'][n] - 1), indent=1))
    else:
        import accept_rate
        assert not measure.has_experts(a.folder), 'the pass over a large model already uses every expert; there is nothing to compare'
        usual = measure.run(a, 'accept-rate')
        a.full_precision = True
        full = measure.run(a, 'validate-accept-rate', measured=accept_rate.LIMIT)
        print(json.dumps(dict(full=full, usual=usual, difference=usual['tokens_per_step'] - full['tokens_per_step']), indent=1))
