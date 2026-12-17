-include .env
export TEST_DATABASE_URL

.PHONY: check-db migrate sqlc test live fmt-check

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
	go test -count=1 ./...

# Calls the real Monnify SANDBOX with the keys in .env and logs what it answers.
# Add LIVE_TRANSFER=yes to also send a 10 naira sandbox transfer.
live:
	go test -count=1 -v -run 'TestLive' ./internal/platform/monnify
