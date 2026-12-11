# PaySplit Backend

PaySplit splits a salary the moment it arrives. A user gets a salary account, sets rules ("10% tithe, ₦100,000 to Mum, 20% to savings"), and when the salary lands the money is divided into wallets and bank transfers, with every naira accounted for. Built for Nigeria, in naira, against sandbox providers only: **no real money moves**.

Go, PostgreSQL (Neon), goose migrations, sqlc + pgx, Monnify (payments), Bytid (KYC), Resend (email), Render (hosting).

## How money moves

1. A pay-in webhook from Monnify is verified (HMAC signature) and recorded once in an inbox table. A replay changes nothing.
2. In **one database transaction** the credit is booked in the ledger, the allocation engine splits it, wallet postings are written, and one transfer job per beneficiary is put in an outbox.
3. A worker sends each transfer with a deterministic reference, so a retry can never pay twice. The provider's webhook (or the reconciliation sweep) settles each line as successful, failed (refunded) or reversed.

## The money model

- **Integer kobo only.** `int64`, no floats anywhere. The API takes and returns `*_kobo` integers; `50000.5` is rejected.
- **Double-entry ledger.** Every movement is a journal of postings that must balance; a deferred database trigger refuses an unbalanced journal. Postings are insert-only (corrections are new journals, never edits).
- **Allocation is pure and deterministic.** Fixed rules, then percentage rules in priority order, flooring to the kobo; when funds run short a rule is skipped and reported, never half-paid.
- **One clock.** Business timestamps come from the database's `now()`.

## Layout

```
cmd/api                  the only place adapters are built and wired
internal/money           Kobo type, parsing, formatting
internal/allocation      pure split engine
internal/ledger          journals and postings (no SQL here)
internal/split           executions and lines, one-transaction service
internal/webhook         verify, record once, book, split, enqueue
internal/worker          outbox worker (transfers), reconcile-before-retry
internal/reconcile       sweep of stuck transfers
internal/identity        register, verify, sign in, sessions, reset
internal/kyc, access     KYC status and the ownership / KYC guards
internal/catalog         wallets, beneficiaries, rules
internal/secret, audit   field encryption, PII-free audit log
internal/email           templates + outbox handler
internal/httpapi         HTTP edge (no business rules)
internal/platform/*      Postgres, Monnify, Resend, argon2id adapters
db/migrations            goose migrations
docs/                    DESIGN_DECISIONS.md, TOOL_CHOICES.md, DEPLOYMENT.md
```

`money`, `allocation` and `ledger` never import `platform` or `httpapi`.

## Run it locally

Needs Go 1.25+, a Postgres database, and a copy of `.env.example` as `.env`.

```bash
cp .env.example .env          # fill in values; never commit .env
openssl rand -base64 32       # paste as FIELD_ENCRYPTION_KEY
make migrate                  # applies db/migrations to TEST_DATABASE_URL
go run ./cmd/api              # needs the variables below in the environment
```

| Variable | Required | Meaning |
|---|---|---|
| `DATABASE_URL` | yes | database the API uses |
| `FIELD_ENCRYPTION_KEY` | yes | 32 random bytes, base64 |
| `MONNIFY_BASE_URL`, `MONNIFY_API_KEY`, `MONNIFY_SECRET_KEY`, `MONNIFY_SOURCE_ACCOUNT` | yes | Monnify sandbox |
| `MONNIFY_CONTRACT_CODE` | no | needed to create salary accounts; without it the `/salary-account` endpoints are off |
| `BYTID_API_KEY` | no | identity verification; without it the `/kyc` endpoints are off |
| `BYTID_BASE_URL` | no | default `https://api.bytid.com/v1` |
| `KYC_SANDBOX_APPROVE` | no | `true` lets a user skip liveness in a sandbox demo; refused unless Monnify is a sandbox |
| `RESEND_API_KEY`, `EMAIL_FROM`, `APP_BASE_URL` | all or none | email; without them emails wait in the outbox |
| `PORT` | no | default 8080 (Render sets it) |
| `COOKIE_SECURE` | no | `false` only for local plain http |

Values are trimmed of spaces and `\r`. A bad or missing value stops start-up with a message that names the variable and never prints the value.

Deploying: see [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md).

## Tests

```bash
make migrate test     # vet + the whole suite; integration tests need TEST_DATABASE_URL
```

- Pure logic (money, allocation, validation): table-driven tests, including the ₦600,000 split and shortfall cases.
- Database behaviour (ledger trigger, unique constraints, inbox and outbox idempotency, concurrency): integration tests on real Postgres. CI runs them on a Postgres 16 container.
- HTTP: handler tests for cookies, ownership, KYC refusals, error mapping and strict bodies.

The integration tests truncate tables. Point `TEST_DATABASE_URL` at a throwaway database, never production.

## API

Session cookie `paysplit_session` (HttpOnly, SameSite=Lax, Secure). Bodies are JSON. Errors are `{"error": "<code>", ...}`.

| | |
|---|---|
| `GET /health` | database ping |
| `POST /webhooks/monnify` | signed provider events |
| `POST /auth/register`, `verify-email`, `resend-verification`, `login`, `logout`, `forgot-password`, `reset-password` | account lifecycle |
| `GET /me` | who am I |
| `POST /salary-account`, `GET /salary-account` | the user's reserved bank account for salary (needs approved KYC); `POST` returns the same account if one exists |
| `GET /kyc/status`, `POST /kyc/identity` | BVN check against the user's registered name; the number is stored encrypted, never returned |
| `POST /kyc/sandbox-approve` | sandbox demos only (needs `KYC_SANDBOX_APPROVE=true`) |
| `GET`/`POST /wallets`, `PATCH`/`DELETE /wallets/{id}` | wallets with balances from the ledger |
| `GET`/`POST /beneficiaries`, `PATCH`/`DELETE /beneficiaries/{id}` | account numbers are encrypted and shown masked |
| `GET`/`POST /rules`, `PATCH`/`DELETE /rules/{id}`, `POST /rules/{id}/activate`, `/pause` | split rules; activation needs approved KYC |

## Security

- Passwords: argon2id. Sessions: random token in an HttpOnly cookie, only its hash stored, server-side, revocable.
- Webhooks are signature-checked before anything is stored.
- Ownership: another user's resource answers exactly like a missing one (404) and the attempt is audited.
- KYC gate: restricted actions need a signed-in, email-verified, KYC-approved user, checked on the server; it fails closed.
- Beneficiary account numbers are AES-256-GCM encrypted, bound to their row; responses show `******1234`.
- No secrets in the repo; no PII in logs or audit metadata (the audit recorder refuses it).

Decisions, with what was refused and why, are in [`docs/DESIGN_DECISIONS.md`](docs/DESIGN_DECISIONS.md); provider choices in [`docs/TOOL_CHOICES.md`](docs/TOOL_CHOICES.md).

## Notes for reviewers

Honest status, so nothing surprises you:

- **Sandbox only.** Monnify transfers return `PENDING_AUTHORIZATION` because the sandbox OTP is on, so a payout needs approval in the Monnify dashboard before the success webhook arrives. The reconciler raises an issue if a transfer stays pending for 24 hours.
- **KYC:** the BVN check is real (Bytid sandbox, name-matched). Bytid's liveness check is not proven in the sandbox, so a clearly labelled sandbox-only endpoint (`POST /kyc/sandbox-approve`, audited, refused outside a sandbox by the config) stands in for it. Production would use the real liveness check.
- **Demo without Monnify's simulator:** `scripts/simulate-payin.sh USER_ID 50000` sends a correctly signed pay-in webhook to the API, so the real inbox, credit and split path runs.
- **Not built yet:** the Bytid liveness session and webhook mapping, "Run Now", history and statements, name enquiry when saving a beneficiary, admin endpoints, IP rate limits, CORS, and an OpenAPI file. The services underneath (ledger, split, webhooks, worker, reconciliation, KYC gate) are built and tested; the endpoints that expose them are what remain.
- **Free hosting sleeps** after about 15 minutes idle; background work pauses until the next request or webhook retry.
- **Email** only reaches the Resend account owner's address until a sending domain is verified.
- The local test suite against Neon from some networks is slow (round trips); CI on a Postgres container is the authority.
