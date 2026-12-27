---
name: snowglobe-tuning
description: Use when a snowglobe site is slow in the browser or someone asks to make one faster, to try `--machine` / `snowglobe.machine`, `jit_threshold` or another armless option, `bench/tune.mjs`, `bench/run.mjs`, `snowglobe learn` or `--extender`. Covers finding what is slow, what to try in which order, and measuring it fairly. Every other build flag is in snowglobe-build.
---

# Making a site faster

Measure first, change one thing, measure again. In the order it pays:

1. **A current snowglobe.** Each release brings a newer armless, and a site keeps the one it was built with: rebuild it. (0.33 to 0.34 took a Python site's commands from 6.2 s to 3.9 s.)
2. **Exercises like what visitors do.** They decide which files are preloaded and, on one CPU, which code is compiled at the start.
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

They change the speed of the page's machine and never what the guest computes; natively they do nothing. An unknown option fails the build. `jit_threshold`, `jit_link` (`"loop"` or `false`), and on or off: `jit_merge`, `jit_refresh`, `jit_hints`, `jit_compact`, `jit_large_tables`, `jit_simd`, `jit_sqrt`, `jit_smp_stores`, `long_runs`, `large_tlb`, `write_filter`, `low_memory`. Only the first is likely to gain anything; the others are on where they help, and are there to compare with or to work around a browser.

Let the tuner choose, on a build **without** `--machine` and with exercises that take a second or more in all:

```sh
node bench/tune.mjs dist/my-app --only jit_threshold      # about 20 minutes
node bench/tune.mjs dist/my-app                           # most options: up to an hour or more
```

Run it in the background, say how long it takes, and leave the computer otherwise idle. It ends with the label to add, or `armless's defaults: nothing to set`. That second answer is the usual one: report it and stop, don't look for a winner by hand.

If it finds one: add the label, rebuild, open the page in Safari and Firefox too (it was chosen in Chromium and applies to all), and write next to the label what it gained, on which workload and with which snowglobe version. Tune again, without the label, when armless changes.

## Measuring fairly

- One visit proves nothing: shared CI runners differ by up to 13% on the same build.
- Take turns: old, new, new, old. All of one and then all of the other measures what else the computer did meanwhile.
- The best of many tries looks better than it is. Try it again, alone, before believing it (6.5% became 0.7% that way).
- Rebuild both sides. A new `armless.wasm` under an old snapshot is not what visitors will get.
- Report medians with their range and the number of runs, and say so when they overlap.

More: https://filipecabaco.github.io/snowglobe/docs/building/#extenders, the "Benchmarks" section of the README, and armless's own skill for its options and code, https://github.com/filipecabaco/armless/tree/main/skills/armless-performance
