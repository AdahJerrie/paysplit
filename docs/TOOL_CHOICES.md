# Tool choices

Every tool is free and runs in a sandbox. No real money moves.

## Payments: HePaid (test server)
- **Does:** permanent virtual accounts for salary, bank transfers out, account-name lookup, signed webhooks, behind one REST API with a free test mode.
- **Built and used:** virtual accounts (reference = user id, looked up again if a create fails), single transfers with our deterministic reference, name enquiry, status lookups for reconciliation, and signed pay-in and transfer webhooks (`HePaid-Signature`).
- **Why:** the PaySplit flow needs transfers to beneficiaries that can be shown completing. Paystack's test API refused them ("cannot initiate third party payouts as a starter business"). Monnify's sandbox accepted them but held every payout at `PENDING_AUTHORIZATION` until a person entered an emailed OTP, so a split could never be shown finishing. HePaid's test server has no such step: a real ₦100 test transfer went from pending to successful in seconds. Monnify has been removed (ADR-038).
- **Fit:** a permanent account needs a BVN or NIN, which matches PaySplit creating salary accounts only after KYC is approved.
- **Refused:**
  - Monnify: payout OTP (above). Building the OTP step was refused too.
  - Paystack: blocked as above.
  - Flutterwave: transfer calls only work from whitelisted static IPs, awkward on free hosting; kept as backup.
- **Known gaps:**
  - HePaid documents no way to send money into a virtual account in test mode, so `make simulate-deposit` sends a correctly signed pay-in event instead (ADR-037). It exercises the real signature check, inbox, credit, fee and split path; it does not exercise HePaid's own deposit.
  - Its console was not open to new accounts when this was built, so no webhook endpoint is registered and transfers are settled by the reconciliation sweep. A real signed webhook has not been seen yet.
  - The test server is a development deployment run by a small team; if it is down, nothing completes.
  - A virtual account's `accountName` came back as "Pay" for a requested name, not the name asked for (`docs/SANDBOX_PROOF.md`). Why it is shortened is not established, so nothing in the product relies on that field.
- **Cost:** free test mode.

## KYC: Bytid (sandbox)
- **Does:** BVN and NIN lookup, face match, liveness, one REST API.
- **Why:** its sandbox is free and open from sign-up. Prembly needed business email and details, and Dojah did not respond.
- **Refused:** Dojah (no response), Prembly (business sign-up), Youverify and QoreID (kept as backups).
- **Built and used:** the BVN lookup (`POST /v1/identity/bvn`) and the NIN lookup (`POST /v1/identity/nin`), both written against Bytid's published docs and tested against a fake server. **Neither has been run against Bytid's sandbox**, and the suite has no live check for them, so the request and answer shapes are taken from the documentation. Both pass only when Bytid says `verified` and the first and last name match. Bytid's `failed` status means its registry was unreachable, so it is treated as an outage, never as a rejection.
- **Port:** hidden behind the `kyc.Provider` interface, so the vendor can change without touching core code.
- **Liveness:** the liveness session (`POST /v1/liveness/sessions`) and BVN face match (`POST /v1/identity/bvn/face-match` with a `liveness_session_id`) were run by hand against the sandbox, and the adapter follows the shapes seen there (ADR-048). Only a session binds the face, so the selfie-image form is never used.
- **Known gap:** the sandbox-only shortcut for the liveness step still exists for local demos; the config refuses to enable it unless the HePaid key is a test key. The Bytid `duplicates` field, the `liveness.completed` webhook and the NIN face match are not used.
- **Cost:** free sandbox.

## Database: PostgreSQL on Neon
- Money needs transactions and a balance trigger. Free tier.

## Email: Resend
- Free tier. Without a verified domain it only sends to the account owner's address, enough for testing.
- **Proven:** a test email sent from `onboarding@resend.dev` reached the owner's inbox (2026-12-09).
- **Known gap:** until a domain is verified, emails to other users are refused. For the demo, register test users with the owner's address, or verify a domain.
- **Why Resend:** simple HTTP API, no SDK needed from Go, free for 3,000 emails a month.
- **Refused:** Cloudflare email (free plan only reaches verified addresses).

## Hosting: Render (at shipping time)
- Free tier, native Go build; the build step also runs the migrations. It sleeps when idle, which pauses the workers until the next request or webhook retry.
- **Neon note:** use the **direct** connection string. The pooled one (PgBouncer) breaks prepared statements and the migration tool.
