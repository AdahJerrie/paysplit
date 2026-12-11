package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/export"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
)

type exportFake struct {
	b     export.Bundle
	err   error
	user  string
	calls int
}

func (f *exportFake) Export(_ context.Context, p identity.Principal) (export.Bundle, error) {
	f.calls++
	f.user = p.UserID
	return f.b, f.err
}

func exportRig() (*rig, *exportFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	f := &exportFake{b: export.Bundle{ExportedAt: time.Date(2026, 12, 11, 4, 30, 0, 0, time.UTC), Currency: "NGN",
		Account: export.Account{Email: "ada@example.com"}, Wallets: []export.Wallet{}, Transactions: []export.Transaction{}}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Export: f, CookieSecure: true})
	return r, f
}

func TestExportNeedsASession(t *testing.T) {
	r, f := exportRig()
	if rec := r.call("GET", "/me/export", "", false); rec.Code != 401 || f.calls != 0 {
		t.Fatalf("%d, service ran %d times", rec.Code, f.calls)
	}
}

func TestExportIsADownloadOfTheSessionUsersData(t *testing.T) {
	r, f := exportRig()
	rec := r.call("GET", "/me/export?user_id=someone-else", "", true)
	if rec.Code != 200 || f.user != "u-session" {
		t.Fatalf("%d user=%q", rec.Code, f.user)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="paysplit-export-2026-12-11.json"` {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("headers %v", rec.Header())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["currency"] != "NGN" || out["wallets"] == nil || out["transactions"] == nil {
		t.Fatalf("body %s", rec.Body.String())
	}
}

func TestExportFailureIsAnErrorNotAHalfFile(t *testing.T) {
	r, f := exportRig()
	f.err = errors.New("pq: connection refused at 10.0.0.5")
	rec := r.call("GET", "/me/export", "", true)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "10.0.0.5") || rec.Header().Get("Content-Disposition") != "" {
		t.Fatalf("%d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
}

func TestExportRouteAbsentWhenNotConfigured(t *testing.T) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u", EmailVerified: true}
	if rec := r.call("GET", "/me/export", "", true); rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
}
