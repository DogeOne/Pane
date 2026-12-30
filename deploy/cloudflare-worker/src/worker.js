import { Relay, reply, route } from "../../relay.mjs";

const quotaURL = "https://quota.invalid/check";

export default {
  async fetch(request, env) {
    try {
      const { id, health, error } = route(request);
      if (health) return reply(200, { ok: true });
      const objects = env.MAILBOXES;
      const get = name => objects.get(objects.idFromName(name));
      // One IP bucket across channels and edge isolates. Only the trusted
      // edge header selects it. No channel ID or request body is forwarded.
      const ip = request.headers.get("CF-Connecting-IP") || "unknown";
      const quota = await get("ip/" + ip).fetch(new Request(quotaURL));
      if (quota.status !== 204) return quota;
      if (error) return reply(error);
      return await get("channel/" + id).fetch(request);
    } catch {
      return reply(503);
    }
  },
};

export class ChannelMailbox {
  constructor(state, env) {
    this.storage = state.storage;
    this.relay = new Relay(env.TTL_SECONDS);
    this.alarmAt = Infinity;
  }

  async fetch(request) {
    // This URL can only be issued by the entry Worker to an IP object.
    if (request.url === quotaURL) {
      return reply(this.relay.ips.allow("client", 20, 100) ? 204 : 429);
    }
    const response = await this.relay.fetch(request);
    if (response.status === 201) await this.schedule();
    return response;
  }

  async schedule() {
    const next = this.relay.sweep();
    if (next >= this.alarmAt) return;
    this.alarmAt = next;
    try {
      await this.storage.setAlarm(next);
    } catch (error) {
      this.alarmAt = Infinity;
      throw error;
    }
  }

  async alarm() {
    // Only the deadline uses storage. An evicted object already lost all
    // ciphertext and starts with a fresh boot identifier.
    this.alarmAt = Infinity;
    await this.schedule();
  }
}
