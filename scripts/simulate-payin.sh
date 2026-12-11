#!/usr/bin/env bash
# Simulates Monnify telling PaySplit that a salary arrived, for demos when the
# Monnify simulator is not available. It signs the body the way Monnify does
# (HMAC-SHA512 of the raw body with your client secret) and posts it to
# /webhooks/monnify, so the real webhook path runs: signature check, inbox,
# credit, split, transfer jobs.
#
#   export MONNIFY_SECRET_KEY=...            # the same value the API runs with
#   scripts/simulate-payin.sh USER_ID 50000  # ₦50,000 to that user
#
# USER_ID is "user_id" from GET /me. BASE defaults to the local API. Each run
# uses a new transaction reference, so each run is a new payment. Set
# TXN_REF=... to replay one payment (the second delivery must change nothing).
# Set DRY_RUN=1 to print the body and signature without sending.
set -euo pipefail

user_id="${1:?usage: simulate-payin.sh USER_ID AMOUNT_NAIRA}"
amount="${2:?usage: simulate-payin.sh USER_ID AMOUNT_NAIRA}"
: "${MONNIFY_SECRET_KEY:?set MONNIFY_SECRET_KEY to the value the API runs with}"
base="${BASE:-http://localhost:8080}"
txn="${TXN_REF:-MNFY|SIM|$(date +%s)|$RANDOM}"

[[ "$user_id" =~ ^[0-9a-fA-F-]{36}$ ]] || { echo "USER_ID must be a UUID (see GET /me)" >&2; exit 1; }
[[ "$amount" =~ ^[0-9]+(\.[0-9]{1,2})?$ ]] || { echo "AMOUNT_NAIRA must be like 50000 or 50000.50" >&2; exit 1; }

body=$(printf '{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{"product":{"reference":"%s"},"transactionReference":"%s","paymentStatus":"PAID","amountPaid":%s}}' \
  "$user_id" "$txn" "$amount")
sig=$(printf '%s' "$body" | openssl dgst -sha512 -hmac "$MONNIFY_SECRET_KEY" | awk '{print $NF}')

if [[ "${DRY_RUN:-}" == "1" ]]; then
  printf 'body: %s\nsignature: %s\n' "$body" "$sig"
  exit 0
fi
printf 'POST %s/webhooks/monnify (transaction %s)\n' "$base" "$txn"
curl -sS -o /dev/stderr -w 'HTTP %{http_code}\n' -X POST "$base/webhooks/monnify" \
  -H 'Content-Type: application/json' -H "monnify-signature: $sig" --data-binary "$body"
