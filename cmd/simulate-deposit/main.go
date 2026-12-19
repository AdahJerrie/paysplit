// Command simulate-deposit makes a salary arrive in a PaySplit test server.
//
// HePaid's test server has no way to send money into a salary account, so this
// builds the virtual_account.credited event HePaid would send, signs it with
// the webhook secret and posts it to the server's own /webhooks/hepaid route.
// The server checks the signature and processes it like any other event, so
// the credit, the fee and the split all run for real.
//
//	make simulate-deposit USER_ID=<user id> AMOUNT=600000
//
// It has no HTTP surface of its own, it refuses a live HePaid key, and the
// events it makes are marked in the inbox (id starts with sim_).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/platform/hepaid"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, http.DefaultClient, time.Now); err != nil {
		fmt.Fprintln(os.Stderr, "simulate-deposit:", err)
		os.Exit(1)
	}
}

type doer interface {
	Do(*http.Request) (*http.Response, error)
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer, hc doer, now func() time.Time) error {
	fs := flag.NewFlagSet("simulate-deposit", flag.ContinueOnError)
	user := fs.String("user", "", "user id (GET /me shows it): the salary account's reference")
	amount := fs.String("amount", "", "amount in naira, such as 600000 or 600000.50")
	fee := fs.String("fee", "0", "fee HePaid is taken to keep, in naira")
	key := fs.String("key", "", "optional repeatable id: sending the same -key twice shows that a replayed event changes nothing")
	target := fs.String("target", getenv("SIMULATE_TARGET_URL"), "the PaySplit server, such as http://localhost:8080 (or SIMULATE_TARGET_URL)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// A live key means this machine can move real money, so do nothing at all.
	if k := getenv("HEPAID_SECRET_KEY"); k != "" && hepaid.KeyMode(k) != hepaid.ModeTest {
		return errors.New("refusing to run: HEPAID_SECRET_KEY is not a test key")
	}
	secret := getenv("HEPAID_WEBHOOK_SECRET")
	if secret == "" {
		return errors.New("HEPAID_WEBHOOK_SECRET is required: it must be the same value the server uses")
	}
	if *user == "" || *amount == "" {
		return errors.New("-user and -amount are required")
	}
	if *target == "" {
		return errors.New("-target or SIMULATE_TARGET_URL is required")
	}
	u, err := url.Parse(strings.TrimRight(*target, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return errors.New("target must be an http(s) address")
	}
	gross, err := money.ParseNaira(*amount)
	if err != nil {
		return fmt.Errorf("amount: %w", err)
	}
	feeKobo, err := money.ParseNaira(*fee)
	if err != nil {
		return fmt.Errorf("fee: %w", err)
	}

	body, sig, err := hepaid.SimulatedDeposit{Account: *user, Amount: gross, Fee: feeKobo, Key: *key, At: now()}.Build(secret)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String()+"/webhooks/hepaid", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(hepaid.SignatureHeader, sig)
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach the server: %w", err)
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	fmt.Fprintf(out, "sent ₦%s (fee ₦%s) to account reference %s: HTTP %d %s\n",
		money.FormatNaira(gross), money.FormatNaira(feeKobo), *user, resp.StatusCode, strings.TrimSpace(string(reply)))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server did not accept it (HTTP %d); on 401 the secret differs from the server's, on 500 the user may have no salary account yet", resp.StatusCode)
	}
	return nil
}
