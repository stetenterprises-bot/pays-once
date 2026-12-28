// Pays a seller for one order: node pay.mjs <order>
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

const res = await fetch("https://api.stripe.com/v1/transfers", {
  method: "POST",
  headers: { Authorization: `Bearer ${process.env.STRIPE_SECRET_KEY}`, "Idempotency-Key": `order-${order}` },
  body: new URLSearchParams({ amount: "4200", currency: "usd", destination: "acct_1Seller", "metadata[order]": order }),
});
const transfer = await res.json();
if (!res.ok) throw new Error(transfer.error.message);

all[order] = { status: "paid", transfer: transfer.id };
save(all);
console.log(`order ${order} paid: ${transfer.id}`);
