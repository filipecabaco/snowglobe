---
name: snowglobe-tuning
description: Use when a snowglobe site is slow in the browser or someone asks to make one faster, to try `--machine` / `snowglobe.machine`, `jit_threshold` or another armless option, `bench/run.mjs`, `snowglobe learn` or `--extender`. Covers finding what is slow, what to try in which order, and measuring it fairly. Every other build flag is in snowglobe-build.
---

# Making a site faster

Measure first, change one thing, measure again. In the order it pays:

1. **A current snowglobe.** Each release brings a newer armless, and a site keeps the one it was built with: rebuild it. (0.33 to 0.34 took a Python site's commands from 6.2 s to 3.9 s.)
2. **Exercises like what visitors do.** They decide which files are preloaded and which code is compiled at the start.
3. **An extender**, for code the exercises don't reach.
4. **`--machine` options, last.** Tuned on two sites they gained 4% and nothing. Don't promise more.

## What is slow?

Needs a checkout of snowglobe, Node 22 and, once, `(cd bench && npm ci && npx playwright install chromium)`.

```sh
snowglobe build ./my-app --out dist/my-app
snowglobe pwa dist/my-app            # warm visits use its service worker
node bench/run.mjs dist/my-app       # bench-results/my-app.json and summary.md
```

| Slow | Look at |
|---|---|
| cold, 4G cold | Downloads: `snapshot_bytes` and `warm_pack_bytes` in `run.json`, `warm-report.json`. A smaller image; less running before `--ready`. |
| workload, the first time a command runs | `warm-report.json`: files read on demand. Add the command as an exercise. |
| workload, every time | The guest's computing: a current armless, an extender, then `--machine`. More `--cpus` only for programs that use them. |

`workload` types the site's exercises, so a site without any has none to measure.

## Extenders

What earlier runs of a program got compiled, so that a page compiles it whole at once. Put programs like the visitors' in `learn/` beside the Dockerfile, as executable files:

```sh
snowglobe learn ./my-app -o my-app.ext       # again with the same -o adds to it
snowglobe build ./my-app --extender my-app.ext --out dist/my-app
```

A snowglobe built from source has no native runtime of its own and `learn` needs one: use a release, or set `SNOWGLOBE_VM`. An extender works for the same build of the program only (the same `python3` package): learn again when the package changes. A wrong one costs time, never a wrong result.

## `--machine`: armless's speed options

```sh
snowglobe build ./my-app --machine '{"jit_threshold":8192}'
# or in the Dockerfile: LABEL snowglobe.machine='{"jit_threshold":8192}'
```

They change the speed of the page's machine and never what the guest computes; natively they do nothing. An unknown option fails the build. There are three:

| Option | |
|---|---|
| `jit_threshold` | How often a block of code runs before it is compiled. The only one likely to gain anything. |
| `jit_link` | `"loop"` or `false`: how compiled code goes from one block to the next. To work around a browser. |
| `jit_simd` | `false`: vector instructions without the browser's own. To work around a browser. |

`bench/run.mjs` tries one without a rebuild. Try `jit_threshold` at a half and at four times its default (2048), on exercises that take a second or more in all:

```sh
node bench/run.mjs dist/my-app --scenarios workload --name t8192 --machine '{"jit_threshold":8192}'
```

No gain is the usual answer: report it and stop. If one wins, check the page in Safari and Firefox too, and write next to the label what it gained, on which workload and with which snowglobe version. Measure again when armless changes.

## Measuring fairly

- One visit proves nothing: shared CI runners differ by up to 13% on the same build.
- Take turns: old, new, new, old. All of one and then all of the other measures what else the computer did meanwhile.
- The best of many tries looks better than it is. Try it again, alone, before believing it (6.5% became 0.7% that way).
- Rebuild both sides. A new `armless.wasm` under an old snapshot is not what visitors will get.
- Report medians with their range and the number of runs, and say so when they overlap.

More: https://snowglobe.build/docs/speed/, the "Benchmarks" section of the README, and armless's own skill for its options and code, https://github.com/filipecabaco/armless/tree/main/skills/armless-performance
