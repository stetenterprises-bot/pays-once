// Pays a seller for one order through PayPal Payouts: node payout.mjs <order>
import { existsSync, readFileSync, writeFileSync, renameSync } from "node:fs";

const API = "https://api-m.sandbox.paypal.com";
const FILE = "payouts.json";
const order = process.argv[2];
const paid = existsSync(FILE) ? JSON.parse(readFileSync(FILE, "utf8")) : {};
if (paid[order]) {
  console.log(`order ${order} already paid: ${paid[order]}`);
  process.exit(0);
}

const login = Buffer.from(`${process.env.PAYPAL_CLIENT_ID}:${process.env.PAYPAL_SECRET}`).toString("base64");
const token = await fetch(`${API}/v1/oauth2/token`, { method: "POST", headers: { Authorization: `Basic ${login}` }, body: new URLSearchParams({ grant_type: "client_credentials" }) }).then((r) => r.json());

const res = await fetch(`${API}/v1/payments/payouts`, {
  method: "POST",
  headers: { Authorization: `Bearer ${token.access_token}`, "Content-Type": "application/json" },
  body: JSON.stringify({
    sender_batch_header: { sender_batch_id: `order-${order}`, email_subject: "You have a payout!" },
    items: [{ recipient_type: "EMAIL", receiver: "seller@example.com", amount: { value: "42.00", currency: "USD" }, sender_item_id: order }],
  }),
});
const body = await res.json();
// PayPal refuses a batch id that it has seen in the last 30 days, and links to the batch it made then: the order is paid.
const first = body.name === "USER_BUSINESS_ERROR" && body.links?.find((l) => l.href.includes("/v1/payments/payouts/"));
if (!res.ok && !first) throw new Error(body.message);

paid[order] = first ? first.href.split("/").pop() : body.batch_header.payout_batch_id;
writeFileSync(FILE + ".tmp", JSON.stringify(paid));
renameSync(FILE + ".tmp", FILE);
console.log(`order ${order} paid: ${paid[order]}`);
