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

## 6. Monnify is the payment provider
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
- **Decision:** GitHub Actions starts a PostgreSQL 16 service container, runs `make migrate` (goose) and then `make test` (`go vet` and `go test -count=1 ./...`) on every push and pull request to `main`. Database tests read `TEST_DATABASE_URL` and skip locally when it is unset, but fail when `CI` is set. Pure packages (`money`, `allocation`, `ledger`, `kyc`) use table-driven tests with no database. Before Phase 4, the same migrations and tests were also run by hand against a Neon test database, which is a separate manual check and not part of CI.
- **Why:** a fresh, isolated database on every run proves the migrations work from scratch, and a missing database in CI cannot hide as a silent skip. Real Postgres is needed because the balance trigger and unique constraints are the thing under test.
- **Refused:** mocking the database for ledger tests; pointing CI at the shared Neon database (rows in an insert-only ledger can never be cleaned up); Docker for local development (deferred, see decision 5).
- **Requirement:** MASTER_PLAN §1 Local/CI; project rule 5 (mandatory Go testing).
