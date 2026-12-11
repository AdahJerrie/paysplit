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
}

func (h *handlers) notificationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /notifications", h.require(h.listNotifications))
	mux.HandleFunc("POST /notifications/{id}/read", h.require(h.readNotification))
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
