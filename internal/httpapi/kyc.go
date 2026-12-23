package httpapi

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

// KYC is what the verification endpoints need from kyc.Flow.
type KYC interface {
	SubmitIdentity(ctx context.Context, userID string, idType kyc.IDType, number string) (kyc.Submission, error)
	Profile(ctx context.Context, userID string) (kyc.Profile, error)
	SandboxApproveLiveness(ctx context.Context, userID string) (kyc.Status, error)
	StartLiveness(ctx context.Context, userID string) (kyc.LivenessStart, error)
	CompleteLiveness(ctx context.Context, userID string) (kyc.Submission, error)
}

func (h *handlers) kycRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /kyc/status", h.require(h.kycStatus))
	mux.HandleFunc("POST /kyc/identity", h.require(h.kycIdentity))
	mux.HandleFunc("POST /kyc/liveness/start", h.require(h.kycLivenessStart))
	mux.HandleFunc("POST /kyc/liveness/complete", h.require(h.kycLivenessComplete))
	mux.HandleFunc("GET /kyc/liveness/return", h.require(h.kycLivenessReturn))
	if h.KYCSandbox {
		mux.HandleFunc("POST /kyc/sandbox-approve", h.require(h.kycSandboxApprove))
	}
}

type kycJSON struct {
	Status        string `json:"status"`
	IdentityCheck string `json:"identity_check,omitempty"`
	LivenessCheck string `json:"liveness_check,omitempty"`
	NextStep      string `json:"next_step"`
	Message       string `json:"message,omitempty"`
}

func (h *handlers) kycStatus(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	pr, err := h.KYC.Profile(r.Context(), p.UserID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, kycJSON{Status: string(pr.Status), IdentityCheck: string(pr.Identity),
		LivenessCheck: string(pr.Liveness), NextStep: access.NextStep(pr.Status)})
}

// kycIdentity checks a BVN or a NIN (exactly one of the two). A failed or not-found check is an answer, not an
// error (200 with the status); only trouble on our side or the vendor's is.
func (h *handlers) kycIdentity(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if !p.EmailVerified {
		h.fail(w, r, identity.ErrEmailNotVerified)
		return
	}
	var in struct {
		BVN string `json:"bvn"`
		NIN string `json:"nin"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	idType, number := kyc.BVN, in.BVN
	if in.NIN != "" {
		idType, number = kyc.NIN, in.NIN
	}
	if (in.BVN != "") == (in.NIN != "") {
		writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: "validation", Fields: map[string]string{"bvn": "send exactly one of bvn or nin"}})
		return
	}
	sub, err := h.KYC.SubmitIdentity(r.Context(), p.UserID, idType, number)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, kycJSON{Status: string(sub.Status), IdentityCheck: string(sub.Check),
		NextStep: access.NextStep(sub.Status), Message: sub.Message})
}

// kycSandboxApprove passes the liveness step without a liveness check. The
// route exists only when the process was started with it enabled, which the
// config allows only against sandbox providers.
func (h *handlers) kycSandboxApprove(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if !p.EmailVerified {
		h.fail(w, r, identity.ErrEmailNotVerified)
		return
	}
	st, err := h.KYC.SandboxApproveLiveness(r.Context(), p.UserID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, kycJSON{Status: string(st), NextStep: access.NextStep(st),
		Message: "Sandbox only: the liveness step was marked passed without a check."})
}

// kycLivenessStart opens a liveness check and returns the link the user opens
// to take it. The link carries a secret: it goes to this user only.
func (h *handlers) kycLivenessStart(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if !p.EmailVerified {
		h.fail(w, r, identity.ErrEmailNotVerified)
		return
	}
	st, err := h.KYC.StartLiveness(r.Context(), p.UserID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := map[string]any{"url": st.URL,
		"next_step": "Open the link, take the liveness check, then call POST /kyc/liveness/complete (or just come back through the redirect)."}
	if !st.ExpiresAt.IsZero() {
		out["expires_at"] = st.ExpiresAt.UTC().Format(time.RFC3339)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, out)
}

// kycLivenessComplete checks the user's own open liveness session with the
// vendor and, if it passed, matches the face to their BVN. Nothing in the
// request is used: not an id, not a status.
func (h *handlers) kycLivenessComplete(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if !p.EmailVerified {
		h.fail(w, r, identity.ErrEmailNotVerified)
		return
	}
	sub, err := h.KYC.CompleteLiveness(r.Context(), p.UserID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, kycJSON{Status: string(sub.Status), LivenessCheck: string(sub.Check),
		NextStep: access.NextStep(sub.Status), Message: sub.Message})
}

// kycLivenessReturn is where the vendor sends the user after the check. The
// query string is ignored: it is whatever anyone typed, so the answer comes
// from the vendor, for the signed-in user's own session, exactly as in
// complete. The user then lands on KYCReturnURL (with kyc_status added) or on a
// plain page. A GET that does this work is harmless to repeat: at worst it uses
// a rate-limited attempt on the caller's own session.
func (h *handlers) kycLivenessReturn(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if !p.EmailVerified {
		h.fail(w, r, identity.ErrEmailNotVerified)
		return
	}
	sub, err := h.KYC.CompleteLiveness(r.Context(), p.UserID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if h.KYCReturnURL != "" {
		if u, err := url.Parse(h.KYCReturnURL); err == nil {
			q := u.Query()
			q.Set("kyc_status", string(sub.Status))
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.String(), http.StatusSeeOther)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<!doctype html><meta charset=utf-8><title>PaySplit</title><p>Verification status: " +
		html.EscapeString(string(sub.Status)) + "</p><p>" + html.EscapeString(sub.Message) + "</p><p>You can close this tab.</p>"))
}
