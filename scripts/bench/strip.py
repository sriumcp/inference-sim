# strip.py <Result.json>: a short hash of a Result without its runtime and revisions sections,
# the parts that legitimately differ between two builds of the same simulation.
import hashlib
import json
import sys

d = json.load(open(sys.argv[1]))
d.pop('runtime', None)
d.pop('revisions', None)
print(hashlib.sha256(json.dumps(d).encode()).hexdigest()[:16])
