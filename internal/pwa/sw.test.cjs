// The service worker, with a cache and a network of its own: node --test internal/pwa/sw.test.cjs
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const origin = "https://site.test";

/** The worker as pwa.go writes it, its cache (URL to response) and its network (network.answer). */
function worker() {
  const source = fs.readFileSync(path.join(__dirname, "sw.js"), "utf8")
    .replace("__CACHE__", "snowglobe-1").replace("__SHELL__", "[]").replace("__ISOLATE__", "false").replace("__BLOBS__", '""');
  const cached = new Map(), handlers = {}, network = {};
  const key = (r) => new URL(typeof r === "string" ? r : r.url, `${origin}/`).href;
  const cache = { put: async (r, response) => void cached.set(key(r), response) };
  const context = {
    URL, Headers, Response, location: new URL(`${origin}/sw.js`),
    self: { registration: { scope: `${origin}/` }, addEventListener: (name, f) => { handlers[name] = f; } },
    caches: { open: async () => cache, match: async (r) => cached.get(key(r))?.clone() },
    fetch: async () => network.answer(),
  };
  vm.runInNewContext(source, context);
  const visit = async () => {
    let answer;
    handlers.fetch({ request: { url: `${origin}/`, method: "GET", mode: "navigate", headers: new Headers() }, respondWith: (p) => { answer = p; } });
    const response = await answer;
    await new Promise((done) => setImmediate(done)); // the copy is kept behind the answer
    return response;
  };
  return { network, visit };
}

/** A response as the network gives it: type and redirected are not a constructor's to set. */
function response(body, status, props = {}) {
  const r = new Response(body, { status });
  const as = { type: "basic", redirected: false, ...props };
  for (const [name, value] of Object.entries(as)) Object.defineProperty(r, name, { value });
  r.clone = () => response(body, status, props);
  return r;
}

test("only a page that loaded replaces the offline copy", async () => {
  for (const [what, bad] of Object.entries({
    "a 404": () => response("not found", 404),
    "a 503": () => response("deploying", 503),
    "a page from elsewhere": () => response("log in", 200, { type: "cors" }),
    "a page redirected to": () => response("log in", 200, { redirected: true }),
  })) {
    const { network, visit } = worker();
    network.answer = () => response("the app", 200);
    await visit();
    network.answer = bad;
    assert.equal(await (await visit()).text(), await bad().text(), `${what} is still what the visitor sees`);
    network.answer = () => { throw new TypeError("offline"); };
    assert.equal(await (await visit()).text(), "the app", `offline after ${what}`);
    // A newer page that loads is the new offline copy
    network.answer = () => response("the next app", 200);
    await visit();
    network.answer = () => { throw new TypeError("offline"); };
    assert.equal(await (await visit()).text(), "the next app");
  }
});
