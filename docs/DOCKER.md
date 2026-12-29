# Running PaySplit in Docker

For a local run, a demo or the test suite. Production is still Render's Go build (`render.yaml`); nothing here changes it.

## Run

```bash
cp .env.example .env     # fill in HEPAID_*, FIELD_ENCRYPTION_KEY, BYTID_*, RESEND_* as usual
make docker-up           # same as: docker compose up --build
curl -s localhost:8080/health
```

What starts, in order: `db` (Postgres 16, data kept in the `pgdata` volume), `migrate` (applies every migration, then exits), `api` (waits for `migrate` to finish). The API is published on `127.0.0.1:8080` only, so other machines on your network cannot reach it. Stop with `make docker-down`; `docker compose down -v` also deletes the local database.

## Test

```bash
make docker-test         # same as: docker compose --profile test run --rm --build test
```

This starts its own empty Postgres (in memory, deleted afterwards), migrates it and runs `make test`. The test container does not read `.env`, so it cannot reach Neon or any real provider.

## Rules the setup follows

- **Never Neon.** `DATABASE_URL` in `compose.yaml` overrides `.env`, so containers use the local database even if `.env` holds the Neon string. `TEST_DATABASE_URL` is blanked for the API and set only inside the test container.
- **Secrets stay out of the image.** `.env` is in `.dockerignore`, and the API gets it at run time through `env_file`. Do not `COPY` it or bake a key into a build argument.
- **Migrations are a separate step**, not part of API start-up, so a second API container can never race another to change the schema.
- **Small image.** The API is a static binary on a distroless base, run as a non-root user, with no shell.

## Good to know

- `COOKIE_SECURE` is set to `false` in compose, because a browser or `curl` will not send a Secure cookie back over plain `http://localhost`. Never copy that setting to a deployed service.
- The real liveness check needs Bytid to reach `API_PUBLIC_URL/kyc/liveness/return`, which `localhost` is not. Locally use the sandbox shortcut (`KYC_SANDBOX_APPROVE=true`, test keys only) or a tunnel.
- HePaid webhooks cannot reach `localhost` either. Use `make simulate-deposit` with `SIMULATE_TARGET_URL=http://localhost:8080`.
- Email goes out through Resend as usual if `RESEND_API_KEY` is set.
