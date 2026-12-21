# Live demo script

About ten minutes. It uses the deployed API, Bytid's sandbox, HePaid's **test server** and a signed pay-in sent by `make simulate-deposit`, so **no real money moves**. Needs `curl`, `jq` and the repository checked out with a `.env` (`SIMULATE_TARGET_URL`, `HEPAID_WEBHOOK_SECRET`, `HEPAID_SECRET_KEY`).

## Before you start

- **Wake the server.** Render's free tier sleeps. Open `/health` a minute early.
- **Email.** Without a verified sending domain, Resend only delivers to its account owner's address, so register with that address.
- **Name.** The identity check compares the BVN with the name you registered with. Use the name you verified with before (`Adaeze Okafor` with test BVN `22212345678`), or the match fails.
- **Secret.** `HEPAID_WEBHOOK_SECRET` in your `.env` is the same value the server runs with. Keep `.env` out of screen recordings.

```bash
BASE=https://paysplit-api-8xpt.onrender.com
H='Content-Type: application/json'
curl -s $BASE/health        # {"status":"ok"}
```

## 1. Sign up and sign in

```bash
curl -s -X POST $BASE/auth/register -H "$H" -d '{"first_name":"Adaeze","last_name":"Okafor","email":"YOU@EXAMPLE.COM","password":"correct horse 42","confirm_password":"correct horse 42"}'
# Open the email, copy the token from the link:
curl -s -X POST $BASE/auth/verify-email -H "$H" -d '{"token":"TOKEN"}'
curl -s -c jar -X POST $BASE/auth/login -H "$H" -d '{"email":"YOU@EXAMPLE.COM","password":"correct horse 42"}'
```

*Say:* the session is an HttpOnly cookie; only its hash is stored; passwords are argon2id.

## 2. Identity gate

```bash
curl -s -b jar -X POST $BASE/kyc/identity -H "$H" -d '{"bvn":"22212345678"}'   # identity_check: passed
curl -s -b jar -X POST $BASE/kyc/sandbox-approve                              # sandbox-only liveness stand-in
curl -s -b jar $BASE/kyc/status                                               # approved
```

*Say:* the BVN is checked against the registered name, stored encrypted and never returned. Liveness is a clearly labelled, audited, sandbox-only shortcut that the config refuses to enable against a live provider.
*Show (optional):* before approval, `POST /salary-account` answers 403 `kyc_required` with the next step.

## 3. Salary account, wallet, beneficiary, rules

```bash
curl -s -b jar -X POST $BASE/salary-account
WALLET=$(curl -s -b jar -X POST $BASE/wallets -H "$H" -d '{"name":"Rent","category":"rent","target_kobo":0,"description":""}' | jq -r .id)
BEN=$(curl -s -b jar -X POST $BASE/beneficiaries -H "$H" -d '{"name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank","account_number":"0123456789","account_name":"A MUM","narration":"Support"}' | jq -r .id)
R1=$(curl -s -b jar -X POST $BASE/rules -H "$H" -d "{\"name\":\"Mum\",\"destination_type\":\"beneficiary\",\"destination_id\":\"$BEN\",\"method\":\"fixed\",\"amount_kobo\":10000000,\"bps\":0,\"priority\":1}" | jq -r .id)
R2=$(curl -s -b jar -X POST $BASE/rules -H "$H" -d "{\"name\":\"Rent pot\",\"destination_type\":\"wallet\",\"destination_id\":\"$WALLET\",\"method\":\"percentage\",\"amount_kobo\":0,\"bps\":2000,\"priority\":2}" | jq -r .id)
curl -s -b jar -X POST $BASE/rules/$R1/activate
curl -s -b jar -X POST $BASE/rules/$R2/activate
curl -s -b jar $BASE/beneficiaries      # account number shown masked
```

*Say:* ₦100,000 to Mum first, then 20% of the salary to the rent wallet. Rules run in priority order and a rule that cannot be paid in full is skipped, never half-paid.

## 4. The employer pays

```bash
USER_ID=$(curl -s -b jar $BASE/me | jq -r .user_id)
make simulate-deposit USER_ID=$USER_ID AMOUNT=500000 FEE=1000   # ₦500,000, ₦10 provider fee
curl -s -b jar $BASE/wallets | jq    # the rent wallet balance_kobo is now 10000000 (20% of ₦500,000)
```

```bash
curl -s -b jar $BASE/history | jq '.history[0] | {amount_kobo, status, allocated_kobo, remainder_kobo, lines: [.lines[] | {rule, destination, requested_kobo, status}]}'
```

*Say:* this is what HePaid sends when the employer pays the salary account. The signature is verified before anything is stored. In **one database transaction** the credit is booked, split, posted to the wallets, and a transfer job is queued for Mum.

## 4b. Notifications

```bash
curl -s -b jar "$BASE/notifications?unread=true" | jq '.unread, .notifications[0]'
```

Run Now is for a credit that arrived before the user was approved or had rules: `curl -s -b jar $BASE/run-now/preview | jq`, then `curl -s -b jar -X POST $BASE/run-now -H 'Content-Type: application/json' -d '{"credit_id":"<id from preview>","plan_hash":"<plan_hash from preview>"}' | jq`. Editing a rule between the two calls makes the confirm answer 409 `plan_changed`.

## 5. Replay is harmless

```bash
bal() { curl -s -b jar $BASE/wallets | jq '.wallets[0].balance_kobo'; }
bal                                                                                # before
make simulate-deposit USER_ID=$USER_ID AMOUNT=500000 KEY=demo1   # first delivery: credits
bal                                                                                # up by 10000000
make simulate-deposit USER_ID=$USER_ID AMOUNT=500000 KEY=demo1   # same event again
bal                                                                                # unchanged
```

*Say:* the webhook inbox is unique per provider and event id, and each transfer has a deterministic reference, so a retry can never credit or pay twice.

## What to expect from the test server

- The transfer to Mum goes **pending**, then **successful** within a minute: HePaid's test server has no payout OTP, and the reconciliation sweep asks it about pending transfers every 15 seconds. The beneficiary must be a real test account (check it with name enquiry on save), not a made-up number. A reconciliation issue is raised if a transfer stays pending for 24 hours.
- Verification and password-reset emails reach only the Resend account owner until a domain is verified.
