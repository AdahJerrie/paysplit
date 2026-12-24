package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/catalog"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/notifications"
	"paysplit/internal/runnow"
	"paysplit/internal/salaryacct"
	"paysplit/internal/transactions"
	"paysplit/internal/walletmove"
)

// SessionCookie is the cookie that carries the session token.
const SessionCookie = "paysplit_session"

// maxJSONBody is far above any real request body.
const maxJSONBody = 64 << 10

type ctxKey struct{}

// authed is a handler that runs only for a signed-in user.
type authed func(w http.ResponseWriter, r *http.Request, p identity.Principal)

// require turns a session cookie into a Principal. Anything that is not a live
// session is the same 401, whatever the reason.
func (h *handlers) require(next authed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(SessionCookie)
		if err != nil {
			h.fail(w, r, identity.ErrUnauthenticated)
			return
		}
		p, err := h.Identity.Authenticate(r.Context(), c.Value)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		next(w, r, p)
	}
}

// approved is require plus the approval gate: the caller must also have a
// verified email and approved KYC. A refusal is the same 403 kyc_required (with
// the next step) that the restricted actions give, and it is audited.
func (h *handlers) approved(next authed) http.HandlerFunc {
	return h.require(func(w http.ResponseWriter, r *http.Request, p identity.Principal) {
		if h.Gate != nil {
			if err := h.Gate.RequireDisbursement(r.Context(), p, access.UseService); err != nil {
				h.fail(w, r, err)
				return
			}
		}
		next(w, r, p)
	})
}

// decode reads a JSON body: JSON content type only (a browser cannot send that
// cross-site without a preflight), size-limited, no unknown fields, one value.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return errBadRequest("send the body as application/json")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return errTooLarge
		}
		return errBadRequest("the request body is not valid for this endpoint")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errBadRequest("the request body must hold one JSON object")
	}
	return nil
}

type badRequest struct{ msg string }

func (e *badRequest) Error() string { return e.msg }
func errBadRequest(m string) error  { return &badRequest{m} }

var errTooLarge = errors.New("request body too large")

type errorBody struct {
	Error    string            `json:"error"`
	Message  string            `json:"message,omitempty"`
	Fields   map[string]string `json:"fields,omitempty"`
	Status   string            `json:"kyc_status,omitempty"`
	NextStep string            `json:"next_step,omitempty"`
}

// fail maps an error to a status and a body the client can act on. Anything
// unrecognised is a bare 500: its text goes to the log, never to the caller.
func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	var (
		bad  *badRequest
		val  *identity.ValidationError
		kycE *access.KYCRequiredError
		conf *catalog.ConflictError
	)
	switch {
	case errors.As(err, &bad):
		writeJSON(w, 400, errorBody{Error: "bad_request", Message: bad.msg})
	case errors.Is(err, errTooLarge):
		writeJSON(w, 413, errorBody{Error: "too_large"})
	case errors.As(err, &val):
		writeJSON(w, 422, errorBody{Error: "validation", Fields: val.Fields})
	case errors.Is(err, identity.ErrInvalidCredentials):
		writeJSON(w, 401, errorBody{Error: "invalid_credentials", Message: "invalid email or password"})
	case errors.Is(err, identity.ErrUnauthenticated):
		writeJSON(w, 401, errorBody{Error: "unauthenticated"})
	case errors.Is(err, identity.ErrEmailNotVerified):
		writeJSON(w, 403, errorBody{Error: "email_not_verified", Message: "verify your email address first"})
	case errors.Is(err, identity.ErrRateLimited), errors.Is(err, kyc.ErrRateLimited):
		w.Header().Set("Retry-After", "900")
		writeJSON(w, 429, errorBody{Error: "rate_limited", Message: "too many attempts, try again later"})
	case errors.Is(err, identity.ErrInvalidToken):
		writeJSON(w, 400, errorBody{Error: "invalid_token", Message: "this link is invalid or has expired"})
	case errors.Is(err, kyc.ErrInvalidInput):
		writeJSON(w, 422, errorBody{Error: "validation", Fields: map[string]string{"bvn": "must be an 11-digit number"}})
	case errors.Is(err, kyc.ErrIdentifierInUse):
		writeJSON(w, 422, errorBody{Error: "validation", Fields: map[string]string{"id_number": "this number cannot be used for verification"}})
	case errors.Is(err, kyc.ErrUnavailable):
		w.Header().Set("Retry-After", "60")
		writeJSON(w, 503, errorBody{Error: "verification_unavailable", Message: "verification is not available right now, try again shortly"})
	case errors.Is(err, kyc.ErrAlreadyVerified):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "your identity is already verified"})
	case errors.Is(err, kyc.ErrIdentityNotVerified):
		writeJSON(w, 409, errorBody{Error: "identity_required", Message: "verify your BVN first (POST /kyc/identity)"})
	case errors.Is(err, kyc.ErrBVNRequired):
		writeJSON(w, 409, errorBody{Error: "bvn_required", Message: "the liveness check needs a BVN: submit your BVN with POST /kyc/identity"})
	case errors.Is(err, kyc.ErrNoLivenessSession):
		writeJSON(w, 409, errorBody{Error: "no_liveness_session", Message: "start a liveness check first (POST /kyc/liveness/start)"})
	case errors.Is(err, transactions.ErrNotFound):
		writeJSON(w, 404, errorBody{Error: "not_found"})
	case errors.Is(err, transactions.ErrNoReceipt):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "a receipt is available once the transaction is successful"})
	case errors.Is(err, transactions.ErrTooLarge):
		writeJSON(w, 422, errorBody{Error: "validation", Message: "that period holds too many transactions for one statement, choose a shorter one"})
	case errors.Is(err, notifications.ErrNotFound):
		writeJSON(w, 404, errorBody{Error: "not_found"})
	case errors.Is(err, notifications.ErrEmptyPatch):
		writeJSON(w, 422, errorBody{Error: "validation", Message: "send at least one of email_receipts, email_summaries, email_reminders"})
	case errors.Is(err, runnow.ErrNothingToSplit):
		writeJSON(w, 404, errorBody{Error: "not_found", Message: "no salary credit is waiting to be split"})
	case errors.Is(err, catalog.ErrNameEnquiryUnavailable):
		h.Log.Warn("name enquiry unavailable", "error", err.Error())
		w.Header().Set("Retry-After", "30")
		writeJSON(w, 503, errorBody{Error: "name_enquiry_unavailable", Message: "we could not check that account name right now, nothing was saved, try again shortly"})
	case errors.Is(err, runnow.ErrBalanceChanged):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "your salary balance changed since you reviewed it, review it again"})
	case errors.Is(err, runnow.ErrPlanChanged):
		writeJSON(w, 409, errorBody{Error: "plan_changed", Message: "your split rules changed since you reviewed this plan, review it again"})
	case errors.Is(err, walletmove.ErrInsufficientFunds):
		writeJSON(w, 409, errorBody{Error: "insufficient_funds", Message: "that wallet does not hold that much"})
	case errors.Is(err, walletmove.ErrKeyReused):
		writeJSON(w, 409, errorBody{Error: "idempotency_key_reused", Message: "that Idempotency-Key was used for a different move, use a new key"})
	case errors.Is(err, walletmove.ErrNoSalaryAccount):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "you have no salary account to move money to"})
	case errors.Is(err, runnow.ErrNoRules):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "you have no active split rules, activate a rule first"})
	case errors.Is(err, salaryacct.ErrNotFound):
		writeJSON(w, 404, errorBody{Error: "not_found", Message: "you have no salary account yet"})
	case errors.Is(err, salaryacct.ErrRejected):
		h.Log.Warn("salary account rejected", "error", err.Error()) // code and status only, no personal data
		writeJSON(w, 422, errorBody{Error: "salary_account_rejected", Message: "we could not create your salary account, contact support"})
	case errors.Is(err, salaryacct.ErrUnavailable):
		h.Log.Warn("salary account provider unavailable", "error", err.Error())
		w.Header().Set("Retry-After", "60")
		writeJSON(w, 503, errorBody{Error: "salary_account_unavailable", Message: "the salary account service is not available right now, try again shortly"})
	case errors.Is(err, kyc.ErrNoIdentifier):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "no verified identity is on file, verify your identity again"})
	case errors.As(err, &kycE):
		writeJSON(w, 403, errorBody{Error: "kyc_required", Status: string(kycE.Status), NextStep: access.NextStep(kycE.Status)})
	case errors.Is(err, access.ErrNotFound):
		writeJSON(w, 404, errorBody{Error: "not_found"})
	case errors.As(err, &conf):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: conf.Reason})
	case errors.Is(err, catalog.ErrDuplicateDestination):
		writeJSON(w, 409, errorBody{Error: "conflict", Message: "that destination already has a rule"})
	default:
		h.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err.Error())
		writeJSON(w, 500, errorBody{Error: "internal"})
	}
}

func (h *handlers) sameSite() http.SameSite {
	if h.CrossSiteCookie && h.CookieSecure {
		return http.SameSiteNoneMode
	}
	return http.SameSiteLaxMode
}

func (h *handlers) setSession(w http.ResponseWriter, token string) {
	ttl := h.SessionTTL
	if ttl == 0 {
		ttl = identity.DefaultConfig().SessionTTL
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: token, Path: "/", HttpOnly: true,
		Secure: h.CookieSecure, SameSite: h.sameSite(), Expires: time.Now().Add(ttl), MaxAge: int(ttl.Seconds())})
}

func (h *handlers) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: h.CookieSecure, SameSite: h.sameSite(), MaxAge: -1})
}
