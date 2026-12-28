// Pays a seller for one order from a Bridge wallet: node pay.mjs <order>
import { randomUUID } from "node:crypto";
import { existsSync, readFileSync, writeFileSync, renameSync } from "node:fs";

const FILE = "payouts.json";
const load = () => (existsSync(FILE) ? JSON.parse(readFileSync(FILE, "utf8")) : {});
const save = (all) => { writeFileSync(FILE + ".tmp", JSON.stringify(all)); renameSync(FILE + ".tmp", FILE); };

const order = process.argv[2];
const all = load();
if (all[order]?.status === "paid") {
  console.log(`order ${order} already paid: ${all[order].transfer}`);
  process.exit(0);
}

const res = await fetch("https://api.sandbox.bridge.xyz/v0/transfers", {
  method: "POST",
  headers: { "Api-Key": process.env.BRIDGE_API_KEY, "Idempotency-Key": randomUUID(), "Content-Type": "application/json" },
  body: JSON.stringify({
    amount: "42.00",
    on_behalf_of: "cust_1",
    client_reference_id: `order-${order}`,
    source: { payment_rail: "bridge_wallet", currency: "usdc", bridge_wallet_id: "bw_1" },
    destination: { payment_rail: "ach", currency: "usd", external_account_id: "ea_seller" },
  }),
});
const transfer = await res.json();
if (!res.ok) throw new Error(transfer.message ?? `Bridge answered ${res.status}`);

all[order] = { status: "paid", transfer: transfer.id };
save(all);
console.log(`order ${order} paid: ${transfer.id}`);
