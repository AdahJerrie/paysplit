# Monnify sandbox proof

Status: **not run yet.** The checks exist (`make live`, see `internal/platform/monnify/sandbox_proof_test.go`) but the sandbox could not be reached from the environment they were written in, so nothing below is claimed as proven.

Run, with sandbox keys and `MONNIFY_CONTRACT_CODE` in `.env`:

```
make live
LIVE_TRANSFER=yes make live     # also sends a 10 naira sandbox transfer
```

Paste the output below, with the date.

| Check | What it settles | Result |
|---|---|---|
| Login and unknown reference | the status call answers `D02` for a reference that was never sent | not run |
| Name enquiry | the endpoint, the response shape and the "no such account" answer used by beneficiaries | not run |
| Reserved account | the request body (BVN/NIN), the account Monnify returns, and that a repeated reference returns the same account | not run |
| Transfer request | Monnify accepts the verified name and amount; the state it returns | not run |
| Transfer completes | **blocked while Monnify's payout OTP is on**: the transfer stays `PENDING_AUTHORIZATION`. Completion needs Monnify to switch OTP off for the account. | not run |
