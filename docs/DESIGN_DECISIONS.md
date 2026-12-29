# Design decisions

## 1. The database enforces journal balance
- **Decision:** deferred constraint triggers reject, at commit, a journal with fewer than 2 postings or debits != credits.
- **Why:** holds even if Go code has a bug or someone writes raw SQL.
- **Refused:** checking only in `ledger.Validate`.
- **Requirement:** MASTER_PLAN §1 design rules.

## 2. The ledger is insert-only
- **Decision:** triggers block UPDATE, DELETE and TRUNCATE on accounts, journals and postings.
- **Why:** corrections are reversing entries; history is never edited.
- **Refused:** a stored, mutable balance column.
- **Requirement:** MASTER_PLAN §2 Money.

## 3. Every journal has a unique reference
- **Decision:** `journals.reference` is UNIQUE; a repeat returns `ErrDuplicateJournal`.
- **Why:** a replayed event cannot move money twice.
- **Refused:** check-then-insert, which races.
- **Requirement:** MASTER_PLAN §2 Execution & safety.

## 4. One in-flight account per user, one PSP clearing account overall
- **Decision:** salary and in-flight are unique per user; PSP clearing is a single system account.
- **Why:** a user's pending payouts can be read from one balance.
- **Refused:** one shared in-flight account.
- **Requirement:** MASTER_PLAN §2 posting table.

## 5. Docker is deferred
- **Decision:** no local Docker setup for now; local tests use a Neon test database.
- **Why:** focus on the product first.
- **Refused:** installing Docker before it is needed.
- **Requirement:** revisit before shipping; MASTER_PLAN §1 and phase 9 still list it.

## 6. Monnify is the payment provider (superseded by ADR-035 and removed in ADR-038)
- **Decision:** Monnify for salary accounts, transfers and webhooks.
- **Why:** Paystack refused transfers for an unregistered business. See TOOL_CHOICES.md.
- **Refused:** Paystack, Flutterwave.
- **Requirement:** MASTER_PLAN §1 PaymentProvider port.

## 7. Bytid is the KYC provider
- **Decision:** Bytid behind `VerificationProvider`.
- **Why:** free sandbox with easy sign-up; Dojah did not respond and Prembly needed business details.
- **Refused:** Dojah, Prembly.
- **Requirement:** PRD FR-04 and FR-05.

## 8. Transfer OTP and pay-in simulation are deferred
- **Decision:** build everything first; return later to disable Monnify transfer OTP and prove a simulated pay-in.
- **Why:** both are provider-side setup, not code.
- **Risk:** FR-32 needs PaySplit to trigger a pay-in itself. Fallback: send a signed Monnify-format webhook to our own handler.

## 9. KYC sits behind our own interface
- **Decision:** `internal/kyc` defines `Provider`, our statuses and our check results. Vendor adapters translate into them.
- **Why:** swapping Bytid for another vendor must not touch business logic.
- **Rules:** a vendor outage never rejects or approves a user; unknown answers count as pending; approval needs identity and liveness both passed; only `approved` can disburse.
- **Refused:** using a vendor's response types in services.
- **Requirement:** PRD FR-04, FR-05, FR-06; MASTER_PLAN §1 ports.

## 10. A Bytid "failed" is treated as unavailable, not as a rejection
- **Decision:** Bytid status `failed` returns `ErrUnavailable`. A user is rejected only when the number exists but the supplied name or date of birth does not match.
- **Why:** Bytid's sandbox uses `failed` to simulate a registry outage, so it cannot prove the person is fake. Rejecting would lock out honest users during outages.
- **Refused:** mapping `failed` straight to `rejected`.
- **Requirement:** PRD FR-04, FR-05.

## 11. Email goes through Resend, behind our own interface
- **Decision:** Resend over plain HTTP, behind an email port like the other providers.
- **Why:** proven working in the sandbox; no vendor library in core code.
- **Limit:** without a verified domain, only the account owner's address can receive mail.
- **Refused:** Cloudflare email (verified recipients only).
- **Requirement:** PRD FR-24; MASTER_PLAN §2 email list.

## ADR-001: Money is int64 kobo, NGN only
- **Decision:** every amount is an `int64` count of kobo. Every posting carries currency `NGN`, checked in Go (`ledger.Validate`) and by a database `CHECK`. `money.ParseKobo` accepts only a base-10 integer and rejects a decimal point, so a fraction cannot arrive as a string or JSON number. The HTTP layer (Phase 8) must call it for every amount field.
- **Why:** integer arithmetic is exact and fast, so there is no rounding drift between the engine, the ledger and statements. Percentages use `floor(salary*bps/10000)`.
- **Refused:** `float64` (binary rounding errors); arbitrary-precision decimal libraries in core arithmetic (slower, and they add rounding modes we do not need).
- **Requirement:** MASTER_PLAN §2 Money; PRD FR-26, FR-27.
- **Extends:** decision 1 (balance enforced by the database).

## ADR-002: Wallets are ledger accounts, not stored balances
- **Decision:** wallets, salary, in-flight and PSP clearing are double-entry ledger accounts. Postings are insert-only, and a deferred PostgreSQL constraint trigger rejects, at commit, any journal that has fewer than two postings or debits that differ from credits. Balances are always summed from postings. Corrections are reversing entries. Every journal has a unique reference, so a replay cannot post twice.
- **Why:** the database keeps the books balanced even if Go code has a bug or someone runs raw SQL, and history can always be audited.
- **Refused:** a mutable balance column (can drift from history); a provider-side wallet per user (couples us to the vendor).
- **Requirement:** MASTER_PLAN §1 design rules and §2 Money; PRD FR-27.
- **Extends:** decisions 1 to 4.

## ADR-003: CI and testing strategy
- **Decision:** GitHub Actions starts a PostgreSQL 16 service container, runs `make migrate` (goose) and then, in order, `make fmt-check` (every Go file gofmt-clean), `go vet ./...` and `go test -race -count=1 ./...` (the race detector is on, since the outbox, sweeps and per-user locks are concurrent) on every push and pull request to `main`. Database tests read `TEST_DATABASE_URL` and skip locally when it is unset, but fail when `CI` is set. Pure packages (`money`, `allocation`, `ledger`, `kyc`) use table-driven tests with no database. Before Phase 4, the same migrations and tests were also run by hand against a Neon test database, which is a separate manual check and not part of CI.
- **Why:** a fresh, isolated database on every run proves the migrations work from scratch, and a missing database in CI cannot hide as a silent skip. Real Postgres is needed because the balance trigger and unique constraints are the thing under test.
- **Refused:** mocking the database for ledger tests; pointing CI at the shared Neon database (rows in an insert-only ledger can never be cleaned up); Docker for local development (deferred, see decision 5).
- **Requirement:** MASTER_PLAN §1 Local/CI; project rule 5 (mandatory Go testing).

## ADR-004: Credits, executions and lines are separate tables with database-enforced uniqueness
- **Decision:** `salary_credits` has `UNIQUE (provider, provider_reference)`. `split_executions` has `UNIQUE (salary_credit_id)`. `execution_lines` has `UNIQUE (idempotency_key)` and `UNIQUE (execution_id, rule_id)`. Credits are insert-only; executions and lines can never be deleted, and their identity and amount columns (`requested_kobo`, `available_kobo`, key, destination) cannot be edited. A line that is not skipped must satisfy `0 < requested_kobo <= available_kobo` (all-or-nothing). Every line stores `requested_kobo` and `available_kobo`, so `Skipped — Insufficient Funds` can report both. The line key is `split:<credit id>:<rule id>` (`split.LineIdempotencyKey`), so a retry or replay computes the same key.
- **Why:** a replayed webhook, a double click on Run Now or a second worker must collide in the database, not in a check-then-insert that can race. History is audit evidence (PRD FR-27), so it is never rewritten.
- **Refused:** checking for duplicates in Go before inserting; a random UUID as the line key (a retry would get a new key and pay twice); a stored `allocated`/`remainder` total on the execution (derivable from lines, so it could drift).
- **Requirement:** MASTER_PLAN §2 Execution & safety (unique provider reference per credit, unique execution per credit, deterministic idempotency key per line).
- **Extends:** decision 3 (unique journal reference).
- **Deferred:** `salary_credits.user_id`, `execution_lines.rule_id` and `execution_lines.destination_id` have no foreign keys yet, because `users`, `split_rules`, wallets and beneficiaries are built in Phases 7 and 8 (the same choice as `ledger_accounts.user_id`). Add the `ALTER TABLE ... ADD CONSTRAINT` in the migration that creates each table, after checking existing rows. Until then the service checks that a wallet destination is the user's own ledger wallet account.
- **Resolved in ADR-008:** the key is 79 characters, so the provider reference is derived from it (`ps_` + 32 hex of its SHA-256, 35 characters); the key itself is never sent.

## ADR-005: Status machine with final states, enforced in Go and in the database
- **Decision:** execution statuses are `pending`, `successful`, `partially_completed`, `failed`. Line statuses are `pending`, `successful`, `failed`, `skipped_insufficient_funds`. Stored in snake_case, matching `allocation`; display labels such as "Partially Completed" belong to the API layer. `split.CanTransition` and `split.CanTransitionLine` allow only `pending -> final`; a replay of the same status is a no-op; a final status never changes (`ErrFinalState`). A pending line can only end as `successful` or `failed`. `skipped_insufficient_funds` is decided when the line is created. `split.DeriveStatus` gives the execution status from its lines (any pending line means `pending`). A `BEFORE UPDATE` trigger enforces the same rules for raw SQL, and a test compares the two for every pair of statuses. Update queries are compare-and-set (`WHERE status = 'pending'`): the first final answer wins, and a late or duplicate answer changes nothing.
- **Why:** webhooks and polling arrive duplicated, late and out of order. Pending is not success, and a final state is never reopened.
- **Refused:** a status-update query without the `pending` guard (a late "failed" could overwrite "successful"); a free-form status column with no transition rules.
- **Requirement:** MASTER_PLAN §2 Split engine status and Execution & safety (final states never regress).
- **Consequence for Phase 5:** because `failed` is final, a retry keeps the line `pending` and is recorded as an attempt. A line becomes `failed` only after the provider confirms the transfer failed or reconciliation proves it. A failed transfer's money returns to salary through a reversing journal.
- **Open:** a salary with no rules derives `successful`, as `allocation.Execute` does today. PRD behaviour is still to be confirmed (MASTER_PLAN §5).

## ADR-006: The expected salary date is display only
- **Decision:** `split.NextExpectedDate(day, now)` returns the salary day in the current month, or the next month once it has passed. Today still counts. A day the month lacks is clamped to the last day (31 in February is 28 or 29). It reads the date in `now`'s own time zone, ignores the time of day and returns midnight, so callers pass `now` in `Africa/Lagos`. A day outside 1 to 31 is `ErrInvalidDay`.
- **Why:** execution is triggered only by a confirmed credit, never by a date. The date is for the dashboard and the "upcoming salary" email.
- **Refused:** firing a split on the date; silently accepting day 0 or 32.
- **Requirement:** MASTER_PLAN §2 Execution & safety (expected salary day, clamp to month end, display only).

## ADR-007: One service turns a credit into one execution, in one transaction
- **Decision:** `split.Service.Execute(creditID, rules, trigger)` runs `allocation.Execute`, then in a single `Store.InTx` writes the execution first, then each line and its journal. A wallet line posts salary -> wallet and is `successful` at once. A beneficiary line posts salary -> in-flight (`payout_started`) and stays `pending` until the provider answers (Phase 5); no provider call is made here. A skipped line posts nothing and keeps `requested_kobo` and `available_kobo`. The execution status is `DeriveStatus` of its lines and takes its completion time from the injected clock. Journal references are `<line idempotency key>:<event>`, so a replay collides there too. `split` defines the `Store` and `Tx` interfaces; `platform/postgres.SplitStore` implements them with one `RunInTx`.
- **Why:** if the execution, lines and journals did not commit together, a crash could leave money moved with no record, or a record with no money moved. Writing the execution first means a second attempt on the same credit fails on `split_executions_salary_credit_key` before it posts anything, and the loser returns `ErrAlreadyExecuted` with nothing written. Tested with 8 concurrent attempts, a forced failure part-way through, and books that must add back to the credit.
- **Refused:** SQL or `pgx` inside `internal/split` (the plan says `split` uses small interfaces); a lock plus check-then-insert (the unique constraint is the lock); posting journals first and recording the execution afterwards.
- **Requirement:** MASTER_PLAN §1 (one `RunInTx` for money writes; salary credit -> allocation engine -> balanced journal -> wallet posting) and §2 posting table.
- **Not here:** the pay-in journal (PSP clearing -> salary) belongs to credit ingestion in Phase 5, so `Execute` assumes it was posted. Transfer confirmation, failure reversal and retries are Phase 5 and 6. Percentage rules are evaluated against the credit amount; Run Now over "unallocated confirmed funds" still needs the PRD.

## ADR-008: Webhook inbox and transactional outbox
- **Decision:**
  1. **Verify first.** `monnify.Parser.Verify` computes HMAC-SHA512 of the raw body with the client secret and compares it to `monnify-signature` with `hmac.Equal`. A missing, non-hex or wrong signature is `ErrInvalidSignature`, returned before any database access. An empty secret is refused at construction.
  2. **Inbox.** `webhook_inbox` has `UNIQUE (provider, event_id)`; the id is the transaction reference for pay-ins and `<event type>:<our reference>` for disbursements. One `RunInTx` claims the row (insert, then `SELECT ... FOR UPDATE`), does the work and finishes the row, so `processed` always means the change committed. A second delivery of an event waits on the first, then sees `processed` or `ignored` and is acknowledged (`200`) with no work. If processing fails, everything rolls back, including the inbox row; a second small transaction records `failed` and the error (never over a `processed` or `ignored` row), and the error is returned so the provider retries. A retried `failed` event is processed again from scratch.
  3. **Pay-in.** In that one transaction: credit (`INSERT ... ON CONFLICT DO NOTHING`, so a repeated provider reference never aborts the transaction), `pay_in` journal `payin:<provider>:<reference>` (PSP clearing -> salary), notification, `email.send` message, then `split.Service.ExecuteIn`. Each pending beneficiary line enqueues a `disbursement.transfer` message in the same transaction. With no active rules the credit stays unallocated and no execution is created, because only one execution per credit is ever allowed.
  4. **Outbox.** `outbox_messages.idempotency_key` is `UNIQUE`; enqueueing twice is one message. A worker claims with one `UPDATE ... WHERE id = (SELECT ... FOR UPDATE SKIP LOCKED)`, which also leases the message by moving `next_attempt_at` forward; a worker that died is reclaimed when the lease passes. Delivery is at-least-once, so handlers are idempotent. Retries back off 30 s doubling to 15 min; after 6 attempts the message is `failed` and its line stays `pending`.
  5. **Transfer reference.** `split.TransferReference(key) = "ps_" + hex(sha256(key))[:32]` (35 characters). The database computes the same value with `transfer_reference(text)` and a unique index on it, so a webhook finds its line by reference. A Go test and a SQL test pin the same vector.
  6. **Reconcile before retry.** From the second attempt, `TransferHandler` asks the provider for the status of our reference first. Success or failure settles the line; pending ends the message (the answer arrives by webhook); only "not found" lets it send again; any other error retries later without sending. The deterministic reference also makes the provider refuse a blind duplicate.
  7. **Settlement.** `split.SettleTransferIn` locks the execution row, re-reads the line, then: confirmed posts `payout_confirmed` (in-flight -> PSP clearing); failed posts `payout_failed` (in-flight -> salary) and tells the user in app and by email. Journal references are `<line key>:<event>`. The line moves by compare-and-set, the execution status is re-derived with `DeriveStatus`, and a repeat of the same answer is a no-op. A contradicting answer (failed after successful) is `ErrConflictingOutcome`: nothing changes, the inbox row is `failed`, and a person must look.
  8. Finished inbox and outbox rows are frozen by triggers, and neither table can be deleted from.
- **Why:** providers deliver at least once, out of order and sometimes twice at the same instant. Putting the dedupe key, the ledger change and the follow-up work in one commit means a crash can lose none of them and a replay can repeat none. The outbox keeps slow provider calls out of the database transaction. The execution lock is needed because two lines of one execution can settle at once; without it each could see the other as `pending` and the execution would stay `pending` forever.
- **Refused:** a "seen it" cache or a check-then-insert in Go; calling the provider inside the database transaction; retrying a transfer without asking the provider first; a random reference per attempt (a retry would pay twice); treating `PENDING` or `IN_PROGRESS` as failure; rewriting a final line or inbox row to match a later webhook; guessing ledger entries for `REVERSED_DISBURSEMENT`.
- **Requirement:** MASTER_PLAN §2 Execution & safety (webhook inbox, signature verification, transactional outbox, deterministic transfer reference, reconcile before retry, reversals); PRD FR-27.
- **Extends:** decisions 3 and 4 (unique references, one `RunInTx`), ADR-004, ADR-005 (compare-and-set, final states), ADR-007.
- **Assumptions to confirm** (not verifiable without the sandbox): the reserved account's `product.reference` is the user's id (no reserved-account table exists yet); the credit is `amountPaid`, not `settlementAmount`; `eventData.reference` on disbursement events is our reference; the `monnify-signature` header is also sent in the sandbox (the docs summary says production only; verification stays strict). A new notification kind, `salary_received`, was added to the list.
- **Not built yet:** the Monnify HTTP client (auth, transfer, status), the beneficiary resolver (Phase 8), the active-rules source, the KYC gate (Phase 7), the HTTP handler and `cmd` wiring, the `email.send` handler (messages wait as `pending`), and a reconciliation job for a message that exhausts its attempts or a `REVERSED_DISBURSEMENT` after success (Phase 6, FR-27).

## ADR-009: Monnify HTTP client is an adapter that never guesses
- **Decision:**
  1. `monnify.Client` implements `payment.Provider` with the standard library only. It logs in with `Basic base64(apiKey:secretKey)`, caches the bearer token under a mutex and logs in again 60 s before it expires (so concurrent callers share one login). On a `401` it logs in once more and repeats the call; an unauthorised request was never processed, so repeating it cannot pay twice.
  2. **Transfer** is `POST /api/v2/disbursements/single` with our deterministic `ps_` reference. The amount is written from integer kobo as a naira number with two decimals (`100000.00`), never through a float. `destinationAccountName` is required by Monnify, so a transfer without a verified name is refused here with `ErrRejected` before any network call. `async` is a config switch: when on, Monnify answers `PENDING` and the webhook settles the line.
  3. **Only a proven refusal is `ErrRejected`:** codes `D01`, `D02`, `D03` and HTTP 400. Everything else is an error that means "outcome unknown", so the worker asks `TransferStatus` before sending again: `99`, timeouts, network errors, 5xx, 429, unreadable bodies, a login failure, and also `D04` (our wallet is empty), `D06` (IP not whitelisted) and `D07` (same account and amount within 2 minutes). Those last three are our setup or timing, not a verdict on the beneficiary, so they must not fail a line or refund the salary.
  4. **`D05` (reference already used)** is read as "an earlier attempt reached Monnify": the client returns that transfer's real status instead of an error. If the status endpoint then says it does not exist, that is a contradiction and is reported as an error, never as `ErrNotFound`.
  5. **`ErrNotFound` only for `D02` from the status endpoint**, the one documented "does not exist" answer. A bare 404 or any other code is a plain error, so an unfamiliar reply can never trigger a blind re-send.
  6. **Status mapping:** `SUCCESS`/`COMPLETED` successful; `FAILED`/`EXPIRED` failed; `PENDING`, `IN_PROGRESS`, `AWAITING_PROCESSING`, `PENDING_AUTHORIZATION`, `PENDING_BATCH_AUTHORIZATION` and `OTP_EMAIL_DISPATCH_FAILED` pending (money still in flight). `REVERSED` is an error wrapping `payment.ErrReversed` and any unknown status is a plain error: both need a person or reconciliation (FR-27), not a guess. A reply for a different reference is refused.
  7. **No leaks:** errors carry only HTTP status and Monnify's code, never the URL, headers, tokens, response text, account numbers or credentials. The default HTTP client has a 20 s timeout and does not follow redirects.
- **Why:** a payment adapter has one job beyond calling the API: never turn "I don't know" into "it failed" or "it did not happen", because the first refunds money that may have been sent and the second pays twice. Every branch above was chosen so the only way to a re-send or a refund is a clear answer from Monnify.
- **Refused:** treating timeouts or `99` as failure; treating every `D` code as a refusal; mapping an undocumented 404 to not-found; a random reference per attempt; sending without a verified account name; floats for the amount; logging response bodies.
- **Requirement:** MASTER_PLAN §2 Execution & safety (deterministic reference, reconcile before retry, no PII or secrets in logs); extends ADR-008 point 6.
- **Confirmed against the sandbox (2026-12-10):** login works, and the status endpoint answers `D02` for an unknown reference (`TestLiveSandboxLoginAndUnknownReference`, skipped without credentials).
- **Assumptions still to confirm in the sandbox:** `reference` is echoed in the result body (a missing one is accepted); sandbox wallet OTP is ON, which leaves transfers `PENDING_AUTHORIZATION` until it is switched off or authorised.
- **Not built yet:** name enquiry (to get `destinationAccountName`) and the beneficiary resolver (Phase 8); `cmd` wiring and config loading from env.

## ADR-010: Reconciliation reports what it cannot prove, repairs what the provider settled, and the outbox keeps one clock
- **Decision:**
  1. **One clock for the outbox.** `worker.Queue` takes lengths of time (`Claim(topics, lease)`, `Retry(id, delay, err)`), never clock readings, and `Complete`/`Fail` take none. The SQL stamps due time, lease, retry and completion with the database's `now()`. A worker host with a skewed clock can no longer make a message due early or late. `Worker.Clock` is gone.
  2. **The sweep** (`reconcile.Reconciler.Sweep`, run on an interval by `Run`) lists pending beneficiary lines at least `MinAge` (5 min) old, keyset-paged by id so long-stuck lines never hide the rest, and asks the provider about each:
     - successful or failed: settle through `split.SettleTransfer`, the same idempotent path the webhook uses, so racing a webhook is safe and counted only if it changed something;
     - pending: leave it; after `StuckAfter` (24 h) raise `transfer_stuck_pending`;
     - not found and the transfer message is `pending` or `in_flight`: do nothing, the worker is still on it;
     - not found and the message is `failed` (attempts exhausted) and the line is at least `UnsentAfter` (1 h) old: the money never left, so fail the line and return it to salary;
     - not found but the message is `completed` (or missing): raise `unknown_to_provider`. We believe we handed it over and the provider disagrees, so we neither refund nor re-send;
     - `ErrReversed`: (changed by ADR-011) book the reversal; a contradiction with a final line: raise `conflicting_outcome`;
     - any other error: do nothing now, ask again next sweep.
     The sweep never calls `Transfer`.
  3. **`reconciliation_issues`** (migration 00004): one row per `(kind, reference)` so a problem that stays open does not flood the table; the first wording is kept. Identity columns are frozen, `open -> resolved` is the only change and resolved is final, nothing is deleted. Resolving is an admin action (Phase 8).
  4. **Reversal webhooks.** (Superseded by ADR-011.) At the time a `REVERSED_DISBURSEMENT` stayed `ignored` in the inbox and the sweep reported each as `reversed_disbursement`, once. Now they are booked; only events stored as `ignored` before ADR-011 are still reported this way.
- **Why:** the only things the sweep may do with money are the two things the provider has settled beyond doubt (confirm, or "never left"). Everything uncertain becomes a visible, durable finding rather than a guess in either direction, because a wrong refund pays the user twice and a wrong confirmation hides a loss. The grace periods exist because refunding while a slow request is still in flight is the one way to pay twice.
- **Refused:** failing a line on a timeout, a 5xx or an unfamiliar reply; re-sending from the reconciler; refunding when the provider has no record but we handed the transfer over; treating `PENDING_AUTHORIZATION` as failure (a person can still approve it); app-clock arithmetic against database timestamps; posting reversal entries before FR-27 is read.
- **Requirement:** MASTER_PLAN §2 Execution & safety (reconcile uncertain transfers before retry, surface reconciliation mismatches, final states never regress); extends ADR-008 points 4 and 6 and ADR-009.
- **Residual risk:** a transfer the provider accepts only after our message failed AND an hour has passed would be refunded and then paid. Unlikely (the last attempt precedes the exhaustion by about 8 minutes and the provider answers within seconds), and a late `SUCCESSFUL_DISBURSEMENT` then lands as `conflicting_outcome` for a person.
- **Not built yet:** ledger entries for reversals (needs PRD FR-27); missed pay-ins (needs the reserved-account table and Monnify's transaction listing, Phase 8); a non-negative-balance trigger on user accounts (held until Run Now); admin endpoints to read and resolve issues; wiring `Run` into `cmd` (Phase 8).

## ADR-011: A reversal is a new fact with its own journal, never an edit
- **Decision:**
  1. When the provider reports a transfer as reversed (`REVERSED_DISBURSEMENT` webhook, or `ErrReversed` from the sweep), `split.SettleTransfer` posts a new journal `<lineKey>:payout_reversed`: debit PSP clearing, credit the user's salary account (`ledger.ReversePayout`). The earlier `payout_started` and `payout_confirmed` journals stay exactly as they are.
  2. The line moves `successful -> reversed` (migration 00005 widens the guard to allow that single move, with `completed_at` unchanged). `reversed` is final. `pending -> reversed` is refused by the domain and by the database.
  3. If the reversal arrives while the line is still `pending` (the success event was lost or is late), settlement does confirm-then-reverse in one transaction: `payout_confirmed` then `payout_reversed`. The books then show what happened and in-flight never keeps the money.
  4. Idempotent: a repeated reversal is a no-op; a late `confirmed` after a reversal is a no-op (it was true, and was superseded); `failed` after a reversal and a reversal of a `failed` line are `ErrConflictingOutcome` for a person.
  5. **The execution's status never changes after it is final** (ADR-005). A reversal is visible on the line (`reversed`) and in the journals. If it arrives before the execution is final, the status is derived with the reversed line counted as not successful.
  6. The user gets an in-app notification (`transfer_reversed`) and an `email:transfer_reversed:<lineID>` message.
  7. `ListUnreportedReversals` now lists only inbox rows stored as `ignored` (from before this change), so handled reversals do not raise issues. The sweep settles a provider-reported reversal on a pending line; a reversal after success can only be learned from the webhook, because the sweep scans pending lines only.
- **Why:** FR-27 asks for "appropriate corresponding ledger entries rather than silently overwriting historical records". A new balanced journal does that, and the history of what we believed and when stays auditable. Posting back to the salary account matches the failed path and the remainder rule, so the user sees the money where it started.
- **Refused:** editing or deleting the confirmed journal; moving the line back to `pending`; changing a final execution status; posting a reversal for a `failed` line (the money already came back once); returning the money to in-flight (it would look like a transfer still under way).
- **Requirement:** PRD FR-27 (reversals create corresponding ledger entries, history is not overwritten), FR-28 (final states do not regress), §9.3 (reversed transactions stay visible and identifiable).
- **Assumptions to confirm:** the PRD does not say where reversed money goes or what the execution status should become; both are my choices above. If product wants reversed funds held for review instead of returned to salary, only the target account in `ReversePayout` changes.
- **Not built yet:** missed pay-ins (Phase 8); a non-negative-balance trigger; admin endpoints for issues; `cmd` wiring.

## ADR-012: Identity is server-side sessions, one-time hashed links and argon2id, with every attempt counted outside the transaction
- **Decision:**
  1. **Package split.** `internal/identity` is registration, email verification, sign-in, sessions, reset and rate limiting rules, with `Store`, `Hasher` and `Limiter` interfaces and no SQL, HTTP or hashing library. `platform/postgres.IdentityStore` implements `Store` and `Limiter`; `platform/auth` implements `Hasher`. Migration `00006_identity.sql` adds `users`, `user_tokens`, `sessions`, `rate_limits` and `audit_log`.
  2. **Passwords** are argon2id (OWASP minimum: 19 MiB, 2 passes, 1 lane, so concurrent sign-ins fit a small free server), stored as PHC strings with a random salt. Verification is constant time, rejects malformed or absurd stored parameters instead of running them, and a correct password on older settings is re-hashed at sign-in. The encoding and comparison code takes the KDF as a function so it is tested without the x/crypto module; only a 3-line file imports it.
  3. **Policy (assumptions, the PRD says only "displayed and enforced"):** 10 to 128 characters with at least one letter and one number; email is trimmed, lower-cased and must parse as a bare address (stored lower-case, unique). A breached-password check and the shape and personal rules came later, in ADR-042.
  4. **Sessions** are random 256-bit tokens; only the SHA-256 is stored. Absolute lifetime 7 days (assumption), revoked at sign-out and on every password reset. No JWT: a signed token cannot be revoked before it expires.
  5. **Email verification and reset links** are random 256-bit single-use tokens, hash only in the table, purpose-bound (a verification link cannot reset a password). Verification lasts 24 h, reset 1 h. Consuming is one `UPDATE ... WHERE used_at IS NULL AND expires_at > now() RETURNING`, so two requests cannot both win. A newer link retires older unused ones of that purpose. The raw token travels in the `email.send` outbox payload (the mail adapter, Phase 8, builds the link) and stays in that insert-only row after use; it is dead once used or expired.
  6. **No account enumeration.** Register, resend and reset answer the same for known and unknown addresses; sign-in gives one error for a wrong password and an unknown email and does the same hashing work in both cases (a real hash of a dummy password is verified). A duplicate registration of a verified account sends nothing; of an unverified one it sends a fresh link. `ErrEmailNotVerified` is returned only after the password was right, so it reveals nothing to a stranger.
  7. **Rate limits** per email hash (never the address): sign-in 10 / 15 min, resend 3 / h, reset 3 / h, register 5 / h. Fixed window, one row per key, on the database clock, counted by one upsert. They are written in their own statement, not the caller's transaction, because an attempt that is refused must still count. IP limits belong to the HTTP layer (Phase 8). Trade-off: an attacker can lock a victim out of sign-in for 15 minutes by guessing; an IP limit and the 15-minute window keep that bounded.
  8. **Audit** is append-only (trigger rejects update, delete and truncate) and holds ids and action names, never passwords, tokens or email addresses. Successful actions are audited in the same transaction as the action; a failed sign-in is audited in a transaction of its own so it survives the error.
  9. **Time is the database's:** expiry, revocation and windows use `now()`; the service passes lengths of time.
  10. **Hashing never runs inside a transaction**, so a slow hash cannot hold a connection or a lock.
- **Why:** FR-01 (duplicate registrations handled safely, expiring links, resend with rate limits), FR-26 (access control, auditable sensitive operations, no secrets in logs) and §11.1 all point at the same failure modes: leaked tables, guessable or reusable links, account discovery, and lost evidence. Each choice above closes one of them with the least machinery (no Redis, no JWT library, one extra module).
- **Refused:** JWT sessions; storing raw tokens or passwords; Redis for counters; an error that differs between "no such user" and "wrong password"; rate-limit counters inside the request transaction; deleting users; verifying with a code typed from memory (a 256-bit link needs no brute-force limiter).
- **Requirement:** PRD FR-01, FR-26, §11.1; MASTER_PLAN §2 Auth & KYC and Security & ops.
- **Assumptions to confirm:** password policy, session lifetime, rate-limit numbers, and that a registered but unverified user may not sign in.
- **Not built yet:** foreign keys from existing `user_id` columns (accounts, notifications) to `users` (the shared test databases hold ids with no user; add them when Phase 8 creates users through the service); country and phone profile (FR-03); admin accounts (separate auth, Phase 8); `email.send` handler; sign-in IP limits; the KYC gate and ownership helpers (Phase 7b); field encryption (7c); HTTP endpoints and cookie handling (Phase 8).

## ADR-013: KYC status is stored in Postgres and read by the gate; foreign resources look like missing ones
- **Decision:**
  1. **Status is stored, not asked.** `kyc_profiles` (migration `00007`) holds one row per user: the result of the identity step, the result of the liveness step, the overall status and the vendor references. Never the BVN or NIN. The gate reads this row; it does not call the vendor at the moment of an action.
  2. **Status is derived from the two steps** by `kyc.Overall`, in `kyc.Tracker.RecordStep`. `approved` needs both steps `passed`, and the table has a `CHECK` that says so too, so no code path or hand-run `UPDATE` can approve a user without both. A passed step never goes back to pending (a late "pending" callback cannot undo a pass). `RequireReverification` clears both steps and sets `reverification_required`.
  3. **Atomic updates.** `KYCStore.Update` inserts the row if missing and locks it with `FOR UPDATE`, so an identity result and a liveness result arriving together take turns and neither is lost. A change of status writes `kyc_status_changed` (`from`, `to`, nothing else) to the audit log in the same transaction; an unchanged status writes nothing.
  4. **Fail closed.** `Tracker.CanDisburse` returns false on any read error. `access.Guard.RequireDisbursement` checks, in order: signed in, email verified, KYC approved; a status that cannot be read refuses the action with an error that is not a verification verdict.
  5. **One gate for every restricted action** (`activate_rule`, `run_now`, `external_transfer`, `wallet_to_salary`, `create_salary_account`). Refusals carry the status and a next step in words (`KYCRequiredError`) and are audited with the action and status.
  6. **Ownership failures look like missing resources.** `Guard.Owns` returns `access.ErrNotFound` for a resource that is someone else's, has no recorded owner, or does not exist, and writes `access_denied_ownership` with the resource kind only (no ids of the other user). Only the KYC gate answers "forbidden": the caller owns the thing, so nothing is revealed.
  7. **Pay-ins for unapproved users are booked, not split.** `webhook.Service.WithEligibility` asks the tracker inside the webhook transaction. Not approved: the credit and its journal are recorded, no execution is created, and the inbox note says why. The credit stays unallocated and its single allowed run is unspent, so Run Now after approval can use it. Status unreadable: the event fails and rolls back, and the provider's retry decides again.
- **Why:** FR-06 holds back activating rules, Run Now, external transfers and wallet-to-salary until approval, and says the check must hold from a direct API call as well as the interface. A stored status is cheap and testable; a vendor call per action would make every transfer depend on the vendor being up, and "approve when the vendor is down" is the failure that matters. Treating a foreign id as missing stops id probing (§11.1, FR-26).
- **Refused:** a live vendor call per action; approving or allowing on an outage; one 403 for foreign resources (it confirms the id exists); recording the BVN/NIN or any identifier in the audit log; letting a late "pending" undo a pass; splitting a salary for a user whose status could not be read.
- **Requirement:** PRD FR-06, FR-26, §11.1; MASTER_PLAN §2 Auth & KYC.
- **Assumptions to confirm:** the PRD does not say what happens to an unapproved user's salary. I keep it on their salary account, unallocated. If product wants it held in a separate "pending KYC" balance, only the webhook branch changes.
- **Not built yet:** re-check at send time in the transfer worker (a user whose approval is withdrawn after a split but before the send still sends; ask me if you want this in 7c or Phase 8); KYC HTTP endpoints and mapping vendor webhook events to `RecordStep` (Phase 8); starting the liveness check; an admin action for reverification; the `cmd` wiring that passes the tracker to the webhook service.

## ADR-014: Sensitive fields are encrypted one by one with AES-256-GCM bound to their row; audit events come from a closed list that refuses personal data
- **Decision:**
  1. **`internal/secret`** (standard library only) encrypts a field before it is stored: AES-256-GCM, a fresh random 12-byte nonce each time, stored as `v1:` + base64url(nonce, ciphertext, tag). The `v1:` prefix is the format version, so a later algorithm or key change can be told apart.
  2. **Every value is bound to a context** such as `beneficiary.account:<beneficiary id>` or `kyc.bvn:<user id>`, passed as GCM additional data. It is not stored. A ciphertext copied to another row or column, or encrypted with another key, does not decrypt. An empty context is refused. Every decryption failure is the same `ErrDecrypt`, so a caller cannot tell a wrong key from a damaged value.
  3. **One key from the environment:** `FIELD_ENCRYPTION_KEY`, 32 random bytes, base64. Whitespace and `\r` are trimmed. A missing or wrong-length key stops startup and the error names the variable, never the value. Generate one with `openssl rand -base64 32`.
  4. **Masked display** uses `Last4` stored beside the ciphertext, shown as `******1234` (`Mask`). The full number is decrypted only where a transfer or name enquiry needs it.
  5. **`internal/audit`** is the only way application code writes audit events. The list of event names is closed (rules, beneficiaries, Run Now, disbursement, wallet to salary, KYC result, admin actions). `Recorder.Record` refuses unknown names, keys that look like personal data (`password`, `token`, `email`, `phone`, `name`, `account_number`, and whole-word `bvn`, `nin`, `pin`, `otp`, `card`), nested or non-scalar values, strings containing `@`, and strings over 200 characters. It writes through `access.StoreAuditor`, so the append-only `audit_log` from ADR-012 is the only store.
- **Why:** FR-26 and PROJECT_SCOPE security requirements ask for encrypted BVN/NIN and account numbers, no PII in logs, and audit of sensitive operations. A leaked database dump then shows ciphertext, and a row-bound context stops a swapped value from passing as valid. Refusing bad audit metadata in code is cheaper than finding leaked PII in a log later.
- **Refused:** encrypting the whole row or database (cannot mask, cannot query other columns); a fixed or counter nonce; a key in the repo or a default key; one shared context for all rows; storing the BVN/NIN or full account number in the audit log; free-form audit metadata.
- **Requirement:** PRD FR-26, §11.1; PROJECT_SCOPE cross-cutting security; MASTER_PLAN §2 Security & ops.
- **Assumptions to confirm:** one key is enough for this build. The format carries a version, but there is no key id, so rotating the key means re-encrypting every value in one job. If the reviewers expect rotation, add a key id after `v1`.
- **Not built yet:** the encrypted columns themselves (beneficiary table, `kyc` identifier storage) arrive in Phase 8 with those tables, using `secret` and the contexts above; a blind index to detect the same BVN/NIN on two accounts (needs a keyed hash, add when the KYC endpoints decide whether to enforce uniqueness); audit calls from handlers and services (Phase 8, through `audit.Recorder`); admin audit trail endpoints; the `cmd` wiring that builds the `Cipher` from the environment.

## ADR-015: The catalog (wallets, beneficiaries, rules) is rules-in-Go over tables that refuse what the rules refuse
- **Decision:**
  1. **`internal/catalog`** holds the rules and has no SQL or HTTP. `catalog.Service` takes the signed-in `Principal` on every call and uses `access.Guard` for ownership and the KYC gate, `secret.Cipher` for account numbers and `audit.Recorder` for events. Storage is the `catalog.Store`/`Tx` port; `platform/postgres.CatalogStore` implements it and `testutil/catstore` is the in-memory test double.
  2. **Migration `00008`:** `wallets` (its `id` *is* the ledger account id, so the split service resolves wallets exactly as before), `beneficiaries` (`account_number_enc` must start with `v1:`, so a plain number cannot be stored; `account_last4` for masked display; `account_name` is the bank's name-enquiry answer, which Monnify needs on every transfer) and `split_rules`.
  3. **Tenant safety in the schema, not only in Go:** `split_rules` points at its wallet or beneficiary with a composite foreign key `(wallet_id, user_id)`, so a rule cannot reference another user's destination even through a bug. Exactly one destination per rule; fixed rules have an amount and no percentage, percentage rules the reverse (1 to 10000 basis points); priority 1 to 10; one live rule per destination (partial unique indexes).
  4. **Deleting is `deleted_at`, set once.** Rows are never removed (triggers reject `DELETE` and `TRUNCATE`; identity columns and an existing `deleted_at` cannot change), because execution history points at them. Names are unique per user among live wallets, ignoring case.
  5. **Rules have three states.** A draft is saved with no KYC and no cross-checks (FR-06). `ActivateRule` needs a verified email and approved KYC (`Guard.RequireDisbursement`), takes a per-user lock (`SELECT ... FOR NO KEY UPDATE` on the user row, so audit and KYC inserts that only reference the user are not blocked), re-reads under the lock, and checks the whole live set with `allocation.ValidateActive`: one rule per destination, percentages at most 100%, and fixed plus percentage amounts at most the user's last salary when there is one. A refusal is a `ConflictError` with a sentence the user can act on. Editing a live rule is checked the same way. Pausing and deleting need no KYC: stopping is always allowed.
  6. **Deletion rules (FR-11, assumptions marked):** a wallet is refused (conflict) while its balance is not zero or a rule points at it; a beneficiary while a rule points at it or a transfer to it is pending. Pending money in a wallet only exists as balance, so balance covers it.
  7. **Ownership.** Get methods look rows up by id; the service then calls `Guard.Owns`, so a foreign id answers `access.ErrNotFound` and writes an `access_denied_ownership` event naming only the kind of thing. A missing, deleted and foreign id look the same.
  8. **Account numbers** are encrypted with context `beneficiary.account:<id>`; the id is generated before the insert for that reason. Only `postgres.BeneficiaryResolver` (used by the transfer worker) decrypts. It still resolves a deleted beneficiary, so a line created before the delete can be sent; a wrong key is an error for a person to look at, not `ErrNoBeneficiary` (which would refund the salary).
  9. **`postgres.ActiveRulesSource`** implements `webhook.Rules`: live rules in priority order with the destination's name as the label. The wallet-account lookup used by the split service now ignores deleted wallets.
  10. **Audit:** `rule_created/updated/activated/paused/deleted`, `beneficiary_added/changed/removed`, written after the change commits with ids only. If the audit write fails the change stands and `Service.AuditFailed` is called.
- **Why:** FR-09 to FR-17 define these objects and FR-06 gates activation. Putting the invariants in the database as well as in Go means a handler bug, a second code path or a hand-run query cannot create a rule on someone else's wallet, a plain-text account number, or two rules for one destination.
- **Refused:** a wallet table separate from the ledger account (two ids for one thing); foreign keys on a bare `destination_id` (cross-user rules possible); hard deletes; validating drafts against other rules (the user is still building the set); letting an unapproved user activate "just this once".
- **Requirement:** PRD FR-06, FR-09 to FR-17, FR-26; MASTER_PLAN §2 Resources, Split engine and Security.
- **Assumptions to confirm:** the PRD does not say whether a wallet with a rule can be deleted (refused here, delete the rule first); wallet names are unique per user (ignoring case) but beneficiary names are not; a beneficiary with a pending transfer cannot be deleted.
- **Not built yet (Phase 8):** name enquiry through Monnify when a beneficiary is added or its bank details change (the service takes the verified name as input); wallet detail (total in, total moved back, pending, target progress, activity); the HTTP endpoints; the deferred foreign keys from `ledger_accounts.user_id`, `salary_credits.user_id` and `execution_lines.rule_id`, which cannot be added while the shared test databases hold rows with ids that were never users or rules (they can be added `NOT VALID` once the test fixtures create real users and rules); the active-rules and resolver wiring in `cmd`.

## ADR-016: One process runs the API, the transfer worker and the reconciliation sweep; the webhook endpoint answers by what the provider should do next
- **Decision:**
  1. **`cmd/api` is the only place adapters are built.** It loads configuration, opens the database pool, builds the Monnify client (async on), the webhook service (with the KYC tracker as `Eligibility`), the transfer worker and the reconciliation sweep, and runs them with the HTTP server until SIGINT or SIGTERM, then shuts the server down. If any component stops, the process stops (and the host restarts it). The `email.send` topic has no handler yet, so those messages wait as pending.
  2. **`internal/config`** reads the environment once: `DATABASE_URL`, `MONNIFY_BASE_URL`, `MONNIFY_API_KEY`, `MONNIFY_SECRET_KEY`, `MONNIFY_SOURCE_ACCOUNT`, `FIELD_ENCRYPTION_KEY` (required), `MONNIFY_CONTRACT_CODE` and `PORT` (default 8080, optional). Every value is trimmed of spaces and `\r`. Start-up fails with one error that lists every problem by variable name and never prints a value.
  3. **Router:** standard library `net/http` `ServeMux` with method and path patterns (a wrong method is 405 for free). No framework; OpenAPI will be written by hand.
  4. **`GET /health`** pings the database with a 2 s limit: 200 `{"status":"ok"}` or 503 `{"status":"unavailable"}`; the reason goes to the log, not the response.
  5. **`POST /webhooks/monnify`** reads at most 1 MiB (413 above that, before the service runs), passes the exact body bytes and the `monnify-signature` header to `webhook.Service.Handle`, and answers: 200 handled or duplicate, 401 bad or missing signature, 400 signed but malformed, 500 for anything else so the provider retries. Responses carry no error text; logs carry the event kind and outcome, never the body, signature, email or account number.
- **Why:** FR-26 (verify webhook signatures, no PII in logs) and the "replayed webhook creates nothing" goal both depend on the edge staying thin: the service already does the verify-then-record work, so the handler only has to read the bytes untouched and report honestly whether a retry will help. A single process fits the Render free tier and removes any need for a second deployment.
- **Refused:** parsing or re-encoding the body before verification (the signature covers exact bytes); a 200 for a failed event (the provider would never retry and the credit would be lost); a 500 for a bad signature (it would invite retries of a forgery); returning internal error text to a caller.
- **Requirement:** PRD FR-26, §9 webhook rules; MASTER_PLAN §2 Execution and safety, Security and ops; "Done when: `/health` up on live URL".
- **Assumptions to confirm:** Render free sleeps when idle, which pauses the worker and the sweep until the next request (already listed as a risk); the sweep runs every 5 minutes; the transfer worker polls every 2 seconds.
- **Not built yet:** customer and admin endpoints and cookies (next slices), the `email.send` handler, reserved-account creation, a reserved-account-to-user table (the pay-in still reads the user id from `product.reference`), request logging middleware and IP rate limits, and running migrations automatically on deploy (run `goose up` as a release step).

## ADR-017: Cookie sessions at the edge; customer endpoints are thin and the service decides
- **Decision:**
  1. **Session cookie `paysplit_session`** carries the raw session token: `HttpOnly`, `SameSite=Lax`, `Path=/`, `Secure` unless `COOKIE_SECURE=false` (local http only), lifetime = session TTL. The token is never in a response body, a log or a URL. Logout revokes the session in the database and clears the cookie.
  2. **No cross-site request forgery by construction:** every body must be `application/json` (a browser cannot send that cross-site without a preflight), and `Lax` keeps the cookie off cross-site POSTs. Bodies are limited to 64 KiB, unknown fields are refused, and only one JSON value is allowed.
  3. **The user always comes from the session.** Handlers never read a user id from a body or path; a `user_id` field in a body is an unknown field and a 400. The path `id` goes to the service, which checks ownership.
  4. **One error map** (`fail`): validation 422 with the field messages; wrong password 401 (same text for unknown email); unverified 403; rate limited 429 with `Retry-After`; bad or used link 400; KYC 403 with `kyc_required`, the status and the next step; not found or not yours 404 with an identical body; conflicts 409 with the reason; anything else a bare 500 whose text goes to the log only.
  5. **Register, resend and forgot-password answer 202 whatever the account state**, so the responses cannot be used to find out who has an account.
  6. **Money on the wire is integer kobo** (`amount_kobo`, `target_kobo`, `balance_kobo`); `50000.5`, `"5000"` and `1e3` are 400. A beneficiary is shown only as `******` plus its last four digits.
  7. **Endpoints:** `POST /auth/{register,verify-email,resend-verification,login,logout,forgot-password,reset-password}`, `GET /me`; `GET|POST /wallets`, `PATCH|DELETE /wallets/{id}`; the same for `/beneficiaries`; `GET|POST /rules`, `PATCH|DELETE /rules/{id}`, `POST /rules/{id}/activate`, `POST /rules/{id}/pause`. Routes exist only when their services are wired.
- **Why:** FR-26 and the ownership and KYC goals depend on one place deciding. The services already enforce them; the edge must not be able to weaken them by trusting the client (an id, a user, a decimal amount) or by explaining too much (error text, account existence).
- **Refused:** a token in the JSON body (readable by any script on the page); trusting a client-supplied user id; separate status codes for "not yours" and "does not exist"; echoing internal error text; accepting decimals or strings for money.
- **Requirement:** PRD FR-26, FR-06 (KYC gates), ownership checks in MASTER_PLAN §2; Phase 8 "customer endpoints".
- **Assumptions to confirm:** the web app is served from the same site as the API, or is cross-site and will need `SameSite=None; Secure` and an allow-listed origin (CORS) added; sessions last 7 days.
- **Not built yet:** IP-based rate limits, CORS, a request-id/logging middleware, KYC endpoints and the Bytid webhook, Run Now, history and statements, name enquiry when saving a beneficiary, wallet transfers, the email adapter (verification and reset links stay in the outbox until it exists), admin endpoints, and the OpenAPI file.

## ADR-018: Email goes out through the outbox as plain text via Resend; failures are sorted into retry and give-up
- **Decision:**
  1. **`internal/email`** turns an `email.send` job into a subject and plain-text body (`verify_email`, `reset_password`, `password_changed`, `salary_received`, `transfer_reversed`, `transfer_failed`, `insufficient_funds`) and hands it to a `Sender`. It runs as a worker handler on the existing outbox, so an email is sent after the change that caused it has committed, never inside its transaction.
  2. **Links** are `APP_BASE_URL` + `/verify-email?token=...` or `/reset-password?token=...`, with the token query-escaped. The web app must serve those two pages and post the token to `POST /auth/verify-email` or `/auth/reset-password`.
  3. **Plain text only.** No HTML means nothing for a name or value to break out of; the greeting name is collapsed to one line so it cannot add lines or headers.
  4. **`internal/platform/resend`** posts to Resend's `/emails` with the outbox key as `Idempotency-Key`, so a retry after a crash or timeout does not send twice. Timeouts, network errors, 429, 409 and 5xx are retried with the worker's backoff; other 4xx (bad key, bad sender, bad address) are permanent. A job that cannot render, or names a user that does not exist, is permanent.
  5. **Error text never holds an address, a token, a body or the API key**, because the worker stores it.
  6. **Config:** `RESEND_API_KEY`, `EMAIL_FROM` and `APP_BASE_URL` come as a group: all three or none. With none, the API starts and email jobs wait in the outbox, with a warning in the log.
- **Why:** FR-26 (no PII in logs) and "a replayed event creates nothing" apply to email as to money: the outbox plus an idempotency key gives at-least-once delivery that the provider collapses to once. Plain text keeps the first version small and safe.
- **Refused:** sending inside the request or the database transaction (a slow provider would hold locks and a rollback could still have sent mail); HTML templates for now; putting the token in the subject or in logs.
- **Requirement:** MASTER_PLAN Phase 8 (Resend adapter; templates verify_email, reset_password, password_changed, transfer_reversed); PRD FR-26.
- **Assumptions to confirm:** the sender domain is verified in Resend (until it is, only the test sender works and mail goes only to your own address); the raw verification or reset token sits in the outbox row until that row is cleared. It is single-use, hashed in `user_tokens`, and expires after 24 hours (verification) or 1 hour (reset).
- **Not built yet:** clearing finished outbox rows, HTML templates, unsubscribe and preference settings, bounce handling, and emails for KYC results.

## ADR-019: Deploy as one native-Go Render service with Neon; migrations run in the build
- **Decision:**
  1. **One Render web service, native Go runtime, free plan**, defined in `render.yaml`. It runs the API, the transfer worker, the email worker and the reconciliation sweep in one process (ADR-016). No Docker for now (the owner deferred it on 2026-12-08).
  2. **Migrations run in the build command**, after the binary compiles: `goose up` against `DATABASE_URL`. If a migration fails the build fails and the previous version keeps serving.
  3. **Production has its own Neon database**, separate from the test database, because the integration tests truncate tables. `DATABASE_URL` is the direct (non-pooled) connection string, so the migration tool and prepared statements behave.
  4. **Secrets live only in the Render dashboard** (`sync: false` in the blueprint). The blueprint holds names and the one non-secret value (the Monnify sandbox URL). `.env` stays git-ignored; `.env.example` lists every variable the code reads.
  5. **Health check** is `GET /health`, which checks the database, so a service that cannot reach its database is reported unhealthy.
- **Why:** the demo needs a live URL (MASTER_PLAN "Done when") with the least moving parts. One process means one thing to deploy and one place to read logs. Putting migrations in the build makes "deployed code" and "database shape" move together without a separate release step, which the free plan does not offer (pre-deploy commands are not free).
- **Refused:** Docker (deferred); a separate worker service (extra cost and a second thing to configure); running migrations when the server starts (two instances could race, and a failure would crash-loop a serving app); reusing the test database for production (a test run would erase real data).
- **Requirement:** MASTER_PLAN Phase 9 "Render + Neon deploy"; PRD §15 live URL.
- **Assumptions to confirm:** Render's native Go runtime follows the newest stable Go, so `go 1.25.0` in `go.mod` builds there; the free plan's cold start (about a minute) is acceptable for the demo; Neon's direct endpoint accepts connections from Render.
- **Not built yet:** automatic clearing of finished outbox rows, a keep-alive for the free plan (an external uptime monitor on `/health` is the suggested fix), CORS for a separate web origin, structured request logging, and database backups beyond what Neon's free tier gives.

## ADR-020: KYC is a real BVN check with name matching; liveness is a labelled sandbox shortcut
- **Decision:**
  1. **`internal/platform/bytid`** implements `kyc.Provider` for Bytid's BVN lookup (`POST /identity/bvn`, bearer key). It sends the number and the user's registered first and last name. A user **passes only when the vendor says `verified` and reports both names as matching**; a missing or null name match fails. A vendor `not_found` is "not found"; any other unknown status is "pending", which never approves. Vendor trouble of any kind (outage, 401/402/403, 429, 5xx, unreadable reply) is `ErrUnavailable`: it changes nothing and never rejects or approves the user.
  2. **`kyc.Flow`** runs a submission: per-user rate limit (5 an hour), refuse if the identity already passed (the stored number is the one the salary account is tied to), look up the names, call the vendor, and, on a pass only, **encrypt the BVN with `internal/secret` (context `kyc.bvn:<user id>`) and store it in `kyc_identifiers` before recording the pass**, so an approved user always has a stored number.
  3. **Endpoints:** `POST /kyc/identity` (needs a verified email), `GET /kyc/status`. A failed or not-found check is a normal 200 answer with the status and next step; vendor outage is 503 with `Retry-After`. The number is never in a response, a log line, an error or audit metadata.
  4. **Liveness shortcut:** `POST /kyc/sandbox-approve` marks only the liveness step passed (reference `sandbox`) and is audited as `kyc_sandbox_approved`. The route exists only when `KYC_SANDBOX_APPROVE=true`, and the config **refuses to start** with it on unless `MONNIFY_BASE_URL` has a host containing `sandbox`. Approval still needs the real identity step to have passed, enforced by `kyc.Overall` and the database check on `kyc_profiles`.
  5. **Bytid's webhook and status polling are refused** until their bodies and signature scheme have been seen.
- **Why:** the demo must reach "approved" through the real gate (FR-04: identity plus liveness), but Bytid's liveness sandbox has never been exercised, and a demo that depends on an unproven integration can fail on the day. A shortcut that is audited, off by default, and impossible to enable against a production provider keeps the gate real and the demo reliable. Name matching makes a BVN lookup mean "this number belongs to this person", not only "this number exists".
- **Refused:** trusting `status: verified` alone (any valid BVN would pass); storing the BVN in plain text, or in `kyc_profiles` where it would be copied by every status read; approving or rejecting on a vendor outage; a shortcut that sets the whole status, or that can be switched on at runtime.
- **Requirement:** PRD FR-04 and FR-05 (identity plus liveness, statuses), FR-26 (no PII in logs, encrypted identifiers); MASTER_PLAN Phase 7b and 7c ("kyc.bvn:<user id>").
- **Assumptions to confirm:** Bytid's reply for a name mismatch is a 200 with `verified` and a false name match, or a non-`verified` status (both fail here); its not-found reply is 404 or status `not_found`; registered names usually equal the BVN names (a user registered as "Ada" with a BVN of "Adaeze" fails and must re-register or contact support; there is no appeal flow); NIN is not supported yet.
- **Not built yet:** the real liveness session and webhook mapping, NIN, a re-verification flow, and an admin override.

## ADR-021: One reserved account per user, referenced by the user id, created through Monnify
- **Decision:**
  1. **`internal/salaryacct`** owns the use case and has no database or HTTP code. `Create` runs the access gate (`RequireDisbursement(CreateSalaryAcct)`: signed in, email verified, KYC approved), returns the user's existing account if there is one (no provider call), otherwise loads the encrypted BVN from the vault, decrypts it with the user-bound context, reads the registered name and email, asks the provider for an account, stores it, and audits `salary_account_created` (no number in the event).
  2. **The account reference sent to Monnify is the user id.** The pay-in webhook already treats the product reference as the user id, so the credit finds its owner with no extra lookup table, and a repeated request asks for the same account instead of a new one.
  3. **`monnify.Client.Reserve`** calls `POST /api/v2/bank-transfer/reserved-accounts` with `getAllAvailableBanks: true`, and keeps one account: Moniepoint (`50515`) when offered, otherwise the first with a ten-digit number. If the create does not give a usable account, it **looks the reference up** (`GET /api/v2/bank-transfer/reserved-accounts/{reference}`) and returns that account if one exists. Otherwise failures are split into final (`ErrRejected`: other 4xx) and retryable (`ErrUnavailable`: no connection, 401, 408, 429, 5xx, unreadable reply, reply without a usable account). Errors carry the HTTP status and Monnify's response code only, never its free-text message, the BVN, the email or the name.
  4. **`salary_accounts`** (migration 00010): one row per user (primary key = user id), the account number must be ten digits, `(bank_code, account_number)` is unique so one bank account can never belong to two users, and rows cannot be deleted. `Save` is `INSERT ... ON CONFLICT DO NOTHING` followed by a read, so two requests that race both get the stored account, and only the one that inserted writes the audit event.
  5. **Endpoints:** `POST /salary-account` (201 when created, 200 when it already existed), `GET /salary-account` (404 until created). The user comes from the session only; the body is not read. Routes exist only when `MONNIFY_CONTRACT_CODE` is set.
  6. **Saving a salary account also opens the user's `salary` and `in_flight` ledger accounts**, in the same transaction (`INSERT ... ON CONFLICT DO NOTHING`), and migration 00011 gives them to users who already had a salary account. A pay-in is booked to the salary account and fails as "unknown account" without it; nothing else in the app created these accounts, and the integration tests only passed because they created them by hand.
  7. `access.NextStep` for an approved user is now "create your salary account" (it used to fall through to a message about verifying identity).
- **Why:** the BVN is held encrypted so the account can be reserved later without asking the user again, and the gate keeps unverified users from getting a number that can receive money. Using the user id as the reference and looking it up after a failed create makes the call safe to repeat after a timeout, which matters because the reply can be lost after Monnify has already created the account.
- **Refused:** creating the account at registration (before KYC, and the BVN is not known yet); a reference that is not the user id; trusting a failed create to mean "nothing exists"; returning Monnify's message text to users or logs; several accounts per user in this version.
- **Requirement:** PRD FR-01 to FR-08 (onboarding, KYC and salary account), FR-26 (no personal data in logs); MASTER_PLAN Phase 9c.
- **Assumptions to confirm against the live sandbox:** a repeated reference returns an error or the same account (the docs do not say, the lookup covers both); the sandbox returns the account list in `responseBody.accounts` with `bankCode`, `bankName`, `accountNumber`, `accountName` (taken from the documentation sample); the contract code in use allows reserved accounts; Monnify accepts the user's registered name as `accountName`.
- **Not built yet:** closing or replacing an account, restricting payment sources, per-account limits, and an admin view.

## ADR-022: History is read straight from the credit and execution tables, newest first, with the remainder worked out per credit

- **Decision:**
  1. **`GET /history`** (session required) returns the user's salary credits newest first (`settled_at`, then id), each with its split execution and one entry per execution line. Paging is `limit` (1 to 100, default 20) and `offset`; the store is asked for `limit + 1` rows so `has_more` needs no count query. Bad values are a 400, not silently clamped.
  2. **`internal/history`** has no SQL or HTTP. `allocated_kobo` counts only `pending` and `successful` lines; `remainder_kobo` is the credit minus that, so failed, reversed and skipped lines show as money still in the salary account. A credit with no execution yet has status `awaiting_split` and an empty `lines` array.
  3. **Two queries** (`ListHistoryCredits`, `ListHistoryLines`). Lines are loaded for the page's executions in one query that filters by the credit's owner, so asking for another user's execution returns nothing. Rule, wallet and beneficiary names come from left joins; a destination that cannot be named stays visible with an empty name. Beneficiary names are shown, account numbers are not.
- **Why:** it answers "where did my salary go" (PRD FR-21 to FR-25) from the same rows the split wrote, with no second copy that could drift.
- **Refused:** a running balance column (the ledger is the only source of balances); counting failed lines as allocated; returning all rows with no paging.
- **Requirement:** PRD history and transparency requirements; MASTER_PLAN Phase 8.
- **Not built yet:** filters (type, status, destination, date), search, receipts, CSV/PDF statements, and a reversal destination view.

## ADR-023: Run Now splits a waiting credit through the normal split, recorded as manual; notifications are read-only here

- **Decision:**
  1. **`internal/runnow`**: `Preview` plans the oldest credit that has no execution (pure `allocation.Execute`, nothing recorded). `Confirm` takes the credit id the user saw, checks it is theirs and still unsplit, and calls the same `split.Service.Execute` with the `manual` trigger. The unique execution per credit is the shared lock with the webhook path: a race ends in `ErrAlreadyExecuted`, reported as "nothing to split".
  2. Both calls need `RequireDisbursement(RunNow)` (signed in, email verified, KYC approved). With no active rules Confirm refuses (409) so the credit's one execution is not used up. Confirm is audited as `run_now_confirmed`.
  3. **`internal/notifications`**: list (newest first, `unread` filter, paging, unread count) and mark one read, always scoped by the session user. The rows are written by the split and settlement code, unchanged.
- **Why:** FR-14 to FR-20 (Run Now, preview then confirm, manual source) with no second splitting path that could disagree with the automatic one.
- **Refused:** a Run Now that picks the credit itself at confirm time (the user might confirm a different amount than they previewed); running the split outside the unique-execution rule; marking notifications read by anyone but the owner.
- **Assumptions to confirm:** Run Now only covers whole unsplit credits, not "unallocated funds" left after skipped rules (one execution per credit, PRD FR-18).
- **Not built yet:** notification preferences, email for manual runs, a count-only unread endpoint.

## ADR-024: Profile and dashboard: the expected salary date is an estimate computed in Lagos time; the dashboard only reads

- **Decision:**
  1. **`user_profiles`** (migration 00012): one row per user with country (two letters), phone (E.164, enforced by a CHECK) and an optional expected salary day (1 to 31). `PUT /profile` needs a verified email and normalises Nigerian numbers to `+234...`; other countries must give E.164.
  2. **`profile.NextExpected`** is a pure function: this month's date if it is today or later, otherwise next month's, with a day past a month's end clamped to its last day (31 in February is 28 or 29). Dates are WAT calendar dates (a fixed UTC+1 zone; Nigeria has no daylight saving). It only feeds display; nothing in the split path reads it (PRD FR-08).
  3. **`GET /dashboard`** (`internal/dashboard`) reads through ports: KYC status, profile, salary account, ledger balances (salary account, all live wallets), the last five credits, unread count. `salary_awaited` is true only when this month's expected day has passed with no credit this month. `prompts` lists the next actions in a fixed order. Absent parts are `null`, not missing keys.
- **Why:** FR-03, FR-08, FR-21, FR-25. A client needs one call for the home screen, and every figure has to agree with the ledger.
- **Refused:** a scheduler that splits on the expected date (the PRD forbids it); storing balances on the profile or dashboard; local-time zone database lookups (a fixed zone is exact for Nigeria and avoids a tzdata dependency).
- **Assumptions to confirm:** other countries are accepted with any E.164 number (no per-country format table); the "this month" window for `salary_awaited` uses the last five credits only.
- **Not built yet:** profile edit confirmation for sensitive changes, account closure, per-country phone rules beyond Nigeria.

## ADR-025: Transactions are one derived list; receipts and statements read the same query

- **Decision:**
  1. **One query, three views.** `ListTransactions` unions the user's salary credits with their execution lines, so the list, a transaction's detail, its receipt and the statement all come from the same rows and cannot disagree. A skipped line is not a transaction (no money moved or was asked for); it stays visible in `/history`.
  2. **Ids and references.** A transaction id is `cr_<credit id>` or `ln_<line id>`. The reference is the provider's reference for a credit and the deterministic transfer reference (`ps_...`) for a line, so a user and support see the same value the provider sees. No new table: nothing here can drift from the ledger-backed split records.
  3. **Filters** are validated (type, status, date order); dates are Lagos calendar dates, both ends included, turned into a half-open time range. Search is literal: `%` and `_` are escaped before ILIKE.
  4. **Receipts** exist only for successful transactions (409 otherwise). **Statements** are CSV only, for at most 366 days and 5,000 rows, rows oldest first, with totals (received, allocated, pending) that equal the sums of the rows. Amounts are written in naira from integer kobo with integer arithmetic. Cells that start with `= + - @` are prefixed with `'` so a wallet named like a formula cannot run in a spreadsheet.
- **Why:** FR-22 and FR-23 (history with filters and search, details, receipts, statements that reconcile).
- **Refused:** a separate transactions table (a second copy to keep in step); floats for the naira column; unescaped search text; a statement without a size cap.
- **Assumptions to confirm:** a transaction's time is when the line completed (or was created while pending); wallet-to-salary movements and fees are not listed because they are not built; the receipt is JSON, not a PDF.
- **Not built yet:** PDF statements and receipts, fee lines, reversal rows as their own transactions (a reversed line shows as `reversed`).

## ADR-026: A missed-run sweep splits credits that had to wait

- **Decision:**
  1. **Why it exists.** A webhook records a credit but splits it only if the user is approved and has active rules (FR-06). Otherwise the credit waits unsplit. Without the sweep, the only way out is Run Now.
  2. **What it does.** Every minute it looks for credits with no execution, settled between 2 minutes and 14 days ago, whose owner is approved and has an active rule. For each it runs the same automatic split the webhook would have run (`split.Service.Execute`, trigger `automatic`), oldest first.
  3. **No new way to move money.** The one-execution-per-credit rule is the lock shared with the webhook and Run Now. If one of them wins a race the sweep gets `ErrAlreadyExecuted` and counts it as already split, not as a failure.
  4. **Fails closed.** The candidate query already requires approval and a rule, and the sweep checks both again in Go. An unreadable KYC status or rule list skips the user and is reported; it never splits. One failing credit does not stop the others.
  5. **Event-driven, not date-driven.** The split is still triggered by a confirmed salary. The sweep only finishes work for a salary that was already confirmed.
- **Why:** FR-06 (saved rules do not run without verification) combined with FR-18 (confirmed salary is split automatically): the second must happen once the first is satisfied.
- **Refused:** a sweep that splits credits older than 14 days (a user who adds rules months later would see old salary move without asking; Run Now covers it, with a preview); a sweep that skips the lock; splitting for users who are not approved.
- **Assumptions to confirm:** the 14-day window and the 2-minute minimum age; a credit that is waiting because the user has no rules is split automatically when they later create rules, with no extra confirmation.
- **Not built:** a notification saying "your waiting salary was split" beyond the normal split notification; per-user opt-out.

## ADR-027: The data export is read through the existing services and fails whole

- **Decision:**
  1. **Read-only composition.** `GET /me/export` calls the same services the API already uses (account, profile, verification status, salary account, wallets, beneficiaries, rules, transactions, notifications). It has no queries of its own, so it cannot show more than the user could already see, and it can only be asked about the signed-in user (the id comes from the session, never from the request).
  2. **Excluded on purpose.** Password hash, sessions and tokens, identity numbers and documents, full beneficiary account numbers (only the last four digits are kept), provider payloads and the internal ledger. The file lists these in `not_included`.
  3. **All or nothing.** If any source cannot be read the request fails (500, nothing leaked). A file that looks complete but is missing a section would mislead the user.
  4. **Bounded.** 5,000 transactions and 1,000 notifications, read in pages of 100, with explicit `*_truncated` flags. Nothing is dropped silently.
  5. **Audited.** `data_exported` is recorded with counts only (no contact data, which the audit log refuses by design). A failed audit write is logged and does not block the user's own data.
- **Why:** FR for data portability and privacy (user can obtain their own data) and the project rule that sensitive identifiers never leave the vault.
- **Refused:** a raw table dump (would include secrets and other users' references); exporting full account numbers; partial exports without a flag.
- **Assumptions to confirm:** the caps; JSON only (no CSV or PDF); no per-user rate limit yet (the global rate limit applies).
- **Not built:** account deletion, a scheduled or emailed export.

## ADR-028: A provider answer that contradicts a final line is acknowledged and raised, not retried

- **Decision:**
  1. **What counts.** A disbursement webhook whose outcome contradicts the line's final status (for example `SUCCESSFUL_DISBURSEMENT` after the line failed and the salary was handed back, or `FAILED_DISBURSEMENT` after a reversal).
  2. **What happens.** In the event's own transaction: nothing is booked (the check runs before any posting), one `reconciliation_issues` row of kind `conflicting_outcome` is recorded for the transfer reference and line, and the inbox row is finished as `processed`. The webhook answers 200.
  3. **Why not an error.** Returning 500 rolled the event back, so the provider retried a message whose answer can never change, and nothing told a person. The outbox worker and the reconciliation sweep already treated the same contradiction as a permanent, reportable condition; the webhook path now matches them (same kind and reference, so one issue however it is found).
  4. **The books keep the history.** If the provider says it paid after we refunded the salary, the refund stands and a person decides. The system never reverses a refund by itself.
- **Refused:** retrying until the provider stops; marking the inbox row `failed` (it is final and a retry changes nothing); posting a compensating journal automatically.
- **Not built:** a way to read or resolve issues (no admin area yet). Until then the rows are readable in the database only.

## ADR-029: Run Now can split the salary balance that earlier splits left behind

- **Decision:**
  1. **The gap.** Run Now only handled a credit with no execution. After a credit was split once, a leftover remainder or the refund of a failed transfer could never be split again, though FR-18 says Run Now evaluates eligible, unallocated salary funds currently available.
  2. **Order.** A credit that is still waiting is always split first, with percentages of that payment. Only when none waits does Run Now offer the salary account balance (`source: balance`).
  3. **A balance run is a re-offered credit.** It writes a `salary_credits` row (provider `paysplit`, reference `balance:<uuid>`, amount = the balance) and no pay-in journal, because the money is already in the salary account. The ordinary split runs on that row, so the one-execution-per-credit rule, line keys, transfer references, settlement, history and receipts all work unchanged. Every run has its own funds record (traceable, FR-18 and section 9.4).
  4. **Not income.** The salary-received rows of `/transactions` and the last-salary figure leave `paysplit` credits out, so a balance run never counts as salary.
  5. **Percentages** are of the amount being split (the balance), as the user sees in the preview.
  6. **No double allocation.** Confirm sends the amount the user reviewed. In one transaction the run takes a per-user advisory lock, checks that no credit waits, reads the salary balance from the ledger and compares it. A different balance means nothing is done and a 409 asks the user to review again. Two confirmations at once split the money once (test `TestConcurrentBalanceRunsAllocateTheMoneyOnce`; without the lock 2 to 4 of 4 succeed).
- **Refused:** an automatic sweep of leftover balance (v1 excludes remainder auto-sweep; the user chooses); splitting the balance while a credit waits; splitting by the previewed lines instead of re-checking funds.
- **Assumption to confirm:** the whole salary balance is eligible. A user who keeps money in the salary account on purpose can decline at the preview.
- **Not built:** choosing a part of the balance; a salary-account-to-wallet transfer (FR-11) is a separate feature.

## ADR-030: A beneficiary's account name comes from the bank, never from the client

- **Decision:**
  1. **Source of the name.** Creating a beneficiary, or changing its bank or account number, calls the provider's name enquiry (Monnify `GET /api/v2/disbursements/account/validate`; the v1 path was deprecated, see ADR-033). The name it returns, with spaces collapsed, is the only value stored as `account_name`. A name in the request body is dropped.
  2. **Port.** `payment.AccountResolver.ResolveAccount`, implemented by the Monnify client. `catalog.Service.Names` is required; without it nothing is saved.
  3. **Two kinds of failure.** `payment.ErrAccountNotFound` (Monnify answered 400, 404 or 422 to a request it understood) becomes a 422 on `account_number`. Every other failure (timeout, 401, 429, 5xx, unreadable or mismatched answer, no name) is `catalog.ErrNameEnquiryUnavailable`, a 503 with `Retry-After`, and nothing is saved. An outage is never reported as "no such account".
  4. **No network call inside a transaction.** Update reads and authorises, asks the bank, then writes in a second transaction that re-checks ownership.
  5. **Bank change needs the number.** The stored number is never sent back to the client, so changing only the bank code is refused with an `account_number` error.
  6. **Pending transfers.** Changing the account is refused (409) while a transfer to the beneficiary is in progress, so a payout in flight cannot be pointed somewhere else. Renaming and narration edits stay allowed.
- **Why:** a transfer pays whatever name is stored (FR-10: name from a fresh enquiry). A client-supplied name let anyone save an invented bank code, number and name that only failed at payout time.
- **Refused:** trusting the client's name and checking it later; saving when the enquiry fails and verifying lazily; comparing the client's name to the bank's (it would still store client input).
- **Assumptions to confirm:** Monnify's validate endpoint is available in the sandbox and live account. Its response shape and 4xx behaviour come from Monnify's published documentation and a fake server, not from a live call (that is fix 7).
- **Not built:** re-checking existing beneficiaries; matching the bank name to the bank code (`bank_name` is still a label from the client).

## ADR-031: NIN, one number per account, and transfer limits for approved users

- **Decision:**
  1. **NIN.** `POST /kyc/identity` takes exactly one of `bvn` or `nin` (both or neither is 422). The Bytid adapter calls `/identity/nin` for a NIN with the same body and the same pass rule (verified and both names match). The stored type travels with the encrypted number, so the salary account is created with `nin` (Monnify takes a BVN, a NIN or both) when that is what was verified.
  2. **Outage is not a rejection.** Bytid documents `status: failed` as "the registry was unreachable, not charged". The adapter used to read it as a failed check and would have rejected the user. It is now `kyc.ErrUnavailable` (503, status unchanged).
  3. **One number, one account.** `kyc_identifiers.id_hash` holds `HMAC-SHA256(derived key, "kyc.id-index:<type>" || number)` (`secret.Cipher.Blind`), with a partial unique index on `(id_type, id_hash)`. The number stays encrypted; the hash only answers "seen before?". The key is derived from `FIELD_ENCRYPTION_KEY`, so a leaked table cannot be brute-forced over the 11-digit space without the key.
  4. **Order of checks.** The vendor is asked first. Only a number that passes with matching names reaches the duplicate check, so the endpoint is no lookup service for random numbers. A duplicate is `ErrIdentifierInUse` (422 on `id_number`, same words whoever holds it), is audited as `kyc_result_recorded` with `check: duplicate`, records no step, and stores nothing. The unique index is the final word when two requests race.
  5. **Limits.** Approved users may send at most `MAX_TRANSFER_KOBO` (default ₦1,000,000) per beneficiary transfer and `MAX_DAILY_TRANSFER_KOBO` (default ₦5,000,000) to beneficiaries in 24 hours; `0` turns one off. Wallet allocations are inside PaySplit and are not limited. The pure engine (`allocation.ExecuteWithLimits`) skips a beneficiary line whole when it would pass a limit, like a shortfall, and later rules still run; short funds are decided first.
  6. **What counts toward the day.** Beneficiary lines created in the last 24 hours that are `pending` or `successful`, read inside the split transaction on the database clock. Failed, reversed and skipped lines gave the money back or never took it. The user lock (`LockUser`, the same lock balance runs use) is taken first, so salaries of one user landing together cannot both see the same room.
  7. **Stored shape.** A limit skip reuses the status `skipped_insufficient_funds`, with `available_kobo` set to the room the limit left. The user is told it was the limit: the notification title and body and the email carry the reason.
- **Why:** PRD asks for BVN or NIN and tiers for verified users; the evaluation found neither, nor any guard against one person opening many accounts.
- **Refused:** storing the number in plain text to compare it; a hash without a key; checking duplicates before asking the vendor; rejecting on `failed`; limiting wallets.
- **Not built:** (a) a separate stored line status for a limit skip (the reason is in the message, not in the row; a later migration can add it); (b) hashes for identifiers saved before migration 00013 (they are not covered, and cannot be back-filled without the plaintext); (c) the same person using their BVN on one account and their NIN on another (the two numbers are not linked without the vendor's record); (d) real liveness: Bytid's liveness sandbox is unproven, so the audited sandbox shortcut stays and the README says so; (e) limits that differ per user or per tier above "approved".
- **Assumptions to confirm:** the default amounts; Bytid's NIN endpoint (taken from its published docs, not run live); Monnify's `nin` field on reserved accounts (taken from its V2 docs).

## ADR-032: Edge protections: rate limits, CORS and a cross-site write check

- **Decision:**
  1. **Where.** `httpapi.Edge` wraps the router, so everything below applies to all routes and a 429 or 403 still carries the CORS headers. The zero value changes nothing, which keeps every older handler test as it was.
  2. **Rate limit.** A token bucket per client and per class, in process memory. General: `RATE_LIMIT_PER_MIN` (default 120). Strict: `AUTH_RATE_LIMIT_PER_MIN` (default 10) for `POST /auth/*` except logout, `POST /kyc/*` and `POST /salary-account`, the calls that guess passwords and tokens, send email, or cost a paid lookup. `0` turns one off. `/health` and `/webhooks/*` are never limited (the platform polls the first; the second is signed and Monnify retries on failure). The answer is 429 `rate_limited` with `Retry-After`.
  3. **Who the client is.** The socket address, unless `TRUST_PROXY_HOPS=n` is set: then the entry n places from the right of `X-Forwarded-For`. The left of that header is written by the client and is never read. IPv6 clients are grouped by `/64`, since one customer holds a whole `/64`.
  4. **Memory.** Idle buckets are dropped after 10 minutes. At 100,000 buckets with none idle the table is reset (everyone briefly gets a fresh bucket) rather than grown without bound or made to refuse users.
  5. **CORS.** `ALLOWED_ORIGINS` is an exact-match list (scheme and host, no path, no `*`). A listed origin gets the origin echoed back, `Access-Control-Allow-Credentials: true`, `Vary: Origin`, and a 204 preflight for `GET, POST, PUT, PATCH, DELETE` and `Content-Type`. An unlisted origin gets no CORS headers.
  6. **Cross-site writes.** Whatever the list says, a non-read request that carries an `Origin` that is neither listed nor the API's own host is refused with 403 `origin_not_allowed`. Requests with no `Origin` (curl, server to server) are untouched. This is the second guard behind `SameSite=Lax` on the session cookie.
- **Why:** the evaluation found no rate limit at all (password and token guessing, mail and paid KYC calls unmetered) and no CORS, so no browser app could work.
- **Refused:** trusting the first `X-Forwarded-For` entry (Render appends to what the client sent, so it can be forged); limiting by user id before login (it does not stop guessing); a database-backed limiter (a write on every request, for a single instance); `Access-Control-Allow-Origin: *` (cannot be combined with cookies).
- **Not built:** (a) a limit shared across several instances; the counters live in one process, so with N instances the real limit is N times higher, and a restart resets them; (b) per-account lockout after repeated failed logins; (c) a cookie that works for every frontend: the cookie is `SameSite=Lax`, so a web app must share a site with the API. `COOKIE_SAMESITE=none` (needs `COOKIE_SECURE` and `ALLOWED_ORIGINS`) sends `SameSite=None` for a different-site app; the cross-site write check is then the only guard against a foreign page posting with the cookie, and it relies on the browser sending `Origin` on cross-site writes, which current browsers do.
- **Assumptions to confirm:** how many proxies Render puts in front of the service (see `docs/DEPLOYMENT.md`; the setting is chosen by checking the log, not assumed); the default numbers.

## ADR-033: What a name-enquiry failure may tell a customer

- **Decision:** `ResolveAccount` says "no such account" (`ErrAccountNotFound`) only for the answer the real sandbox gave for a wrong number: a 4xx, not successful, whose message says "invalid account" (seen: HTTP 404, code `99`, "Invalid account details supplied"). Everything else is "name check unavailable" (503, retry) and nothing is saved: code 99 on its own, a 404 with no such message, a reply with no code, a 5xx, a timeout.
- **Why:** Monnify documents code `99` as "an unexpected error", and the first live check returned 422/99 for a good account: that was Monnify saying the v1 path is deprecated ("migrate to /api/v2/disbursements/account/validate"). A 404 can also mean a wrong path. Telling a customer their account does not exist, when Monnify failed or our path is wrong, would reject valid beneficiaries with a misleading message.
- **Found by the live runs (2026-12-18):** the client now calls v2 (same two query parameters; reply has `accountNumber`, `accountName`, `bankCode`, `bankName`); a good account resolved (`0068687503`, bank `232`) and a made-up one answered as above.
- **Refused:** treating every 4xx as "not found" (the first version); trusting the code alone.
- **Cost of matching on the message:** if Monnify rewords it, a typo shows "name check unavailable" instead of "no such account". That is the safe direction, and `make live` shows the wording on every run.
- **Open:** how Monnify answers an unknown bank code is not known; it falls under "unavailable".

## ADR-034: A skipped line records why (reason column, status unchanged)

- **Decision:** `execution_lines.skip_reason` (migration 00014) holds `insufficient_funds` or `transfer_limit` on a skipped line, set when the line is created. The status stays `skipped_insufficient_funds`. `GET /history` shows it as `skip_reason`. A skipped line saved before the migration has NULL, which reads as `insufficient_funds`. A CHECK allows a reason only on a skipped line.
- **Why:** the evaluation found limit skips stored under a funds-shortfall status, with the real reason only in the notification (ADR-031 listed this as not built). The status is a final state read by the state machine, the guard triggers, the sweeps and every statement; a new status would touch all of them. A reason column keeps those untouched and puts the truth in the record.
- **Refused:** a new status `skipped_transfer_limit` (changes the guard triggers, the CHECKs and every reader); parsing the notification text.
- **Not built:** the reason in the CSV statement and the receipt (skipped lines are not in the transaction list); a backfill (lines are never updated, and a legacy skip was always a shortfall).

## ADR-035: HePaid as the payment rail (Monnify stays selectable until HePaid is proven)

- **Decision:**
  1. **Why switch.** Monnify's sandbox holds every payout at `PENDING_AUTHORIZATION` until a person enters an emailed OTP, so a split can never be seen to finish. HePaid's test server (checked live, 2026-12-19) sends a ₦100 payout to `Succeeded` in about 1.4 s with no OTP, resolves names, and reserves salary accounts.
  2. **Ports only.** `internal/platform/hepaid` implements `payment.Provider`, `payment.AccountResolver`, `salaryacct.Provider` and `webhook.Parser`. Nothing in the core changed shape. `cmd/api/provider.go` is the only place that picks a rail, from `PAYMENT_PROVIDER` (`monnify` default until the switch is complete, or `hepaid`). Only the chosen provider's variables are required, and only its webhook route exists.
  3. **Idempotency.** HePaid stores a 4xx answer under an `Idempotency-Key` and replays it, so a fixed key would make one `insufficient_balance` permanent. Every write therefore carries a fresh key. Duplicate payments are stopped by the unique `reference` (our deterministic `ps_…`, refused as 409 `duplicate_reference`, then answered from `GET /transfers/{reference}`) and by the reconcile-before-retry rule, which is unchanged.
  4. **What counts as "rejected".** `payment.ErrRejected` only for HTTP 400 `validation_failed` or a request our own checks stop. A 422 `insufficient_balance`, `product_disabled` or `transfers_not_available`, a 401/403/429/5xx, a timeout, an idempotency conflict and an unreadable answer are plain errors, so the line is retried and never released while money may have moved. `not_found` (404) is the only "never sent".
  5. **Name enquiry.** "No such account" only for 422 `invalid_recipient`; anything else is "unavailable". The echoed account number and bank code must match the request.
  6. **Webhooks.** Signature is HMAC-SHA256 over `"<t>.<raw body>"` keyed with the whole `whsec_…` secret, compared in constant time. Unlike Monnify, HePaid signs a timestamp, so we reject anything outside `HEPAID_WEBHOOK_TOLERANCE` (default 5 m; HePaid signs each retry afresh, so late retries still pass). `HEPAID_WEBHOOK_SECRET_PREVIOUS` is accepted during a rotation. The event id is the body's `id`. An event whose `mode` is not the key's mode is recorded and ignored, so a test server can never credit from a live event or the reverse. A pay-in must be `Succeeded`, through a virtual account, in NGN, with an integer positive `amountPaid`.
  7. **Live money is opt-in.** A live HePaid key or a non-sandbox Monnify address stops start-up unless `ALLOW_LIVE_PAYMENTS=yes`. `KYC_SANDBOX_APPROVE` is allowed only in test mode. Live probes refuse any key but `hp_test_sk_…`.
  8. **Database.** Migration 00015 lets `hepaid` into `webhook_inbox.provider` and `salary_accounts.provider`. Salary accounts record the provider that made them.
- **Why:** the PRD does not name a provider, and the demo must show a transfer completing.
- **Refused:** a fixed idempotency key; treating 422 as rejected (it covers an empty balance); a second adapter hidden behind an `if` in the Monnify package; building Monnify's OTP step.
- **Not yet built (next patches):** deleting Monnify (done in ADR-038). Fees are ADR-036 and the deposit simulator is ADR-037.
- **Found by the first live run (2026-12-19):** name enquiry, a salary account (a repeated reference returned the same account) and a ₦100 transfer to `successful` all passed with the adapter. HePaid's console was not available (no account creation), so no webhook secret exists yet; the server runs with a secret we generate, and transfers settle through the reconciliation sweep (`RECONCILE_MIN_AGE`, `RECONCILE_INTERVAL`: 10 s and 15 s for HePaid, 5 m and 5 m for Monnify).
- **Assumptions to confirm with real runs:** that the body `id` equals the `HePaid-Event-Id` header and is stable across retries; the shape of a failed and a reversed payout; why a salary account's `accountName` came back as "Pay"; that a repeated transfer reference answers 409 `duplicate_reference`. `make live-hepaid` logs the last one.

## ADR-036: PaySplit bears the provider fee, booked as its own expense

- **Decision:**
  1. **Who pays.** The PRD is silent on who bears provider fees. It requires only that fees be visible (FR-11, FR-22, FR-23 and the open decision "Transaction limits and fees" in section 14). PaySplit bears them: a user is credited exactly what the employer paid (`amountPaid`).
  2. **Books.** Migration 00016 adds one platform account, `provider_fees` (kind of expense: it increases on debit, `normal = 'expense'`, no user). A pay-in with a fee posts two journals in the same transaction: `pay_in` (debit `psp_clearing`, credit the user's salary, for `amountPaid`, unchanged) and `provider_fee` (debit `provider_fees`, credit `psp_clearing`, for the fee), referenced `fee:<provider>:<transaction reference>`. `psp_clearing` therefore equals what the provider really holds for us: amount less fee. A replay or the same payment under a new event id books neither journal twice (the credit's unique provider reference stops it first).
  3. **Parsing.** The fee comes from `transaction.fee` as whole kobo. A fee that is missing is zero. A fee that is negative, fractional or not below the amount makes the event malformed (400), so a bad fee can never credit a user.
  4. **Payout fees.** HePaid charges a transfer fee on top of the amount and keeps it on a reversal. The test server charged 0 on a ₦100 transfer, and `payment.TransferStatus` does not carry a fee. Booking it needs the fee at settlement and a decision for reversals; it is not built.
- **Why:** the fee is a cost of PaySplit's rail, not a deduction the user agreed to, and the evaluation's rule that the ledger must tie to the provider's balance holds only if the fee is booked.
- **Refused:** deducting the fee from the user's credit (it changes what an employer's payment means and breaks FR-11's "amount received"); booking the fee inside the `pay_in` journal (a three-line journal hides the expense and changes a journal the earlier tests pin); a float or a percentage guess when `fee` is absent.
- **Not built:** (a) the payout fee (see 4); (b) showing the fee to the user (FR-22 and FR-23 are about transfer fees); (c) a report of fees paid.
- **Assumptions to confirm with real runs:** that `amountPaid` is what the payer sent and that HePaid credits our wallet `amountPaid` less `fee` (the docs say "amount less fee"); whether `transaction.fee` is ever fractional (then every such event would be refused as malformed, which is the safe direction).

## ADR-037: A signed, simulated deposit, because HePaid's test server cannot make one

- **Decision:**
  1. **The gap.** HePaid documents no way to send money into a virtual account in test mode, and without a deposit nothing can be split. Without one the demo would show a payout but never a salary arriving.
  2. **The tool.** `make simulate-deposit USER_ID=<id> AMOUNT=600000 [FEE=0]` (`cmd/simulate-deposit`) builds the `virtual_account.credited` event HePaid documents, signs it with `HEPAID_WEBHOOK_SECRET`, and posts it to `SIMULATE_TARGET_URL/webhooks/hepaid`. The server verifies the signature and processes it like any event, so the credit, the fee journal, eligibility and the split all run for real. Only the arrival of money at a bank is simulated. The payout to the beneficiary is a real call to HePaid's test server.
  3. **No new door.** It is a command-line tool, not an endpoint. The server gained no route and no switch; whoever holds the webhook secret can already do this, which is the trust model of every signed webhook. The secret is one we generate while HePaid's console is unavailable (see ADR-035).
  4. **Guards.** The tool refuses to run if `HEPAID_SECRET_KEY` is set and is not a test secret key. Every event it makes has an id starting `sim_`, a transaction reference starting `SIM-`, and `mode` Test. A server with a live key records and ignores such an event, and a server ignores any event whose mode is not its own. The prefix makes simulated credits recognisable in the inbox.
  5. **Honesty about it.** The README and the demo say the deposit leg is simulated and the payout leg is real.
- **Refused:** an admin HTTP endpoint that credits a user (it would be a way to create money in production; PRD FR-32's admin pay-in is a separate decision); skipping signature checks in test mode; writing the credit straight to the database (it would bypass the code under test).
- **Not built:** simulating a failed or reversed payout (real ones can be provoked only on HePaid's side).

## ADR-038: Monnify is removed; HePaid is the only provider

- **Decision:**
  1. **One provider.** `internal/platform/monnify`, `scripts/simulate-payin.sh`, the `make live` target, every `MONNIFY_*` variable and `PAYMENT_PROVIDER` are deleted. `cmd/api/provider.go` builds the HePaid rail and nothing else. The ports (`payment.Provider`, `payment.AccountResolver`, `salaryacct.Provider`, `webhook.Parser`) stay, so a later provider is a new adapter, not a rewrite.
  2. **Config.** `HEPAID_BASE_URL`, `HEPAID_SECRET_KEY` and `HEPAID_WEBHOOK_SECRET` are required. The reconciliation sweep defaults to 10s and 15s. `KYC_SANDBOX_APPROVE` is allowed only with a test key, and a live key still needs `ALLOW_LIVE_PAYMENTS=yes`.
  3. **Webhook route.** Only `POST /webhooks/hepaid` exists, reading `HePaid-Signature`. `/webhooks/monnify` is a 404.
  4. **History is kept.** Migration 00015 and the older `monnify` values in the `provider` CHECK constraints stay, and so does the reconcile query for reversal events recorded under `monnify`, because rows written before this change must remain valid and readable. No migration rewrites them. The older ADRs are left as written; they record what was true then.
  5. **Tests.** The webhook, Postgres and HTTP tests now build HePaid-shaped, signed events through `internal/testutil/hepaidevent`, so they test the format the server really receives.
  6. **Bad ids.** A path id that is not a uuid (`/rules/null`) used to reach Postgres and come back as a 500. Postgres's `invalid_text_representation` is now the same answer as no row: 404 `not_found`.
  7. **Demo helper.** `make simulate-deposit` takes an optional `KEY=` so the same deposit can be sent twice to show a replay changes nothing.
- **Why:** the user chose to replace Monnify, not to run two providers; a second provider behind a switch is code and configuration that nothing exercises.
- **Refused:** keeping Monnify "selectable" (dead code that rots); deleting the `monnify` values from the database constraints (it would fail on, or silently orphan, existing rows).
- **Not built:** a data migration of old `monnify` rows; Monnify's OTP step.

## ADR-039: Hardening — headers, attempt limits that cannot lock a person out, and ledger guards

- **Decision:**
  1. **Headers on every answer.** One wrapper outside the router *and* outside the edge sets `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`, `Referrer-Policy: no-referrer`, a `Permissions-Policy` that grants nothing, and `Cache-Control: no-store`. A 403 or 429 from the edge carries them too. The API serves only JSON, so "nothing is allowed" is the honest policy.
  2. **HSTS only over https, and without `includeSubDomains`.** `Strict-Transport-Security: max-age=31536000` is sent when the request arrived over TLS (`r.TLS`, or `X-Forwarded-Proto: https` from Render's proxy). A plain-http local run is never bound, which would otherwise make `http://localhost:8080` unreachable for a year. Trusting that header decides nothing else, and a client that forges it binds only itself. `includeSubDomains` is left off on purpose (ADR-040): it would pin every subdomain of whatever apex the service ends up on, including ones this service knows nothing about, for a year, and it cannot be taken back quickly.
  3. **Attempt limits are per address *and* per client.** Sign-in, registration, resend and password-reset attempts were counted per email address alone, so anybody who knew an address could spend its whole budget and leave its owner unable to sign in or to reset their password — a lockout anyone could trigger. The key is now the address and the client together (`identity.WithClient`, set by httpapi from the same client key the rate limiter uses, an IPv6 /64 grouped as one). One attacker exhausts only their own bucket; the owner's client is untouched. Like the rate limits, this is only as good as `TRUST_PROXY_HOPS`: unset behind Render, every caller looks like the proxy and the protection is lost. The start-up log already warns when requests arrive through a proxy and nothing is trusted.
  4. **The trade-off, stated plainly.** Capping guesses per *account* and never locking the owner out are not both possible: a cap must refuse something, and refusing a correct password is the lockout. PaySplit chooses never to lock the owner out. A spread-out attack from many clients is met by argon2id's cost, the per-client limit at the edge (`AUTH_RATE_LIMIT_PER_MIN`, 10 a minute by default) and the audit trail, which records every failed sign-in. Alerting on a burst is **not built**.
  5. **A posting may only join an open journal.** The ledger was already insert-only and every journal had to balance, but a *balanced pair* could still be added to a journal committed long ago: the deferred check recomputes the journal and still finds zero. Migration 00017 refuses a posting whose journal was not created in the same transaction (`journals.created_at <> transaction_timestamp()`).
  6. **An account held for a person may not be overdrawn.** Migration 00017 also refuses, at commit, a negative balance on any account with a `user_id` and `normal = 'liability'` (salary, wallet, in_flight). That would mean the person owes PaySplit money, which no flow produces; it could only be a bug in the split, a reversal or Run Now. Deferred, so a transaction may take money out and put it back. The platform's own accounts are exempt: `psp_clearing` swings both ways by design and `provider_fees` only rises.
  7. **CI gates.** A second job runs `go mod verify`, `govulncheck` and `make secret-scan`. Dependabot opens weekly pull requests for Go modules and for the actions themselves. `gosec` is not wired in (ADR-040).
  8. **The secret scan is narrow on purpose.** `scripts/secret-scan.sh` looks for a committed `.env`, a live HePaid key, private-key blocks, and cloud tokens, plus a real value assigned to one of the variables that must stay out of the repository. It is not a general scanner: the tests and `.env.example` hold obviously fake values on purpose, and a scanner that cries about those gets switched off. The live-key pattern skips `*_test.go`, where the live shape is named to prove the guards that refuse it.
  9. **`KYC_SANDBOX_APPROVE` is out of the blueprint.** It was `value: "true"` in `render.yaml`, so deleting it in the dashboard would come back on the next deploy. It is now a comment: set it by hand for a sandbox demo, delete it afterwards.
- **Why:** the evaluation scored security 5/10, and a service that moves salaries is judged on exactly these. Each item above closes something that was either a real hole (the lockout, the journal append) or a missing seatbelt.
- **Refused:** `gitleaks` (its action needs a licence key for organisations, and a homegrown narrow scan is honest about what it does); a blanket non-negative check on every ledger account (clearing legitimately goes either way); a per-account guess cap (see 4); `Cross-Origin-Resource-Policy`, which would fight the CORS the deployment can be configured with.
- **Already in place, so not changed:** every session is revoked on a password reset, and a confirmation email is queued in the same transaction.
- **Not built (next patch):** asking for the password again before a sensitive change (editing a beneficiary, changing the password while signed in); telling a user about a new sign-in; error reporting with PII scrubbing and a log-redaction test.

## ADR-040: Three of ADR-039's guards traded for smaller ones

Reviewing ADR-039 against the rule that a security change must not leave the
codebase worse off than before it, three of its parts cost more than they bought.

- **Decision:**
  1. **A posting belongs to the journal it was written with.** 00017 compared the journal's `created_at` with `transaction_timestamp()`. That also refuses a restore: `pg_dump` carries the original timestamps and row triggers fire during `COPY`, so loading a backup into a fresh database failed until somebody knew to run `ALTER TABLE postings DISABLE TRIGGER USER` first — a trap that springs during an outage, which is the worst moment to meet it. Migration 00018 compares the posting's own `created_at` with its journal's instead. Both default to `now()`, the transaction's start, so postings written with their journal match and a restore matches too, while a posting added to a settled journal gets `now()` and cannot match that journal's older timestamp. The hole ADR-039 closed stays closed; the backup works again.
  2. **HSTS without `includeSubDomains`.** On `onrender.com` the directive does nothing. On the apex this will eventually run under it pins every subdomain to https in every visitor's browser for a year, including subdomains the API knows nothing about, and undoing it means serving `max-age=0` for a year. The protection that matters for a single API hostname is the same without it.
  3. **gosec is not wired in.** `securego/gosec@master` is the project's own recommendation, but `@master` is a floating reference to a third party that runs with read access to the repository, and Dependabot cannot pin it. Running it advisory meant nobody would read the output while the exposure was real: a security patch that adds an unpinned dependency whose findings are ignored is a net loss. Run `gosec` locally, triage what it says, and add it to CI pinned to a commit SHA when somebody will act on it.
- **Why:** each of these defended something narrow (an append that needs database write access, a subdomain nobody has yet, a lint nobody had read) at the cost of something broad (restoring a backup, an irreversible year-long commitment, an unpinned dependency).
- **Kept as they were:** the headers, the per-client attempt limits and the overdraw guard. Each of those closes a hole that is reachable over HTTP, and their trade-offs are bounded and reversible.
- **Refused:** a session-variable escape hatch on the posting trigger (it would let the application's own database role bypass the guard, which `DISABLE TRIGGER` does not); dropping the posting guard altogether (with 00018 it costs one primary-key lookup and breaks nothing).

## ADR-041: A changed beneficiary is reported to its owner, and the log is tested for leaks

Each part of this was weighed against leaving the code alone, and two of the
three things sec-2 set out to do are not worth their cost.

- **Decision:**
  1. **A changed bank detail emails the owner.** `UpdateBeneficiary` already checked ownership twice, ran name enquiry whenever the bank or number changed, and refused while a transfer to that beneficiary was in progress. What remained was that a stolen session could point a beneficiary at another account and nothing would say so. The update now queues a `beneficiary_changed` email **in the same transaction as the change**, so the two cannot come apart: no change without the warning, no warning without the change.
  2. **Only a real change.** The email goes out when the bank code, the last four digits or the name the bank returned differ from what was stored. Re-submitting the same number resolves the name again but changes nothing, and warns about nothing.
  3. **The payload carries no name.** The outbox is append-only and never cleared, so a message holds only the bank and the last four digits — both already stored in the clear — and never the beneficiary's name or the whole number. "GTBank ******3210" is enough for its owner to know which one and act.
  4. **Detection, not re-authentication.** Asking for the password again before the change would *prevent* the stolen-session case instead of reporting it. It was refused for now: a password on a PATCH is a new guessing surface that must be limited per user and per client or it rebuilds the lockout ADR-039 removed, it costs an argon2 verify on a 0.1-CPU instance, and it changes the endpoint's contract for every client. The email costs none of that. Prevention is the stronger control and belongs here once a web client exists that can ask for a password sensibly.
  5. **What the log may hold is now a test.** `internal/httpapi/redaction_test.go` drives registration, sign-in, password reset and the beneficiary endpoints with a password, a session cookie, a reset token, an email address, an account number and a BVN, and asserts none of them reaches the log. A second test asserts that whatever a lower layer puts in an error, the caller is told only `{"error":"internal"}` while the cause goes to the log, and that the session token goes to neither.
  6. **Where that test stops.** It covers what the handler itself controls: it holds the decoded body, the cookie and the path, and must add none of them to the log. It cannot defend against a lower layer embedding personal data in an error string, because the handler logs the error on purpose — losing the cause of a 500 is worse than the risk. That errors name no person stays a producers' discipline, with the adapters' own tests behind it.
- **Refused:** an error-reporting service such as Sentry. A payments service shipping stack traces and request context to a third party is a new way for personal data to leave, added by a patch meant to reduce risk, and scrubbing is a best-effort filter in front of it. Render already keeps stdout, the code already keeps values out of errors, and 5 above now tests the part that was only a convention. Also refused: a new-sign-in alert (until the sending domain is verified Resend delivers only to the account owner, so it would warn nobody, and "new" needs per-session client bookkeeping) and a signed-in password-change endpoint (it does not exist, so adding one creates surface rather than securing any; reset-by-email already works and already revokes every session).
- **Kept as it was:** the beneficiary flow itself. Ownership, name enquiry and the pending-transfer refusal were already right; nothing about them was rewritten to add the email.
- **Not built:** re-authentication (4), in-app notification of the same event (an attacker holding the session can read and dismiss it, so it adds code without adding a channel the owner alone has).

## ADR-042: A password may not be one that has already been breached

ADR-039 stopped counting sign-in attempts per email address, which removed a
lockout anybody could trigger but left the number of guesses against one account
bounded only by how many addresses an attacker has. That made password quality
load-bearing, and the policy at the time — ten characters, a letter and a digit —
accepted `password12`. This closes that.

- **Decision:**
  1. **Have I Been Pwned, by hash prefix.** Registration and password reset ask the public range API whether the password appears in the breach corpus. The password never leaves the process: only the first five hex characters of its SHA-1 are sent, the answer holds every suffix sharing that prefix, and the comparison happens here. `Add-Padding: true` makes every answer about the same size, so its length says nothing. No key and no account are needed. SHA-1 is what the API is keyed by, not a protection.
  2. **It fails open.** A timeout, a 429 or a bad answer lets the password through and is logged through `BreachLog`. Credential reuse is one risk; turning somebody else's outage into an inability to sign up or recover an account is another, and the second is worse. Three seconds is the whole budget.
  3. **An offline floor.** A password must use at least five different characters and must not hold six or more characters in order. Both are principled rather than a pattern list: the first refuses `aaaaaaaaaa1` and `abababab12` however they are arranged, the second refuses anything holding `abcdef` or `987654`. An earlier attempt refused only a password that *was* entirely one character or entirely a run, and a single trailing character defeated it — the tests caught that before it shipped.
  4. **Not your own name.** At registration a password must not contain the first name, the last name, or the part of the email address before the `@`, for any of those at least four characters long. Three-character names turn up inside ordinary words. It is not repeated at reset: a reset carries a token, not a person, and looking the person up to validate would mean reading them before the token has been consumed.
  5. **Order of work.** The attempt limit comes first, so registration cannot be used to make this call at will; the shape checks come next, so a password that is doomed anyway is never sent; the breach check is last, before the email address is looked at, so it leaks nothing about who already has an account.
  6. **`PASSWORD_BREACH_CHECK`** turns it off, and `HIBP_BASE_URL` points it elsewhere for tests. On by default.
- **Why this and not a bundled word list:** a local list of common passwords needs no network, but it catches only what is *common*, and the attack that matters is credential stuffing — a password breached at another service and reused here, which may be unique and still worthless. HIBP sees those; a top-100k list does not. A list typed from memory would also be a security control with no provenance.
- **Refused:** sending the full hash (the range API exists so that nobody has to); failing closed (2); checking on sign-in, which would tell an attacker that a guessed password is breached and slow every sign-in with a network call for no gain; a bundled word list as well as HIBP (the floor in 3 is cheaper and needs no data file); alerting on a burst of failed sign-ins — the audit trail records every one, and an alert needs a threshold, a query per failure and an email channel that until the sending domain is verified reaches only the Resend account owner; wiring `gosec` with a pinned commit SHA, which has to wait for somebody who will read its findings.
- **Trade-off accepted:** registration and reset now depend on a third party being reachable to be at their strongest, and are weaker while it is not. The dependency is one GET with a three-second timeout, no key, and no data about the person.

## ADR-043: Run Now confirms the plan the user reviewed, not whatever the rules say at confirm time

Run Now was already guarded against a changed amount: a balance run sends the
previewed `amount_kobo` and `ExecuteBalance` answers `ErrBalanceChanged` if the
salary balance moved. Nothing guarded the rules. Both paths read the active rules
again at confirm time, so a rule edited, paused or activated between the preview
and the confirm made the user approve one split and get another. A credit run was
not even checked against the amount.

- **Decision:**
  1. **`plan_hash` on the preview.** `Preview` returns a SHA-256 over the source (`credit` or `balance`), the credit id (empty for a balance run), the amount, the remainder and the status, and for every line the rule id, destination type and id, priority, and the requested, allocated and available amounts, status and reason the engine gave it. Names and labels are left out, so a rename does not invalidate a review.
  2. **Confirm sends it back.** `Confirm` and `ConfirmBalance` take the hash, read the active rules, run the same pure `allocation.Execute` the preview ran, and compare. Not equal, or empty: `runnow.ErrPlanChanged`, mapped to 409 `plan_changed`, nothing recorded, the credit's one execution unspent. The rules that were hashed are the rules handed to the split, so they cannot change between the check and the write.
  3. **Required.** A confirm with no `plan_hash` is 422 at the handler and never reaches the service. `credit_id` runs are bound too: a hash from another credit's preview does not match.
  4. **Existing guards stay.** `ErrBalanceChanged` still decides whether the salary balance equals the reviewed amount, inside the user lock; the hash cannot see the live balance. The unique execution per credit still stops a double run.
- **Why:** FR-18 says Run Now is preview then confirm. A confirm that does something other than what the preview showed is not a confirm.
- **Refused:** a version number or `updated_at` on the rule set (it needs a new column and a migration, and a no-op edit would still invalidate a review); re-reading the rules inside the split transaction and comparing there (the pure check above already compares the exact rules the split uses); keeping `plan_hash` optional for old clients (there is no client to break, and an optional guard is skipped by the one caller that matters).
- **Not covered:** transfer limits. The preview runs the engine without them, as it always did, so a limit that bites between the preview and the confirm still skips a line; the user is told in the notification and the history reason (ADR-034). A beneficiary's bank details are not in the hash either: an edit to them is emailed to the owner (ADR-041), and the rule still points at the same beneficiary.
- **Trade-off accepted:** a client written against the old contract gets a 422 until it sends the hash. The hash is not a secret or a signature; it only has to differ when the plan differs.

## ADR-044: Moving money from a wallet back to the salary account (FR-11)

FR-11 lets a user move money from a wallet to the salary account. The ledger
already had the journal (`ledger.WalletToSalary`), the KYC action and the audit
action; nothing used them, and nothing could make a repeated request safe.

- **Decision:**
  1. **An internal ledger movement.** One balanced journal, wallet to salary account, in one transaction. No provider call and no fee (`fee_kobo` is always 0), so there is no pending or failed state to show: a move is `successful` or refused. FR-11's "internal movement, not an external transfer" is the ledger event `wallet_to_salary`.
  2. **`POST /wallets/{id}/move-to-salary`, amount 1 kobo up to the wallet's balance.** KYC approval is required (FR-06). The overdraft trigger on user accounts stays the backstop; the service checks the balance first so the answer is 409 `insufficient_funds`, not a database error.
  3. **`Idempotency-Key` header, required.** The PRD says duplicate requests cannot move the same funds twice. A new insert-only table `wallet_movements` holds the key with `UNIQUE (user_id, idempotency_key)`, the wallet, the amount and the journal reference. The same key with the same wallet and amount answers 200 `replayed: true` with the first move; with another wallet or amount it is 409 `idempotency_key_reused`. Keys belong to a user.
  4. **Serialised with Run Now.** The move takes the same per-user advisory lock as a balance run, so a move and a split of the salary balance cannot interleave, and two moves cannot both pass the balance check. The journal reference is `wallet_to_salary:<user>:<key>`, a second guard against a double post.
  5. **History.** `wallet_to_salary` is a new transaction type in the flat list, filterable by wallet (the wallet is the row's `destination_id`, FR-22), with a receipt. A statement counts it under "Total moved back to salary account" and not under "allocated and transferred", so the totals still reconcile with the rows.
  6. **Audited, not notified.** A move writes an audit entry with the movement id and the amount; the wallet name is not in it. The user is the one who asked, so no notification is sent.
- **Why a table and not the journal reference alone:** the reference would stop a second post but cannot say "this is a repeat of that request" or notice the same key used for something else; the table answers both, and gives the history query one row per move with the amount, wallet and time.
- **Refused:** an optional key (the one client that retries is the one that omits it); a fixed or percentage amount (the user asked for any amount up to the balance); a fee or limit check (limits in this API apply to external transfers, and the PRD's fee decision is open).
- **Not covered:** FR-10's "total moved back" on the wallet detail, which needs a field on the wallet response. Wallet moves have no pending state because there is no provider to wait for.
- **Trade-off accepted:** every move takes the user lock, so a user's moves and splits queue behind one another. A user does these rarely, and the wait is one short transaction.

## ADR-045: Wallet detail view (FR-10)

FR-10 asks for a wallet's balance, total allocated, total moved back to the salary account, target progress, linked rule and recent activity. The API had only the wallet list, with a balance and nothing else, so the detail view did not exist.

- **Decision:**
  1. **`GET /wallets/{id}`**, behind the same ownership check as every wallet route: a wallet that is not the caller's, was deleted or does not exist is 404, and the attempt is audited.
  2. **Totals come from the ledger, in one statement.** Allocated is the credits of `wallet_allocation` journals on the wallet's account; moved back is the debits of `wallet_to_salary` journals; the balance is credits minus debits. One query returns all three, so they cannot disagree with each other even while a move lands. An integration test asserts `balance = allocated - moved back` against `AccountBalance`, after a move, a retry of that move and a second split.
  3. **Target progress is basis points of the balance against the target**, computed with integers (`big.Int`, so a huge balance cannot overflow) and absent when there is no target. It is not capped at 10000: the target is informational (PRD FR-10), it locks nothing and never changes a split, so a wallet over its target says so.
  4. **`pending_kobo` is always 0.** A wallet only receives instant ledger allocations and gives money back by an instant ledger movement (ADR-044). Nothing is ever held, so the balance is the available balance. The field is there so a client does not have to guess.
  5. **Linked rule and recent activity.** The one rule for this wallet (one rule per destination, FR-14) is returned whole or `null`. Recent activity is the latest 10 transactions for the wallet, from the same query as `/transactions?destination_id=`; the full history is that endpoint.
- **Refused:** storing running totals on the wallet row (a second number that can drift from the ledger); returning the full history in the detail response (the paged endpoint already does that); capping the progress at 100%.
- **Related:** the same detail view for beneficiaries is ADR-046 (FR-13) and for rules ADR-047 (FR-17).
- **Trade-off accepted:** the detail makes two reads, the catalog read and the transaction list, so the activity is a moment newer or older than the totals in the rare case a move lands between them. Each part is exact on its own, and the activity is labelled recent, not a statement.

## ADR-046: Beneficiary detail view (FR-13)

FR-13 asks for a beneficiary's details, its linked rule, recent transfers and a way into each transfer and receipt. The API had the list, create, edit and delete, but no way to read one beneficiary.

- **Decision:**
  1. **`GET /beneficiaries/{id}`** behind the same ownership check as the edit and delete routes: not the caller's, deleted or unknown is 404, audited.
  2. **The account number stays masked** (last four, as in the list). The encrypted number never leaves the store, and the detail returns nothing the list does not, plus the rule, the transfers and one flag.
  3. **Linked rule:** the one rule that pays this beneficiary (one rule per destination, FR-14) or `null`, so a client can offer "create a rule" or "reconfigure". The lookup is the same helper the wallet detail uses, so the two cannot drift.
  4. **Recent transfers:** the latest 10 for the beneficiary, from the same query as `/transactions?destination_id=`, through a helper shared with the wallet detail. Each opens through `/transactions/{id}` and its receipt, which already exist.
  5. **`transfer_in_progress`:** true while a transfer to the beneficiary is being paid out. It is the check the edit and delete already make, shown so a client can grey the buttons instead of learning from a 409.
  6. **No wallet balance and no verification section**, as FR-13 says. A beneficiary is an external bank account, not a wallet.
- **Refused:** returning the full account number to "reveal" it (it would make the detail a way to read stored account numbers); copying the wallet detail's code (two helpers are shared instead); a total-sent figure (the transaction list already answers it, and FR-13 does not ask for one).
- **Trade-off accepted:** as with the wallet detail, two reads (the catalog read and the transaction list), so the transfers can be a moment newer than the flag.

## ADR-047: Rule detail view (FR-17)

FR-17 asks that a user can open a rule to see its complete configuration and execution history, and that a rule which cannot execute because of verification, funds or provider problems is not shown as fully operational. The API had the rule list and the edit, pause, resume and delete actions, but no way to read one rule.

- **Decision:**
  1. **`GET /rules/{id}`** behind the same ownership check as the other rule routes: not the caller's, deleted or unknown is 404, audited. It takes no lock and changes nothing.
  2. **Execution history is the rule's execution lines.** The latest 10, newest first, each with its status, skip reason, requested and available amounts, and the transaction id (`ln_<line id>`) when money moved. A skipped line moved no money and is not a transaction (it is listed in `/history`, not `/transactions`), so it has none. The query joins through the salary credit to the user, so a line can never come from someone else's credit. Runs are kept when a rule is deleted, as FR-17 requires: the rule becomes a 404 and its lines are untouched.
  3. **`operational` and `blockers`, computed when asked and never stored.** A rule is operational only when it is active and nothing blocks it. Blockers: draft or paused; email not verified; KYC not approved (with the next step in words); and, only for an active rule, the outcome of its last run (skipped for funds, skipped for a transfer limit, failed, reversed). A pending last run is not a blocker. The KYC and email blockers are also shown on a draft or paused rule, because activating or resuming it is what they would stop.
  4. **KYC is read without the audit.** The refusal path of `RequireDisbursement` writes an audit event, which a read-only view must not; the detail reads the status directly and fails closed (an unreadable status is an error, not "fine").
- **Refused:** storing an `operational` column (it would drift from the real state); judging a paused rule by an old failed run (it runs nothing, so the old failure says nothing about now); showing a flat "active" for a rule whose last transfer failed.
- **Trade-off accepted:** a last-run blocker describes the last run, so it stays until the next run; for a funds skip that can be a salary cycle. The message says "last run", so it is not presented as a live fault. Provider outages as such are not detected here; they surface as a failed or reversed last run.

## ADR-048: A real liveness check bound to the BVN (PRD FR-04)

FR-04 makes approval depend on identity **and** liveness. Until now the liveness step could only be passed with the sandbox shortcut (ADR-031). Bytid's own sandbox was run by hand and showed a hosted liveness session and a BVN face match that takes a `liveness_session_id`.

- **Decision:**
  1. **Flow.** `POST /kyc/liveness/start` opens a Bytid session and returns its link. The user takes the check there. `POST /kyc/liveness/complete`, or Bytid's redirect to `GET /kyc/liveness/return`, finishes it: PaySplit asks Bytid for the session's state, and only a passed one goes on to `POST /identity/bvn/face-match` with the user's own stored BVN, registered names and that session. The liveness step passes only when Bytid says the record is verified, **both** names match, the face is `matched` **and** the liveness is `passed`.
  2. **What is trusted.** Nothing in a request. The redirect's query string (session id, status) is ignored, because anyone can type it. A new table, `kyc_liveness_sessions` (migration 00020), records which vendor session belongs to which user. A user finishes only their own open session, one vendor session can belong to one row, and a user has at most one open session (a new start closes the old). The link is never stored.
  3. **Outcomes.** A matching face passes the step (approval follows when identity has passed). A face that is `not_matched` fails it and the status is `rejected`, but the user may start a new check (5 starts and 5 face matches an hour). A session that is pending changes nothing. One that failed or expired, or that Bytid refuses for a face match, is closed without judging the person. A vendor outage changes nothing and keeps the session open, and the retry uses the same reference, so Bytid does not charge twice.
  4. **BVN only.** Bytid face-matches a NIN only from an uploaded selfie, which a photo can fake, so a NIN user cannot pass liveness. A NIN user is told to send a BVN (`bvn_required`). `POST /kyc/identity` therefore accepts a BVN over a NIN while liveness has not passed; nothing is tied to the NIN yet, because the salary account needs an approved user. A BVN is never swapped for another number, and a NIN is never swapped once liveness has passed.
  5. **Setup.** The return trip needs this API's public address (`API_PUBLIC_URL`). Without it the real check is off and only the sandbox shortcut works. `KYC_RETURN_URL` (optional) is where the user lands; it comes only from configuration, never from the request. The shortcut stays for local demos; it must be removed from any deployment once this is in use.
- **Refused:** trusting the redirect parameters or a session id sent by the client; a selfie upload (no proof of presence); approving a NIN user without a face match; the `liveness.completed` webhook (its signature scheme has not been seen, and the redirect plus a status check is enough); rejecting a person for a vendor outage or a spent session.
- **Trade-offs accepted:**
  - `GET /kyc/liveness/return` does work on a GET, so another site could send a signed-in user's browser there and use up one of their rate-limited attempts. It can only act on the caller's own session and cannot approve anyone who has not passed the check.
  - A rejected user can retry. The 5-an-hour limit stops guessing but is not a lifetime cap.
  - Bytid's `duplicates` field was `null` in every run so far, so **nothing here blocks one face opening two accounts yet**. The agreed rule (record it, keep the user unapproved, say nothing that reveals another account) waits for a probe that shows the field with a real duplicate. One BVN per account is already enforced (ADR-031).

## ADR-049: Unverified users are blocked completely; per-user caps; sign-in burst alarm

PRD FR-06 holds back only the restricted actions until KYC is approved (drafts, wallets and beneficiaries stayed open). The product owner decided that an unapproved user should be blocked from the money-related product altogether. This is **stricter than FR-06 on purpose**.

- **Decision 1: the approval gate.** Every money-related route needs a verified email and approved KYC (`access.Guard.RequireDisbursement` with the new action `use_service`): wallets, beneficiaries, rules (drafts included), Run Now, the salary account, history, dashboard, transactions, receipts and statements. A refusal is the existing 403 `kyc_required` with `kyc_status` and `next_step`, and is audited. Still open to a signed-in user: `/auth/*`, `/me`, `/me/export`, `/kyc/*`, `/profile`, `/notifications`. A user who was approved and later needs re-verification is blocked in the same way, but can still download their data. The gate runs in the HTTP layer before any handler, and it fails closed: if the status cannot be read the answer is a 500, never access. The services keep their own checks (activation, Run Now, wallet-to-salary), so the gate is a second lock, not the only one. `Deps.Gate` is set in `cmd/api`; a router built without it leaves the routes open, which only tests do.
- **Decision 2: caps.** One user keeps at most 20 wallets and 50 beneficiaries (`MAX_WALLETS_PER_USER`, `MAX_BENEFICIARIES_PER_USER`, 0 = off). The count is read under the user's lock, so two parallel creates cannot both pass. A beneficiary cap is also checked before the name enquiry, so no provider call is spent on a save that would be refused. Rules are already limited to one per destination, so they are capped by the other two.
- **Decision 3: sign-in burst alarm.** `identity.Service.OnBurst` is told once per window when failed sign-ins pass 30 across all accounts in 10 minutes, or 8 against one account (from any address) in 15 minutes. The server logs it at error level with `alert=signin_burst` and the scope, never an email address, so the host can alert on it. It reuses the rate-limit store, adds no table, and never changes the answer to the caller.
- **Trade-offs accepted:**
  - Pausing a rule is blocked too. This only matters to a user who is no longer approved, and their rules do not run (the webhook eligibility check holds the split), so nothing keeps running that they cannot stop.
  - An unapproved user cannot see their dashboard prompts; they get the next step from `GET /kyc/status` and from every 403.
  - A cap of 20 or 50 may be low for a few users; it is one environment variable.
  - The alarm is a log line, not a pager: it needs an alert rule on the host to reach a person.

## ADR-050: PDF statement without a PDF library (PRD FR-23)

The statement was CSV only. `GET /statements?format=pdf` now returns the same statement as a PDF.

- **Decision:** the PDF is written by a small function in `internal/transactions` (`Statement.WritePDF`): plain text and lines in the standard Helvetica fonts, landscape A4, a repeated header row, page numbers, and the same four totals as the CSV. The same statement always gives the same bytes. The CSV is unchanged and stays the default.
- **Why no library:** every PDF package is a new dependency that parses or builds complex files in a service that handles money, and none was needed for a table of text. The standard fonts are in every reader, so nothing is embedded.
- **Safety:** only printable ASCII is drawn (anything else becomes `?`), and `(`, `)` and `\` are escaped, so a name chosen by the user cannot leave its string and add drawing commands. A test feeds hostile text. A long value is cut to its column with `...`. The limits are the CSV's (366 days, 5,000 rows); the largest statement is about 100 pages and a few hundred kilobytes.
- **Checked:** a unit test reads the file back (header, trailer, every xref offset, every stream length, page count), and the output was also opened with `qpdf --check` and rendered to images.
- **Trade-offs accepted:** the naira sign and accented letters are not drawn (`NGN` is written instead, `?` for other letters), because the standard fonts have no naira glyph; the statement carries no account-holder name or logo; it is not signed or tamper-evident, so it is a convenience copy and the ledger remains the record.

## ADR-051: Notifications v2: result notice, receipts, preferences, new sign-in alert, summary and reminder (PRD FR-24)

The first version sent a salary email and the failure alerts. This adds the rest of the notification list in the Role brief.

- **Decision 1: two kinds of email.** *Optional* emails belong to one of three categories the user can switch off with `PATCH /me/notification-preferences`: receipts (salary received, a receipt for each paid transfer, split finished), summaries (monthly) and reminders (before the expected salary day). *Mandatory* emails never look at the preferences: verification and password emails, new sign-in, identity result, failed or reversed transfers, skipped rules, beneficiary changes. A user with no saved choice gets everything. Which template belongs to which category is one table in `internal/email`, and a test lists both sets.
- **Decision 2: the choice is read when the email is sent, not when it is queued.** Turning a category off therefore also stops emails already waiting, and nothing in the money code knows about preferences. A failing lookup retries the email; it does not send and does not drop it.
- **Decision 3: receipts are looked up at send time.** The queued job carries only ids and the amount. The rule and destination names, and the split's totals, are read when the email is sent (always for the job's own user), so the money code did not need to carry names and a rename before sending shows the current name. If the lookup finds nothing the email still goes, without the names. A receipt is queued when a line becomes successful (at once for a wallet line, on confirmation for a bank transfer) and never for a failed or reversed one. "Split finished" is queued once, when the last transfer settles, and only if at least one rule was paid: a split that paid nothing already produced the skip or failure alerts. All keys are per line or per execution, so a repeated webhook queues nothing twice.
- **Decision 4: identity result.** When a user becomes approved or rejected, one transaction writes the in-app notice (`kyc_status`) and queues the email, once per user and outcome. If the notice cannot be written the verification result stands and the failure is logged; a notice never changes a verification.
- **Decision 5: new sign-in alert.** After a successful sign-in the network (the same client key the rate limits use: an address, or a range for IPv6) is looked up in `login_devices`. The first sign-in only sets the baseline. A later sign-in from a network not seen before queues the email. Only a 128-bit digest of user and network is stored, never the address, and the newest 20 networks are kept. The email states the time (WAT) and the network. It is best effort and never delays or fails the sign-in.
- **Decision 6: calendar emails.** `internal/digest` runs once an hour in the API process, only when email is configured. The monthly summary covers last month for users who were paid in it (salary received and money moved out), from 08:00 WAT on the 1st with two days to catch up. The reminder goes from 08:00 WAT the day before the expected salary date to approved users with a date set; a day a month does not have counts as that month's last day, as in the profile. Keys hold the user and the period, so a restart, a second instance or the next hourly run queues nothing twice. The jobs are queued in pages of 500 users.
- **Storage:** migration 00021 adds `notification_preferences` and `login_devices`, both without a foreign key to `users` so they can never block an identity or money write.
- **Refused:** preferences that switch off security emails; a "new device" fingerprint built from the browser's User-Agent (the attacker controls it, and it adds nothing a network does not); emailing a user who has no approved identity (they cannot receive salary); a push or SMS channel (not in scope).
- **Trade-offs accepted:**
  - The new sign-in alert is per network, so a phone moving between mobile networks raises it often. It is only an email.
  - The first sign-in after this ships sets the baseline, so no one is alerted about the network they are already using.
  - The monthly summary is skipped for a month in which no salary arrived.
  - A receipt can arrive before the split-finished email, or after it, because the two are queued independently.
  - Until a domain is verified at Resend, only the owner's own address receives any email.


## ADR-052: Docker for local runs and tests, not for production

- **Decision:** a multi-stage `Dockerfile` (targets `api`, `migrate`, `test`) and a `compose.yaml` run the app with its own Postgres on a developer's computer, and run the test suite against a throwaway database. Render keeps building from source; the production deploy is unchanged.
- **Why not deploy the image too:** Render's Go build already runs the migrations before the new version takes traffic (`render.yaml`), and switching it would change the one path that moves money without a reason. It can be done later by pointing the service at the `api` target.
- **Safety choices:** the compose database URL overrides `.env`, so a developer who keeps the Neon string in `.env` cannot hit it from a container; the test container does not load `.env`; the API port is bound to 127.0.0.1; the image holds no secrets (`.env` is in `.dockerignore`); the API runs as a non-root user on a distroless base.
- **Trade-offs accepted:** `COOKIE_SECURE=false` in compose (plain http locally); the compose `api` has no health check because the image has no shell or curl (use `curl localhost:8080/health` from the host); the images were written without a Docker daemon in the build environment, so the first `make docker-up` is their first real build.
