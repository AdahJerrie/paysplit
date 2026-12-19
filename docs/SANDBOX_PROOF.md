# Provider proof

> **Monnify was retired in ADR-038.** The runs below are kept as the record of why: its sandbox never got past `PENDING_AUTHORIZATION`. The current provider is HePaid; its runs are at the end of this file. `make live-hepaid` repeats them.

## Monnify (retired)

Run with `make live` (sandbox keys and `MONNIFY_CONTRACT_CODE` in `.env`; `LIVE_TRANSFER=yes make live` also sends a 10 naira transfer). Paste each run below with its date.

## Run 1, 2026-12-17

| Check | Result | What it means |
|---|---|---|
| Login and unknown reference | **pass**: an unknown reference reports D02 (not found) | the keys, the base URL and the status call work |
| Name enquiry | **fail**: HTTP 422, code `99` for Monnify's documentation sample (account 0068687503, bank 232) | not proven. Monnify documents 99 as "an unexpected error", so this may be the sandbox not resolving that account, not a missing account. Classification changed in ADR-033; Monnify's message not yet captured |
| Reserved account | **fail**: HTTP 422, code `R42`, with BVN `22222222226` | not proven. The default BVN is a guess, and what R42 means is unknown; Monnify's message not yet captured |
| Transfer request | not run | |
| Transfer completes | not run, and blocked while Monnify's payout OTP is on | |

Next run: with `fix8c` applied, the output prints `Monnify says: "..."` for each failure. Add `LIVE_BVN` (a valid sandbox BVN) to `.env` first.

## Run 2, 2026-12-18 (fix8c applied: Monnify's message is printed)

| Check | Result | What it means |
|---|---|---|
| Login and unknown reference | **pass** | unchanged |
| Name enquiry | **fail**: HTTP 422, code `99`: "This API endpoint has been deprecated and is no longer available. Please migrate to the more secure endpoint: /api/v2/disbursements/account/validate" | cause found: the v1 path is gone. The client now calls v2. Not yet re-run |
| Reserved account | **fail**: HTTP 422, code `R42`: "You cannot reserve more than 1 account(s) for a customer." | Monnify's docs list R42 with the action "use a unique customer email". The check reused one email on every run; it now uses a fresh email per run and sends no BVN unless `LIVE_BVN` is set. Not yet re-run |
| Transfer request | not run | |
| Transfer completes | not run, and blocked while Monnify's payout OTP is on | |

Next run: apply `fix8e`, then `make live`.

## Run 3, 2026-12-18 (fix8e applied)

| Check | Result | What it means |
|---|---|---|
| Login and unknown reference | **pass** | |
| Name enquiry | **pass**: account 0068687503, bank 232 resolved to "DAMILARE SAMUEL OGUNNAIKE"; a made-up account answered HTTP 404, code `99`, "Invalid account details supplied" | v2 path, request and reply shape proven for a good account. The wrong-number answer is now recognised (ADR-033) |
| Reserved account | **pass**: account 2105945339 at Sterling (232); a repeated reference returned the same account | creation and the repeat-reference path proven **without a BVN or NIN**. Sending `bvn` or `nin` is **not** proven (run with `LIVE_BVN`) |
| Transfer request | **pass**: accepted, state pending, detail `PENDING_AUTHORIZATION`; the status lookup returned the same | the request, the verified name and the reference are accepted by Monnify |
| Transfer completes | **not proven**: waiting on Monnify's payout OTP | the one remaining gap in the money-out path |

Still unproven against the real services: a signed Monnify webhook from Monnify itself, the BVN/NIN fields on a reserved account, the Bytid NIN lookup and liveness, Resend delivery.


# HePaid test-server proof

Run with `make live-hepaid` (`HEPAID_BASE_URL` and a `hp_test_sk_…` key in `.env`; add `HEPAID_TEST_BANK_CODE` and `HEPAID_TEST_ACCOUNT` for name enquiry, and `LIVE_TRANSFER=yes` to also send a 100 naira test transfer). Live keys are refused. Paste each run below with its date.

## Probe by hand, 2026-12-19 (curl, before the adapter)

| Check | Result |
|---|---|
| Name enquiry | **pass**: `0068687503` at bank `232` resolved; a made-up account answered 422 `invalid_recipient` |
| Transfer | **pass**: ₦100 went `Pending` then `Succeeded` in about 1.4 s, with no OTP (`gateway: monnify`, fee 0) |
| Salary account | **pass**: `Active` at once, two accounts (Sterling `232`, Wema `035`); `accountName` came back as "Pay", not the name requested |
| Webhook delivered to our server | not run |
| Deposit arriving | not run: HePaid documents no way to simulate one (ADR-037) |
