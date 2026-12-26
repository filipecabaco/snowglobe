import assert from "node:assert/strict";
import { test } from "node:test";
import { gain, kept, promising } from "./tune-lib.mjs";

test("a gain is over the visits before and after, so a computer getting slower is none", () => {
  assert.ok(Math.abs(gain(100, 90, 100) - 0.1) < 1e-9);
  assert.equal(gain(100, 150, 200), 0);
});

test("only settings that gained are tried together, the best value of each", () => {
  const tried = [
    { options: { jit_threshold: 512 }, gain: 0.02 },
    { options: { jit_link: false }, gain: -0.4 },
    { options: { jit_threshold: 1024 }, gain: 0.05 },
    { options: { large_tlb: false }, gain: 0.03 },
  ];
  assert.deepEqual(promising(tried), [{ jit_threshold: 1024 }, { large_tlb: false }]);
});

test("a setting is kept when it gains enough, in nearly every round", () => {
  assert.equal(kept([0.1, 0.1, 0.1, 0.1, 0.1, 0.1], 0.03), true);
  assert.equal(kept([0.02, 0.02, 0.02, 0.02, 0.02, 0.02], 0.03), false);
  assert.equal(kept([0.1, 0.1, 0.1, 0.1, 0.1, -0.2], 0.03), true);
  assert.equal(kept([0.2, 0.2, 0.2, 0.2, -0.2, -0.2], 0.03), false);
});
