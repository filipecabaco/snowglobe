#!/usr/bin/env node
// Checks that a built site's programs reach the internet from the page: types a command into it in
// Chromium and waits for the output to have the text a working network gives. `snowglobe run`
// can't tell: outside a browser a guest has connections a page can't make.
//
//   node bench/online.mjs SITE_DIR COMMAND EXPECTED [--channel chrome] [--timeout SECONDS]
//
// EXPECTED mustn't be in COMMAND, which the terminal echoes.
import { parseArgs } from "node:util";
import { chromium } from "playwright";
import { serve } from "./server.mjs";

const { values: opt, positionals } = parseArgs({
  allowPositionals: true,
  options: { channel: { type: "string" }, timeout: { type: "string", default: "60" } },
});
const [site, command, expected] = positionals;
if (positionals.length !== 3 || !expected || command.includes(expected)) {
  console.error("usage: node bench/online.mjs SITE_DIR COMMAND EXPECTED (which COMMAND doesn't contain)");
  process.exit(2);
}
const timeout = Number(opt.timeout) * 1000;

const server = await serve(site);
const browser = await chromium.launch({ channel: opt.channel });
let text = "";
let found = false;
try {
  const page = await browser.newPage();
  page.on("console", (m) => ["error", "warning"].includes(m.type()) && console.error(`page: ${m.text()}`.slice(0, 300)));
  await page.addInitScript(() => {
    const decoder = new TextDecoder();
    let value;
    window.__text = "";
    Object.defineProperty(window, "snowglobe", {
      configurable: true,
      get: () => value,
      set(v) {
        value = v;
        v?.emulator?.on("console", (bytes) => { window.__text += decoder.decode(bytes, { stream: true }); });
      },
    });
  });
  await page.goto(server.url);
  await page.waitForFunction(() => performance.getEntriesByName("snowglobe:running").length, null, { timeout: 240_000 });
  // The network or the server on the other side may fail once: a site that is offline always does
  for (let attempt = 1; attempt <= 3 && !found; attempt++) {
    await page.evaluate((c) => { window.__text = ""; window.snowglobe.emulator.console_input(c + "\r"); }, command);
    found = await page.waitForFunction((e) => window.__text.includes(e), expected, { timeout, polling: 100 }).then(() => true, () => false);
    text = await page.evaluate(() => window.__text);
  }
} finally {
  await browser.close();
  await server.close();
}
console.log(found ? `${site}: online` : `${site}: no "${expected}" in:\n${text.slice(-2000)}`);
process.exit(found ? 0 : 1);
