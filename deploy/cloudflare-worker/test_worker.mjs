// Run with Node 18+ from any directory. All traffic stays in memory.
import assert from "node:assert/strict";
import { webcrypto } from "node:crypto";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import { setTimeout as pause } from "node:timers/promises";
import worker, { ChannelMailbox } from "./src/worker.js";

globalThis.crypto ??= webcrypto;
const id = "1234567890123456789012345678901234567890123";
const path = key => "/v1/signal/channels/" + key + "/messages";
const target = path(id);
const boot = "Pane-Relay-Boot";
const envelope = { v: 1, nonce: "AAAAAAAAAAAAAAAA", ciphertext: "AAAAAAAAAAAAAAAAAAAAAA" };
const valid = JSON.stringify(envelope);

function client(fetch) {
  return async (status, method = "GET", url = target, body, headers, ip = "192.0.2.7", signal) => {
    const req = new Request("https://relay.invalid" + url, {
      method, headers: { "CF-Connecting-IP": ip, ...headers }, body, signal, duplex: "half",
    });
    const res = await fetch(req, ip);
    assert.equal(res.status, status, method + " " + url + " got " + res.status);
    assert.equal(res.headers.get("Cache-Control"), "no-store");
    if (status === 429) assert.equal(res.headers.get("Retry-After"), "1");
    if (status === 405) assert.equal(res.headers.get("Allow"), "GET, POST");
    if (status === 201 || status === 200 && url !== "/healthz") {
      assert.match(res.headers.get(boot), /^[0-9a-f]{32}$/);
      assert.match(res.headers.get("Content-Type"), /^application\/json/);
    }
    return res;
  };
}

function cloudflare(ttl) {
  const instances = new Map();
  const alarms = new Map();
  const env = {
    TTL_SECONDS: ttl,
    MAILBOXES: {
      idFromName: key => key,
      get(key) {
        if (!instances.has(key)) {
          const storage = { async setAlarm(when) { alarms.set(key, when); } };
          instances.set(key, new ChannelMailbox({ storage }, env));
        }
        return instances.get(key);
      },
    },
  };
  return {
    call: client(req => worker.fetch(req, env)),
    instances, alarms,
    async sweep() {
      for (const [key, when] of alarms) {
        if (when > Date.now()) continue;
        alarms.delete(key);
        await instances.get(key).alarm();
      }
    },
  };
}

// The entry point uses just the JavaScript subset of TypeScript. Bind the
// actual module to a fake Deno server, even on Node without a TS loader.
let generation = 0;
async function deno(ttl) {
  const source = await readFile(new URL("../deno-deploy/main.ts", import.meta.url), "utf8");
  const code = source.replace("../relay.mjs", new URL("../relay.mjs", import.meta.url).href);
  const interval = globalThis.setInterval;
  let handler, sweep;
  globalThis.Deno = { env: { get: () => ttl }, serve: fn => { handler = fn; } };
  globalThis.setInterval = fn => { sweep = fn; };
  try {
    await import("data:text/javascript;base64," + Buffer.from(code).toString("base64") + "#" + ++generation);
  } finally {
    delete globalThis.Deno;
    globalThis.setInterval = interval;
  }
  assert.equal(typeof sweep, "function");
  return { call: client((req, ip) => handler(req, { remoteAddr: { hostname: ip } })), sweep };
}

for (const runtime of [cloudflare, deno]) {
  const check = (name, fn) => test(runtime.name + " / " + name, { timeout: 6000 }, fn);

  check("routes, methods and strict uint64 parameters", async () => {
    const { call } = await runtime();
    assert.deepEqual(await (await call(200, "GET", "/healthz")).json(), { ok: true });
    await call(404, "GET", "/other");
    await call(404, "GET", target + "/");
    await call(405, "DELETE");
    for (const key of [id.slice(1), id + "0", id.slice(1) + "=", "%31" + id.slice(1)]) {
      await call(400, "POST", path(key), valid);
    }
    await call(400, "GET", target.replace("messages", "%6dessages"));
    for (const q of ["foo=1", "after=", "wait=", "after=1&after=0", "wait=1&wait=0", "wait=26",
      "after=-1", "after=+1", "wait=1.0", "wait=%ZZ", "after=1e2", "after=18446744073709551616"]) {
      await call(400, "GET", target + "?" + q);
    }
    const empty = await call(200, "GET", target + "?wait=00&after=18446744073709551615");
    assert.deepEqual(await empty.json(), { messages: [] });
  });

  check("streaming body cap and strict envelope validation", async () => {
    const { call } = await runtime();
    await call(413, "POST", target, valid, { "Content-Length": "16385" });
    const chunks = new ReadableStream({
      start(controller) {
        controller.enqueue(new Uint8Array(16384));
        controller.enqueue(new Uint8Array(1));
      },
    });
    await call(413, "POST", target, chunks);
    await call(413, "POST", target, "文".repeat(5500));
    for (const body of ["", "{}", "[]", "null", valid + "{}", valid.slice(0, -1),
      valid.replace("1", "1.0"), valid.replace("1", "1e0"),
      valid.replace('{"v":1', '{"v":1,"v":1'), valid.replace('{"v":1', '{"\\u0076":1,"v":1'),
      valid.replace("{", '{"nonce":null,'), new Uint8Array([255, 0, 1]),
      ...[{ hidden: null }, { v: true }, { v: 2 }, { v: "1" }, { nonce: null }, { nonce: [] },
        { nonce: envelope.nonce.slice(1) }, { nonce: envelope.nonce + "=" }, { nonce: "/".repeat(16) },
        { ciphertext: "A".repeat(20) }, { ciphertext: "A".repeat(21) + "B" },
        { ciphertext: envelope.ciphertext + "==" }, { ciphertext: "A".repeat(25) },
        { ciphertext: "A".repeat(22) + "\n" }].map(patch => JSON.stringify({ ...envelope, ...patch }))]) {
      await call(400, "POST", target, body);
    }
    const res = await call(201, "POST", target, valid.padEnd(16384));
    assert.equal((await res.json()).seq, 1);
    await call(201, "POST", target, JSON.stringify({ ciphertext: "-_".repeat(12), nonce: "_-".repeat(8), v: 1 }));
  });

  check("receipts, exact batch shape, sequence filter, isolation and FIFO", async () => {
    const { call } = await runtime();
    const posted = await call(201, "POST", target, valid);
    const receipt = await posted.json();
    assert.deepEqual(Object.keys(receipt).sort(), ["expiresAtUtc", "seq"]);
    assert.equal(receipt.seq, 1);
    assert.match(receipt.expiresAtUtc, /Z$/);
    const first = await call(200);
    assert.equal(first.headers.get(boot), posted.headers.get(boot));
    const { messages } = await first.json();
    const receivedAtUtc = messages[0].receivedAtUtc;
    assert.match(receivedAtUtc, /Z$/);
    assert.equal(Date.parse(receipt.expiresAtUtc) - Date.parse(receivedAtUtc), 60000);
    assert.deepEqual(messages, [{ ...receipt, receivedAtUtc, envelope }]);
    assert.deepEqual(await (await call(200, "GET", path("B".repeat(43)))).json(), { messages: [] });
    for (let i = 2; i <= 18; i++) assert.equal((await (await call(201, "POST", target, valid)).json()).seq, i);
    const batch = await (await call(200)).json();
    assert.deepEqual(batch.messages.map(m => m.seq), Array.from({ length: 16 }, (_, i) => i + 3));
    const after = await (await call(200, "GET", target + "?after=17")).json();
    assert.deepEqual(after.messages.map(m => m.seq), [18]);
  });

  check("concurrent wakeup, cursor mismatch, cancellation and timeout", async () => {
    const { call } = await runtime();
    const state = await call(201, "POST", target, valid);
    const headers = { [boot]: state.headers.get(boot) };
    const start = performance.now();
    const read = after => call(200, "GET", target + "?after=" + after + "&wait=2", undefined, headers);
    const readers = [read(1), read(1), read(1)];
    const ahead = read(2);
    await pause(35);
    await call(201, "POST", target, valid);
    for (const res of await Promise.all(readers)) {
      assert.deepEqual((await res.json()).messages.map(m => m.seq), [2]);
    }
    await call(201, "POST", target, valid);
    assert.deepEqual((await (await ahead).json()).messages.map(m => m.seq), [3]);
    const stale = await call(200, "GET", target + "?after=99&wait=2", undefined, { [boot]: "old" });
    assert.equal(stale.headers.get(boot), headers[boot]);
    assert.deepEqual(await stale.json(), { messages: [] });
    const abort = new AbortController();
    const pending = call(200, "GET", target + "?after=3&wait=25", undefined, headers, undefined, abort.signal);
    await pause(10);
    abort.abort();
    await pending;
    assert.ok(performance.now() - start < 1500, "reader slept to the long-poll timeout");
    const before = performance.now();
    assert.deepEqual(await (await call(200, "GET", target + "?after=3&wait=1")).json(), { messages: [] });
    assert.ok(performance.now() - before >= 950);
  });

  check("idle expiry, rearming and TTL bounds", async t => {
    let now = 1800000000000;
    const realNow = Date.now;
    Date.now = () => now;
    t.after(() => { Date.now = realNow; });
    for (const [ttl, duration] of [["1", 10000], ["999", 120000], ["0", 60000]]) {
      const { call, sweep, instances, alarms } = await runtime(ttl);
      const key = "channel/" + id;
      const first = await (await call(201, "POST", target, valid)).json();
      const expires = now + duration;
      assert.equal(Date.parse(first.expiresAtUtc), expires);
      now += 2000;
      await call(201, "POST", target, valid);
      if (alarms) assert.equal(alarms.get(key), expires);
      now = expires;
      await sweep();
      if (alarms) {
        assert.equal(alarms.get(key), expires + 2000);
        assert.equal(instances.get(key).relay.boxes.get(id).entries.length, 1);
      }
      assert.deepEqual((await (await call(200)).json()).messages.map(m => m.seq), [2]);
      now += 2000;
      await sweep();
      if (alarms) {
        assert.equal(alarms.size, 0);
        assert.equal(instances.get(key).relay.boxes.get(id)?.entries.length ?? 0, 0);
      }
      assert.deepEqual(await (await call(200)).json(), { messages: [] });
    }
  });

  check("IP and channel bursts, refill and restart", async t => {
    let now = Date.now();
    const realNow = Date.now;
    Date.now = () => now;
    t.after(() => { Date.now = realNow; });
    for (const sameIP of [false, true]) {
      const { call } = await runtime();
      const burst = sameIP ? 100 : 48;
      const attempt = (i, status) => call(status, "GET", sameIP ? path(String(i % 5).repeat(43)) : target,
        undefined, { "X-Forwarded-For": "198.51.100." + i }, sameIP ? "192.0.2.1" : "192.0.2." + i);
      const first = await attempt(0, 200);
      for (let i = 1; i < burst; i++) await attempt(i, 200);
      await attempt(burst, 429);
      now += sameIP ? 50 : 125;
      await attempt(burst, 200);
      await attempt(burst, 429);
      const restarted = await runtime();
      assert.notEqual((await restarted.call(200, "GET", sameIP ? path("0".repeat(43)) : target)).headers.get(boot), first.headers.get(boot));
    }
  });
}
