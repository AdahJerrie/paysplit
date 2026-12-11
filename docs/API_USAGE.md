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
| 403 | `email_not_verified`, `kyc_required` | verify the email, or finish KYC (`next_step` says how) |
| 404 | `not_found` | missing, or someone else's resource (the same answer on purpose) |
| 409 | `conflict` | name already used, rule limit, already verified |
| 413 | `too_large` | body over the limit |
| 422 | `validation` | `fields` names each bad field |
| 429 | `rate_limited` | too many attempts (`Retry-After` set) |
| 503 | `verification_unavailable`, `salary_account_unavailable` | a provider is down; nothing changed, try again |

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

Restricted actions (activating a rule, creating the salary account) need an approved identity.

```bash
# A real BVN lookup, matched against the name registered above.
curl -s -b jar -X POST $BASE/kyc/identity -H "$H" -d '{"bvn":"22212345678"}'
# {"status":"in_progress","identity_check":"passed","next_step":"finish the liveness check",...}

# Sandbox demos only (server needs KYC_SANDBOX_APPROVE=true): skip the liveness step.
curl -s -b jar -X POST $BASE/kyc/sandbox-approve
curl -s -b jar $BASE/kyc/status      # "status":"approved"
```

The BVN is stored encrypted and is never returned. The test BVN must belong to the name you registered with (Bytid sandbox).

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
  "account_number":"0123456789","account_name":"A MUM","narration":"Monthly support"}'

# 20% of each salary to the wallet; ₦100,000 to Mum. Rules run in priority order (1 to 10, lowest first).
curl -s -b jar -X POST $BASE/rules -H "$H" -d '{
  "name":"Rent pot","destination_type":"wallet","destination_id":"WALLET_ID",
  "method":"percentage","amount_kobo":0,"bps":2000,"priority":2}'
curl -s -b jar -X POST $BASE/rules -H "$H" -d '{
  "name":"Mum","destination_type":"beneficiary","destination_id":"BENEFICIARY_ID",
  "method":"fixed","amount_kobo":10000000,"bps":0,"priority":1}'

curl -s -b jar -X POST $BASE/rules/RULE_ID/activate     # needs approved KYC
curl -s -b jar $BASE/wallets                            # balances come from the ledger
```

Wallet categories: `savings, emergency, rent, bills, education, travel, investment, other`. Beneficiary categories: `family, personal, rent, utilities, education, bills, other`. Beneficiary account numbers come back masked (`******6789`). `PATCH` replaces a wallet's, beneficiary's or rule's editable fields; `DELETE` answers 204.

## 5. History

`GET /history?limit=20&offset=0` returns the user's salary credits, newest first. Each has `amount_kobo`, `status` (the split's status, or `awaiting_split`), `allocated_kobo`, `remainder_kobo` (what stays in the salary account) and `lines`: one per rule, with `requested_kobo`, `available_kobo` and a status of `pending`, `successful`, `failed`, `skipped_insufficient_funds` or `reversed`. Failed, reversed and skipped lines are shown but are not counted as allocated. `limit` is 1 to 100; `has_more` says whether another page exists.

## 5a. Download my data

`GET /me/export` returns one JSON file (`paysplit-export-<date>.json`) with the signed-in user's account, profile, verification status, salary account, wallets with balances, beneficiaries (account numbers masked to the last four digits), rules, transactions and notifications. A `not_included` list in the file says what is left out: password and sessions, identity numbers and documents, full beneficiary account numbers, provider payloads and the internal ledger. At most 5,000 transactions and 1,000 notifications are included; `transactions_truncated` and `notifications_truncated` say if a cap was hit. If any part cannot be read the request fails with an error instead of returning an incomplete file. Each export is recorded in the audit log (counts only).

## 5b. Transactions, receipts and statements

`GET /transactions` is one flat list: `salary_received`, `wallet_allocation` and `beneficiary_transfer`, newest first. Filters: `type`, `status` (`pending`, `successful`, `failed`, `reversed`), `destination_id`, `from` and `to` (dates, both days included, Lagos time), `q` (matches the reference or description) and `limit`/`offset`. Skipped rules are not transactions; they show in `/history`. `GET /transactions/{id}` gives one (the `cr_...` or `ln_...` id from the list) and says whether a receipt is available. `GET /transactions/{id}/receipt` returns the receipt (the reference is the receipt number); a transaction that is not successful gets 409. `GET /statements?from=2026-12-01&to=2026-12-31` downloads a CSV: a header, one row per transaction oldest first, and totals for salary received, allocated and pending that equal the sums of the rows. A period is at most 366 days and 5,000 rows.

## 6. Profile and dashboard

`PUT /profile` saves `country` (two letters), `phone` (Nigerian numbers such as `08012345678` are stored as `+2348012345678`) and an optional `expected_salary_day` (1 to 31; a day past a month's end uses its last day). `GET /dashboard` returns the KYC status and next step, profile, salary account, `salary_balance_kobo` and `wallet_total_kobo` (both from the ledger), `expected_salary_date` (an estimate: `expected_salary_is_estimate` is always true), `salary_awaited`, `unread_notifications`, the last five credits and `prompts`, a list of what the user still has to do. The expected date never triggers a split; only a confirmed salary credit does.

## 6b. Run Now

A salary credit is split automatically when it arrives, but not if the user was not yet approved or had no active rules. Those credits show in `/history` as `awaiting_split`. `GET /run-now/preview` shows what the oldest one would become (nothing is recorded). `POST /run-now` with `{"credit_id": "..."}` splits that credit now, recorded as `manual`. It needs approved KYC; a credit that is not yours, or was already split, is a 404; no active rules is a 409.

## 7. Notifications

`GET /notifications?unread=true&limit=20&offset=0` lists in-app notifications (salary received, split executed, insufficient funds, transfer problems) with an `unread` count. `POST /notifications/{id}/read` marks one read (204; 404 if it is not yours).

## 8. Money in (provider webhook)

Monnify calls `POST /webhooks/monnify` with an `HMAC-SHA512` signature (header `monnify-signature`) of the raw body. Nothing is stored unless the signature is valid, and a replay changes nothing. When Monnify's simulator is not available, `scripts/simulate-payin.sh` sends a correctly signed pay-in; see [`DEMO.md`](DEMO.md).
