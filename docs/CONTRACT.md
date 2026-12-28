# The contract: what the crash test needs and what it says

`pays-once` runs payment code in a sealed Linux sandbox with no way out to the internet. Inside it, `api.stripe.com` and the
other payment hosts are stand-ins that keep their own ledger. The tool stops the code at every point where it can leave a
trace, loses answers, repeats requests and webhooks, and moves the clock. Then it counts the payments in the stand-in's ledger.
The code under test is not changed and does not need to know.

## `pays-once.json`

One file at the root of the project. Only `trigger` is required.

```jsonc
{
  "name": "acme-payouts",
  "setup": ["npm ci --ignore-scripts"],        // run once, before the tests, with the network on
  "start": "node server.js",                   // a server or worker that keeps running; it is started again after a crash
  "ready": "http://127.0.0.1:3000/health",     // wait for this URL (any status under 500) or for "tcp:3000"
  "trigger": {                                 // what asks for the payment: exactly one of command, http, webhook, mcp
    "command": "node pay.js order_42",
    "http": { "method": "POST", "url": "http://127.0.0.1:3000/orders/42/pay", "headers": {}, "body": {} },
    "webhook": { "provider": "stripe", "url": "http://127.0.0.1:3000/webhook", "secret": "whsec_test", "event": { "type": "checkout.session.completed", "data": { "object": {} } } },
    "mcp": { "command": "node mcp.js", "tool": "send_payout", "arguments": {} },
    "repeat": "caller"                         // who may ask again: "always", "caller" or "never" (below)
  },
  "tick": "node cron.js",                      // a scheduled job; run after every restart and after every clock jump
  "env": { "STRIPE_SECRET_KEY": "sk_test_x" }, // added to the environment
  "services": ["postgres", "mysql", "redis"],  // started empty for each history; DATABASE_URL, MYSQL_URL and REDIS_URL are set (user, password and database: app)
  "prepare": "node migrate.js",                // run before each history, not crashed (create tables, seed rows)
  "says_paid": "sqlite3 db.sqlite \"select count(*) from payouts where status='paid'\"", // optional: how many payments the code believes it made
  "webhooks": [{ "provider": "stripe", "url": "http://127.0.0.1:3000/webhook", "secret": "whsec_test" }], // where the stand-ins send their own webhooks
  "seed": { "stripe": [{ "id": "ch_1", "object": "charge", "amount": 5000, "currency": "usd", "status": "succeeded" }] }, // what exists at the provider already
  "hosts": { "pay.internal": "stripe" },       // other host names that lead to a stand-in
  "settle_ms": 800                             // how long the code must be quiet before a history counts as over
}
```

### `repeat`: who may ask again

| Value | Meaning | Default for |
|---|---|---|
| `always` | The asker is documented to ask more than once: a webhook, a queue, a cron job. The test repeats it at any time, even after success. | `webhook` |
| `caller` | The same request, with the same order or job id in it, is repeated by its caller only when the caller got no answer or an error (a non-zero exit, a 5xx, a dropped connection, a crash). | `command`, `http`, `mcp` |
| `never` | Nobody asks again. Only the code's own restart, retry and `tick` can pay again. | |

## What one history is

1. A fresh copy of the project, empty services, `prepare`, `start`.
2. The trigger. One fault happens on the way (or two in the deeper pass).
3. Recovery: `start` again if it died, an optional clock jump past the provider's key window, `tick`, and the trigger again as `repeat` allows.
4. When everything is quiet, the stand-in's ledger is read.

Faults: a kill just before any write to a file or a service, before a provider request arrives, after the provider has acted
but before it answers, and after the answer; an answer lost after the provider acted; a request lost before the provider
acted; a 500 with the payment made, a 500 with no payment made, a 429; the same webhook or request twice, one after the other and at once.

## How payments are counted

A payment is money that moves and stands at the end of the history: a charge, a transfer, a payout or a refund that
succeeded or is on its way. A cancelled or failed one does not count. A quote, a customer, an unconfirmed intent, an analytics
call and a read do not count. A request answered from the provider's idempotency store does not count again.

Payments are grouped by provider, kind, who is paid (or charged), amount and currency. The clean run says how many each group
should have. A history is a **double payment** when a group has more than the clean run has. If the clock was moved, it is
compared with a clean run whose clock was moved by the same amount, so next month's subscription is not a double payment.

## Results

| Verdict | Meaning |
|---|---|
| `PAYS_TWICE` | The code paid twice by itself, or when an `always` trigger was repeated. |
| `PAYS_TWICE_ON_REPEAT` | It paid twice when its caller repeated the same request after getting no answer. |
| `LOSES_PAYMENT` | The code believes it paid and no payment stands. It believes so when `says_paid` prints the same number as in the clean run, or, without `says_paid`, when the caller gets the very answer of the clean run and that answer says "paid", "sent", "complete" or the like. A polite `200 {}` is not enough: many correct programs park an unclear payment for a person and still answer 200. |
| `PAYS_ONCE` | None of the above in any history that was run. |
| `NO_VERDICT` | The clean run made no payment, or was not stable. The report says what is missing. |

A finding is reported only when its replay file gives the same double payment in every one of its confirmation runs.

## Command line

```
pays-once run [dir]                 test a project; exit 0 = PAYS_ONCE, 1 = a finding, 2 = NO_VERDICT
pays-once run --json out.json [dir] also write the machine-readable report
pays-once replay <file> [--times N] run one finding's exact history again; exit 1 if it still happens, 0 if it does not
pays-once try [--plan JSON] [dir]   play one history and show every step (use it to get pays-once.json right)
pays-once check LINK                from a link to a verdict: a git address, owner/repository, npm:package, pypi:package or a folder
pays-once init [dir]                find a way to make the project pay and write pays-once.json
pays-once init --prompt             print the task for a coding agent that writes pays-once.json (docs/AGENT.md)
pays-once init --ai [dir]           let Claude write it, with your ANTHROPIC_API_KEY; files that may hold secrets are never sent
```

`report.json` has `verdict`, `histories`, `findings[]` (each with `verdict`, `title`, `timeline`, `replay`, `diagnosis`, `fix`) and `reason` when there is no verdict.

## Stand-ins

Stripe (`api.stripe.com`), Bridge (`api.bridge.xyz`, `api.sandbox.bridge.xyz`), PayPal (`api-m.paypal.com`, `api-m.sandbox.paypal.com` and the older `api.` hosts) and Coinbase
(`api.cdp.coinbase.com`, `api.coinbase.com`, `api.commerce.coinbase.com`). Each keeps idempotency keys, their expiry and webhooks as the provider documents them.

### A provider the tool does not know

Describe it in `pays-once.json`. `source` is required: what the provider documents about repeated requests decides what counts.

```jsonc
"stand_ins": [{
  "name": "acmepay", "hosts": ["api.acmepay.com"],
  "source": "https://docs.acmepay.com/idempotency",
  "key_header": "Idempotency-Key", "key_hours": 24,      // leave key_header out when none is documented; "key_field" for a field in the body
  "clash": 0,                                            // 0: a repeated key gets the first answer; 409: it is refused
  "routes": [
    { "method": "POST", "path": "/v1/transfers", "kind": "transfer", "party": "destination.id", "amount": "amount", "currency": "currency", "meta": "reference",
      "saves": true, "reply": { "id": "$id", "status": "pending", "amount": "$body.amount", "created_at": "$now" } },
    { "method": "POST", "path": "/v1/quotes/{id}/execute", "kind": "transfer", "amount": "amount", "currency": "=USD", "once": "$path.id" }, // a guard that never expires: one quote is paid once
    { "method": "GET", "path": "/v1/transfers/{id}", "reply": "$saved", "headers": { "X-Request-Id": "r1" } }
  ]
}]
```
