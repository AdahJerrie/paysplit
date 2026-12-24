// Package httpapi is the HTTP edge: it turns requests into calls on the
// services and results into status codes. It holds no business rules.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/identity"
	"paysplit/internal/webhook"
)

// maxWebhookBody is far above any real provider event; a larger body is refused
// before it is read in full.
const maxWebhookBody = 1 << 20

// SignatureHeader is the header HePaid signs webhook bodies with.
const SignatureHeader = "HePaid-Signature"

// Pinger checks the database is reachable.
type Pinger interface {
	Ping(ctx context.Context) error
}

// WebhookService verifies, records and acts on one webhook body.
type WebhookService interface {
	Handle(ctx context.Context, body []byte, signature string) (webhook.Result, error)
}

// Deps are what the handlers need.
type Deps struct {
	DB      Pinger
	Webhook WebhookService
	// WebhookProvider names the provider whose webhooks Webhook handles. The
	// route is POST /webhooks/<name> and the signature is read from
	// WebhookSignatureHeader. Both default to HePaid's. Only the active
	// provider's route exists, so a webhook for the other one is a 404.
	WebhookProvider        string
	WebhookSignatureHeader string
	Log                    *slog.Logger
	// Identity and Catalog are optional: their routes exist only when set.
	Identity Identity
	Catalog  Catalog
	// KYC enables the verification endpoints. KYCSandbox adds the sandbox-only
	// liveness shortcut; the config allows it only against sandbox providers.
	KYC        KYC
	KYCSandbox bool
	// KYCReturnURL is where GET /kyc/liveness/return sends the user once the
	// check is done (with kyc_status=... added). Empty shows a plain page.
	KYCReturnURL string
	// Gate refuses the money-related areas to anyone whose email is not
	// verified or whose KYC is not approved (ADR-049). access.Guard implements
	// it. Left nil, those areas are open to every signed-in user, so the
	// server always sets it.
	Gate Gate
	// Dashboard and Profiles enable GET /dashboard and GET/PUT /profile.
	Dashboard Dashboard
	Profiles  Profiles
	// Transactions enables the transaction, receipt and statement endpoints.
	Transactions Transactions
	// Export enables GET /me/export.
	Export Exporter
	// Notifications enables the in-app notification endpoints.
	Notifications Notifications
	// RunNow enables the Run Now endpoints.
	RunNow RunNow
	// WalletMove enables moving money from a wallet back to the salary account.
	WalletMove WalletMover
	// Salary enables the salary account endpoints.
	Salary SalaryAccounts
	// History enables GET /history.
	History History
	// CookieSecure marks the session cookie Secure (always true in production;
	// false only for local http).
	CookieSecure bool
	// CrossSiteCookie sends the session cookie as SameSite=None, for a web app
	// on a different site. Off (Lax) by default. Only valid with CookieSecure.
	CrossSiteCookie bool
	// SessionTTL is the cookie lifetime; it should match the identity service.
	SessionTTL time.Duration
	// Edge adds CORS, the cross-site write check and rate limits in front of
	// the router. The zero value leaves the router as it is.
	Edge Edge
}

// Gate decides whether a signed-in user may use the money-related areas.
type Gate interface {
	RequireDisbursement(ctx context.Context, p identity.Principal, a access.Action) error
}

// New returns the router. Patterns carry the method, so a wrong method is a 405.
func New(d Deps) http.Handler {
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	h := &handlers{Deps: d}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.health)
	if h.WebhookProvider == "" {
		h.WebhookProvider = "hepaid"
	}
	if h.WebhookSignatureHeader == "" {
		h.WebhookSignatureHeader = SignatureHeader
	}
	mux.HandleFunc("POST /webhooks/"+h.WebhookProvider, h.providerWebhook)
	if d.Identity != nil {
		h.authRoutes(mux)
	}
	if d.Catalog != nil && d.Identity != nil {
		h.customerRoutes(mux)
	}
	if d.KYC != nil && d.Identity != nil {
		h.kycRoutes(mux)
	}
	if d.History != nil && d.Identity != nil {
		h.historyRoutes(mux)
	}
	if d.Dashboard != nil && d.Identity != nil {
		h.dashboardRoutes(mux)
	}
	if d.Profiles != nil && d.Identity != nil {
		h.profileRoutes(mux)
	}
	if d.Transactions != nil && d.Identity != nil {
		h.transactionRoutes(mux)
	}
	if d.Export != nil && d.Identity != nil {
		h.exportRoutes(mux)
	}
	if d.Notifications != nil && d.Identity != nil {
		h.notificationRoutes(mux)
	}
	if d.RunNow != nil && d.Identity != nil {
		h.runNowRoutes(mux)
	}
	if d.WalletMove != nil && d.Identity != nil {
		h.walletMoveRoutes(mux)
	}
	if d.Salary != nil && d.Identity != nil {
		h.salaryRoutes(mux)
	}
	// secured is outermost: every answer, the edge's own refusals included,
	// carries the security headers and knows which client asked.
	return secured(d.Edge.wrap(mux, h), d.Edge.TrustedProxyHops)
}

type handlers struct{ Deps }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// health answers 200 when the process is up and the database answers within
// two seconds, 503 otherwise. The body never says why.
func (h *handlers) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := h.DB.Ping(ctx); err != nil {
		h.Log.Error("health check: database unreachable", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// providerWebhook maps the outcome to what the provider should do next:
//
//	200  accepted, or already handled (a duplicate): do not resend
//	400  signed but unusable: resending will not help
//	401  signature missing or wrong: nothing was read or stored
//	500  we could not process it: resend later
//
// Nothing about the body or the error text goes back to the caller.
func (h *handlers) providerWebhook(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unreadable body"})
		return
	}
	res, err := h.Webhook.Handle(r.Context(), body, r.Header.Get(h.WebhookSignatureHeader))
	switch {
	case err == nil:
		h.Log.Info("webhook handled", "kind", res.Kind, "duplicate", res.Duplicate)
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "duplicate": res.Duplicate})
	case errors.Is(err, webhook.ErrInvalidSignature):
		h.Log.Warn("webhook rejected: bad signature")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid signature"})
	case errors.Is(err, webhook.ErrMalformed):
		h.Log.Warn("webhook rejected: malformed event")
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "malformed event"})
	default:
		h.Log.Error("webhook processing failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "processing failed"})
	}
}
