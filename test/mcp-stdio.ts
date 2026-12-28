// Drive the MCP over stdio (used by test/clients-rooms.sh): args BASE TOKEN, then JSON tool calls {name, args}.
const [base, token, ...calls] = process.argv.slice(2);
const p = Bun.spawn(["bun", "mcp/src/server.ts"], { env: { ...process.env, SIDECHAT_URL: base, SIDECHAT_TOKEN: token }, stdin: "pipe", stdout: "pipe", stderr: "ignore" });
const reader = p.stdout.getReader(); let buf = ""; const dec = new TextDecoder();
async function rpc(id: number, method: string, params: any) {
  p.stdin.write(JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n"); p.stdin.flush();
  for (;;) {
    const nl = buf.indexOf("\n");
    if (nl >= 0) { const line = buf.slice(0, nl); buf = buf.slice(nl + 1); const m = JSON.parse(line); if (m.id === id) return m; continue; }
    const { value, done } = await reader.read(); if (done) throw new Error("mcp exited"); buf += dec.decode(value);
  }
}
await rpc(1, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "e2e", version: "0" } });
p.stdin.write(JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) + "\n");
const out: any = {};
out.tools = (await rpc(2, "tools/list", {})).result.tools.map((t: any) => t.name);
let id = 3;
for (const c of calls) { const { name, args } = JSON.parse(c); const r = await rpc(id++, "tools/call", { name, arguments: args }); out[name + "#" + id] = r.result?.content?.[0]?.text ?? r.error ?? r.result; }
console.log(JSON.stringify(out));
p.kill();
