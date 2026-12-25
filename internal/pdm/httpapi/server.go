package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
)

// Version is the PDM server version reported by the health endpoint.
const Version = "dev"

const maxRequestBodyBytes = 1 << 20

// Config configures the PDM HTTP handler.
type Config struct {
	DB             *storage.DB
	Service        *service.Service
	BootstrapToken string
	BootstrapUser  model.User
}

// Handler exposes the PDM HTTP API: the single product-facing API entry point
// defined by the System Overview.
type Handler struct {
	db             *storage.DB
	service        *service.Service
	bootstrapToken []byte
	bootstrapUser  model.User
}

// NewHandler builds the PDM HTTP handler.
func NewHandler(cfg Config) http.Handler {
	h := &Handler{
		db:             cfg.DB,
		service:        cfg.Service,
		bootstrapToken: []byte(cfg.BootstrapToken),
		bootstrapUser:  cfg.BootstrapUser,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.healthz)

	mux.Handle("POST /api/v1/projects", h.authenticate(http.HandlerFunc(h.createProject)))
	mux.Handle("GET /api/v1/projects", h.authenticate(http.HandlerFunc(h.listProjects)))
	mux.Handle("GET /api/v1/projects/{project}", h.authenticate(http.HandlerFunc(h.getProject)))
	mux.Handle("POST /api/v1/projects/{project}/repos", h.authenticate(http.HandlerFunc(h.createRepository)))
	mux.Handle("GET /api/v1/projects/{project}/repos", h.authenticate(http.HandlerFunc(h.listRepositories)))
	mux.Handle("GET /api/v1/projects/{project}/repos/{repo}", h.authenticate(http.HandlerFunc(h.getRepository)))
	return mux
}

func (h *Handler) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok || len(h.bootstrapToken) == 0 ||
			subtle.ConstantTimeCompare([]byte(token), h.bootstrapToken) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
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

type createProjectRequest struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
}

type createRepositoryRequest struct {
	Slug       string `json:"slug"`
	Visibility string `json:"visibility"`
}

type projectsResponse struct {
	Projects []model.Project `json:"projects"`
}

type repositoriesResponse struct {
	Repositories []model.Repository `json:"repositories"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) {
	var req createProjectRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	project, err := h.service.CreateProject(r.Context(), h.bootstrapUser, service.CreateProjectInput{
		Slug:       req.Slug,
		Name:       req.Name,
		Visibility: req.Visibility,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/projects/"+project.Slug)
	writeJSON(w, http.StatusCreated, project)
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := h.service.ListProjects(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if projects == nil {
		projects = []model.Project{}
	}
	writeJSON(w, http.StatusOK, projectsResponse{Projects: projects})
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) {
	project, err := h.service.GetProject(r.Context(), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (h *Handler) createRepository(w http.ResponseWriter, r *http.Request) {
	var req createRepositoryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	projectSlug := r.PathValue("project")
	repository, err := h.service.CreateRepository(r.Context(), h.bootstrapUser, projectSlug, service.CreateRepositoryInput{
		Slug:       req.Slug,
		Visibility: req.Visibility,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/projects/"+projectSlug+"/repos/"+repository.Slug)
	writeJSON(w, http.StatusCreated, repository)
}

func (h *Handler) listRepositories(w http.ResponseWriter, r *http.Request) {
	repositories, err := h.service.ListRepositories(r.Context(), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if repositories == nil {
		repositories = []model.Repository{}
	}
	writeJSON(w, http.StatusOK, repositoriesResponse{Repositories: repositories})
}

func (h *Handler) getRepository(w http.ResponseWriter, r *http.Request) {
	repository, err := h.service.GetRepository(r.Context(), r.PathValue("project"), r.PathValue("repo"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repository)
}

func bearerToken(header string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return "", false
	}
	return token, true
}

func requestMeta(r *http.Request) service.RequestMeta {
	ipAddress := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ipAddress); err == nil {
		ipAddress = host
	}
	return service.RequestMeta{
		Origin:    audit.OriginAPI,
		IPAddress: ipAddress,
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return errors.New("request body must be a valid JSON object")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON value")
	}
	return nil
}

func writeServiceError(w http.ResponseWriter, err error) {
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		writeError(w, statusForCode(domainErr.Code), domainErr.Code, domainErr.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
}

func statusForCode(code string) int {
	switch code {
	case "invalid_slug", "invalid_name", "invalid_visibility", "invalid_request", "visibility_exceeds_project":
		return http.StatusBadRequest
	case "not_found":
		return http.StatusNotFound
	case "project_exists", "repository_exists":
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorEnvelope{Error: apiError{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
