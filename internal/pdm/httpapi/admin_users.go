package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func (h *Handler) changePassword(w http.ResponseWriter, r *http.Request) {
	var req service.ChangePasswordInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := h.service.ChangePassword(r.Context(), requestActor(r), req, requestToken(r), requestMeta(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changed": true})
}

func parseAdminUserListQuery(r *http.Request) (limit, offset int, err error) {
	for key := range r.URL.Query() {
		if key != "limit" && key != "offset" {
			return 0, 0, model.NewError("invalid_request", "unknown user list query parameter: "+key)
		}
	}
	limit = 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		value, parseErr := parsePositiveInt(raw)
		if parseErr != nil || value > 200 {
			return 0, 0, model.NewError("invalid_request", "limit must be between 1 and 200")
		}
		limit = value
	}
	offset = 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		value, parseErr := parseNonNegativeInt(raw)
		if parseErr != nil {
			return 0, 0, model.NewError("invalid_request", "offset must be zero or positive")
		}
		offset = value
	}
	return limit, offset, nil
}

func parsePositiveInt(raw string) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, errors.New("must be positive")
	}
	return value, nil
}

func parseNonNegativeInt(raw string) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, errors.New("must be non-negative")
	}
	return value, nil
}

func (h *Handler) listAdminUsers(w http.ResponseWriter, r *http.Request) {
	limit, offset, err := parseAdminUserListQuery(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.ListAdminUsers(r.Context(), requestActor(r), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getAdminUser(w http.ResponseWriter, r *http.Request) {
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	result, err := h.service.GetAdminUserDetail(r.Context(), requestActor(r), userID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type adminCreateUserRequest struct {
	Username           string  `json:"username"`
	Email              string  `json:"email"`
	Password           string  `json:"password"`
	Role               *string `json:"role,omitempty"`
	MustChangePassword *bool   `json:"must_change_password,omitempty"`
	SendEmail          bool    `json:"send_email,omitempty"`
	ServerAddress      string  `json:"server_address,omitempty"`
}

func (h *Handler) createAdminUser(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	var req adminCreateUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.CreateAdminUser(r.Context(), requestActor(r), service.CreateUserInput{
		Username: req.Username, Email: req.Email, Password: req.Password,
		Role: req.Role, MustChangePassword: req.MustChangePassword,
		SendEmail: req.SendEmail, ServerAddress: req.ServerAddress,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/admin/users/"+strconv.FormatInt(result.ID, 10))
	writeJSON(w, http.StatusCreated, result)
}

func (h *Handler) setAdminUserPassword(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	var req service.AdminSetPasswordInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	emailStatus, err := h.service.SetAdminUserPassword(r.Context(), requestActor(r), userID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"email": emailStatus})
}

func (h *Handler) signOutAdminUser(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	result, err := h.service.AdminSignOutUser(r.Context(), requestActor(r), userID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type disableUserRequest struct {
	ReleaseLocks bool `json:"release_locks"`
}

func (h *Handler) setUserDisabledWithBody(w http.ResponseWriter, r *http.Request, disabled bool) {
	userID, ok := parseUserID(r)
	if !ok {
		writeServiceError(w, model.ErrUserNotFound)
		return
	}
	var req disableUserRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	user, err := h.service.SetUserDisabledWithReleaseLocks(r.Context(), requestActor(r), userID, disabled, disabled && req.ReleaseLocks, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}
