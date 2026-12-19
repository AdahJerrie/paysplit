-include .env
export TEST_DATABASE_URL
# make reads .env but only passes on what is exported, so name the variables
# the live sandbox checks need.
export MONNIFY_BASE_URL MONNIFY_API_KEY MONNIFY_SECRET_KEY MONNIFY_SOURCE_ACCOUNT MONNIFY_CONTRACT_CODE
export SIMULATE_TARGET_URL
export HEPAID_BASE_URL HEPAID_SECRET_KEY HEPAID_WEBHOOK_SECRET HEPAID_TEST_BANK_CODE HEPAID_TEST_ACCOUNT
export LIVE_TRANSFER LIVE_ENQUIRY_ACCOUNT LIVE_ENQUIRY_BANK LIVE_BVN

.PHONY: check-db migrate sqlc test live live-hepaid simulate-deposit fmt-check

check-db:
	@test -n "$(TEST_DATABASE_URL)" || (echo "Set TEST_DATABASE_URL in .env" && exit 1)

migrate: check-db
	@go run github.com/pressly/goose/v3/cmd/goose@v3.30.2 -dir db/migrations postgres "$(TEST_DATABASE_URL)" up

sqlc:
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate

# Fails and lists the files when any Go file is not gofmt-clean. CI runs this.
fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

test: check-db
	go vet ./...
	go test -count=1 -timeout 30m ./...

# Calls the real Monnify SANDBOX with the keys in .env and logs what it answers.
# Add LIVE_TRANSFER=yes to also send a 10 naira sandbox transfer.
live:
	LIVE_SANDBOX=yes go test -count=1 -v -run 'TestLive' ./internal/platform/monnify

# Calls the real HePaid TEST server with the key in .env and logs what it answers.
# Needs HEPAID_BASE_URL and HEPAID_SECRET_KEY (hp_test_sk_...); refuses a live key.
# Add HEPAID_TEST_BANK_CODE and HEPAID_TEST_ACCOUNT to check name enquiry, and
# LIVE_TRANSFER=yes to also send a 100 naira test transfer.
live-hepaid:
	LIVE_SANDBOX=yes go test -count=1 -v -run 'TestLive' ./internal/platform/hepaid

# Makes a salary arrive in a test server, since HePaid's test server cannot send
# money into a salary account. Signs a virtual_account.credited event with
# HEPAID_WEBHOOK_SECRET and posts it to SIMULATE_TARGET_URL/webhooks/hepaid.
# USER is the user id (GET /me shows it); AMOUNT is naira; FEE is optional.
# Refuses a live HePaid key.
simulate-deposit:
	@test -n "$(USER_ID)" -a -n "$(AMOUNT)" || (echo "usage: make simulate-deposit USER_ID=<user id> AMOUNT=600000 [FEE=0]" && exit 1)
	go run ./cmd/simulate-deposit -user "$(USER_ID)" -amount "$(AMOUNT)" -fee "$(or $(FEE),0)"
