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
