package httpapi

import (
	"context"
	"net/http"

	"paysplit/internal/export"
	"paysplit/internal/identity"
)

// Exporter is what GET /me/export needs from export.Service.
type Exporter interface {
	Export(ctx context.Context, p identity.Principal) (export.Bundle, error)
}

func (h *handlers) exportRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /me/export", h.require(h.exportGet))
}

// exportGet returns the signed-in user's data as a JSON download. The whole
// document is built before anything is written, so a failure is a normal
// error response and never a half-sent file.
func (h *handlers) exportGet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	b, err := h.Export.Export(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="paysplit-export-`+b.ExportedAt.Format("2006-01-02")+`.json"`)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, b)
}
