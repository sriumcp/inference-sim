"""Entry point: python compile_jit.py <group> ... (see specs.GROUPS). Writes $KC_OUT/<label>/ and index-<group>.json."""
import sys
import traceback

import harness
import specs

harness.install()
rc = 0
for g in sys.argv[1:]:
    harness.RESULTS.clear()
    harness.SOURCES.clear()
    try:
        b = specs.GROUPS[g]()
        bundled = getattr(b, "files", [])
    except Exception:
        traceback.print_exc()
        harness.RESULTS.append(dict(label=g, error=traceback.format_exc()[-4000:]))
        bundled = []
        rc = 1
    harness.write_index(g)
    bad = [r["label"] for r in harness.RESULTS if "error" in r]
    print(f"{g}: {len(harness.RESULTS)} launches, {len(bad)} failed {bad}")
    rc |= bool(bad)
sys.exit(rc)
