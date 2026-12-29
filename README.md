# PaySplit Backend

A salary-splitting backend for Nigeria. A user gets a bank account number to give their employer; when the salary lands it is divided by the user's rules into wallets and bank transfers, and every naira is accounted for. Naira only, **sandbox providers only: no real money moves.**

## 1. Project Overview

Most people split their pay by hand: send rent, send family, move some to savings. PaySplit does it the moment the money arrives, from rules the user set once ("₦100,000 to Mum, 20% to rent").

The hard part is not the splitting, it is **never losing or duplicating money**: a webhook can arrive twice, a transfer can time out after it was sent, a server can stop halfway. The design is built around those cases (see section 3 and 13).

- **Live API:** https://paysplit-api-8xpt.onrender.com (free tier; the first request after idle takes a while)
- **Demo:** *https://drive.google.com/file/d/1I9EIesno-ii_Bm5wBdsZd91xy-HqGM1X/view?usp=sharing*

## 2. Key Features

- **Accounts:** register, email verification, sign in with a revocable server-side session (HttpOnly cookie), password reset that ends every session.
- **Identity (KYC):** BVN or NIN lookup matched against the registered name (Bytid), passing only when the provider says `verified` and both names match; the number is stored encrypted and never returned, and one number can verify only one account. Approval also needs a real liveness check: the user takes a Bytid liveness session and its face is matched to the record behind their BVN (a NIN user sends a BVN for this step). Until KYC is approved a user can only sign in, verify, finish verification, edit their profile and read their notifications and data export; every money-related route answers 403 `kyc_required` with the next step (ADR-049). Approved users have transfer limits (per transfer and per 24 hours).
- **Salary account:** a reserved bank account per user (HePaid virtual account), tied to the user so a payment finds its owner.
- **Wallets, beneficiaries, rules:** wallets with balances read from the ledger, beneficiaries with encrypted account numbers (shown masked), fixed and percentage rules with priorities.
- **Money in:** signed HePaid webhooks are verified, recorded once, credited, split and queued for payout in one database transaction.
- **Money out:** a worker sends one transfer per beneficiary with a deterministic reference, then settles it from the provider's webhook, or from a reconciliation sweep if the webhook is lost. A credit that arrived before the user was verified or had rules is split by a missed-run sweep once they are (or by Run Now).
- **Double-entry ledger** with a database-enforced balance check, insert-only postings and an audit log that refuses personal data.
- **Email** through a transactional outbox (verification, reset, salary received, transfer failed or reversed).

Not built (listed honestly in section 13): admin endpoints.

## 3. Architecture & Approach

```
HTTP (cookie sessions, JSON, strict bodies)      Provider webhooks (signed)
        │                                                │
   internal/httpapi  ───────────────►  internal/webhook (verify, inbox, book, split, enqueue)
        │                                                │
 identity · kyc · access · catalog · salaryacct          ├─ internal/split      (execution + lines)
        │                                                ├─ internal/allocation (pure split engine)
        │                                                └─ internal/ledger     (journals, no SQL)
        ▼
 internal/platform/*  (Postgres, HePaid, Bytid, Resend, argon2id)  ◄── the only code that talks to the outside
```

- **Ports and adapters.** Business packages define small interfaces; `internal/platform/*` implements them; `cmd/api` is the only place they are wired together. `money`, `allocation` and `ledger` never import `platform` or `httpapi`.
- **Integer kobo only.** `int64`, no floats anywhere. `50000.5` is rejected.
- **Ledger.** Every movement is a balanced journal; a deferred database trigger refuses an unbalanced one. Postings are insert-only: a correction is a new journal.
- **Idempotency at every edge.** Webhook inbox is unique per provider and event id; each transfer reference is derived from the credit and rule, so a retry collides instead of paying twice.
- **Transactional outbox.** Transfer jobs and emails are written in the same transaction as the business change, then delivered by workers.
- **One clock.** Business timestamps come from the database `now()`.
- **Fail closed.** If KYC status cannot be read, the answer is "no".

Every significant choice, what was refused and why, is an entry in [`docs/DESIGN_DECISIONS.md`](docs/DESIGN_DECISIONS.md) (numbered ADRs, newest at the end).

## 4. Technology Stack

Go 1.26 (standard library `net/http` router) · PostgreSQL 16 (Neon) · goose migrations · sqlc + pgx · HePaid (payments) · Bytid (KYC) · Resend (email) · Render (hosting) · GitHub Actions (CI). Why each was chosen, and what was refused: [`docs/TOOL_CHOICES.md`](docs/TOOL_CHOICES.md).

## 5. Prerequisites

- Go 1.26 or newer
- A PostgreSQL database (a local one, or a free Neon database)
- For the full flow: a HePaid test API key, and Bytid and Resend accounts (all free). Without Bytid the app still starts; those endpoints are simply off.
- `curl`, `openssl` (and `jq` for the demo script)

## 6. Installation & Setup

```bash
git clone https://github.com/AdahJerrie/paysplit && cd paysplit
cp .env.example .env              # fill in values; never commit .env
openssl rand -base64 32           # paste as FIELD_ENCRYPTION_KEY
make migrate                      # applies db/migrations to TEST_DATABASE_URL
```

| Variable | Required | Meaning |
|---|---|---|
| `DATABASE_URL` | yes | database the API uses (Neon: the **direct** host, not `-pooler`) |
| `FIELD_ENCRYPTION_KEY` | yes | 32 random bytes, base64 |
| `HEPAID_BASE_URL`, `HEPAID_SECRET_KEY` (`hp_test_sk_…`), `HEPAID_WEBHOOK_SECRET` (`whsec_…`) | yes | HePaid. The key decides test or live; the webhook endpoint to register is `/webhooks/hepaid` |
| `HEPAID_WEBHOOK_SECRET_PREVIOUS`, `HEPAID_WEBHOOK_TOLERANCE` | no | the old secret while rotating; how far a webhook's timestamp may be from our clock (default `5m`) |
| `RECONCILE_MIN_AGE`, `RECONCILE_INTERVAL` | no | how old a pending transfer must be before the sweep asks the provider, and how often it sweeps (default 10s/15s) |
| `ALLOW_LIVE_PAYMENTS` | no | must be `yes` to start with a live HePaid key |
| `PASSWORD_BREACH_CHECK` | no | `on` (default) asks Have I Been Pwned whether a password has been exposed elsewhere; `off` turns it off |
| `HIBP_BASE_URL` | no | overrides the range API, for tests |
| `BYTID_API_KEY` | no | identity verification; without it `/kyc` is off |
| `BYTID_BASE_URL` | no | default `https://api.bytid.com/v1` |
| `MAX_TRANSFER_KOBO`, `MAX_DAILY_TRANSFER_KOBO` | no | transfer limits for approved users, in kobo: default 100000000 (₦1m) per transfer and 500000000 (₦5m) per 24 hours; `0` turns one off |
| `API_PUBLIC_URL` | for liveness | this API's own public address (for example `https://paysplit-api-8xpt.onrender.com`); Bytid sends the user back to `<it>/kyc/liveness/return`. Without it the real liveness check is off |
| `KYC_RETURN_URL` | no | where the user lands after the liveness check, with `kyc_status=` added; without it a plain status page is shown |
| `KYC_SANDBOX_APPROVE` | no | `true` lets a user skip liveness in a sandbox demo; refused at start-up unless the HePaid key is a test key, and deliberately absent from `render.yaml` |
| `RESEND_API_KEY`, `EMAIL_FROM`, `APP_BASE_URL` | all or none | email; without them emails wait in the outbox |
| `ALLOWED_ORIGINS` | no | browser apps allowed to call the API, exact origins separated by commas (`https://app.example.com`); empty means no CORS headers |
| `MAX_WALLETS_PER_USER`, `MAX_BENEFICIARIES_PER_USER` | no | most wallets (default 20) and beneficiaries (default 50) one user may keep; `0` turns a cap off; the next create answers 409 |
| `RATE_LIMIT_PER_MIN`, `AUTH_RATE_LIMIT_PER_MIN` | no | per-client limits: 120 a minute in general and 10 a minute for `POST /auth/*`, `POST /kyc/*` and `POST /salary-account`; `0` turns one off. `/health` and the webhook are never limited |
| `TRUST_PROXY_HOPS` | no | how many proxies in front append to `X-Forwarded-For`; default `0` (the socket address is the client). **Behind Render set this**, or every user shares one limit; see `docs/DEPLOYMENT.md` |
| `COOKIE_SAMESITE` | no | `lax` (default) or `none`; `none` lets a web app on a different site send the session cookie and needs `COOKIE_SECURE=true` and `ALLOWED_ORIGINS` |
| `PORT` | no | default 8080 (Render sets it) |
| `COOKIE_SECURE` | no | `false` only for local plain http |
| `TEST_DATABASE_URL` | tests | a throwaway database, **never** the one the app uses |
| `SIMULATE_TARGET_URL` | `make simulate-deposit` | where the signed deposit is posted, e.g. `http://localhost:8080` or the Render URL. Local only; never set it on Render |

Values are trimmed of spaces and `\r`. A bad or missing value stops start-up with a message that names the variable and never prints the value.

## 7. Running the Project

```bash
set -a; . ./.env; set +a          # export the variables
go run ./cmd/api                  # listens on :8080
curl -s localhost:8080/health     # {"status":"ok"}
```

The API, the transfer worker, the email worker, the reconciliation sweep and the missed-run sweep run in this one process. For a plain-http local run set `COOKIE_SECURE=false`.

**In containers instead** (no Go or Postgres needed on your computer): `make docker-up` starts a local Postgres, applies the migrations and runs the API on `http://localhost:8080`, using your `.env` for everything except the database. `make docker-test` runs the whole test suite against an empty throwaway database. Details and limits: [docs/DOCKER.md](docs/DOCKER.md) (ADR-052).

## 8. API Documentation

- [`api/openapi.yaml`](api/openapi.yaml): OpenAPI 3.0 for all 42 endpoints.
- [`postman/collection.json`](postman/collection.json): the same endpoints as a Postman collection.
- [`docs/API_USAGE.md`](docs/API_USAGE.md): `curl` walkthrough, conventions and the error table.

| | |
|---|---|
| `GET /health`, `POST /webhooks/hepaid` | liveness; signed provider events |
| `POST /auth/register`, `verify-email`, `resend-verification`, `login`, `logout`, `forgot-password`, `reset-password`; `GET /me` | account lifecycle |
| `GET /me/export` | download my data as one JSON file (account, profile, wallets, masked beneficiaries, rules, transactions, notifications) |
| `GET /kyc/status`, `POST /kyc/identity`, `POST /kyc/sandbox-approve` | identity; the last exists only in sandbox demos |
| `POST /kyc/liveness/start`, `POST /kyc/liveness/complete`, `GET /kyc/liveness/return` | the real liveness check and BVN face match (ADR-048) |
| `POST /salary-account`, `GET /salary-account` | the user's reserved bank account |
| `GET /transactions`, `GET /transactions/{id}`, `GET /transactions/{id}/receipt`, `GET /statements` | flat transaction list with filters and search, receipt, CSV or PDF statement (`?format=pdf`) |
| `GET /dashboard`, `GET`/`PUT /profile` | one-screen summary; country, phone and expected salary day |
| `GET /run-now/preview`, `POST /run-now` | split a credit that was not split automatically (preview, then confirm with the preview's `plan_hash`) |
| `POST /wallets/{id}/move-to-salary` | move money from a wallet back to the salary account (internal, no fee, needs an `Idempotency-Key` header) |
| `GET /notifications`, `POST /notifications/{id}/read` | in-app notifications |
| `GET`/`PATCH /me/notification-preferences` | which optional emails I want: receipts, monthly summary, salary reminder (ADR-051) |
| `GET /history?limit=&offset=` | salary credits newest first, each with its split lines and the remainder |
| `GET`/`POST /wallets`, `GET`/`PATCH`/`DELETE /wallets/{id}` | wallets; the detail view has ledger totals, target progress, the linked rule and recent activity |
| `GET`/`POST /beneficiaries`, `GET`/`PATCH`/`DELETE /beneficiaries/{id}` | beneficiaries (account numbers masked); the detail view has the linked rule and recent transfers |
| `GET`/`POST /rules`, `GET`/`PATCH`/`DELETE /rules/{id}`, `POST /rules/{id}/activate`, `/pause` | split rules; activation needs approved KYC; the detail view says whether a rule can run, what blocks it, and its recent runs |

Session cookie `paysplit_session`; bodies are JSON; amounts are integer kobo; percentages are basis points; errors are `{"error": "<code>", ...}`.

## 9. Live Deployment

Render (one web service) + Neon Postgres, defined in [`render.yaml`](render.yaml); the build step runs the migrations. Step by step, including the secrets to set and the Neon pooled-host pitfall: [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md). Free tiers sleep when idle: open `/health` a minute before a demo.

### Trying a salary split on HePaid's test server

HePaid's test server cannot send money into a salary account, so the deposit is simulated and the payout is real: `make simulate-deposit USER_ID=<id from GET /me> AMOUNT=600000` posts a correctly signed `virtual_account.credited` event to the server (`SIMULATE_TARGET_URL`, with the same `HEPAID_WEBHOOK_SECRET`), which then credits, splits and sends the transfers through HePaid for real. It refuses a live key. See ADR-037.

## 10. Testing

```bash
make migrate test     # go vet + the whole suite; database tests need TEST_DATABASE_URL
make fmt-check        # fails and lists any file that is not gofmt-clean
```

The database tests make many round trips, so a remote database (Neon) makes the suite take 10 to 20 minutes and a dropped connection fails a test at random. A local Postgres runs it in seconds (Ubuntu or WSL):

```
sudo apt install -y postgresql && sudo service postgresql start
sudo -u postgres psql -c "CREATE ROLE paysplit LOGIN PASSWORD 'paysplit' CREATEDB" -c "CREATE DATABASE paysplit_test OWNER paysplit"
# in .env:
TEST_DATABASE_URL=postgres://paysplit:paysplit@localhost:5432/paysplit_test?sslmode=disable
```

CI runs the format check, `go vet` and `go test -race` on every push and pull request.

- **Pure logic** (money, allocation, validation): table-driven tests, including the ₦600,000 split and shortfall cases.
- **Database behaviour** (balance trigger, unique constraints, inbox and outbox idempotency, concurrency, insert-only history): integration tests on real Postgres.
- **HTTP:** handler tests for cookies, ownership, KYC refusals, error mapping, strict bodies, security headers, and that nothing from a request reaches the log.
- **Adapters:** HePaid, Bytid, Have I Been Pwned and Resend against local fake servers (including error classification and "no personal data in errors").
- **CI** (GitHub Actions) runs everything on Postgres 16 for every push, plus `go mod verify`, `govulncheck` and a secret scan (`make secret-scan`). Dependabot opens weekly dependency pull requests.

**Live sandbox proof.** `make live-hepaid` calls the real HePaid test server with the key in `.env` (name enquiry, a salary account, and with `LIVE_TRANSFER=yes` a ₦100 test transfer) and logs what HePaid answered. It refuses a live key. Everything else in the suite uses fakes, so these tests are the only ones that show what HePaid really does; the output is kept in `docs/SANDBOX_PROOF.md` once run.

The integration tests truncate tables and the suite is run against a database the tests own. Point `TEST_DATABASE_URL` at a local or throwaway database, never the one the app uses.

## 11. Demo

[`docs/DEMO.md`](docs/DEMO.md) is a ten-minute scripted run against the live API: sign up, identity gate, salary account, rules, a signed pay-in sent by `make simulate-deposit` (HePaid has no deposit simulator), the split, and a replay that changes nothing. Video: *https://drive.google.com/file/d/1I9EIesno-ii_Bm5wBdsZd91xy-HqGM1X/view?usp=sharing*.

## 12. Tool Choices

[`docs/TOOL_CHOICES.md`](docs/TOOL_CHOICES.md): why each provider was chosen, what was refused and why, and the known gaps of each. The payment provider was changed once during the build; the reason and what it cost are recorded there and in ADR-035 and ADR-038 of [`docs/DESIGN_DECISIONS.md`](docs/DESIGN_DECISIONS.md).

## 13. Notes for Reviewers

**The design choice to look at first.** When a salary arrives, one database transaction books the credit, runs the split, writes the wallet postings and enqueues one transfer job per beneficiary. A signed webhook is recorded once (unique per provider and event id), and every transfer carries a reference derived from the credit and rule. So a replayed webhook, a worker that dies mid-way, or a retry after a timeout cannot credit twice or pay twice, and the reconciliation sweep settles anything the provider's webhook never reported. This is what the tests in `internal/platform/postgres` (inbox, outbox, concurrency) exist to prove.

Honest status, so nothing surprises you:

- **Test server only.** HePaid's test server moves no real money, and it is a development deployment run by one team. Its console was not open to new accounts, so no webhook endpoint is registered: transfers are settled by the reconciliation sweep, and the deposit is simulated (below).
- **Identity checks are built but not proven live.** The BVN and NIN lookups are written against Bytid's published API and tested against a fake server; neither has been run against Bytid's sandbox, and there is no live check for them in the suite (ADR-031, [`docs/TOOL_CHOICES.md`](docs/TOOL_CHOICES.md)). Name matching, the encrypted store and the one-number-one-account rule are covered by tests. The liveness session and BVN face match were run by hand against Bytid's sandbox, and the adapter follows the answers seen there, but no live check for them is in the suite; the duplicate-face field has not been seen with a real duplicate. `POST /kyc/sandbox-approve` (audited, off unless `KYC_SANDBOX_APPROVE=true`, refused at start-up unless the HePaid key is a test key) still marks the liveness step passed without a check, and must be removed from any deployment once the real check is in use.
- **Pay-in for the demo** is sent by `make simulate-deposit`: a correctly signed webhook, through the real verification, inbox, credit, fee and split path. A real signed HePaid webhook and a real deposit have not been seen yet.
- **Proven against HePaid's test server** (`docs/SANDBOX_PROOF.md`): name enquiry (a good account resolves, a wrong one is recognised), a salary account, and a ₦100 transfer that goes from pending to successful in seconds.
- **Rate limits** are per process (in memory), and count real clients only when `TRUST_PROXY_HOPS` is set correctly (see `docs/DEPLOYMENT.md`). **CORS** is off until `ALLOWED_ORIGINS` is set; the session cookie is `SameSite=Lax` unless `COOKIE_SAMESITE=none`.
- **Not built:** admin endpoints (PRD FR-29 to FR-33), the Bytid liveness webhook (the redirect and a status check are used), a duplicate-face check, rate limits shared across instances.
- **Free hosting sleeps** after about 15 minutes idle; workers pause until the next request or webhook retry.
- **Email** only reaches the Resend account owner's address until a sending domain is verified.
- Security basics: argon2id passwords, hashed server-side sessions (every one revoked on a password reset), signature-checked webhooks, ownership answers 404 (same as missing) and is audited, AES-256-GCM field encryption bound to the row, no secrets in the repo, no personal data in logs or audit metadata. Every answer carries `nosniff`, `no-store`, a frame-deny and a `default-src 'none'` policy, and HSTS over https (without `includeSubDomains`, so no subdomain is pinned for a year). Sign-in and password-reset attempts are counted per email address **and** per client, so knowing someone's address is not enough to lock them out (this needs `TRUST_PROXY_HOPS` set behind a proxy, as the rate limits do). The database refuses to overdraw an account it holds for a person, or to add postings to a journal that was already committed. Changing a beneficiary's bank details emails the owner, queued in the same transaction as the change. A test drives the endpoints with a password, a session cookie, an account number and a BVN and asserts none of them reaches the log.
- **Guessing a password** is slowed per client, not capped per account: the alternative is letting anybody lock an account by guessing at it. A spread-out attack is met by argon2id's cost, the per-client limit at the edge, and the audit trail, which records every failed sign-in. Alerting on a burst is not built (ADR-039).
- **A password must not already be breached.** Registration and password reset ask Have I Been Pwned, sending only the first five characters of the password's SHA-1 and comparing the rest here (ADR-042). A password also has to use at least five different characters, must not hold six or more characters in order, and at registration must not contain the owner's own name or the front of their email address. The check fails open, so an outage there does not stop anybody signing up.
