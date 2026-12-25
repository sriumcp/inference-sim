# Two inputs that code does not show, measured on a CPU

How unevenly a mixture-of-experts model uses its experts, and how many draft tokens speculative decoding accepts, depend on the
weights and the text. One command measures both from the published weights, without a GPU and without any timing:

    python measure.py expert-use  --repo <hub name> --folder <folder> --texts <texts.jsonl>
    python measure.py accept-rate --repo <hub name> --folder <folder> --texts <texts.jsonl>

It is run once per model, when the model is added. `spread` in its output is the catalog's `routing_spread`.

- A large model is streamed: one layer at a time is fetched, applied to the texts and dropped. For expert use, a layer fetches only the
  smallest set of experts that holds 90% of the router's weight. For the accept rate the same pass also runs the draft layer, uses every
  expert, and gives expert use as well.
- A model without experts that fits in memory writes its own answers with real speculative decoding, 256 tokens each, and the accepted
  drafts are counted.

`validate.py` compares the command with the full computation. It is for changing the method, not for measuring a model.

Two limits, both found by measuring:

- Leaving out experts is safe for expert use only. On GLM-5, keeping 90% of the router's weight moves the number of distinct experts by
  less than 1% but lowers the accept rate by 3 points; at 70% the accept rate falls by 14 points.
- The accept rate needs the model's own answers. For MiMo-7B, text by other models reads about 6 points lower at the same positions.

This supersedes `../routing_spread_stream.py`, which reads every expert over a new connection each time.

Needs Python with torch, transformers, tokenizers, requests, safetensors and jinja2. The 8-bit kernel (`linear8.cpp`) is compiled at
first use with g++ and needs a CPU with AMX; without one PyTorch does the work, more slowly.

    python -m pytest test_cpu_measure.py
