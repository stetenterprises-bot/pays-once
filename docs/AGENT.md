# Task: write `pays-once.json` for this project

You are a coding agent in a repository that moves money. `pays-once` tests such code for double payments: it runs the real, unchanged code in a sealed Linux sandbox, kills it at every moment where it can leave a trace, loses the provider's answers, repeats webhooks and requests, moves the clock, and counts the payments in a stand-in for the provider. It needs one file, `pays-once.json`, that says how to start the project and what asks for a payment. Your job is to write that file and to prove that it works.

You are done when `pays-once try .` shows the payment you expect, and `pays-once run .` gives a verdict that is not `NO_VERDICT`. A verdict that says the code pays twice is a success of your task, not a mistake to hide. **Do not change the project's payment, retry or storage code**, and do not fix what you find unless you are asked to.

If the command `pays-once` is missing, ask the person for it. It runs on Linux and in Docker. Everything it runs is offline: no real provider is reached, and no real key is needed. Never put a real key in the file.

## Step 1: find the payment

1. Find the lines that ask a provider for money: transfers, payouts, refunds, confirmed payment intents, captures, charges, paid invoices, subscriptions.
2. For each one, walk up the callers until you reach what starts it in production: a route, a webhook handler, a queue job, a cron command, a CLI command, a tool of an MCP server.
3. Choose the entry with the **most of the project's own logic** between it and the provider: its database rows, its retries, its queue. A webhook that queues a payout is a better choice than the helper that sends it.
4. If several entries can pay, start with the one that moves money **out** (transfers, payouts, refunds), then one that a queue or a webhook repeats.

Stand-ins exist for Stripe (`api.stripe.com`), PayPal (`api-m.paypal.com`, `api-m.sandbox.paypal.com`), Coinbase (`api.cdp.coinbase.com`, `api.coinbase.com`, `api.commerce.coinbase.com`) and Bridge (`api.bridge.xyz`, `api.sandbox.bridge.xyz`). Every other host answers `200 {}` with nothing behind it. If the payment goes to another company, describe that provider under `stand_ins` (step 2). Do it from the provider's own documentation, never from memory: what it says about repeated requests decides what counts as a second payment. If you cannot open its documentation, stop and say so.

## Step 2: write the file

Only `trigger` is required. Lines that start with `//` are allowed as comments.

```jsonc
{
  "name": "acme-payouts",
  // Run once, before the tests, with the network on. Prefer commands that run no install scripts.
  "setup": ["npm ci --ignore-scripts", "npm run build"],
  // Started empty for every history: postgres, mysql, redis. DATABASE_URL, MYSQL_URL and REDIS_URL are set for you
  // (user, password and database are all "app"; also PGHOST, MYSQL_HOST, REDIS_HOST and so on).
  "services": ["postgres", "redis"],
  // Run before every history and never crashed: create the tables and the rows that the payment needs.
  "prepare": "npm run migrate && node pays-once.seed.mjs",
  // The server or the worker that keeps running. It is started again after a crash. Join two processes with "&": "node web.js & node worker.js; wait"
  "start": "node dist/server.js",
  "ready": "http://127.0.0.1:3000/health",
  // What asks for the payment: exactly one of command, http, webhook, mcp.
  "trigger": { "http": { "method": "POST", "url": "http://127.0.0.1:3000/orders/42/pay", "headers": {}, "body": { "amount": 700 } }, "repeat": "caller" },
  // The scheduled job that production runs again and again: a cron command, a sweep, a reconciliation. Run after every restart and every clock jump.
  "tick": "node dist/cron/retry-payouts.js",
  // Only what the code needs to start. Fake values with the right shape: sk_test_x, whsec_test.
  "env": { "STRIPE_SECRET_KEY": "sk_test_x", "STRIPE_WEBHOOK_SECRET": "whsec_test" },
  // Where the provider sends its own webhooks in production. Leave it out only if production has none.
  "webhooks": [{ "provider": "stripe", "url": "http://127.0.0.1:3000/webhook", "secret": "whsec_test" }],
  // What already exists at the provider. A partial refund needs the charge with its full amount.
  "seed": { "stripe": [{ "id": "ch_1Order", "object": "charge", "amount": 5000, "currency": "usd", "status": "succeeded", "paid": true, "captured": true }] },
  // Optional: prints how many payments the project's own records call paid. Lets the test find lost payments too.
  "says_paid": "psql \"$DATABASE_URL\" -Atc \"select count(*) from payouts where status = 'paid'\"",
  // Optional: other host names that lead to a stand-in, and how long the code must be quiet before a history is over.
  "hosts": { "payments.internal": "stripe" },
  "settle_ms": 800
}
```

The other three triggers:

```jsonc
{ "command": "node pay.js order_42" }
{ "webhook": { "provider": "stripe", "url": "http://127.0.0.1:3000/webhook", "secret": "whsec_test", "event": { "type": "checkout.session.completed", "data": { "object": { "id": "cs_test_1", "object": "checkout.session", "payment_status": "paid", "amount_total": 9000, "metadata": { "order_id": "42" } } } } } }
{ "mcp": { "command": "node dist/index.js", "tool": "create_refund", "arguments": { "charge": "ch_1Order", "amount": 700 } } }
```

A provider that the tool does not know:

```jsonc
"stand_ins": [{
  "name": "acmepay", "hosts": ["api.acmepay.com"],
  "source": "https://docs.acmepay.com/idempotency",  // required: the page that says what happens to a repeated request
  "key_header": "Idempotency-Key", "key_hours": 24,   // leave key_header out when none is documented; "key_field" is a field of the body
  "clash": 0,                                         // 0: a repeated key gets the first answer again; 409: it is refused
  "routes": [
    { "method": "POST", "path": "/v1/transfers", "kind": "transfer", "party": "destination.id", "amount": "amount", "currency": "currency", "meta": "reference",
      "saves": true, "reply": { "id": "$id", "status": "pending", "amount": "$body.amount", "created_at": "$now" } },
    { "method": "GET", "path": "/v1/transfers/{id}", "reply": "$saved" }
  ]
}]
```

`party`, `amount`, `currency` and `meta` are places in the request's body. `reply` is what the provider answers; list every field that the project's code reads, and every route it calls, also the ones for tokens and look-ups.

A webhook is signed with `secret` the way the provider signs it, so leave the project's signature check on and give it the same secret in `env`.

### `repeat` decides what counts as a defect. Be honest.

- `always`: the asker is documented to ask more than once even after success: a provider's webhook, a queue with at-least-once delivery, a cron job. This is the default for `webhook`.
- `caller`: the same request, for the same order, is repeated only when its caller got no answer or an error. This is the default for `command`, `http` and `mcp`.
- `never`: nobody asks again. Only the code's own restart, retry and `tick` can pay again.

Choose `always` only if you can name the scheduler, queue or provider in this project that repeats it. If a request carries an idempotency key or an order id in production, send the same one here every time: the test repeats the exact same request.

## Step 3: when there is no program to start

For a library, or a job that only a framework can call, write the thinnest file that calls the project's **real** function, and name it `pays-once.driver.mjs` (or `.py`, `.rb`, `.php`). It may load the framework, find the seeded row and call one function. It may not repeat, catch, retry or decide anything: that would test the driver instead of the project. Let errors end it with a non-zero exit code. Put rows into the database in a separate file, for example `pays-once.seed.mjs`, and run that from `prepare`.

| Project | Usual shape |
|---|---|
| Express, Fastify, Nest, Hono | `start`: the built server. `trigger`: `http`, or `webhook` |
| Next.js | `setup`: `npx next build`. `start`: `npx next start -p 3000` |
| BullMQ, pg-boss, Sidekiq, Celery | `start`: the worker with production's own attempts and backoff. `trigger`: a `command` that adds one job. `repeat`: `caller`, because the queue inside the test repeats by itself |
| Cron job | `trigger`: the command of the job, with `"repeat": "always"`; the same command as `tick` |
| Django | `prepare`: `.venv/bin/python manage.py migrate --noinput`. `trigger`: a management command |
| Rails | `prepare`: `bundle exec rails db:schema:load`. `trigger`: `bundle exec rails runner "PayoutJob.perform_now(42)"` |
| Laravel | `prepare`: `php artisan migrate --force --seed`. `start`: `php artisan queue:work`. `trigger`: `php artisan payouts:send` |
| Go, Rust | `setup`: build one binary into the project folder. `trigger` or `start`: that binary |

## Step 4: try it

```
pays-once try .            # one clean history, with every step it takes. Repeat this until it is right
pays-once try --no-setup . # the same without the setup commands
```

Read the output from the top. You want: the trigger, the provider calls in the order you expect, `Payment:` lines for exactly the payments that production would make, and an answer that says success.

| You see | Do this |
|---|---|
| `Payment:` is missing and no provider call | The code stopped earlier. Read "What the code printed". Usually a row, a variable or a login is missing |
| A provider call answered 400 or 404 | An id or an amount does not fit. Add the object to `seed`, or send what the code really sends |
| `(no stand-in for this host: answered 200 {})` | Another service was called. Usually harmless (mail, analytics). If the code needs its answer, switch it off with the project's own setting |
| `"start" ended before it was ready` | Run fails at start. Read the log; add the missing variable, service or migration |
| `not ready after 30 seconds` | Wrong port or path in `ready`; `tcp:3000` works for every server. Bind to 127.0.0.1 or 0.0.0.0 |
| Signature errors on a webhook | The secret in `env` and in the trigger differ |
| The tool server did not answer | The MCP server prints something to standard output or needs an argument to use stdio |
| It pays, but not every time | Something depends on time or on chance. Raise `settle_ms`, or make `prepare` wait until its work is done |

If a login stands in the way, seed a user and a session in `prepare` and send its cookie or token in `headers`. Do not switch off a check that lies between the request and the payment.

## Step 5: run it and look at the result critically

```
pays-once run --json report.json --replays replays .
pays-once replay --times 20 replays/pays_twice-1.replay.json   # after a fix: does it still happen?
```

Exit code 0 is `PAYS_ONCE`, 1 is a finding, 2 is `NO_VERDICT`. Before you report a finding, try to prove it wrong. Read its timeline next to the source and answer these questions:

1. Does production have a guard that this setup left out: a unique index, a lock, a webhook handler, a reconciliation job? If so, add it to the setup and run again.
2. Would the asker really repeat this request? If not, correct `repeat`.
3. Is the second payment really a second payment, or two that should both exist? Then the clean run should already show two.

## What to tell the person

- The verdict, and the entry you tested, in one sentence.
- What you assumed: made-up rows and values, `repeat`, anything that was switched off.
- Each finding: what happens, step by step, with the source line, and the fix that the report proposes.
- What is not covered: other entries that can pay, and other providers.

Keep `pays-once.json` and any `pays-once.*` files in the repository, so that the test can run on every change.
