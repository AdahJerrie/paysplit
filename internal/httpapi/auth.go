package httpapi

import (
	"context"
	"net/http"

	"paysplit/internal/identity"
)

// Identity is what the auth endpoints need from the identity service.
type Identity interface {
	Register(ctx context.Context, in identity.RegisterInput) error
	VerifyEmail(ctx context.Context, token string) error
	ResendVerification(ctx context.Context, email string) error
	Login(ctx context.Context, email, password string) (identity.LoginResult, error)
	Authenticate(ctx context.Context, token string) (identity.Principal, error)
	Logout(ctx context.Context, p identity.Principal, token string) error
	RequestPasswordReset(ctx context.Context, email string) error
	ResetPassword(ctx context.Context, token, password, confirm string) error
}

func (h *handlers) authRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/register", h.register)
	mux.HandleFunc("POST /auth/verify-email", h.verifyEmail)
	mux.HandleFunc("POST /auth/resend-verification", h.resendVerification)
	mux.HandleFunc("POST /auth/login", h.login)
	mux.HandleFunc("POST /auth/logout", h.require(h.logout))
	mux.HandleFunc("POST /auth/forgot-password", h.forgotPassword)
	mux.HandleFunc("POST /auth/reset-password", h.resetPassword)
	mux.HandleFunc("GET /me", h.require(h.me))
}

// accepted is the answer whenever the response must not reveal whether an
// account exists (register, resend, forgot-password).
func accepted(w http.ResponseWriter) {
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (h *handlers) register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FirstName       string `json:"first_name"`
		LastName        string `json:"last_name"`
		Email           string `json:"email"`
		Password        string `json:"password"`
		ConfirmPassword string `json:"confirm_password"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.Identity.Register(r.Context(), identity.RegisterInput{FirstName: in.FirstName, LastName: in.LastName,
		Email: in.Email, Password: in.Password, ConfirmPassword: in.ConfirmPassword}); err != nil {
		h.fail(w, r, err)
		return
	}
	accepted(w)
}

func (h *handlers) verifyEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.Identity.VerifyEmail(r.Context(), in.Token); err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "verified"})
}

func (h *handlers) resendVerification(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.Identity.ResendVerification(r.Context(), in.Email); err != nil {
		h.fail(w, r, err)
		return
	}
	accepted(w)
}

func (h *handlers) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	res, err := h.Identity.Login(r.Context(), in.Email, in.Password)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.setSession(w, res.Token) // the token travels only in the cookie, never in the body
	writeJSON(w, http.StatusOK, map[string]string{"status": "signed_in"})
}

func (h *handlers) logout(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	c, _ := r.Cookie(SessionCookie)
	if err := h.Identity.Logout(r.Context(), p, c.Value); err != nil {
		h.fail(w, r, err)
		return
	}
	h.clearSession(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) forgotPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.Identity.RequestPasswordReset(r.Context(), in.Email); err != nil {
		h.fail(w, r, err)
		return
	}
	accepted(w)
}

func (h *handlers) resetPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token           string `json:"token"`
		Password        string `json:"password"`
		ConfirmPassword string `json:"confirm_password"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.Identity.ResetPassword(r.Context(), in.Token, in.Password, in.ConfirmPassword); err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "password_changed"})
}

func (h *handlers) me(w http.ResponseWriter, _ *http.Request, p identity.Principal) {
	writeJSON(w, http.StatusOK, map[string]any{"user_id": p.UserID, "email_verified": p.EmailVerified})
}
