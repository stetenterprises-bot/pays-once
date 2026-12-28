// Pays the courier when a delivery is confirmed. A repeated event is answered and ignored.
import { createServer } from "node:http";
import { DatabaseSync } from "node:sqlite";
const db = new DatabaseSync("courier.sqlite");
db.exec("create table if not exists paid (delivery text primary key, transfer text)");
createServer(async (req, res) => {
  let body = ""; for await (const c of req) body += c;
  const { data: { object: d } } = JSON.parse(body);
  const done = () => res.end("{}");
  if (db.prepare("select 1 from paid where delivery = ?").get(d.id)) return done();
  const r = await fetch("https://api.stripe.com/v1/transfers", { method: "POST", headers: { Authorization: "Bearer sk_test_x" }, body: new URLSearchParams({ amount: "800", currency: "usd", destination: "acct_1Courier", transfer_group: d.id }) });
  const t = await r.json();
  db.prepare("insert or ignore into paid values (?, ?)").run(d.id, t.id);
  done();
}).listen(8080);
