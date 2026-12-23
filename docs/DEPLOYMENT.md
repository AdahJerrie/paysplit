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
| `HEPAID_BASE_URL`, `HEPAID_SECRET_KEY`, `HEPAID_WEBHOOK_SECRET` | HePaid console: API keys, and a webhook endpoint for `https://<service>.onrender.com/webhooks/hepaid` with the events `virtual_account.credited`, `transfer.succeeded`, `transfer.failed`, `transfer.reversed` |
| `BYTID_API_KEY` | Bytid dashboard (test key). Optional; without it the `/kyc` endpoints are off. |
| `API_PUBLIC_URL` | This service's own public address. Optional; without it the real liveness check is off. |
| `KYC_RETURN_URL` | Where the user lands after the liveness check. Optional. |
| `MAX_TRANSFER_KOBO`, `MAX_DAILY_TRANSFER_KOBO` | Optional. Transfer limits per transfer and per 24 hours, in kobo (defaults ₦1m and ₦5m; `0` = off). |
| `RESEND_API_KEY`, `EMAIL_FROM` | Resend dashboard. `EMAIL_FROM` looks like `PaySplit <noreply@yourdomain>`. Without a verified domain Resend only delivers to your own address. |
| `ALLOWED_ORIGINS` | Optional. The web app's exact origin, e.g. `https://app.example.com` (comma-separated for more). Without it the API sends no CORS headers. The session cookie is `SameSite=Lax`, so the web app must be on the same site as the API (a subdomain of one domain); a different site cannot send the cookie. |
| `COOKIE_SAMESITE` | Optional. `none` only if the web app is on a different site than the API; needs `ALLOWED_ORIGINS`. Default `lax`. |
| `TRUST_PROXY_HOPS` | Set this on Render, see "Rate limits behind Render" below. |
| `RATE_LIMIT_PER_MIN`, `AUTH_RATE_LIMIT_PER_MIN` | Optional. Per-client limits, defaults 120 and 10 a minute; `0` = off. |
| `APP_BASE_URL` | The web app's address, no trailing slash. With no web app yet, use the API's own URL. |

Never commit any of these. `.env` is git-ignored; on Render they live in the dashboard.

### Rate limits behind Render

The limiter counts requests per client address. Render sits in front of the service, so the socket address is Render's proxy, not the user: with `TRUST_PROXY_HOPS` unset, **every user shares one bucket** (10 logins a minute for everybody). Render appends the address it saw to `X-Forwarded-For` and does not clear what the client sent, so the header can only be trusted from the right-hand end. Set `TRUST_PROXY_HOPS` to the number of proxies Render puts in front of you. This has not been confirmed against the live service: try `1`, then check it:

0. The service logs one warning, "rate limits count every client as one address", on the first request that arrives through a proxy while `TRUST_PROXY_HOPS` is 0. Its `x_forwarded_for_entries` field is the number to try (correct when the caller sent no `X-Forwarded-For` itself). It also shows the proxy's address in `proxy_address`.
1. Send 11 wrong logins quickly from your own connection, then look at the Render log line `rate limited` and its `client` field.
2. If `client` is your own public address, the setting is right. If it is a Render or Cloudflare address, raise it by one and repeat. Wait a minute between tries.

Never set it higher than the real number: a too-high value reads an address the client wrote.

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

## 5. Tell HePaid where to send events

In the HePaid console, add a webhook endpoint for the events above at:

```
https://<your-service>.onrender.com/webhooks/hepaid
```

and copy its `whsec_…` secret into `HEPAID_WEBHOOK_SECRET`. Requests without a valid `HePaid-Signature` get a 401 and are not recorded.

If the console is not open to you yet, generate a secret yourself (`echo "whsec_$(openssl rand -hex 24)"`) and set the same value on Render and in your local `.env`. Real HePaid webhooks cannot arrive then; pending transfers are settled by the reconciliation sweep, and `make simulate-deposit` stands in for the salary deposit. Replace the secret with the console's once you can register the endpoint.

## 6. Smoke test

`curl` examples for every endpoint are in [`API_USAGE.md`](API_USAGE.md), and a ten-minute scripted run of the whole flow (sign up, identity, salary account, rules, simulated pay-in, replay) is in [`DEMO.md`](DEMO.md). After a deploy, at minimum:

```bash
curl -s $BASE/health      # {"status":"ok"}
```

For the demo, set `BYTID_API_KEY` and `API_PUBLIC_URL` (this service's own address, for example `https://paysplit-api-8xpt.onrender.com`, with no trailing slash); the liveness check then runs for real and `KYC_SANDBOX_APPROVE` is not needed. `KYC_RETURN_URL` is optional (where the user lands afterwards). If `KYC_SANDBOX_APPROVE=true` was added by hand earlier, delete it from the Render dashboard once the real check is working. It is for sandbox only. It is deliberately not in `render.yaml`, so a redeploy cannot bring it back, and the app refuses to start with it on unless `HEPAID_SECRET_KEY` is a test key.

## 7. Free-tier behaviour to know about

- Render free services **sleep after about 15 minutes without traffic**. While asleep the transfer worker, the email worker and the reconciliation sweep are paused. The next request (or a webhook retry) wakes it and the backlog is processed. For a demo, open `/health` a minute beforehand, or point a free uptime monitor at `/health` every 5 minutes.
- Neon free also pauses when idle; the first request after a pause is slower.

## 8. Troubleshooting

| Symptom | Likely cause |
|---|---|
| Build fails at the migration step | `DATABASE_URL` wrong, or the database is not reachable from Render. The build log names the error. |
| Service exits at start with `configuration: ...` | The message lists each missing or malformed variable by name (never by value). |
| `/auth/login` returns 403 `email_not_verified` | The user has not used the emailed link yet, or email is not configured so the message is still waiting in the outbox. |
| No emails arrive | Email variables unset (check the start-up warning in the log), sender domain not verified in Resend, or recipient is not your own address. |
| Everyone gets 429 `rate_limited` | `TRUST_PROXY_HOPS` is unset, so all users share one bucket. See "Rate limits behind Render". |
| A browser app gets 403 `origin_not_allowed` or a CORS error | The app's origin is not in `ALLOWED_ORIGINS` (exact match, no trailing slash). |
| Webhooks return 401 | `HEPAID_WEBHOOK_SECRET` differs from the endpoint's secret, the timestamp in the signature is more than 5 minutes off, or the request did not come from HePaid. |
