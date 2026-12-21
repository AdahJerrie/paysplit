package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/walletmove"
)

type walletMoveFake struct {
	res                walletmove.Result
	err                error
	calls              int
	gotUser, gotWallet string
	gotKey             string
	gotAmount          money.Kobo
}

func (f *walletMoveFake) Move(_ context.Context, p identity.Principal, wallet, key string, amount money.Kobo) (walletmove.Result, error) {
	f.calls++
	f.gotUser, f.gotWallet, f.gotKey, f.gotAmount = p.UserID, wallet, key, amount
	return f.res, f.err
}

func walletMoveRig() (*rig, *walletMoveFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	f := &walletMoveFake{res: walletmove.Result{
		ID: "m1", WalletID: "w1", Reference: "wm_abc", Amount: 25_000, Status: "successful",
		CreatedAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), WalletBalance: 35_000, SalaryBalance: 65_000,
	}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, WalletMove: f, CookieSecure: true})
	return r, f
}

func (r *rig) move(wallet, key, body string, signedIn bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/wallets/"+wallet+"/move-to-salary", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if signedIn {
		req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: "tok"})
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

func TestWalletMoveNeedsASession(t *testing.T) {
	r, f := walletMoveRig()
	if rec := r.move("w1", "key-0000001", `{"amount_kobo":1}`, false); rec.Code != 401 || f.calls != 0 {
		t.Fatalf("%d calls %d", rec.Code, f.calls)
	}
}

func TestWalletMoveUsesTheSessionUserTheKeyAndTheAmount(t *testing.T) {
	r, f := walletMoveRig()
	rec := r.move("w1", "key-0000001", `{"amount_kobo":25000}`, true)
	b := rec.Body.String()
	if rec.Code != 201 || f.gotUser != "u-session" || f.gotWallet != "w1" || f.gotKey != "key-0000001" || f.gotAmount != 25_000 {
		t.Fatalf("%d %s %+v", rec.Code, b, f)
	}
	for _, w := range []string{`"amount_kobo":25000`, `"fee_kobo":0`, `"status":"successful"`, `"replayed":false`, `"wallet_balance_kobo":35000`, `"salary_balance_kobo":65000`, `"wallet_id":"w1"`, `"reference":"wm_abc"`} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
	// A user id in the body is refused, never trusted.
	if rec := r.move("w1", "key-0000002", `{"amount_kobo":1,"user_id":"x"}`, true); rec.Code != 400 {
		t.Fatalf("unknown field gave %d", rec.Code)
	}
}

func TestWalletMoveReplayAnswersOKWithTheFirstMove(t *testing.T) {
	r, f := walletMoveRig()
	f.res.Replayed = true
	rec := r.move("w1", "key-0000001", `{"amount_kobo":25000}`, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"replayed":true`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestWalletMoveErrorsMap(t *testing.T) {
	tests := []struct {
		err  error
		code int
		body string
	}{
		{walletmove.ErrInsufficientFunds, 409, "insufficient_funds"},
		{walletmove.ErrKeyReused, 409, "idempotency_key_reused"},
		{walletmove.ErrNoSalaryAccount, 409, "conflict"},
		{access.ErrNotFound, 404, "not_found"},
		{&identity.ValidationError{Fields: map[string]string{"amount_kobo": "must be more than zero"}}, 422, "amount_kobo"},
		{&access.KYCRequiredError{}, 403, "kyc_required"},
		{errors.New("pq: password authentication failed"), 500, "internal"},
	}
	for _, tc := range tests {
		r, f := walletMoveRig()
		f.err = tc.err
		rec := r.move("w1", "key-0000001", `{"amount_kobo":1}`, true)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.body) || strings.Contains(rec.Body.String(), "password") {
			t.Errorf("%v: %d %s", tc.err, rec.Code, rec.Body)
		}
	}
}

func TestWalletMoveRouteAbsentWhenNotConfigured(t *testing.T) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u", EmailVerified: true}
	if rec := r.move("w1", "key-0000001", `{"amount_kobo":1}`, true); rec.Code != 404 && rec.Code != 405 {
		t.Fatalf("got %d", rec.Code)
	}
}
