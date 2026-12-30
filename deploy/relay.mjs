// Shared Fetch API implementation of daemon/internal/signalrelay. Only
// opaque envelopes, expiry times and short-lived rate buckets live here.
const maxBody = 16384;
const bootHeader = "Pane-Relay-Boot";
const maxAfter = 18446744073709551615n;

export function reply(status, data, boot) {
  const headers = new Headers({ "Cache-Control": "no-store" });
  if (boot) headers.set(bootHeader, boot);
  if (status === 405) headers.set("Allow", "GET, POST");
  if (status === 429) headers.set("Retry-After", "1");
  if (data !== undefined) headers.set("Content-Type", "application/json");
  return new Response(data === undefined ? null : JSON.stringify(data), { status, headers });
}

export function route(request) {
  // Inspect the original path before URL normalization can discard
  // percent-encoded dot segments. Query escapes are handled separately.
  if (request.url.split("?", 1)[0].includes("%")) return { error: 400 };
  const url = new URL(request.url);
  const path = url.pathname;
  if (path === "/healthz" && request.method === "GET") return { health: true };
  const match = /^\/v1\/signal\/channels\/([^/]+)\/messages$/.exec(path);
  if (!match) return { error: 404 };
  if (!/^[A-Za-z0-9_-]{43}$/.test(match[1])) return { error: 400 };
  return { id: match[1], url };
}

function query(url) {
  const values = new Map();
  for (const [key, value] of url.searchParams) {
    if ((key !== "after" && key !== "wait") || values.has(key) || !/^[0-9]+$/.test(value)) return;
    const digits = value.replace(/^0+/, "") || "0";
    if (digits.length > 20) return;
    values.set(key, BigInt(digits));
  }
  const after = values.get("after") ?? 0n;
  const wait = values.get("wait") ?? 0n;
  if (after <= maxAfter && wait <= 25n) return { after, wait: Number(wait) };
}

function decodedSize(value) {
  if (typeof value !== "string" || !/^[A-Za-z0-9_-]+$/.test(value) || value.length % 4 === 1) return -1;
  const base64 = value.replaceAll("-", "+").replaceAll("_", "/");
  const decoded = atob(base64 + "=".repeat((4 - base64.length % 4) % 4));
  // Re-encode to reject non-zero unused bits in the last sextet.
  return btoa(decoded).replace(/=+$/, "") === base64 ? decoded.length : -1;
}

async function envelope(request) {
  if (Number(request.headers.get("Content-Length")) > maxBody) return 413;
  const reader = request.body?.getReader();
  if (!reader) return 400;
  const bytes = new Uint8Array(maxBody);
  let size = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value.length > maxBody - size) {
        void reader.cancel().catch(() => {});
        return 413;
      }
      bytes.set(value, size);
      size += value.length;
    }
  } catch {
    return 413;
  } finally {
    reader.releaseLock();
  }
  try {
    const raw = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes.subarray(0, size));
    const box = JSON.parse(raw);
    if (!box || Object.keys(box).length !== 3 || box.v !== 1 ||
        decodedSize(box.nonce) !== 12 || decodedSize(box.ciphertext) < 16) return 400;
    // At this point all three required keys and both strings are known
    // colon-free. Each extra member (even an escaped duplicate collapsed
    // by JSON.parse) adds a colon. The sole number must be an integer 1.
    if (raw.split(":").length !== 4 || !/:\s*1\s*[,}]/.test(raw)) return 400;
    return box;
  } catch {
    return 400;
  }
}

export class Limits {
  buckets = new Map();

  allow(key, rate, burst) {
    const now = Date.now();
    let b = this.buckets.get(key);
    if (!b) {
      if (this.buckets.size >= 32768) return false;
      b = { tokens: burst, last: now };
      this.buckets.set(key, b);
    }
    b.tokens = Math.min(burst, b.tokens + Math.max(0, now - b.last) * rate / 1000);
    b.last = now;
    if (b.tokens < 1) return false;
    b.tokens--;
    return true;
  }

  sweep(now) {
    for (const [key, b] of this.buckets) {
      if (now - b.last >= 60000) this.buckets.delete(key);
    }
  }
}

class Mailbox {
  entries = [];
  waiters = new Set();
  touched = Date.now();

  prune(now) {
    this.entries = this.entries.filter(entry => entry.expires > now);
  }

  wake() {
    for (const resume of this.waiters) resume();
  }

  wait(ms, signal) {
    return new Promise(resolve => {
      const resume = () => {
        clearTimeout(timer);
        this.waiters.delete(resume);
        signal.removeEventListener("abort", resume);
        resolve();
      };
      const timer = setTimeout(resume, ms);
      this.waiters.add(resume);
      signal.addEventListener("abort", resume, { once: true });
    });
  }
}

export class Relay {
  boot = Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join("");
  sequence = 0;
  boxes = new Map();
  ips = new Limits();
  channels = new Limits();

  constructor(ttlSeconds = 60) {
    const seconds = Number(ttlSeconds);
    this.ttl = 1000 * (Number.isFinite(seconds) && seconds ? Math.min(120, Math.max(10, seconds)) : 60);
  }

  sweep() {
    const now = Date.now();
    let next = Infinity;
    for (const [id, box] of this.boxes) {
      box.prune(now);
      if (box.entries.length) next = Math.min(next, box.entries[0].expires);
      else if (!box.waiters.size && now - box.touched > 30000) this.boxes.delete(id);
    }
    this.ips.sweep(now);
    this.channels.sweep(now);
    return next;
  }

  box(id) {
    if (this.boxes.has(id)) return this.boxes.get(id);
    if (this.boxes.size >= 2048) {
      let oldest;
      const now = Date.now();
      for (const [key, box] of this.boxes) {
        box.prune(now);
        if (!oldest || !box.entries.length || box.touched < oldest.touched) oldest = { key, touched: box.touched };
        if (!box.entries.length) break;
      }
      const evicted = this.boxes.get(oldest.key);
      this.boxes.delete(oldest.key);
      evicted.wake();
    }
    const box = new Mailbox();
    this.boxes.set(id, box);
    return box;
  }

  // Cloudflare charges the IP bucket in a separate object before routing.
  // Deno supplies the socket's peer address here.
  async fetch(request, ip) {
    const { id, url, error, health } = route(request);
    if (health) return reply(200, { ok: true });
    if (ip !== undefined && !this.ips.allow(ip, 20, 100)) return reply(429, undefined, this.boot);
    const send = (status, data) => reply(status, data, this.boot);
    if (error) return send(error);
    if (!this.channels.allow(id, 8, 48)) return send(429);
    if (request.method === "POST") {
      const data = await envelope(request);
      if (typeof data === "number") return send(data);
      // No await between assigning a sequence, publishing and waking all
      // readers. Only the wire fields are returned, never the internal TTL.
      const now = Date.now();
      const box = this.box(id);
      box.prune(now);
      const expires = now + this.ttl;
      const receipt = { seq: ++this.sequence, expiresAtUtc: new Date(expires).toISOString() };
      const message = { ...receipt, receivedAtUtc: new Date(now).toISOString(), envelope: data };
      if (box.entries.length === 16) box.entries.shift();
      box.entries.push({ expires, message });
      box.touched = now;
      box.wake();
      return send(201, receipt);
    }
    if (request.method !== "GET") return send(405);
    const q = query(url);
    if (!q) return send(400);
    const boot = request.headers.get(bootHeader);
    if (boot && boot !== this.boot) q.wait = 0;
    if (!q.wait && !this.boxes.has(id)) return send(200, { messages: [] });
    const box = this.box(id);
    const deadline = Date.now() + q.wait * 1000;
    for (;;) {
      if (this.boxes.get(id) !== box) return send(200, { messages: [] });
      const now = Date.now();
      box.prune(now);
      const messages = box.entries.filter(e => e.message.seq > q.after).map(e => e.message);
      if (messages.length || now >= deadline || request.signal.aborted) return send(200, { messages });
      if (!box.entries.length) box.touched = now;
      await box.wait(deadline - now, request.signal);
    }
  }
}
