package httpapi

import (
	"context"
	"net/http"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/notifications"
)

// Notifications is what the notification endpoints need from notifications.Service.
type Notifications interface {
	List(ctx context.Context, p identity.Principal, unreadOnly bool, limit, offset int) (notifications.Page, error)
	MarkRead(ctx context.Context, p identity.Principal, id string) error
	Preferences(ctx context.Context, p identity.Principal) (notifications.Preferences, error)
	UpdatePreferences(ctx context.Context, p identity.Principal, patch notifications.PreferencesPatch) (notifications.Preferences, error)
}

func (h *handlers) notificationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /notifications", h.require(h.listNotifications))
	mux.HandleFunc("POST /notifications/{id}/read", h.require(h.readNotification))
	// Open to every signed-in user, like the notifications themselves.
	mux.HandleFunc("GET /me/notification-preferences", h.require(h.getNotificationPreferences))
	mux.HandleFunc("PATCH /me/notification-preferences", h.require(h.patchNotificationPreferences))
}

type preferencesJSON struct {
	EmailReceipts  bool `json:"email_receipts"`
	EmailSummaries bool `json:"email_summaries"`
	EmailReminders bool `json:"email_reminders"`
}

func (h *handlers) getNotificationPreferences(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	pr, err := h.Notifications.Preferences(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, preferencesJSON(pr))
}

// patchNotificationPreferences changes only the fields that are sent. Unknown
// fields are refused by decode, and a body with no known field is a 422.
func (h *handlers) patchNotificationPreferences(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in struct {
		EmailReceipts  *bool `json:"email_receipts"`
		EmailSummaries *bool `json:"email_summaries"`
		EmailReminders *bool `json:"email_reminders"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	pr, err := h.Notifications.UpdatePreferences(r.Context(), p, notifications.PreferencesPatch{
		EmailReceipts: in.EmailReceipts, EmailSummaries: in.EmailSummaries, EmailReminders: in.EmailReminders,
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, preferencesJSON(pr))
}

type notificationJSON struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Read      bool      `json:"read"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *handlers) listNotifications(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	limit, err := intParam(r, "limit", notifications.DefaultLimit, 1, notifications.MaxLimit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	offset, err := intParam(r, "offset", 0, 0, 1_000_000)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	unread := false
	switch r.URL.Query().Get("unread") {
	case "", "false":
	case "true":
		unread = true
	default:
		h.fail(w, r, errBadRequest("unread must be true or false"))
		return
	}
	pg, err := h.Notifications.List(r.Context(), p, unread, limit, offset)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	items := make([]notificationJSON, 0, len(pg.Items))
	for _, n := range pg.Items {
		items = append(items, notificationJSON{n.ID, n.Kind, n.Title, n.Body, n.Read, n.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": items, "unread": pg.Unread, "limit": pg.Limit, "offset": pg.Offset, "has_more": pg.HasMore})
}

func (h *handlers) readNotification(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if err := h.Notifications.MarkRead(r.Context(), p, r.PathValue("id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
