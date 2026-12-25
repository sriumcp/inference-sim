# Two inputs that code does not show, measured on a CPU

Two properties of a model depend on its trained weights and on the text it writes, so no reading of code gives them:

- **expert use**: how unevenly a mixture-of-experts model spreads tokens over its experts (the catalog's `routing_spread`);
- **the accept rate**: how many drafted tokens speculative decoding accepts, at every draft length.

Both are measured once, when a model is added, from the published weights. No GPU and no timing enter, so one measurement holds for
every GPU, engine and precision of the model.

## The method

1. **Take text the model wrote itself.** The accept rate asks how often the draft layer guesses what this model says next. Text by another
   model is a different question: for MiMo-7B it reads about 6 points lower at the same positions. Look for a published data set of the
   model's answers, of the kind of request to be simulated (coding, with thinking on, unless there is a reason for another). 40 answers
   of 640 tokens are enough for an interval of a few percent. A model that fits in memory writes its own answers.
2. **Run the model over that text once.** One layer at a time is fetched, applied to every text and dropped, so the memory needed is that of
   one layer, not of the model. Every expert is used: on GLM-5, keeping only the experts with 90% of the router's weight lowers the accept
   rate by 3 points.
3. **Run the draft layer from every position of the text at once**, 8 tokens deep. This gives, for each position, how many drafted tokens
   would be accepted. With greedy drafting a drafted token is accepted if the text continues with it.
4. **Walk the text as a server does**: at a position, draft K tokens, accept the prefix that agrees, move past it and the one token the
   model adds, and draft again. The mean number of tokens per step is the accept length at K. One pass gives it for K = 1 to 8, with a
   95% interval from resampling the texts.
5. **Count experts in the same pass.** Expert use needs no more runs.

## The commands

    python measure.py accept-rate --repo <hub name> --folder <folder> --texts <texts.jsonl> [--drafter <hub name of an EAGLE-3 model>]
    python record.py --result <folder>/accept-rate.json --model <catalog name> [--also <same model, other precision>] \
        --text-source '<data set and which rows>' --thinking on --category coding
    (cd ../../../../.. && go run ./validate/cmd/unmeasured-models <catalog name>)

The texts file has one JSON object per line, with `prompt` and `answer`. A mixture-of-experts model without a draft layer uses
`measure.py expert-use`, which reads only the experts that hold 90% of the router's weight; that is safe for expert use, where it changes
the number of distinct experts by less than 1%. The first command resumes at the layer where it stopped. The second writes the model's
entry in the catalog and in the acceptance registry, and nothing is typed by hand. The third names whatever is still missing.

## When a result must not be recorded

`measure.py` states `own_text`, and `record.py` refuses an accept rate without it. The check is the model's own loss on the text: written by
the model, most tokens are nearly certain (median loss below 0.3, and the model's first choice at 70% of positions or more). Two other
conditions are for the person who measures:

- The text must have been written at a known temperature before sampled drafting is measured on it. Greedy drafting needs no such fact.
- Expert use depends on the text too. The catalog names the text beside the value; compare spreads only between like texts.

## How the numbers are used

The accept rate of a run is, in this order: the value the scenario states; a published measurement for the same model, method and draft
length; the measurement made here. A benchmark run that recorded its accept length is therefore simulated with the recorded value.
Tripod's core uses the measured expert use. The standard BLIS core assumes that experts are used evenly, as its coefficients were fitted
under that assumption, and says so in each result.

## Checks of the method

- `validate.py` compares the command with the full computation. It is for changing the method, not for measuring a model.
- MiMo-7B, 12 answers, draft length 4: speculative decoding run for real gives 1.800 tokens per step; the replay above gives 1.800.
- The comparison with published accept curves is in the commit that added each measurement.

Needs Python with torch, transformers, tokenizers, requests, safetensors and jinja2. The 8-bit kernel (`linear8.cpp`) is compiled at
first use with g++ and needs a CPU with AMX; without one PyTorch does the work, more slowly. With 4 cores and 16 GB, a model of 400 to
750 billion parameters takes 40 minutes to 2 hours, most of it download.

    python -m pytest test_cpu_measure.py
