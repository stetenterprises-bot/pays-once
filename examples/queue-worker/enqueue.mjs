import pg from "pg";
const c = new pg.Client(process.env.DATABASE_URL); await c.connect();
await c.query("insert into refunds (id, payment_intent, amount) values ('rf_1', 'pi_1Order', 700) on conflict do nothing");
await c.end(); console.log("queued");
