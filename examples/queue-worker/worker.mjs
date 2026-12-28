import pg from "pg"; import Stripe from "stripe";
const stripe = new Stripe(process.env.STRIPE_SECRET_KEY, { maxNetworkRetries: 0 });
const db = new pg.Client(process.env.DATABASE_URL); await db.connect();
for (;;) {
  const { rows: [job] } = await db.query("update refunds set attempts = attempts + 1, status = 'working' where id = (select id from refunds where status in ('queued', 'retry', 'working') order by id limit 1) returning *");
  if (job) {
    try {
      const r = await stripe.refunds.create({ payment_intent: job.payment_intent, amount: job.amount }, { idempotencyKey: `${job.id}-${job.attempts}` });
      await db.query("update refunds set status = 'done', refund = $2 where id = $1", [job.id, r.id]);
    } catch (e) {
      await db.query("update refunds set status = $2 where id = $1", [job.id, job.attempts < 5 ? "retry" : "failed"]);
    }
  }
  await new Promise((r) => setTimeout(r, 100));
}
