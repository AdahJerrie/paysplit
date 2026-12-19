package httpapi_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
)

// What a request carries that must never reach the log. The handler has all of
// it in hand — the decoded body, the session cookie, the path — and the log
// leaves the process, so whoever can read it must not learn these.
var mustNotLog = map[string]string{
	"password":       "correct horse 9 battery",
	"session token":  "SESSION-TOKEN-VALUE",
	"reset token":    "RESET-TOKEN-VALUE",
	"email address":  "ada@example.com",
	"account number": "0123456789",
	"BVN":            "22212345678",
}

// plainError is what a well-behaved layer returns: it says what went wrong and
// names no person. Keeping it that way is the producers' job, and their own
// tests cover it; this one covers the handler, which must add nothing of its
// own to the log even though it holds the whole request.
type plainError struct{ s string }

func (e plainError) Error() string { return e.s }

func TestTheHandlerLogsNothingFromTheRequestItself(t *testing.T) {
	boom := plainError{"store: connection refused"}
	calls := []struct {
		name, method, path, body string
		signedIn                 bool
	}{
		{"register", "POST", "/auth/register", `{"first_name":"Ada","last_name":"Obi","email":"ada@example.com","password":"correct horse 9 battery","confirm_password":"correct horse 9 battery"}`, false},
		{"login", "POST", "/auth/login", `{"email":"ada@example.com","password":"correct horse 9 battery"}`, false},
		{"forgot password", "POST", "/auth/forgot-password", `{"email":"ada@example.com"}`, false},
		{"reset password", "POST", "/auth/reset-password", `{"token":"RESET-TOKEN-VALUE","password":"correct horse 9 battery","confirm_password":"correct horse 9 battery"}`, false},
		{"create beneficiary", "POST", "/beneficiaries", `{"name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank","account_number":"0123456789","account_name":"A MUM","narration":"Support"}`, true},
		{"update beneficiary", "PATCH", "/beneficiaries/b1", `{"name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank","account_number":"0123456789","account_name":"A MUM"}`, true},
		{"list beneficiaries", "GET", "/beneficiaries", "", true},
		{"a body that does not parse", "POST", "/beneficiaries", `{"account_number":"0123456789"`, true},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			id := &idFake{principal: identity.Principal{UserID: "u-session", EmailVerified: true}, err: boom}
			h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: id, Catalog: &catFake{err: boom},
				Log: slog.New(slog.NewJSONHandler(&logs, nil))})

			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			if c.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			if c.signedIn {
				req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: "SESSION-TOKEN-VALUE"})
			}
			h.ServeHTTP(httptest.NewRecorder(), req)

			for what, value := range mustNotLog {
				if strings.Contains(logs.String(), value) {
					t.Errorf("the log holds the %s: %s", what, logs.String())
				}
			}
		})
	}
}

// Whatever a lower layer puts in an error, the caller is told only that the
// request failed. The cause belongs in the log, where this deployment keeps it;
// the session token belongs in neither.
func TestAFailureTellsTheCallerNothingAboutWhy(t *testing.T) {
	var logs bytes.Buffer
	leak := plainError{"pq: connection to host db-secret.internal refused for ada@example.com"}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Catalog: &catFake{err: leak},
		Identity: &idFake{principal: identity.Principal{UserID: "u-session", EmailVerified: true}},
		Log:      slog.New(slog.NewJSONHandler(&logs, nil))})

	req := httptest.NewRequest("GET", "/beneficiaries", nil)
	req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: "SESSION-TOKEN-VALUE"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
	for _, hidden := range []string{"db-secret.internal", "ada@example.com", "pq:", "SESSION-TOKEN-VALUE"} {
		if strings.Contains(rec.Body.String(), hidden) {
			t.Fatalf("the answer explains the failure: %s", rec.Body)
		}
	}
	if !strings.Contains(logs.String(), "request failed") {
		t.Fatalf("the failure was not logged at all: %s", logs.String())
	}
	if strings.Contains(logs.String(), "SESSION-TOKEN-VALUE") {
		t.Fatalf("the log holds the session token: %s", logs.String())
	}
}
