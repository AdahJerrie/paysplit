# Using the API

A copy-paste walkthrough with `curl`. The same endpoints are in [`api/openapi.yaml`](../api/openapi.yaml) and [`postman/collection.json`](../postman/collection.json). A script for the full live demo is in [`DEMO.md`](DEMO.md).

## Conventions

- **Session:** `POST /auth/login` sets an HttpOnly cookie `paysplit_session`. With `curl`, `-c jar` saves it and `-b jar` sends it.
- **Bodies:** JSON only, at most 64 KiB, unknown fields are refused (400).
- **Money:** integer **kobo**. `"amount_kobo": 5000000` is ₦50,000. Decimals are rejected.
- **Percentages:** basis points. `"bps": 2000` is 20%.
- **Errors:** `{"error": "<code>", "message": "...", "fields": {...}}`.

| Status | `error` | When |
|---|---|---|
| 400 | `bad_request`, `invalid_token` | malformed body, unknown field, bad or expired link token |
| 401 | `unauthenticated`, `invalid_credentials` | no or ended session, wrong email or password |
| 403 | `email_not_verified`, `kyc_required`, `origin_not_allowed` | verify the email, finish KYC (`next_step` says how), or the browser origin is not in `ALLOWED_ORIGINS` |
| 404 | `not_found` | missing, or someone else's resource (the same answer on purpose) |
| 409 | `conflict`, `plan_changed` | name already used, rule limit, already verified; or the split plan moved since you previewed it |
| 413 | `too_large` | body over the limit |
| 422 | `validation`, `salary_account_rejected` | `fields` names each bad field; or the provider refused to create the salary account |
| 429 | `rate_limited` | too many attempts (`Retry-After` set) |
| 503 | `verification_unavailable`, `salary_account_unavailable`, `name_enquiry_unavailable` | a provider is down; nothing changed, try again |

## 1. Account

```bash
BASE=https://paysplit-api-8xpt.onrender.com      # or http://localhost:8080
H='Content-Type: application/json'

curl -s -X POST $BASE/auth/register -H "$H" -d '{
  "first_name":"Adaeze","last_name":"Okafor","email":"you@example.com",
  "password":"correct horse 42","confirm_password":"correct horse 42"}'
# 202 {"status":"accepted"}; the verification email holds a token

curl -s -X POST $BASE/auth/verify-email -H "$H" -d '{"token":"TOKEN_FROM_EMAIL"}'   # {"status":"verified"}
curl -s -c jar -X POST $BASE/auth/login -H "$H" -d '{"email":"you@example.com","password":"correct horse 42"}'
curl -s -b jar $BASE/me        # {"user_id":"...","email_verified":true}
```

Passwords need 10 to 128 characters with a letter and a number. Also: `POST /auth/resend-verification`, `/auth/forgot-password`, `/auth/reset-password` (ends every session), `/auth/logout`.

## 2. Identity (KYC)

Until the identity is approved, a user can only reach `/auth/*`, `/me`, `/me/export`, `/kyc/*`, `/profile`, `/notifications` and `/me/notification-preferences`. Wallets, beneficiaries, rules, the salary account, Run Now, history, dashboard, transactions and statements all answer 403 `kyc_required`, with `kyc_status` and `next_step` in the body (ADR-049).

```bash
# A real BVN lookup, matched against the name registered above. A NIN works the same way: {"nin":"..."}.
curl -s -b jar -X POST $BASE/kyc/identity -H "$H" -d '{"bvn":"22212345678"}'
# {"status":"in_progress","identity_check":"passed","next_step":"finish the liveness check",...}

# The liveness check (needs a BVN identity pass; a NIN user sends a BVN here first):
curl -s -b jar -X POST $BASE/kyc/liveness/start
# {"url":"https://bytid.com/liveness/...#...","expires_at":"...","next_step":"Open the link, ..."}
# Open the url in a browser with a camera. When it is done Bytid sends the browser to
# /kyc/liveness/return (the same browser must be signed in); a client can also call:
curl -s -b jar -X POST $BASE/kyc/liveness/complete
# {"status":"approved","liveness_check":"passed","message":"Your identity is verified."}
curl -s -b jar $BASE/kyc/status      # "status":"approved"

# Sandbox demos only (server needs KYC_SANDBOX_APPROVE=true): skip the liveness step.
curl -s -b jar -X POST $BASE/kyc/sandbox-approve
```

The liveness link is a secret for that user: do not share or log it. Starting again replaces the open check (5 starts and 5 face matches an hour). A face that does not match the BVN's record makes the status `rejected`; the user may start a new check. `complete` and the return page take their answer from Bytid for the caller's own session and ignore anything in the request (ADR-048). In Bytid's sandbox, `POST /v1/liveness/sessions/{id}/simulate` with `{"outcome":"passed"}` stands in for the person, and a BVN ending in `98` is "verified, face not matched".

The BVN or NIN is stored encrypted and is never returned. Send exactly one of `bvn` or `nin`. The test number must belong to the name you registered with (Bytid sandbox). One number belongs to one account: a number another account already holds is a 422 on `id_number`, with no hint of who holds it. A provider outage is a 503, never a rejection.

**Transfer limits.** An approved user can send at most ₦1,000,000 in one transfer to a beneficiary and ₦5,000,000 to beneficiaries in 24 hours (`MAX_TRANSFER_KOBO`, `MAX_DAILY_TRANSFER_KOBO`; 0 turns a limit off). A beneficiary line over a limit is skipped whole, the rules after it still run, the money stays in the salary account, and the user gets an in-app note and an email saying it was the limit. Wallet allocations are not limited. Unapproved users still cannot send anything.

## 3. Salary account

```bash
curl -s -b jar -X POST $BASE/salary-account      # 201 {"account_number":"...","bank_name":"...","account_name":"..."}
curl -s -b jar $BASE/salary-account              # the same account (404 before it is created)
```

Posting again returns the same account (200). This is the number a user gives their employer.

## 4. Wallets, beneficiaries, rules

```bash
curl -s -b jar -X POST $BASE/wallets -H "$H" -d '{"name":"Rent","category":"rent","target_kobo":0,"description":""}'
curl -s -b jar -X POST $BASE/beneficiaries -H "$H" -d '{
  "name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank",
  "account_number":"0123456789","narration":"Monthly support"}'

# 20% of each salary to the wallet; ₦100,000 to Mum. Rules run in priority order (1 to 10, lowest first).
curl -s -b jar -X POST $BASE/rules -H "$H" -d '{
  "name":"Rent pot","destination_type":"wallet","destination_id":"WALLET_ID",
  "method":"percentage","amount_kobo":0,"bps":2000,"priority":2}'
curl -s -b jar -X POST $BASE/rules -H "$H" -d '{
  "name":"Mum","destination_type":"beneficiary","destination_id":"BENEFICIARY_ID",
  "method":"fixed","amount_kobo":10000000,"bps":0,"priority":1}'

curl -s -b jar -X POST $BASE/rules/RULE_ID/activate     # needs approved KYC
curl -s -b jar $BASE/wallets                            # balances come from the ledger
curl -s -b jar $BASE/wallets/WALLET_ID                  # one wallet in detail
```

`GET /wallets/{id}` is the wallet detail (FR-10): the balance, `total_allocated_kobo` (what salary splits put in), `total_moved_back_kobo` (what you moved back to the salary account), `target_progress_bps` (balance against the target in basis points, absent when there is no target, and it can pass 10000 because a target locks nothing), the `rule` that feeds the wallet (or `null`) and the latest 10 transactions in `recent_activity`. The balance is the first total minus the second, read from the ledger in one statement. `pending_kobo` is always 0: a wallet only receives instant ledger allocations, so nothing is held. Page through the rest of a wallet's history with `GET /transactions?destination_id=WALLET_ID` (ADR-045).

`GET /beneficiaries/{id}` is the beneficiary detail (FR-13): the saved details with the account number masked (the full number is never returned), the date added, the `rule` that pays this beneficiary (or `null`, so a client can offer to create one), `transfer_in_progress` (true while a transfer to it is being paid out, which is when an edit or delete is refused) and the latest 10 transfers in `recent_transfers`. There is no wallet balance and no verification section. Page through the rest with `GET /transactions?destination_id=BENEFICIARY_ID`; each transfer opens through `/transactions/{id}` and its receipt (ADR-046).

`GET /rules/{id}` is the rule detail (FR-17): the whole configuration, `destination_name`, `operational` and `blockers`, and the latest 10 runs in `recent_runs`. `operational` is true only for an active rule with no blocker, so a rule that cannot pay is not shown as working. Blocker codes: `rule_draft`, `rule_paused`, `email_not_verified`, `kyc_not_approved` and, for an active rule, its last run: `last_run_skipped_insufficient_funds`, `last_run_skipped_transfer_limit`, `last_run_failed`, `last_run_reversed`. A blocker from the last run clears by itself once the next run succeeds. Each run has a `status`, a `skip_reason` when skipped, and a `transaction_id` when money moved (a skipped run has none). Runs stay after a rule is deleted; the deleted rule itself is a 404 (ADR-047).

Wallet categories: `savings, emergency, rent, bills, education, travel, investment, other`. Beneficiary categories: `family, personal, rent, utilities, education, bills, other`. Beneficiary account numbers come back masked (`******6789`). The bank is asked who owns the account and its answer is saved as `account_name`; a name you send is ignored. An unknown account is a 422 on `account_number`; if the bank cannot be reached the answer is 503 `name_enquiry_unavailable` and nothing is saved. Changing the bank or account number checks the new account again, needs the number to be sent again, and is refused (409) while a transfer to that beneficiary is in progress. `PATCH` replaces a wallet's, beneficiary's or rule's editable fields; `DELETE` answers 204.

## 5. History

`GET /history?limit=20&offset=0` returns the user's salary credits, newest first. Each has `amount_kobo`, `status` (the split's status, or `awaiting_split`), `allocated_kobo`, `remainder_kobo` (what stays in the salary account) and `lines`: one per rule, with `requested_kobo`, `available_kobo` and a status of `pending`, `successful`, `failed`, `skipped_insufficient_funds` or `reversed`. A skipped line also has `skip_reason`: `insufficient_funds`, or `transfer_limit` when the per-transfer or daily limit stopped it. Failed, reversed and skipped lines are shown but are not counted as allocated. `limit` is 1 to 100; `has_more` says whether another page exists.

## 5a. Download my data

`GET /me/export` returns one JSON file (`paysplit-export-<date>.json`) with the signed-in user's account, profile, verification status, salary account, wallets with balances, beneficiaries (account numbers masked to the last four digits), rules, transactions and notifications. A `not_included` list in the file says what is left out: password and sessions, identity numbers and documents, full beneficiary account numbers, provider payloads and the internal ledger. At most 5,000 transactions and 1,000 notifications are included; `transactions_truncated` and `notifications_truncated` say if a cap was hit. If any part cannot be read the request fails with an error instead of returning an incomplete file. Each export is recorded in the audit log (counts only).

## 5b. Transactions, receipts and statements

`GET /transactions` is one flat list: `salary_received`, `wallet_allocation` and `beneficiary_transfer`, newest first. Filters: `type`, `status` (`pending`, `successful`, `failed`, `reversed`), `destination_id`, `from` and `to` (dates, both days included, Lagos time), `q` (matches the reference or description) and `limit`/`offset`. Skipped rules are not transactions; they show in `/history`. `GET /transactions/{id}` gives one (the `cr_...` or `ln_...` id from the list) and says whether a receipt is available. `GET /transactions/{id}/receipt` returns the receipt (the reference is the receipt number); a transaction that is not successful gets 409. `GET /statements?from=2026-12-01&to=2026-12-31` downloads a CSV: a header, one row per transaction oldest first, and totals for salary received, allocated and pending that equal the sums of the rows. Add `&format=pdf` for the same statement as a PDF (landscape A4, amounts in naira, page numbers). A period is at most 366 days and 5,000 rows.

## 6. Profile and dashboard

`PUT /profile` saves `country` (two letters), `phone` (Nigerian numbers such as `08012345678` are stored as `+2348012345678`) and an optional `expected_salary_day` (1 to 31; a day past a month's end uses its last day). `GET /dashboard` returns the KYC status and next step, profile, salary account, `salary_balance_kobo` and `wallet_total_kobo` (both from the ledger), `expected_salary_date` (an estimate: `expected_salary_is_estimate` is always true), `salary_awaited`, `unread_notifications`, the last five credits and `prompts`, a list of what the user still has to do. The expected date never triggers a split; only a confirmed salary credit does.

## 6b. Run Now

A salary credit is split automatically when it arrives, but not if the user was not yet approved or had no active rules. Those credits show in `/history` as `awaiting_split`. `GET /run-now/preview` shows what the oldest one would become (nothing is recorded). `POST /run-now` with `{"credit_id": "...", "plan_hash": "..."}` splits that credit now, recorded as `manual`. It needs approved KYC; a credit that is not yours, or was already split, is a 404; no active rules is a 409.

The preview carries a `plan_hash`, a fingerprint of the plan it showed: the source, the amount, and every line with its rule, destination, priority, amounts and status. Every confirm must send it back. If a rule was edited, paused, activated or re-ordered since the preview, nothing is done and the answer is 409 `plan_changed`: preview again. A confirm with no `plan_hash` is 422. Renaming a rule or a destination does not change the hash, because it changes nothing that is paid (ADR-043).

When no credit is waiting but the salary account still holds money (what the rules left over, or a failed transfer's refund), the preview has `"source": "balance"`, an empty `credit_id` and `amount_kobo` set to that balance. Confirm it with `{"source": "balance", "amount_kobo": <the preview amount>, "plan_hash": "<from the preview>"}`. If the balance is no longer that amount (a salary arrived, another run, a transfer came back) nothing is done and the answer is a 409: review again. Percentage rules are of the amount being split, not of an earlier salary. Two confirmations at once split the money once. The answer repeats which kind of run it was in `funds`.

```bash
PLAN=$(curl -s -b c.jar $BASE/run-now/preview | jq -r .plan_hash)
curl -s -b c.jar -H "$H" -d "{\"credit_id\":\"$CREDIT\",\"plan_hash\":\"$PLAN\"}" $BASE/run-now
```

## 6c. Move money from a wallet back to the salary account

`POST /wallets/{id}/move-to-salary` with `{"amount_kobo": 2500000}` and an `Idempotency-Key` header moves any amount from 1 kobo up to the wallet's balance back to the salary account (FR-11). It needs approved KYC. It is an internal ledger movement, not a bank transfer: no provider call, no fee (`fee_kobo` is always 0), and no pending state, so the answer is `successful` or a refusal. The answer carries both balances after the move.

The `Idempotency-Key` (8-64 letters, digits, `.`, `_`, `-`) is required. Sending the same request again, for example after a timeout, answers 200 with `"replayed": true` and the first move; money moves once. The same key with another wallet or amount is 409 `idempotency_key_reused`. More than the wallet holds is 409 `insufficient_funds`; a wallet that is not yours is 404. The move appears in `/transactions` as `wallet_to_salary` (filter by wallet with `destination_id`), has a receipt, and statements show it under "Total moved back to salary account" (ADR-044).

```bash
curl -s -b c.jar -H "$H" -H "Idempotency-Key: move-$(uuidgen)" -d '{"amount_kobo":2500000}' $BASE/wallets/$WALLET/move-to-salary
```

## 7. Notifications

`GET /notifications?unread=true&limit=20&offset=0` lists in-app notifications (salary received, split executed, insufficient funds, transfer problems) with an `unread` count. `POST /notifications/{id}/read` marks one read (204; 404 if it is not yours).

**Emails (ADR-051).** Besides the verification and password emails, PaySplit emails the user when: the identity check ends (approved or rejected, also an in-app notice), a transfer is paid (a receipt per transfer) and a split is finished, a transfer fails or is reversed, a rule is skipped, a beneficiary's bank details change, and when the account is signed in to from a network not used before. Twice on the calendar: a summary of last month on the 1st (from 08:00 WAT, only if salary arrived) and a reminder the day before `expected_salary_day`. `GET /me/notification-preferences` shows, and `PATCH /me/notification-preferences` changes, three switches: `email_receipts` (salary received, receipts, split finished), `email_summaries` and `email_reminders`; send only the fields to change, for example `{"email_summaries": false}`. Everything else, the security and compliance emails, is always sent. A switch is checked when the email is sent, so turning it off also stops emails already waiting. Emails need `RESEND_API_KEY`; while Resend has no verified domain it delivers only to the account owner's own address.

## 8. Money in (provider webhook)

HePaid calls `POST /webhooks/hepaid` with a `HePaid-Signature: t=<unix>,v1=<hex>` header: an HMAC-SHA256 of `"<t>.<raw body>"`, refused if `t` is more than 5 minutes from our clock. Nothing is stored unless the signature is valid, and a replay changes nothing. `make simulate-deposit` sends a correctly signed pay-in; see [`DEMO.md`](DEMO.md).
