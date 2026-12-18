# Tool choices

Every tool is free and runs in a sandbox. No real money moves.

## Payments: Monnify (sandbox)
- **Does:** permanent virtual (reserved) accounts for salary, bank transfers out, account-name lookup, signed webhooks.
- **Built and used:** reserved accounts (`POST /api/v2/bank-transfer/reserved-accounts`, reference = user id, looked up again if a create fails), single transfers, and signed pay-in and disbursement webhooks.
- **Why:** the PaySplit flow needs transfers to beneficiaries. Paystack was tried first and its test API refused them with "cannot initiate third party payouts as a starter business", which needs a registered business. Monnify's sandbox opens with just an email and, in a real check, accepted a transfer request and a login.
- **Fit:** a permanent account needs a BVN or NIN, which matches PaySplit creating salary accounts only after KYC is approved.
- **Refused:**
  - Paystack: blocked as above.
  - Flutterwave: transfer calls only work from whitelisted static IPs, awkward on free hosting; kept as backup.
- **Known gaps:**
  - Monnify's payout OTP is on by default: a transfer returns PENDING_AUTHORIZATION until an OTP sent to the account email is submitted. Turning it off is a request to Monnify support that needs business details, so it is not assumed. The client does not send the OTP (not built), so sandbox payouts must be approved in the Monnify dashboard, or a provider without this step used behind the `payment.Provider` port.
  - The Monnify bank simulator page did not load, so `scripts/simulate-payin.sh` sends a correctly signed pay-in webhook instead. It exercises the real signature check, inbox, credit and split path; it does not exercise Monnify itself.
- **Cost:** free sandbox.

## KYC: Bytid (sandbox)
- **Does:** BVN and NIN lookup, face match, liveness, one REST API.
- **Why:** its sandbox is free and open from sign-up. Prembly needed business email and details, and Dojah did not respond.
- **Refused:** Dojah (no response), Prembly (business sign-up), Youverify and QoreID (kept as backups).
- **Built and used:** the BVN lookup (`POST /v1/identity/bvn`) and the NIN lookup (`POST /v1/identity/nin`, built from Bytid's published docs and a fake server, not yet run against the sandbox), passing only when Bytid says `verified` and both the first and last name match. Bytid's `failed` status means its registry was unreachable, so it is treated as an outage, never as a rejection.
- **Port:** hidden behind the `kyc.Provider` interface, so the vendor can change without touching core code.
- **Known gap:** Bytid's liveness sandbox is not proven, so a sandbox-only, audited endpoint stands in for the liveness step; the config refuses to enable it against a non-sandbox Monnify.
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
