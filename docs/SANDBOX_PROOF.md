# Monnify sandbox proof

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
