package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"parametron/internal/pdm/storage"
)

// Version is the PDM server version reported by the health endpoint.
const Version = "dev"

// Handler exposes the PDM HTTP API. It is the single product-facing API entry
// point defined by the System Overview; only /healthz exists in the bootstrap.
type Handler struct {
	db *storage.DB
}

// NewHandler builds the PDM HTTP handler around the storage handle.
func NewHandler(db *storage.DB) http.Handler {
	h := &Handler{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", h.healthz)
	return mux
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.db != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := h.db.PingContext(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"service": "parametron-pdm",
		"version": Version,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
