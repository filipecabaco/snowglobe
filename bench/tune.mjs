#!/usr/bin/env node
// Finds the machine options a built site's own workload runs fastest with: its exercise commands,
// typed into the site in Chromium (run.mjs), with armless's defaults and with each other setting.
//
//   node bench/tune.mjs SITE_DIR [options]
//
// First every setting on its own, between two visits with the defaults, so that a computer that
// gets slower half way slows both. The ones that look faster are then put together, one by one, and
// each is kept only if it wins again in rounds of its own: the fastest of a dozen noisy times
// looks better than it is. Prints them as the label a site is built with. Options:
//
//   --only LIST      the options to try, e.g. jit_threshold,jit_link (all)
//   --rounds N       rounds of each setting on its own (3)
//   --confirm N      rounds that decide whether a setting is kept (6)
//   --gain PERCENT   what a setting must gain to be kept (3)
//   --out FILE       also writes every measurement here, as JSON
//   --channel NAME   as run.mjs's
import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs, promisify } from "node:util";
import { gain, kept, middle, promising } from "./tune-lib.mjs";

const { values: opt, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    only: { type: "string" },
    rounds: { type: "string", default: "3" },
    confirm: { type: "string", default: "6" },
    gain: { type: "string", default: "3" },
    out: { type: "string" },
    channel: { type: "string" },
  },
});
if (positionals.length !== 1) {
  console.error("usage: node bench/tune.mjs SITE_DIR [--rounds N] [--confirm N] [--gain PERCENT] [--out FILE]");
  process.exit(2);
}
const [site] = positionals;
const least = Number(opt.gain) / 100;

// Each option that changes only how fast a machine is, and its values besides armless's default
const SETTINGS = {
  jit_threshold: [512, 1024, 4096, 8192],
  jit_link: ["loop", false],
  jit_merge: [false],
  jit_refresh: [true],
  jit_compact: [false],
  jit_simd: [false],
  long_runs: [false],
  large_tlb: [false],
  write_filter: [false],
};

const run = JSON.parse(await readFile(path.join(site, "run.json"), "utf8"));
if (!run.exercise?.length) throw new Error(`${site} has no exercise commands to tune with (the label snowglobe.exercise)`);
if (run.machine) throw new Error(`${site} is built with ${JSON.stringify(run.machine)} already: tune a build without`);

const measured = [];
const dir = await mkdtemp(path.join(os.tmpdir(), "snowglobe-tune-"));
try {
  const only = opt.only?.split(",") ?? Object.keys(SETTINGS);
  for (const key of only) if (!SETTINGS[key]) throw new Error(`no option ${key} to try; there are ${Object.keys(SETTINGS).join(", ")}`);
  const singles = only.map((key) => [key, SETTINGS[key]]).flatMap(([key, values]) => values.map((value) => ({ [key]: value })));
  const alone = await compare({}, singles, Number(opt.rounds));
  let best = {};
  for (const options of promising(singles.map((options, i) => ({ options, gain: middle(alone[i]) })))) {
    const next = { ...best, ...options };
    const [gains] = await compare(best, [next], Number(opt.confirm));
    const keep = kept(gains, least);
    say(`${JSON.stringify(next)} over ${JSON.stringify(best)}: ${keep ? "kept" : "not kept"}`);
    if (keep) best = next;
  }
  if (opt.out) await writeFile(opt.out, JSON.stringify({ site: path.basename(path.resolve(site)), best, measured }, null, 2) + "\n");
  console.log(Object.keys(best).length ? `LABEL snowglobe.machine='${JSON.stringify(best)}'` : "armless's defaults: nothing to set");
} finally {
  await rm(dir, { recursive: true, force: true });
}

// Rounds of a visit with each of `others`, every other round backwards, and one with `base` before
// and after each: the gain of each of `others` in each round
async function compare(base, others, count) {
  const gains = others.map(() => []);
  let before = await visit(base);
  for (let round = 0; round < count; round++) {
    const order = others.map((_, i) => i);
    if (round % 2) order.reverse();
    for (const i of order) {
      const tried = await visit(others[i]);
      const after = await visit(base);
      gains[i].push(gain(before, tried, after));
      before = after;
    }
  }
  for (const [i, options] of others.entries()) say(`${JSON.stringify(options)}: ${percent(middle(gains[i]))} (${gains[i].map(percent).join(" ")})`);
  return gains;
}

// The ms one visit's exercise commands took
async function visit(options) {
  const args = [fileURLToPath(new URL("run.mjs", import.meta.url)), site, "--name", "tune", "--out-dir", dir, "--scenarios", "workload",
    "--reps", "1", "--settle", "0", "--machine", JSON.stringify(options), ...(opt.channel ? ["--channel", opt.channel] : [])];
  await promisify(execFile)(process.execPath, args, { maxBuffer: 1 << 26 });
  const result = JSON.parse(await readFile(path.join(dir, "tune.json"), "utf8"));
  const { total_ms: ms, commands } = result.scenarios.workload.reps[0];
  measured.push({ options, ms, commands: commands.map((c) => c.ms) });
  return ms;
}

function percent(g) {
  return `${g >= 0 ? "+" : ""}${(g * 100).toFixed(1)}%`;
}

function say(text) {
  console.error(`[${new Date().toISOString().slice(11, 19)}] ${text}`);
}
