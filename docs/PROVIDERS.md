# What the real payment providers do

These are the rules the stand-ins must follow. They come from the providers' own documentation and from the source of their
published packages. Everything was read on **2026-12-28** unless a line says otherwise.

- **[V]** verified: the quote is on the page named, or the code is at the file and line named, or it was run.
- **[I]** inference: our reading, or a source that is not the provider. Do not present it as the provider's word.
- **Not documented** is followed by **Assume**: what the stand-in should do so that it never shows a double payment the real provider would have stopped.

File paths in "What the SDKs do" are inside the published package. Quotes are word for word; `[...]` marks a cut.

## The short version

| | Stripe v1 | Bridge | PayPal | Coinbase CDP v2 | Coinbase App send |
|---|---|---|---|---|---|
| Key | `Idempotency-Key` header | `Idempotency-Key` header, **required** on every POST | `PayPal-Request-Id` header; also `sender_batch_id` for payouts | `X-Idempotency-Key` header (UUID v4) | `idem` field in the body |
| Key lives | 24 h or more | 24 h | Orders 6 h, refunds 45 days, payouts 30 days | 24 h from the first stored response | no end documented |
| Same key, same body | saved status and body, `Idempotent-Replayed: true` | original response | latest state of the original, 200 instead of 201 | same response | the earlier transaction |
| Same key, other body | 400 `idempotency_error` | 400 `not_truly_idempotent` or `duplicate_record` | not documented | 422 `idempotency_error` | the earlier transaction |
| Same key while the first runs | 409 `idempotency_key_in_use` | not documented | 409 `PREVIOUS_REQUEST_IN_PROGRESS` ("might fail") | 409 `already_exists` | not documented |
| **Same key after it expired** | **new request, can pay again** | **422, never pays again** | new request; captures are still protected | **new request, can pay again** | does not expire |
| First call got 5xx | **stored**, replayed | not stored or replayed; one object only | not stored as a failure; the retry shows the real state | **not stored** | not documented |
| First call got 429 | not stored | not stored | not stored [I] | not stored | not stored [I] |
| No key sent | pays each time | refused | pays each time, unless the resource itself stops it | pays each time | pays each time |

### Rules that keep the test honest

1. **A key is only half of the protection.** Many resources can be paid only once whatever the key: a Stripe PaymentIntent, a Stripe
   invoice, a full Stripe refund, a PayPal order capture, a CDP transfer that is executed by id, a signed user operation. A stand-in
   that forgets this invents double payments. Each section has a "Natural guards" table.
2. **A request with no money in it is not a payment.** A Bridge transfer in `awaiting_funds`, a CDP transfer in `quoted`, an unconfirmed
   PaymentIntent, an open Checkout Session, a PayPal order in `CREATED` and a Commerce charge that nobody paid move nothing.
3. **Clock jumps.** Past 24 h, a repeated key pays again at Stripe and CDP. It does **not** at Bridge. At PayPal it depends on the endpoint.
4. **A lost answer and a 5xx are different.** After a lost answer the provider has finished and stored the result, so the same key
   returns it. After a 5xx, follow the row above.
5. **Never fault what the provider would not do.** Do not return 429 with a payment made: Stripe says such errors come before execution, and no provider describes a paid 429.

---

## Stripe

Host `api.stripe.com`. v1 bodies are form-encoded; answers are JSON. Test keys start with `sk_test_`.

### 1. Idempotency (API v1)

| Rule | Quote | Page | |
|---|---|---|---|
| Header, and which calls | "all `POST` requests accept idempotency keys. Don't send idempotency keys in `GET` and `DELETE` requests because it has no effect." | https://docs.stripe.com/api/idempotent_requests | [V] |
| Length | "Idempotency keys are up to 255 characters long." | same | [V] |
| Same key, same body | "Stripe saves the status code and body of the first request made with a given idempotency key after endpoint execution begins. Retries with the same key return the saved response, including `500` errors." | same | [V] |
| How to see a replay | "look for the header `Idempotent-Replayed: true`" | https://docs.stripe.com/error-low-level | [V] |
| Same key, other body | "The idempotency layer compares incoming parameters to those of the original request and errors if they're not the same" | https://docs.stripe.com/api/idempotent_requests | [V] |
| Same key, other endpoint | "`idempotency_error` [...] when an `Idempotency-Key` is re-used on a request that does not match the first request's API endpoint and parameters." So a key is not per endpoint. | https://docs.stripe.com/api/errors | [V] |
| Same key in progress | "If a `409` indicates that another request with the same key is still executing, wait and retry with that key and the same parameters." | https://docs.stripe.com/error-low-level | [V] |
| Its error code | "`idempotency_key_in_use` [...] The idempotency key provided is currently being used in another request." | https://docs.stripe.com/error-codes | [V] |
| How long | "Stripe retains keys for at least 24 hours and can remove them after that. Reusing a key after it's removed can execute a new request." | https://docs.stripe.com/error-low-level | [V] |
| First call failed before it began | "If incoming parameters fail validation, or the request conflicts with another request that's executing concurrently, we don't save the idempotent result" | https://docs.stripe.com/api/idempotent_requests | [V] |
| First call got 4xx | "Retrying a cached `400` response with the same key returns the same error. Errors that occur before execution begins, such as invalid parameters, an invalid API key, or rate limiting, don't cache a result." | https://docs.stripe.com/error-low-level | [V] |
| First call got 5xx | "Stripe caches `500` responses from `POST` requests that use an idempotency key. Retrying with the same key returns the cached response while Stripe retains it." | same | [V] |
| What a 500 means | "Treat the outcome of a request that returns `500` as indeterminate: the operation might have produced side effects" | same | [V] |
| 429 lock timeout | "Stripe doesn't process these failed requests" | https://docs.stripe.com/rate-limits | [V] |
| Scope | "unambiguously identify a single operation within your account over the last 24 hours" | https://docs.stripe.com/error-low-level | [V] |

Details the simulator needs:

- A card decline (402) happens after execution begins, so it is stored: the same key gets the same 402. [I] from the two rows above.
- The mismatch answer is HTTP 400. The SDKs only build an idempotency error from a 400 or 404 (`stripe` 23.4.0 `cjs/Error.js:13-14`; `stripe` gem 22.0.0 `lib/stripe/api_requestor.rb:884-887`). [V] for the SDK, [I] for the server.
- The error `type` on the 409 is not documented. **Assume** `idempotency_error` with `code: idempotency_key_in_use`.
- Scope with the `Stripe-Account` header is not documented for v1. **Assume** the key belongs to the pair (account of the secret key, `Stripe-Account`), and test and live are apart. Payments on two accounts are never one group, so this cannot invent a double payment.
- Expire a key only after more than 24 h. "At least" and "can" mean Stripe may keep it longer, so a finding that needs an expired key should say "Stripe may have forgotten the key by then".

**API v2** (`/v2/...`): "If the first request succeeded, the API skips making new changes and returns an updated response. If the first request failed (or partially failed), the API re-executes the failed requests". Same API, same account or sandbox, "within 30 days of each other", on `POST` and `DELETE`. "If no key is provided, Stripe automatically generates a UUID for you." (https://docs.stripe.com/api-v2-overview) [V]

### 2. What moves money

| Endpoint | Money is moving when | It did not move, or came back |
|---|---|---|
| `POST /v1/charges` (deprecated) | `status` `succeeded` or `pending`, with `captured: true` | `failed`; `captured: false` is only a hold; `amount_refunded` |
| `POST /v1/payment_intents` with `confirm=true`, `POST /v1/payment_intents/:id/confirm` | `succeeded`, `processing` | `requires_payment_method` (declined), `requires_action`, `requires_capture` (a hold), `canceled` |
| `POST /v1/payment_intents/:id/capture` | `succeeded` | |
| `POST /v1/transfers` | at creation; a transfer has no `status` | `reversed: true` or `amount_reversed` |
| `POST /v1/payouts` | `pending`, `in_transit`, `paid` | `canceled`, `failed`; "Some payouts that fail might initially show as `paid`, then change to `failed`." |
| `POST /v1/refunds` | `succeeded`, `pending` | `failed`, `canceled`, `requires_action` |
| `POST /v1/invoices/:id/pay` | invoice `paid` | `open`, `void`, `uncollectible`, `draft` |
| `POST /v1/subscriptions` | when its first invoice is paid (a saved card can be charged at once) [I] | |

Status lists: https://docs.stripe.com/api/charges/object, `/api/payment_intents/object`, `/api/payouts/object`, `/api/refunds/object`, `/api/checkout/sessions/object`, `/api/invoices/object`. [V]
A transfer reversal and a payout reversal are separate objects (`trr_...`; a new `po_...` with a negative `amount` and `original_payout`). [V]

**Natural guards** (they work with any key, or none):

| Call repeated | Real answer | |
|---|---|---|
| Confirm or capture a PaymentIntent that is `succeeded` | error, `payment_intent_unexpected_state`: "The PaymentIntent's state was incompatible with the operation you were trying to perform." | [V] code, [I] for HTTP 400 |
| Refund a charge that is fully refunded | error, `charge_already_refunded`: "Once entirely refunded, a charge can't be refunded again." | [V] |
| Refund **part** of a charge twice | **both succeed** until the charge is used up: "You can do so multiple times, until the entire charge has been refunded." | [V] |
| Pay an invoice that is `paid` | an error, no second charge. Code not documented. **Assume** 400 `invalid_request_error` | [I] |
| Cancel a payout twice | "Returns an error if the payout is already canceled" | [V] |
| Create a charge, transfer, payout, or a new PaymentIntent again with a new key | **no guard: it pays again** | [V] by the key rules |

A transfer or payout needs balance: code `balance_insufficient`. The stand-in should start with a large balance, or an empty one would hide double payments. [I]

### 3. Shapes

Id prefixes [V] from the reference examples: `ch_`, `pi_`, `py_` (charge made by a transfer), `tr_`, `trr_`, `po_`, `re_`, `pyr_`, `in_`, `cs_test_`, `txn_`, `evt_`, `cus_`, `pm_`, `acct_`, `ba_`, `we_`, `whsec_`; `pi_..._secret_...` for the client secret; `req_` in the `Request-Id` header [I].

| Call | Required fields |
|---|---|
| `/v1/charges` | none marked required; in practice `amount`, `currency`, `source` or `customer` |
| `/v1/payment_intents` | `amount`, `currency` |
| `/v1/transfers` | `amount`, `currency`, `destination` |
| `/v1/payouts` | `amount`, `currency` |
| `/v1/refunds` | `charge` or `payment_intent`; `amount` optional |
| `/v1/checkout/sessions` | `mode`; `success_url` or `return_url` by case |

Amounts are integers in the smallest unit. All answers below are HTTP 200.

```jsonc
// transfer
{"id":"tr_1MiN3gLkdIwHu7ixNCZvFdgA","object":"transfer","amount":400,"amount_reversed":0,"balance_transaction":"txn_...","created":1678043844,
 "currency":"usd","description":null,"destination":"acct_1MTfjCQ9PRzxEwkZ","destination_payment":"py_...","livemode":false,"metadata":{},
 "reversals":{"object":"list","data":[],"has_more":false,"total_count":0,"url":"/v1/transfers/tr_.../reversals"},
 "reversed":false,"source_transaction":null,"source_type":"card","transfer_group":"ORDER_95"}
// payout
{"id":"po_1OaFDbEcg9tTZuTgNYmX0PKB","object":"payout","amount":1100,"arrival_date":1680652800,"automatic":false,"balance_transaction":"txn_...",
 "created":1680648691,"currency":"usd","description":null,"destination":"ba_...","failure_balance_transaction":null,"failure_code":null,
 "failure_message":null,"livemode":false,"metadata":{},"method":"standard","original_payout":null,"reconciliation_status":"not_applicable",
 "reversed_by":null,"source_type":"card","statement_descriptor":null,"status":"pending","type":"bank_account"}
// refund
{"id":"re_1Nispe2eZvKYlo2Cd31jOCgZ","object":"refund","amount":1000,"balance_transaction":"txn_...","charge":"ch_...","created":1692942318,
 "currency":"usd","metadata":{},"payment_intent":"pi_...","reason":null,"receipt_number":null,"source_transfer_reversal":null,
 "status":"succeeded","transfer_reversal":null}
// payment_intent after confirm (main fields)
{"id":"pi_3MtweELkdIwHu7ix0Dt0gF2H","object":"payment_intent","amount":2000,"amount_capturable":0,"amount_received":2000,"canceled_at":null,
 "capture_method":"automatic","client_secret":"pi_..._secret_...","confirmation_method":"automatic","created":1680802258,"currency":"usd",
 "customer":null,"last_payment_error":null,"latest_charge":"ch_...","livemode":false,"metadata":{},"next_action":null,"payment_method":"pm_...",
 "payment_method_types":["card","link"],"status":"succeeded"}
// error (400, 401, 402, 403, 404, 409, 429, 5xx)
{"error":{"type":"card_error","code":"card_declined","decline_code":"generic_decline","message":"...","param":null,"charge":"ch_...",
 "doc_url":"...","request_log_url":"..."}}
```

`error.type` is one of `api_error`, `card_error`, `idempotency_error`, `invalid_request_error` (https://docs.stripe.com/api/errors) [V]. The wrapping `{"error": {...}}` object is what every SDK reads. [V]

Response headers to send: `Request-Id`, `Idempotency-Key` (echo), `Idempotent-Replayed: true` on a replay, and `Stripe-Should-Retry`. Rate limits carry `Stripe-Rate-Limited-Reason`; of a 429 without it, Stripe says "It might be a lock timeout". (https://docs.stripe.com/rate-limits) [V]

`Stripe-Should-Retry` changes what the SDK does. The SDK source says: "we expect the stripe-should-retry header to be false in most cases when a 500 is returned, since our idempotency framework would typically replay it anyway" (`stripe` 23.4.0 `cjs/RequestSender.js:241-243`) [V]. **Assume** `false` on a stored 500, `true` on a 429 `lock_timeout`, and leave it out otherwise.

### 4. Webhooks

- Events: `payment_intent.succeeded`, `.processing`, `.payment_failed`, `.canceled`, `.amount_capturable_updated`; `charge.succeeded`, `.pending`, `.failed`, `.captured`, `.refunded`; `refund.created`, `.updated`, `.failed`; `transfer.created`, `.updated`, `.reversed`; `payout.created`, `.updated`, `.paid`, `.failed`, `.canceled`; `invoice.paid`, `.payment_succeeded`, `.payment_failed`; `checkout.session.completed`, `.async_payment_succeeded`, `.async_payment_failed`, `.expired`. There is no `transfer.failed` and no `transfer.paid` in the current list. (https://docs.stripe.com/api/events/types) [V]
- `payout.paid`: "Occurs whenever a payout is *expected* to be available in the destination account. If the payout fails, a `payout.failed` notification is also sent, at a later time." [V]
- Body: `{"id":"evt_...","object":"event","api_version":"...","created":1686089970,"data":{"object":{...}},"livemode":false,"pending_webhooks":0,"request":{"id":null,"idempotency_key":null},"type":"..."}` (https://docs.stripe.com/api/events/object) [V]. `request.idempotency_key` holds the key of the call that caused the event. [I]
- Signature, all from https://docs.stripe.com/webhooks [V]: header `Stripe-Signature: t=<unix seconds>,v1=<hex>`. The signed text is `<t>.<raw body>`, HMAC with SHA-256, key = the whole `whsec_...` secret. Libraries have "a default tolerance of 5 minutes". The header can also hold `v0`, `secret`, `destination` and `payload`.
- Retries [V]: "Stripe attempts to deliver events to your destination for up to three days with an exponential back off in live mode." In a sandbox: "three times over the course of a few hours". Each retry gets a new timestamp and signature, but the same `evt_` id.
- More than once [V]: "Webhook endpoints might occasionally receive the same event more than once." And: "In some cases, two separate Event objects are generated and sent. To identify these duplicates, use the ID of the object in `data.object` along with the `event.type`." So a test may also deliver a **second event id for the same object**.
- Out of order [V]: "Stripe doesn't guarantee the delivery of events in the order that they're generated."
- Checkout [V]: "your `fulfill_checkout` function might be called multiple times, possibly concurrently, for the same Checkout Session." (https://docs.stripe.com/checkout/fulfillment?ui=full-page)

## Bridge

Hosts `api.bridge.xyz` and `api.sandbox.bridge.xyz`, base path `/v0`, header `Api-Key`. Sandbox keys start with `sk-test`. No official server SDK is listed in the documentation index (https://apidocs.bridge.xyz/llms.txt), so every caller does its own retries.

### 1. Idempotency

| Rule | Quote | Page | |
|---|---|---|---|
| Header, required | "All `POST` APIs in Bridge require idempotency [...] You must include an `Idempotency-Key` header with a unique value for each request." | https://apidocs.bridge.xyz/api-reference/introduction/idempotence | [V] |
| Other methods | "Do not include an Idempotency-Key with GET, PUT, PATCH, or DELETE requests." | same | [V] |
| Same key, same body | "Bridge guarantees idempotent behavior for 24 hours after the initial request. During this window, any subsequent request with the same Idempotency-Key will return the original response" | same | [V] |
| Same key, other body | "Reusing an Idempotency-Key with changed, added, or removed fields, including transfer `initiation` data, returns an idempotency error." | same | [V] |
| Its code | HTTP 400, `duplicate_record` ("Idempotency key was reused with different parameters") or `not_truly_idempotent` ("Same idempotency key was used with a different request body") | https://apidocs.bridge.xyz/platform/orchestration/transfers/transfer-errors-and-recovery | [V] |
| **After 24 hours** | "After the 24-hour window expires, reusing the same Idempotency-Key will result in a 422 Unprocessable Entity error." | https://apidocs.bridge.xyz/api-reference/introduction/idempotence | [V] |
| Failed or timed out | "if a request to create a Customer or a Transfer fails or times out, you can safely retry it using the same key to ensure that only one object is ever created" | same | [V] |
| Funding source busy | 409 `resource_state_conflict`: "You may safely retry the same request with the same `Idempotency-Key`." | https://apidocs.bridge.xyz/api-reference/transfers/create-a-transfer | [V] |
| 429 | "Reduce your request rate and retry using the same idempotency key." (written for virtual accounts) | Bridge OpenAPI file, linked from the page above | [V] |

**Bridge is the only one of the four that refuses an old key.** A repeated key can never make a second transfer, however far the clock moves. The danger is code that reads the 422 as "it never happened" and makes a new key.

Not documented:

- *Scope of the key.* "Use separate idempotency keys for Sandbox and production" is all it says. **Assume** one set per API key owner and environment, for all endpoints; the same key on another endpoint is a 400 idempotency error.
- *Same key while the first is in progress.* **Assume** the second call waits and then gets the first call's answer. Never make a second transfer.
- *Missing key.* **Assume** 400 `{"code":"required","location":"header","name":"Idempotency-Key","message":"Missing Idempotency-Key header"}`, in the form of the documented missing `Api-Key` answer.
- *First call failed with 4xx.* **Assume** not stored: the same key and body are judged again. Only one transfer can come out of it either way.
- *First call got 500 after the transfer was made.* **Assume** the retry returns the transfer with 201. "Only one object is ever created."
- *Code of the 422.* **Assume** `unprocessable_entity`. *How long Bridge remembers a dead key.* **Assume** for ever.

### 2. What moves money

`POST /v0/transfers` (201) is the only call that sends a payout at once.

| Source of the transfer | Effect of creating it |
|---|---|
| `bridge_wallet`, or a prefunded account or wallet | "Bridge will pull funds directly from it": **money moves at creation** (https://apidocs.bridge.xyz/platform/orchestration/transfers/transfer) [V] |
| Any outside source (wire, ACH push, a customer's crypto wallet) | It waits in `awaiting_funds` with `source_deposit_instructions`. **No money moves until somebody deposits.** [V] |
| `dry_run: true` | Checks the route only; answers `{"state":"valid","notes":[...]}` [V] |
| `features.static_template: true` | Makes a template. Each deposit makes a new transfer. [V] |

Prefunded Accounts are deprecated "As of Mar 24, 2026" but still work; Prefunded Wallets replace them (https://apidocs.bridge.xyz/platform/orchestration/prefunded-accounts-deprecated). [V]

A liquidation address (`POST /v0/customers/{id}/liquidation_addresses`) moves nothing when made. Each deposit to it makes a **drain**, with its own state. A second address with the same source chain, currency and destination "will fail with an API error". (https://apidocs.bridge.xyz/platform/orchestration/liquidation_address/liquidation_address) [V]

States (https://apidocs.bridge.xyz/platform/orchestration/transfers/transfer-states, https://apidocs.bridge.xyz/platform/orchestration/liquidation_address/drains) [V]:

| Count as | States |
|---|---|
| Not a payment yet | `awaiting_funds` |
| Money is moving or has arrived | `funds_received`, `in_review`, `payment_submitted`, `payment_processed` |
| Did not stand | `canceled`, `undeliverable`, `returned`, `refunded`, `refund_in_flight`, `refund_failed`, `missing_return_policy`, `error` |

"a transfer will always progress from `awaiting_funds` -> `funds_received` -> `payment_submitted` -> `payment_processed`. It can never go backwards." `DELETE /v0/transfers/{id}` works only in `awaiting_funds`. `error` "typically requires manual review", so **assume** it is not a standing payment. [V] for the quotes.

`client_reference_id` is "A client-provided reference ID that uniquely identifies a resource in the client's system". Nothing says Bridge refuses a repeat. **Assume** it does not, and that two transfers with the same reference and different keys are two payments. [I]

### 3. Shapes

Required: `on_behalf_of`, `source` (`payment_rail`, `currency`), `destination` (`payment_rail`, `currency`), and `amount` unless `features.flexible_amount` is on. Amounts are decimal **strings**. Usual extras: `client_reference_id`, `developer_fee`, `source.bridge_wallet_id`, `source.from_address`, `destination.external_account_id`, `destination.to_address`, `travel_rule_data`, `initiation`, `return_instructions`. (OpenAPI schema `TransferRequest`.) [V]

```jsonc
// 201 from POST /v0/transfers, ids are UUIDs
{"id":"00000000-0000-0000-0000-000000000003","client_reference_id":"client_transfer_id_123","state":"awaiting_funds",
 "on_behalf_of":"00000000-0000-0000-0000-000000000001","amount":"75.0","currency":"usd","developer_fee":"0.0",
 "source":{"payment_rail":"ethereum","currency":"usdc","from_address":"0x71C7..."},
 "destination":{"payment_rail":"ach","currency":"usd","external_account_id":"00000000-0000-0000-0000-000000000002"},
 "source_deposit_instructions":{"payment_rail":"ethereum","amount":"75.0","currency":"usdc","from_address":"0x71C7...","to_address":"0xb794..."},
 "receipt":{"initial_amount":"75.0","developer_fee":"0.0","exchange_fee":"0.0","subtotal_amount":"75.0"},
 "created_at":"2020-01-01T00:00:00.000Z","updated_at":"2020-01-02T00:00:00.000Z"}
// errors
{"code":"invalid_parameters","message":"Malformed or invalid field values","source":{"location":"body","key":"source.payment_rail"}}
{"code":"resource_state_conflict","message":"Another transfer or balance update is currently in progress for this funding source. Please retry this request."}
{"errors":[{"code":"unexpected","message":"An expected error occurred, you may try again later"}]}   // 500; "expected" is Bridge's own typo
```

For a wallet source the first state in the create answer is not documented. **Assume** `funds_received`, and count the payment from creation. Status codes used: 400, 401, 403, 404, 409, 422, 424, 500, 503; retry only "transient failures such as `424`, `500`, and `503`". [V]

### 4. Webhooks

- Events: `transfer.created`, `transfer.updated`, `transfer.updated.status_transitioned`; the same endings for `liquidation_address.drain`; `bridge_wallet.activity.created` and `.updated`. (https://apidocs.bridge.xyz/platform/additional-information/webhooks/structure) [V]
- Body: `api_version` "v0", `event_id` (`wh_...`), `event_sequence`, `event_developer_id`, `event_category`, `event_type`, `event_object_id`, `event_object_status`, `event_object`, `event_object_changes` (`{"state":["funds_received","in_review"]}`), `event_created_at`. `event_id` is "Useful as an idempotency key." [V]
- Signature: `X-Webhook-Signature: t=<timestamp>,v0=<base64 encoded signature>`, timestamp in **milliseconds**. It is an RSA signature (PKCS#1 v1.5), checked with the endpoint's own public key. "The signature is over `SHA256(SHA256("<timestamp>.<raw body>"))`": hash the text once yourself, then RSA-sign that digest with SHA-256. (https://apidocs.bridge.xyz/platform/additional-information/webhooks/signature) [V]
- The stand-in therefore needs its own RSA key and must hand the project the public half, in PEM form.
- Retries: "Bridge will automatically retry with exponential backoff for up to two days." Each retry gets a new timestamp. (https://apidocs.bridge.xyz/platform/additional-information/webhooks/overview) [V]
- More than once: the setup guide lists "Implement idempotency to handle duplicate events" (https://apidocs.bridge.xyz/get-started/introduction/quick-start/setting-up-webhooks). [V] Order across deliveries: not documented; `event_sequence` lets a receiver sort them. **Assume** they can come out of order.

---

## PayPal

Hosts `api-m.paypal.com` and `api-m.sandbox.paypal.com`. Token first: `POST /v1/oauth2/token`. The API definitions PayPal publishes were used for the details: https://github.com/paypal/paypal-rest-api-specifications (Orders 2.32, Payments 2.12, Payouts 1.9), and `https://developer.paypal.com/api/<api>/<version>/schema.json`.

### 1. Idempotency

| Rule | Quote | Page | |
|---|---|---|---|
| Header | "To enforce idempotency on REST API `POST` calls, use the `PayPal-Request-Id` request header" | https://developer.paypal.com/reference/guidelines/idempotency | [V] |
| Not everywhere | "Not all APIs support this header." | same | [V] |
| Same key, same body | "PayPal returns the latest status of the previous request that used that header." and "PayPal provides the current status of a request, not the status of the original request." | same | [V] |
| Status of a replay | "If a duplicate response is retried, returns the HTTP `200 OK` status code." (201 the first time) | Orders v2 definition, capture and authorize | [V] |
| No key | "When you omit the `PayPal-Request-Id` header from a request, PayPal duplicates the request." | https://developer.paypal.com/reference/guidelines/idempotency | [V] |
| Scope | "needs to be unique for each request and each API call type. For example, an authorize payment call and a capture authorized payment call each need a unique value." | same | [V] |
| Two at once | "PayPal processes the first request and might fail the second request." | same | [V] |
| Its error | 409 `RESOURCE_CONFLICT`, issue `PREVIOUS_REQUEST_IN_PROGRESS`: "A previous request on this resource is currently in progress." It is about the **resource**, so it can come with different keys too. | Payments v2 definition | [V] |
| After 5xx or a timeout | "You can retry idempotent calls that fail with network timeouts or HTTP `5xx` status codes for as long as the server stores the ID." | https://developer.paypal.com/reference/guidelines/idempotency | [V] |
| 500 with the money moved | "If the initial call fails with the HTTP 500 status code but the server has already refunded the payment, the caller does not need to worry that the server will refund the payment again." | https://developer.paypal.com/api/rest/requests | [V] |

How long keys live:

| Endpoint | Quote | |
|---|---|---|
| Orders: create, authorize, capture | "The server stores keys for 6 hours. The API callers can request the times to up to 72 hours by speaking to their Account Manager." (Orders v2 definition) | [V] |
| Payments: refund | "The user can make the call again with the same ID in the PayPal-Request-Id header for up to 45 days." (https://developer.paypal.com/api/rest/requests) | [V] |
| Payments: capture of an authorization, reauthorize, void | not documented; **assume** 45 days, the longer one | [I] |
| Payouts: create batch | "The server stores keys for 30 days." (Payouts v1 definition) | [V] |

Not documented:

- *Same key, different body.* **Assume** the original resource comes back with 200 and nothing new is made. That is what "returns the latest status of the previous request" says, and it cannot invent a payment.
- *Same key on another resource of the same call type.* One developer reports 400 `DUPLICATE_REQUEST_ID` on refunds, also for long keys that differ only after about 78 characters (https://github.com/angelleye/paypal-woocommerce/issues/2314). [I] **Assume** 400 `DUPLICATE_REQUEST_ID`, no payment, and do not copy the prefix effect.
- *First call failed with 4xx.* **Assume** not stored: the next call is judged again.
- *Key expired.* **Assume** a new request, but the guards below still work.
- *Length.* The guide says 38 characters, Orders 108, Payouts 1000, Payments 10000. **Assume** the per-API limit.
- Creating an order **with** a `payment_source` needs the header: "It is mandatory for all single-step create order calls". Error `PAYPAL_REQUEST_ID_REQUIRED` with 400 is from a developer's sandbox notes, not from the current pages. [I]

**Payout batches have a second key, `sender_batch_id`.** "PayPal does not process duplicate payouts. If you specify a `sender_batch_id` that was used in the last 30 days, the API rejects the request with an error message that shows the duplicate `sender_batch_id` and includes a HATEOAS link to the original payout". (Payouts v1 definition; https://developer.paypal.com/api/payouts/customize) [V] The field is optional. The status and name of that error are not documented. **Assume** 400 with `name: USER_BUSINESS_ERROR` and a `details[].issue` that names the duplicate. A repeated `PayPal-Request-Id` wins over it: that returns the original batch.

### 2. What moves money

| Endpoint | Money is moving when | It did not move, or came back |
|---|---|---|
| `POST /v2/checkout/orders` | only if `payment_source` can be charged at once and `intent` is `CAPTURE` (saved wallet or card): order `COMPLETED` with a capture inside | `CREATED`, `SAVED`, `APPROVED`, `PAYER_ACTION_REQUIRED`, `VOIDED` |
| `POST /v2/checkout/orders/{id}/capture` | capture `COMPLETED`, `PENDING` | `DECLINED`, `FAILED`, `REFUNDED` |
| `POST /v2/checkout/orders/{id}/authorize` | never; it is a hold (`CREATED`) | |
| `POST /v2/payments/authorizations/{id}/capture` | capture `COMPLETED`, `PENDING` | `DECLINED`, `FAILED`, `REFUNDED` |
| `POST /v2/payments/captures/{id}/refund` | refund `COMPLETED`, `PENDING` | `FAILED`, `CANCELLED` |
| `POST /v1/payments/payouts` | per item: `SUCCESS`, `PENDING`, `UNCLAIMED`, `ONHOLD` | `FAILED`, `RETURNED`, `BLOCKED`, `REFUNDED`, `REVERSED`; batch `DENIED`, `CANCELED` |

Status lists from the definitions and https://developer.paypal.com/payouts/use-payouts/track-payout-item-status. [V] An `UNCLAIMED` item goes back to the sender after 30 days, or when it is canceled. `FAILED`: "PayPal does not deduct money from your account." [V]

**Natural guards:**

| Call repeated with a new key, or none | Real answer | |
|---|---|---|
| Capture an order that was captured | 422 `ORDER_ALREADY_CAPTURED`: "No action needed. Use a `GET` call on the order ID to get the capture ID" (https://developer.paypal.com/api/errors/overview). **An order is captured once, whatever the key.** | [V] |
| Authorize an order that was authorized | 422 `ORDER_ALREADY_AUTHORIZED` | [V] code |
| Capture an authorization with `final_capture: true` again | `AUTHORIZATION_ALREADY_CAPTURED`: "additional captures are not possible against the authorization". The default is `false`, and then **several captures are allowed** up to the limit, then 422 `MAX_CAPTURE_AMOUNT_EXCEEDED`. | [V] |
| Full refund (no `amount`) again | `CAPTURE_FULLY_REFUNDED` | [V] |
| Same **partial** refund again | **both succeed** until 422 `REFUND_AMOUNT_EXCEEDED`. A developer saw two $5 refunds with two keys both go through in the sandbox. | [V] rule, [I] sandbox report |
| Same `invoice_id` on a capture | `DUPLICATE_INVOICE_ID`: "Payment for this invoice was already captured." On a refund: `DUPLICATE_REFUND`. It may depend on an account setting. **Assume** it is on. | [V] text, [I] setting |
| Payout batch again with no `sender_batch_id` and no key | **it pays again** | [V] by the rules above |
| Single-step order create again with a new key | **it pays again** | [V] by the rules above |

### 3. Shapes

Ids are 17 characters, upper-case letters and digits, with no prefix (`5O190127TN364715T`, `3C679366HH908993F`); payout batch and item ids have 13 (`5UXD2E8A7EBQJ`). Amounts are strings: `{"currency_code":"USD","value":"100.00"}`; in Payouts the field is `currency`. [V]

Required: order `intent`, `purchase_units[]`; payout `sender_batch_header`, `items[]` with `amount{currency,value}` and `receiver`. [V]
The default answer is `Prefer: return=minimal`: `id`, `status`, `links`. `return=representation` gives the whole object. [V]

```jsonc
// 201 capture order (a replay is the same body with 200)
{"id":"5O190127TN364715T","status":"COMPLETED","purchase_units":[{"reference_id":"default","payments":{"captures":[
  {"id":"3C679366HH908993F","status":"COMPLETED","amount":{"currency_code":"USD","value":"100.00"},"final_capture":true,
   "seller_receivable_breakdown":{"gross_amount":{"currency_code":"USD","value":"100.00"},"paypal_fee":{"currency_code":"USD","value":"3.00"},"net_amount":{"currency_code":"USD","value":"97.00"}},
   "create_time":"2018-04-01T21:20:49Z","update_time":"2018-04-01T21:20:49Z",
   "links":[{"href":"https://api-m.paypal.com/v2/payments/captures/3C679366HH908993F","rel":"self","method":"GET"}]}]}}],
 "links":[{"href":"https://api-m.paypal.com/v2/checkout/orders/5O190127TN364715T","rel":"self","method":"GET"}]}
// 201 refund
{"id":"58K15806CS993444T","amount":{"currency_code":"USD","value":"89.00"},"status":"COMPLETED","create_time":"...","update_time":"...","links":[]}
// 201 payout batch
{"batch_header":{"payout_batch_id":"3TRXJ4Z8XJ8QY","batch_status":"PENDING","sender_batch_header":{"sender_batch_id":"Batch-123","email_subject":"You have a payout!"}},
 "links":[{"href":"https://api-m.sandbox.paypal.com/v1/payments/payouts/3TRXJ4Z8XJ8QY","rel":"self","method":"GET","encType":"application/json"}]}
// error
{"name":"UNPROCESSABLE_ENTITY","message":"The requested action could not be performed, semantically incorrect, or failed business validation.",
 "debug_id":"90957fca61718","details":[{"issue":"ORDER_ALREADY_CAPTURED","description":"..."}],"links":[{"href":"...","rel":"information_link","method":"GET"}]}
```

`name` by status: 400 `INVALID_REQUEST`, 404 `RESOURCE_NOT_FOUND`, 409 `RESOURCE_CONFLICT`, 422 `UNPROCESSABLE_ENTITY`, 429 `RATE_LIMIT_REACHED` (https://developer.paypal.com/api/rest/responses) [V]. That page also says: "An HTTP 5xx or network timeout from an /execute or /capture endpoint could have resulted in the creation of a PayPal transaction." [V]


### 4. Webhooks

- Events (https://developer.paypal.com/api/rest/webhooks/event-names, https://developer.paypal.com/payouts/webhooks) [V]: `CHECKOUT.ORDER.APPROVED`, `CHECKOUT.ORDER.COMPLETED`, `PAYMENT.CAPTURE.COMPLETED`, `.PENDING`, `.DECLINED`, `.REFUNDED`, `.REVERSED`, `PAYMENT.REFUND.PENDING`, `.FAILED`, `PAYMENT.AUTHORIZATION.CREATED`, `.VOIDED`, `PAYMENT.PAYOUTSBATCH.PROCESSING`, `.SUCCESS`, `.DENIED`, and `PAYMENT.PAYOUTS-ITEM.SUCCEEDED`, `.FAILED`, `.UNCLAIMED`, `.RETURNED`, `.REFUNDED`, `.BLOCKED`, `.HELD`, `.CANCELED`.
- Body: `{"id":"WH-3F56...-75F3...","event_version":"1.0","create_time":"...","resource_type":"capture","resource_version":"2.0","event_type":"PAYMENT.CAPTURE.COMPLETED","summary":"...","resource":{...},"links":[...]}`. [V]
- Signature (https://developer.paypal.com/api/rest/webhooks/rest) [V]: the signed text is `<paypal-transmission-id>|<paypal-transmission-time>|<webhook id>|<CRC32 of the raw body, decimal>`; the signature is in `paypal-transmission-sig` (base64, `SHA256withRSA`), the certificate at `paypal-cert-url`. Most code asks `POST /v1/notifications/verify-webhook-signature` instead, so the stand-in needs that endpoint (`{"verification_status":"SUCCESS"}` [I]).
- Retries: "Any non-2xx status code will cause PayPal to reattempt delivery up to 25 times over the course of 3 days". An event can also be sent again by hand or with `/resend`. (https://developer.paypal.com/api/webhooks/overview) [V]
- Duplicates and order: not documented in words. **Assume** both can happen; a retry after a lost 200 is a duplicate. [I]

## Coinbase

Four different products with four different rules.

### A. CDP v2: `api.cdp.coinbase.com/platform/v2/...`


#### 1. Idempotency

| Rule | Quote | Page | |
|---|---|---|---|
| Header | "The CDP APIs support idempotency through the `X-Idempotency-Key` header." Optional. | https://docs.cdp.coinbase.com/api-reference/v2/idempotency | [V] |
| Form | "The idempotency key **must** be a valid UUID v4 string. Any other format will be rejected by the API." The API definition itself allows any string of 1 to 128 characters. | same; `openapi.yaml` | [V], they disagree |
| Same key, same body | "Returns the exact same response as the first request if the same request is retried with the same key" | same | [V] |
| Same key, other body | "Returns an error if the same key is used with different request parameters": 422 `idempotency_error` | same; https://docs.cdp.coinbase.com/api-reference/v2/errors | [V] |
| In progress | 409 `already_exists`: "Another request with the same idempotency key is currently processing." | `openapi.yaml`, EVM send transaction | [V] |
| How long | "Idempotency keys are stored for 24 hours from the first stored response. Retries don't extend that window." | https://docs.cdp.coinbase.com/payments/payment-acceptance/disbursements | [V] |
| After that | "the key expires and a retry with it is processed as a new request, which can create a duplicate" | same | [V] |
| 429 and 5xx | "Those responses aren't stored, so a retry with the same key is processed as a new request. If a request gets a `429` or `5xx`, retry it with the same key and exponential backoff." | same | [V] |
| What a 5xx means | "`5xx` errors are not a guarantee of failure; there's always the chance that the operation may have succeeded in our back-end." | https://docs.cdp.coinbase.com/api-reference/v2/errors | [V] |
| Policy refusal | "A rejected request is final. To retry, change the policy or the request and send a new request with a new idempotency key." | https://docs.cdp.coinbase.com/payments/transfers/policy-enforcement | [V] |

The lines from the disbursements page are written for Disbursements and Payment Sessions. That they hold for wallets and Transfers is [I].

**The 5xx trap.** Read together, those pages say: a 5xx may have paid, its answer is not stored, and the same key is then "a new request". Taken word for word, code that does exactly what Coinbase advises could pay twice. Do not report that as the project's bug.
**Assume**: after "500 with the payment made", a retry with the same key returns the first payment and makes no second one. A retry with a **new** key or none pays again.

Other 4xx answers are stored. [I] from "unless the original returned `429` or a `5xx` status". Scope is not documented: **assume** per CDP project, for all endpoints, with a 422 on another path.

#### 2 and 3. What moves money, and shapes

| Endpoint | Required | Answer (200) | Money is moving when | It did not move |
|---|---|---|---|---|
| `POST /v2/evm/accounts/{address}/send/transaction` | `network`, `transaction` (RLP hex) | `{"transactionHash":"0x..."}` | at once | reverted on chain |
| `POST /v2/evm/smart-accounts/{address}/user-operations/prepare-and-send` | `network`, `calls[]` | user operation: `userOpHash`, `status` | `broadcast`, `complete` | `dropped`, `failed` |
| `POST /v2/evm/smart-accounts/{address}/user-operations/{userOpHash}/send` | `signature` | same | same | same |
| `POST /v2/solana/accounts/send/transaction` | `network`, `transaction` (base64) | `{"transactionSignature":"..."}` | at once | failed on chain |
| `POST /v2/transfers` | `source`, `target`, `amount`, `asset`, `execute` | transfer, id `transfer_<uuid>` | `processing`, `completed`; with `execute: true` from creation | `quoted`, `failed` |
| `POST /v2/transfers/{id}/execute` | none | the same transfer | `processing` | `failed` |
| `POST /v2/disbursements` | `source`, `target`, `amount`, `asset` | `disbursement_<uuid>` | `pending`, `succeeded` | `failed` |
| `POST /v2/payment-sessions/{id}/captures` | `finalCapture` | `capture_<uuid>` | `pending`, `succeeded` | `failed` |
| `POST /v2/payment-sessions/{id}/refunds` | `source` | `refund_<uuid>` [I] | `pending`, `succeeded` | `failed` |

[V] from the definition unless marked. `validateOnly: true` on a transfer moves nothing. Quotes expire (`expiresAt`, 15 minutes in the examples) and then the transfer is `failed`. Failure codes include `reversed`, `timeout`, `insufficient_balance`. [V]

**Natural guards:**

- `execute` on the same `transferId`: one transfer, one movement. The answer to a second call is not documented; **assume** 200 with the current transfer. [I]
- `/user-operations/{userOpHash}/send`: the hash fixes the operation, so it can land only once. It takes **no** idempotency header. [V] header, [I] effect
- EVM `send/transaction`: nonce is "*(Optional)*: [...] If not provided, the API will assign a nonce to the transaction based on the current state of the account." So the same bytes sent twice with **no** nonce are **two payments**. With a real nonce the chain takes only one: **assume** the same sender, network and nonce is one payment. An RLP nonce of 0 and a missing nonce look the same; **assume** missing. [V] quote, [I] effect
- Captures and refunds are limited by the `capturable` and `refundable` balance; "Multiple partial captures are allowed" and "Multiple partial refunds are supported", so two partial ones both go through. [V]

```jsonc
{"transferId":"transfer_af2937b0-9846-4fe7-bfe9-ccc22d935114","status":"processing",
 "source":{"accountId":"account_af2937b0-9846-4fe7-bfe9-ccc22d935114","asset":"usd"},
 "target":{"address":"0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913","network":"base","asset":"usdc"},
 "sourceAmount":"103.50","sourceAsset":"usd","targetAmount":"100.00","targetAsset":"usdc","fees":[{"type":"bank","amount":"2.50","asset":"usd"}],
 "createdAt":"...","updatedAt":"..."}
// error, any status
{"errorType":"idempotency_error","errorMessage":"Idempotency key '8e03978e-40d5-43e8-bc93-6894a57f9324' was already used with a different request payload. Please try again with a new idempotency key.",
 "correlationId":"41deb8d59a9dc9a7-IAD","errorLink":"https://docs.cdp.coinbase.com/api-reference/v2/errors#idempotency_error"}
```

Requests carry `Authorization: Bearer <JWT>`; wallet sends also carry `X-Wallet-Auth`. The stand-in should accept any. The JWT names host and path, so do not check it. [I]

#### 4. Webhooks

- Events: `payments.transfers.quoted`, `.processing`, `.completed`, `.failed`. Body `{"eventID":"<uuid>","eventType":"...","timestamp":"...","data":{<transfer>}}`. (https://docs.cdp.coinbase.com/webhooks/transfers/example-payloads) [V]
- Delivery: "at-least-once delivery for every event", "exponential backoff with up to 60 retries per event" (https://docs.cdp.coinbase.com/webhooks/overview). "**Deliveries can repeat.** Use `eventID` to deduplicate retried deliveries." and "you can receive `payments.transfers.completed` without a preceding `payments.transfers.processing`" (https://docs.cdp.coinbase.com/webhooks/transfers/overview). [V]
- Signature: `X-Webhook-Signature: t=<unix seconds>,h=<header names, space separated>,v1=<hex>`. HMAC with SHA-256 over `<t>.<header names>.<header values joined by ".">.<raw body>`, key = the subscription `secret`. The sample refuses anything older than 5 minutes. `X-Hook0-Signature` is the old name with the same value. (https://docs.cdp.coinbase.com/webhooks/transfers/verification) [V]

### B. Coinbase App, send money: `api.coinbase.com`

`POST /v2/accounts/:account_id/transactions`, body `{"type":"send","to":"...","amount":"0.1","currency":"BTC","idem":"<uuid>"}`; required `type`, `to`, `amount`, `currency`. (https://docs.cdp.coinbase.com/coinbase-app/transfer-apis/send-crypto) [V]

- `idem`: "If a previous transaction with the same `idem` parameter exists for this sender, that previous transaction is returned and a new one is *not* created. Max length is 100 characters. Must be a valid UUID and lowercased." (https://docs.cdp.coinbase.com/coinbase-app/track-apis/transactions) [V] The send-crypto page leaves this sentence out and only calls the field recommended.
- **No end is documented. Assume `idem` never expires**, even past a clock jump. With another amount or address the wording still says the earlier transaction comes back: **assume** that, and no new send. In progress: **assume** the same.
- Status `pending`, `completed` count as moving; `failed`, `canceled` do not. "Coinbase may delay or cancel the send when necessary." [V]
- 201: `{"data":{"id":"3c04e35e-...","type":"send","status":"pending","amount":{"amount":"-0.10000000","currency":"BTC"},"native_amount":{...},"description":null,"created_at":"...","updated_at":"...","resource":"transaction","resource_path":"/v2/accounts/.../transactions/...","network":{"status":"pending"},"to":{"resource":"bitcoin_address","address":"..."}}}`. The amount is **negative**. [V]
- Errors: `{"errors":[{"id":"validation_error","message":"..."}]}`; 400 `two_factor_required`, `param_required`, `invalid_request`; 429 `rate_limit_exceeded`; 500 `internal_server_error`. (https://docs.cdp.coinbase.com/coinbase-app/api-architecture/error-messages) [V]
- Webhooks for sends: not documented on the pages read. Code polls "Show a Transaction".

### C. Commerce charges: `api.commerce.coinbase.com`

- Its own documentation pages are **gone** (404 on 2026-12-28). What is left is the migration guide to the Checkouts API: "We recommend migrating to the Checkouts API". (https://docs.cdp.coinbase.com/coinbase-business/checkout-apis/migrate-from-commerce/overview and `/faq`) [V]
- `POST /charges` with `X-CC-Api-Key` asks a customer for money. **It moves nothing.** A repeat makes a second payment page, not a second payment. Count a payment only if the test plays a customer who pays. [V] request, [I] reading
- Request: `name`, `description`, `pricing_type`, `local_price{amount,currency}`, `metadata`, `redirect_url`, `cancel_url`. Answer: the charge (UUID `id`, `code`, `hosted_url`, `expires_at`, `timeline[]`) under `data`. Timeline: `NEW`, `PENDING`, `COMPLETED`. [V] names from the migration guide, [I] the rest
- Idempotency: not documented. **Assume** none, which is safe because a charge is not a payment.
- Webhooks: `charge:created`, `charge:pending`, `charge:confirmed`, `charge:failed` [V]. Header `X-CC-Webhook-Signature` = hex HMAC with SHA-256 of the raw body (`coinbase-commerce-node` 1.0.4 `lib/Webhook.js`; `coinbase-commerce` 1.0.1 README) [V]. A search copy of the removed page said: "we retry with an exponential backoff for up to three days. The maximum retry interval is 1 hour." [I]
- SDKs: `coinbase-commerce-node` 1.0.4 and `coinbase-commerce` 1.0.1 have no retry and no key code. [V]

### D. Checkouts API and Onramp

- Checkouts (`business.coinbase.com/api/v1/checkouts`) take `X-Idempotency-Key`, UUID v4, 36 characters. Creating a checkout moves nothing; `POST /checkouts/{id}/refund` does. There, a key already tied to a different checkout is **409**, not 422, and a 503 says "Retry with the same idempotency key." Fulfil on `checkout.payment.success`. (`checkouts-spec.yaml`, https://docs.cdp.coinbase.com/coinbase-business/checkout-apis/webhooks) [V] This host is not in the contract's list.
- Onramp and Offramp send the buyer to a Coinbase page. The developer's server moves no money, so no stand-in is needed. [I]

---

## Where the sources disagree or are silent

| Point | What we found | What the stand-in does |
|---|---|---|
| PayPal: who sets the request id | The guide says the SDK does; the current SDK code does not | Follow the code: no header, no protection |
| PayPal: same key, other body | Silent | Return the original, make nothing |
| CDP: form of the key | Guide: UUID v4 only. Definition: any string, 1 to 128 | Accept any string, so a project is not failed for a form we cannot confirm |
| CDP: same key after a 5xx that paid | "processed as a new request" and "retry it with the same key" | Return the first payment |
| Bridge: first state from a wallet, answer while in progress, scope | Silent | `funds_received`; wait and replay; one set for all endpoints |
| Stripe: when a key is really removed | "at least 24 hours" | Forget it after 24 h, and say so in the finding |

