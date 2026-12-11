# Deployment: Render + Neon

One Render web service runs everything (API, transfer worker, email worker, reconciliation sweep). The database is Neon Postgres. Everything here is free-tier and sandbox-only: no real money moves.

## 1. Production database (Neon)

1. In Neon, create a **new database or branch for production**. Do not reuse the test database: the test suite truncates tables.
2. Copy its **direct** connection string (host without `-pooler`, ends with `?sslmode=require`). This becomes `DATABASE_URL`.

## 2. Secrets you generate or collect

| Variable | Where it comes from |
|---|---|
| `DATABASE_URL` | Neon, step 1 |
| `FIELD_ENCRYPTION_KEY` | `openssl rand -base64 32`. Keep a copy somewhere safe: if it is lost, stored beneficiary account numbers cannot be read. |
| `MONNIFY_API_KEY`, `MONNIFY_SECRET_KEY`, `MONNIFY_CONTRACT_CODE`, `MONNIFY_SOURCE_ACCOUNT` | Monnify sandbox dashboard |
| `BYTID_API_KEY` | Bytid dashboard (test key). Optional; without it the `/kyc` endpoints are off. |
| `RESEND_API_KEY`, `EMAIL_FROM` | Resend dashboard. `EMAIL_FROM` looks like `PaySplit <noreply@yourdomain>`. Without a verified domain Resend only delivers to your own address. |
| `APP_BASE_URL` | The web app's address, no trailing slash. With no web app yet, use the API's own URL. |

Never commit any of these. `.env` is git-ignored; on Render they live in the dashboard.

## 3. Create the service

1. Push this repository to GitHub (`main`).
2. Render dashboard: **New > Blueprint**, pick the repository. Render reads `render.yaml`.
3. It asks for every variable marked `sync: false`. Paste the values from step 2. Leave the three email variables all filled or all empty.
4. Deploy. The build compiles the binary and then runs the migrations against `DATABASE_URL`. If a migration fails, the deploy fails and the old version (if any) keeps serving.

## 4. Check it

```bash
BASE=https://paysplit-api-8xpt.onrender.com       # your service URL
curl -s $BASE/health                           # {"status":"ok"}
```

If it says `unavailable`, the database is unreachable from Render: re-check `DATABASE_URL` (direct host, `sslmode=require`). The Render log shows the reason; responses never do.

## 5. Tell Monnify where to send events

In the Monnify sandbox dashboard, set the webhook URL for transaction and disbursement events to:

```
https://<your-service>.onrender.com/webhooks/monnify
```

Requests without a valid `monnify-signature` get a 401 and are not recorded.

## 6. Smoke test with curl

The session is a cookie, so keep a cookie jar (`-c` saves it, `-b` sends it). Passwords need 10 to 128 characters with a letter and a number.

```bash
H='Content-Type: application/json'

curl -s -X POST $BASE/auth/register -H "$H" -d '{
  "first_name":"Ada","last_name":"Obi","email":"you@example.com",
  "password":"correct horse 42","confirm_password":"correct horse 42"}'
# 202. The verification email arrives; copy the token from its link.

curl -s -X POST $BASE/auth/verify-email -H "$H" -d '{"token":"PASTE_TOKEN"}'
curl -s -c jar -X POST $BASE/auth/login -H "$H" -d '{"email":"you@example.com","password":"correct horse 42"}'
curl -s -b jar $BASE/me

# Identity: a real BVN lookup against the sandbox (use a Bytid test BVN whose
# name matches the one you registered with), then the sandbox-only liveness skip.
curl -s -b jar -X POST $BASE/kyc/identity -H "$H" -d '{"bvn":"22212345678"}'
curl -s -b jar -X POST $BASE/kyc/sandbox-approve
curl -s -b jar $BASE/kyc/status                  # "approved"

# The reserved bank account to give an employer (needs MONNIFY_CONTRACT_CODE).
curl -s -b jar -X POST $BASE/salary-account      # 201, then 200 with the same account
curl -s -b jar $BASE/salary-account

# Pretend the employer paid it. USER_ID is "user_id" from GET /me.
curl -s -b jar $BASE/me
MONNIFY_SECRET_KEY=... BASE=$BASE scripts/simulate-payin.sh USER_ID 50000

curl -s -b jar -X POST $BASE/wallets -H "$H" -d '{"name":"Rent","category":"rent","target_kobo":0}'
curl -s -b jar -X POST $BASE/beneficiaries -H "$H" -d '{
  "name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank",
  "account_number":"0123456789","account_name":"A MUM"}'
curl -s -b jar -X POST $BASE/rules -H "$H" -d '{
  "name":"Rent pot","destination_type":"wallet","destination_id":"WALLET_ID",
  "method":"percentage","bps":2000,"priority":1}'
curl -s -b jar $BASE/wallets
curl -s -b jar -X POST $BASE/auth/logout
```

Amounts are integer kobo (`amount_kobo: 5000000` is ₦50,000). Percentages are basis points (`2000` is 20%). Activating a rule needs approved KYC.

## 7. Free-tier behaviour to know about

- Render free services **sleep after about 15 minutes without traffic**. While asleep the transfer worker, the email worker and the reconciliation sweep are paused. The next request (or a Monnify webhook retry) wakes it and the backlog is processed. For a demo, open `/health` a minute beforehand, or point a free uptime monitor at `/health` every 5 minutes.
- Neon free also pauses when idle; the first request after a pause is slower.

## 8. Troubleshooting

| Symptom | Likely cause |
|---|---|
| Build fails at the migration step | `DATABASE_URL` wrong, or the database is not reachable from Render. The build log names the error. |
| Service exits at start with `configuration: ...` | The message lists each missing or malformed variable by name (never by value). |
| `/auth/login` returns 403 `email_not_verified` | The user has not used the emailed link yet, or email is not configured so the message is still waiting in the outbox. |
| No emails arrive | Email variables unset (check the start-up warning in the log), sender domain not verified in Resend, or recipient is not your own address. |
| Webhooks return 401 | Wrong `MONNIFY_SECRET_KEY`, or the request did not come from Monnify. |
