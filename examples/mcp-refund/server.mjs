// A tool server for agents with one tool: refund_order.
import { createInterface } from "node:readline";
const say = (id, result) => process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id, result }) + "\n");
async function refund({ charge, amount }) {
  for (let attempt = 1; ; attempt++) {
    try {
      const r = await fetch("https://api.stripe.com/v1/refunds", { method: "POST", headers: { Authorization: `Bearer ${process.env.STRIPE_SECRET_KEY}` }, body: new URLSearchParams({ charge, amount }) });
      if (r.status >= 500) throw new Error("stripe " + r.status);
      const body = await r.json();
      return r.ok ? { content: [{ type: "text", text: "Refunded: " + body.id }] } : { isError: true, content: [{ type: "text", text: body.error.message }] };
    } catch (e) {
      if (attempt === 3) return { isError: true, content: [{ type: "text", text: String(e) }] };
      await new Promise((r) => setTimeout(r, 200 * attempt));
    }
  }
}
for await (const line of createInterface({ input: process.stdin })) {
  const m = JSON.parse(line);
  if (m.method === "initialize") say(m.id, { protocolVersion: m.params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "refunds", version: "1.0.0" } });
  if (m.method === "tools/call") say(m.id, await refund(m.params.arguments));
}
