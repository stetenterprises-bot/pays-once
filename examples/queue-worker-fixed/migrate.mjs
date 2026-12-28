import pg from "pg";
const c = new pg.Client(process.env.DATABASE_URL); await c.connect();
await c.query("create table refunds (id text primary key, payment_intent text, amount int, status text not null default 'queued', attempts int not null default 0, refund text)");
await c.end();
