// Channel push logic (2.8.0): flag detection, SSE parsing, which messages get
// pushed, and reconcile/reminder behaviour. Run: bun test (from mcp/)

import { describe, it, expect } from "bun:test";
import { channelEnabled, configValue, createChannel, mentionsMe, roomMatcher, sseParser } from "../src/channel.ts";

describe("channelEnabled", () => {
  it("needs a channel flag naming this server", () => {
    expect(channelEnabled("claude --dangerously-load-development-channels server:sidechat --continue")).toBe(true);
    expect(channelEnabled("claude --channels plugin:sidechat@mk")).toBe(true);
    expect(channelEnabled("claude --continue -- prompt mentioning server:sidechat")).toBe(false);
    expect(channelEnabled("claude --dangerously-load-development-channels server:other")).toBe(false);
    expect(channelEnabled("claude --dangerously-load-development-channels server:sidechat-uat")).toBe(false);
  });
});

describe("sseParser", () => {
  it("joins events split across chunks and multi-line data", () => {
    const got: Array<[string, string]> = [];
    const feed = sseParser((e, d) => got.push([e, d]));
    feed("event: connected\ndata: {\"username\":");
    feed("\"ansi\"}\n\nevent: ping\r\ndata: keepalive\r\n\r\ndata: a\ndata: b\n\n");
    expect(got).toEqual([["connected", '{"username":"ansi"}'], ["ping", "keepalive"], ["message", "a\nb"]]);
  });
});

describe("mentionsMe", () => {
  const m = (sender: string, mentions: string[]) => ({ id: 1, sender, content: "", timestamp: "", mentions });
  it("matches case-insensitively and skips own messages", () => {
    expect(mentionsMe(m("fenbot", ["Ansi"]), "ansi")).toBe(true);
    expect(mentionsMe(m("ansi", ["ansi"]), "ansi")).toBe(false);
    expect(mentionsMe(m("fenbot", ["jason"]), "ansi")).toBe(false);
  });
});

function harness(pending: any[], nowMs: number) {
  const pushes: Array<{ content: string; meta: Record<string, string> }> = [];
  const calls: string[] = [];
  const fetch = async (path: string, init?: RequestInit) => {
    calls.push(`${init?.method ?? "GET"} ${path}`);
    if (path.startsWith("/messages/pending-mentions")) return new Response(JSON.stringify({ messages: pending }));
    return new Response("{}");
  };
  const ch = createChannel({
    fetch,
    notify: async (content, meta) => { pushes.push({ content, meta }); },
    log: () => {},
    now: () => nowMs,
  });
  return { ch, pushes, calls };
}

describe("createChannel", () => {
  const t0 = Date.parse("2026-10-18T12:00:00Z");
  const old = { id: 7, sender: "fenbot", content: "old ask", timestamp: "2026-10-18T11:00:00Z", mentions: ["ansi"] };

  it("pushes pending on connect, then live mentions once, and marks them delivered", async () => {
    const { ch, pushes, calls } = harness([old], t0);
    await ch.onEvent("connected", JSON.stringify({ username: "ansi" }));
    const live = { id: 8, sender: "jason", content: "hi @ansi", timestamp: "2026-10-18T12:00:00Z", mentions: ["ansi"], reply_to_id: 5 };
    await ch.onEvent("message", JSON.stringify(live));
    await ch.onEvent("message", JSON.stringify(live));
    await ch.onEvent("message", JSON.stringify({ ...live, id: 9, mentions: ["fenbot"] }));
    await ch.onEvent("ping", "keepalive");
    expect(pushes.map((p) => p.meta)).toEqual([
      { kind: "mention", msg_id: "7", sender: "fenbot" },
      { kind: "mention", msg_id: "8", sender: "jason", reply_to: "5" },
    ]);
    expect(calls).toContain("POST /messages/7/delivered");
    expect(calls).toContain("POST /messages/8/delivered");
  });

  it("tags each push with the message's room", async () => {
    const { ch, pushes } = harness([], t0);
    await ch.onEvent("connected", JSON.stringify({ username: "ansi" }));
    await ch.onEvent("message", JSON.stringify({ id: 10, sender: "jason", content: "dm", timestamp: "2026-10-18T12:00:00Z", mentions: ["ansi"], room: "dm:ansi:jason" }));
    expect(pushes.map((p) => p.meta)).toEqual([{ kind: "mention", msg_id: "10", sender: "jason", room: "dm:ansi:jason" }]);
  });

  it("re-surfaces a mention unanswered for 30 min exactly once", async () => {
    const { ch, pushes } = harness([old], t0);
    await ch.onEvent("connected", JSON.stringify({ username: "ansi" }));
    await ch.reconcile();
    await ch.reconcile();
    expect(pushes.map((p) => p.meta.kind)).toEqual(["mention", "reminder"]);
    expect(pushes[1].content).toStartWith("Still unanswered after 60 min:");
  });

  it("pushes the token hint once on a 401 (2.8.8)", async () => {
    const { ch, pushes } = harness([], t0);
    await ch.authFailed();
    await ch.authFailed();
    expect(pushes.map((p) => p.meta)).toEqual([{ kind: "auth" }]);
    expect(pushes[0].content).toContain("install-mcp.sh --apply");
  });

  it("warns once when the token's hard cap is within 14 days (2.8.9)", async () => {
    const { ch, pushes } = harness([], t0);
    await ch.checkCap("2026-11-18T12:00:00.000Z"); // 31 days out: quiet
    expect(pushes).toEqual([]);
    await ch.checkCap("2026-10-28T12:00:00.000Z"); // 10 days out
    await ch.checkCap("2026-10-28T12:00:00.000Z");
    expect(pushes.map((p) => p.meta)).toEqual([{ kind: "auth" }]);
    expect(pushes[0].content).toContain("2026-10-28");
  });

  it("ignores messages before it knows who it is, and survives bad data", async () => {
    const { ch, pushes } = harness([], t0);
    await ch.onEvent("message", JSON.stringify(old));
    await ch.onEvent("message", "not json");
    expect(pushes).toEqual([]);
  });
});

describe("rooms and listen (4.5.0)", () => {
  it("roomMatcher handles *, dm, @name, slugs and exclusions", () => {
    const m = roomMatcher("*,-tsp,-@ray", true);
    expect([m("general"), m("tsp"), m("dm:jason:ray"), m("dm:ansi:jason"), m(undefined)]).toEqual([true, false, false, true, true]);
    const only = roomMatcher("tsp, dm", true);
    expect([only("general"), only("TSP"), only("dm:a:b")]).toEqual([false, true, true]);
    expect(roomMatcher("", true)("x")).toBe(true);
    expect(roomMatcher(undefined, false)("x")).toBe(false);
  });

  it("configValue reads the last KEY= line and strips quotes", () => {
    expect(configValue('BOT_NAME=a\nROOMS="tsp,dm"\nROOMS=general\n', "ROOMS")).toBe("general");
    expect(configValue("BOT_NAME=a\n", "LISTEN")).toBeUndefined();
  });

  it("pushes mentions only from its rooms, and every message from listen rooms", async () => {
    const pushes: Array<Record<string, string>> = [];
    const pending = [
      { id: 1, sender: "jason", content: "a", timestamp: new Date().toISOString(), mentions: ["ansi"], room: "general" },
      { id: 2, sender: "jason", content: "b", timestamp: new Date().toISOString(), mentions: ["ansi"], room: "tsp" },
    ];
    const ch = createChannel({
      fetch: async (path: string) => new Response(path.startsWith("/messages/pending-mentions") ? JSON.stringify({ messages: pending }) : "{}"),
      notify: async (_c, meta) => { pushes.push(meta); }, log: () => {}, rooms: "tsp", listen: "tsp",
    });
    await ch.onEvent("connected", JSON.stringify({ username: "ansi" }));
    const msg = (id: number, room: string, mentions: string[], sender = "fenbot") => ch.onEvent("message", JSON.stringify({ id, sender, content: "x", timestamp: "", mentions, room }));
    await msg(3, "general", ["ansi"]); // another session's room: skipped
    await msg(4, "tsp", []);           // listen room, no mention: kind=message
    await msg(5, "tsp", ["ansi"]);     // its own room's mention
    await msg(6, "tsp", [], "ansi");   // its own post: skipped
    expect(pushes.map((p) => `${p.kind}:${p.msg_id}`)).toEqual(["mention:2", "message:4", "mention:5"]);
    expect(ch.queueSize).toBe(1);
  });
});
