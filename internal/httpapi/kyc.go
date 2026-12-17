package httpapi

import (
	"context"
	"net/http"

	"paysplit/internal/access"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

// KYC is what the verification endpoints need from kyc.Flow.
type KYC interface {
	SubmitIdentity(ctx context.Context, userID string, idType kyc.IDType, number string) (kyc.Submission, error)
	Profile(ctx context.Context, userID string) (kyc.Profile, error)
	SandboxApproveLiveness(ctx context.Context, userID string) (kyc.Status, error)
}

func (h *handlers) kycRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /kyc/status", h.require(h.kycStatus))
	mux.HandleFunc("POST /kyc/identity", h.require(h.kycIdentity))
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
