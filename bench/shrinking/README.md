# Shrink quality benchmark

Runs shrink-quality benchmarks against `homun` and [`rapid`](https://pgregory.net/rapid) and writes a Markdown report. There are two suites:

| Suite | Source | Report |
|---|---|---|
| `challenge` (default) | every challenge from [jlink/shrinking-challenge](https://github.com/jlink/shrinking-challenge) (13 entries) | [`REPORT.md`](REPORT.md) |
| `quality` | 46 tests ported from Hypothesis's [`test_shrink_quality.py`](https://github.com/HypothesisWorks/hypothesis/blob/a9914c7/hypothesis/tests/quality/test_shrink_quality.py) | [`REPORT-quality.md`](REPORT-quality.md) |

The `quality` suite works as a held-out set. homun's shrinker passes were tuned on the `challenge` suite, so `quality` shows whether the gains carry over to problems the passes were not tuned on.

This directory is a separate Go module, so `rapid` never enters the root module's dependency graph.

## Running

```bash
cd bench/shrinking
go run . -out REPORT.md                          # challenge suite, 100 seeds each, both libraries
go run . -suite quality -out REPORT-quality.md   # Hypothesis shrink-quality suite
go run . -run 'bound5|lengthlist' -lib homun -n 20
go run . -homun-max-shrinks 100000 -lib homun   # check whether the shrink budget is the limit
go test .                                        # validates challenge definitions and both runners
```

Or run `make bench-shrinking` from the repository root to regenerate both reports.

| Flag | Default | Meaning |
|---|---|---|
| `-suite` | `challenge` | `challenge`, `quality` or `all` |
| `-n` | 100 | trials (seeds) per challenge and library |
| `-run` | all | regexp selecting challenges |
| `-lib` | `homun,rapid` | libraries to run |
| `-checks` | 10000 | passing inputs tried before a trial gives up (matches the upstream rapid runner) |
| `-seed` | 1 | seed of trial 0; trial *i* uses `seed+i` |
| `-homun-max-shrinks` | library default | `homun.WithMaxShrinks` budget |
| `-top` | 5 | most common results listed per library |
| `-out` / `-json` | stdout / off | Markdown report path / raw per-trial JSON path |

## What is measured

Each trial searches for a failure, then shrinks it.

- **Found**: trials that found a failure.
- **Optimal**: share of found failures that reach the challenge's optimum. Each optimum is a library-neutral rule listed in the report. Libraries order integers differently, so the rule judges size and structure rather than one exact value wherever the upstream challenge allows it.
- **Distinct**: how many different final counterexamples came out of all trials. 1 means the shrinker always ends at the same result.
- **Shrink evals**: property evaluations after the first failure, including each library's final replay.

The counterexample is read from a log line that the property writes before failing. Both libraries keep the logs of the final shrunk run only (`homun.Result.Logs`, and rapid's last replay through an in-process `rapid.TB`), so the last tagged line is the shrunk result.

## Porting the Hypothesis tests

Hypothesis writes these tests as `minimal(strategy, condition)`, which means "the simplest value satisfying `condition`". The port turns each one into a property that fails when `condition` holds.

Hypothesis's expected values assume its own value ordering. For example, `"0"` is its simplest character, while homun's is `'a'`. So each optimum is restated in library-neutral terms, such as "10 copies of one character" instead of `"0"*10`. `quality_test.go` checks that every original Hypothesis expectation still counts as optimal under the restated rule.

Not ported:
- `fractions`
- 2\*\*256-sized integers (adapted to `int64`)
- mixed-type `one_of`
- `unique_by` on tuples
- sets of frozensets
- the Unicode case-folding text tests, which depend on Python's string model

## Fairness notes

- Both libraries get the same seeds, the same check count and the same list length bound (`maxLen = 100`; homun requires an explicit bound).
- Generators follow the upstream reference implementations. Where the two APIs differ:
  - **calculator**: rapid uses the jqwik-style 3:2 leaf/branch `OneOf`. homun uses `gen.Recursive(8, …)`.
  - **binheap**: homun draws "node" with `DrawBool(0.25)`. rapid uses `IntRange(0, 3) == 3`, which shrinks toward `nil` but follows rapid's biased integer distribution.
  - **lengthlist**: homun uses `FlatMap`. rapid uses `Custom` with dependent draws, as the challenge requires.
- Shrinking budgets are library defaults: homun stops after 1000 evaluations or 10 s, and rapid after 30 s.
- rapid reads its seed and check count from global flags, so all trials run sequentially in one process.
