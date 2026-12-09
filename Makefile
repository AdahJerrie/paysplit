-include .env
export TEST_DATABASE_URL

.PHONY: check-db migrate sqlc test

check-db:
	@test -n "$(TEST_DATABASE_URL)" || (echo "Set TEST_DATABASE_URL in .env" && exit 1)

migrate: check-db
	@go run github.com/pressly/goose/v3/cmd/goose@v3.30.2 -dir db/migrations postgres "$(TEST_DATABASE_URL)" up

sqlc:
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate

test: check-db
	go vet ./...
	go test -count=1 ./...
