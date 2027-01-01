package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type apiTokensResponse struct {
	Tokens []model.APIToken `json:"tokens"`
}

type logoutResponse struct {
	Revoked bool `json:"revoked"`
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var req service.LoginInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	session, err := h.service.Login(r.Context(), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	revoked, err := h.service.Logout(r.Context(), requestActor(r), requestToken(r), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, logoutResponse{Revoked: revoked})
}

func (h *Handler) authMe(w http.ResponseWriter, r *http.Request) {
	me, err := h.service.GetAuthMe(r.Context(), requestActor(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, me)
}

type legacyCreateUserRequest struct {
	Username        string  `json:"username"`
	Email           string  `json:"email"`
	Password        string  `json:"password"`
	IsInstanceAdmin *bool   `json:"is_instance_admin,omitempty"`
	Role            *string `json:"role,omitempty"`
}

func (h *Handler) createUser(w http.ResponseWriter, r *http.Request) {
	var req legacyCreateUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	legacyDefault := false
	user, err := h.service.CreateUser(r.Context(), requestActor(r), service.CreateUserInput{
		Username: req.Username, Email: req.Email, Password: req.Password,
		IsInstanceAdmin: req.IsInstanceAdmin, Role: req.Role,
		MustChangePassword: &legacyDefault,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/users/"+strconv.FormatInt(user.ID, 10))
	writeJSON(w, http.StatusCreated, user)
}

func (h *Handler) listUsers(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	for key := range query {
		if key != "limit" && key != "offset" {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown user list query parameter: "+key)
			return
		}
	}
	limit := 0
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 200")
			return
		}
		limit = value
	}
	offset := 0
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "offset must be zero or positive")
			return
		}
		offset = value
	}
	result, err := h.service.ListUsers(r.Context(), requestActor(r), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func parseUserID(r *http.Request) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func (h *Handler) getUser(w http.ResponseWriter, r *http.Request) {
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	user, err := h.service.GetUser(r.Context(), requestActor(r), userID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

func (h *Handler) disableUser(w http.ResponseWriter, r *http.Request) {
	h.setUserDisabledWithBody(w, r, true)
}

func (h *Handler) enableUser(w http.ResponseWriter, r *http.Request) {
	h.setUserDisabled(w, r, false)
}

func (h *Handler) setUserDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	user, err := h.service.SetUserDisabled(r.Context(), requestActor(r), userID, disabled, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

type updateAdminUserRequest struct {
	Role                *string         `json:"role,omitempty"`
	Username            *string         `json:"username,omitempty"`
	Email               *string         `json:"email,omitempty"`
	ProjectLimit        json.RawMessage `json:"project_limit,omitempty"`
	ProjectLimitDefault *bool           `json:"project_limit_default,omitempty"`
}

func (h *Handler) updateAdminUser(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	var req updateAdminUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	input := service.UpdateAdminUserInput{Role: req.Role, Username: req.Username, Email: req.Email}
	if len(req.ProjectLimit) > 0 {
		input.ProjectLimitSet = true
		if strings.TrimSpace(string(req.ProjectLimit)) != "null" {
			var limit int64
			if err := json.Unmarshal(req.ProjectLimit, &limit); err != nil || limit < 1 {
				writeError(w, http.StatusBadRequest, "invalid_request", "project_limit must be 1 or more, or null for no limit")
				return
			}
			input.ProjectLimit = &limit
		}
	}
	if req.ProjectLimitDefault != nil {
		if !*req.ProjectLimitDefault {
			writeError(w, http.StatusBadRequest, "invalid_request", "project_limit_default must be true when provided")
			return
		}
		input.ProjectLimitDefault = true
	}
	result, err := h.service.UpdateAdminUser(r.Context(), requestActor(r), userID, input, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listProjectUsers(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.ListProjectUsers(r.Context(), requestActor(r), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) issueAPIToken(w http.ResponseWriter, r *http.Request) {
	var req service.CreateAPITokenInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	issued, err := h.service.IssueAPIToken(r.Context(), requestActor(r), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/auth/tokens/"+strconv.FormatInt(issued.ID, 10))
	writeJSON(w, http.StatusCreated, issued)
}

func (h *Handler) listAPITokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := h.service.ListAPITokens(r.Context(), requestActor(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apiTokensResponse{Tokens: tokens})
}

func (h *Handler) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	tokenID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrAPITokenNotFound)
		return
	}
	token, err := h.service.RevokeAPIToken(r.Context(), requestActor(r), tokenID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, token)
}

func (h *Handler) rotateBootstrapToken(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.RotateBootstrapToken(r.Context(), requestActor(r), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) disableBootstrapToken(w http.ResponseWriter, r *http.Request) {
	status, err := h.service.DisableBootstrapToken(r.Context(), requestActor(r), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}
