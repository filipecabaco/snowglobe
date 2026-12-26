// What tune.mjs decides by

export function middle(values) {
  const v = [...values].sort((a, b) => a - b), mid = v.length >> 1;
  return v.length % 2 ? v[mid] : (v[mid - 1] + v[mid]) / 2;
}

// How much faster a visit of `tried` ms was than those before and after it: 0.1 is a tenth
export const gain = (before, tried, after) => 1 - tried / ((before + after) / 2);

// The settings to try together, best first: those that gained on their own, one value of each option
export function promising(tried) {
  const seen = new Set();
  return tried.filter((t) => t.gain > 0).sort((a, b) => b.gain - a.gain).filter(({ options }) => {
    const [key] = Object.keys(options);
    return !seen.has(key) && seen.add(key);
  }).map((t) => t.options);
}

// Whether a setting is kept: it gained at least `least`, and something in all rounds but one in six
export const kept = (gains, least) => middle(gains) >= least && gains.filter((g) => g <= 0).length <= Math.floor(gains.length / 6);
