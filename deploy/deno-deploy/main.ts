import { Relay, reply } from "../relay.mjs";

// The process owns one in-memory sequence space and a fresh boot ID.
// Deploy in one region. No keys, request logging or persistent mailbox.
const relay = new Relay(Number(Deno.env.get("TTL_SECONDS")));
setInterval(() => relay.sweep(), 1000);

Deno.serve(async (request, info) => {
  try {
    return await relay.fetch(request, info.remoteAddr.hostname);
  } catch {
    return reply(503);
  }
});
