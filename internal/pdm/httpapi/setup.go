package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

const (
	setupCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	setupCodeLength   = 8
	setupLockLimit    = 5
	setupLockDuration = 60 * time.Second
	setupBannerRule   = "============================================"
)

// GenerateSetupCode returns an XXXX-XXXX setup code from a cryptographic
// random source without modulo bias and without 0 O 1 I L characters.
func GenerateSetupCode() (string, error) {
	characters := make([]byte, 0, setupCodeLength)
	randomBytes := make([]byte, setupCodeLength*2)
	for len(characters) < setupCodeLength {
		if _, err := rand.Read(randomBytes); err != nil {
			return "", err
		}
		for _, value := range randomBytes {
			// Reject the biased tail: 256 - (256 % 31) = 248.
			if int(value) >= 256-(256%len(setupCodeAlphabet)) {
				continue
			}
			characters = append(characters, setupCodeAlphabet[int(value)%len(setupCodeAlphabet)])
			if len(characters) == setupCodeLength {
				break
			}
		}
	}
	return string(characters[:4]) + "-" + string(characters[4:]), nil
}

// SetupCodeBanner renders the exact stdout setup block shown at startup.
func SetupCodeBanner(code string) string {
	return fmt.Sprintf("%s\n  This server is not set up yet.\n  Setup code: %s\n  Open Parametron Studio and connect to it.\n%s\n",
		setupBannerRule, code, setupBannerRule)
}

func normalizeSetupCode(value string) string {
	normalized := strings.Map(func(char rune) rune {
		if char == '-' || unicode.IsSpace(char) {
			return -1
		}
		return char
	}, value)
	return strings.ToUpper(normalized)
}

type setupStateCompany struct {
	Name    string `json:"name"`
	HasLogo bool   `json:"has_logo"`
}

type setupStateResponse struct {
	State   string             `json:"state"`
	Company *setupStateCompany `json:"company,omitempty"`
}

type setupVerifyRequest struct {
	Code string `json:"code"`
}

type setupVerifyResponse struct {
	Checks map[string]string `json:"checks"`
}

type setupCompanyRequest struct {
	Name       string `json:"name"`
	TimeZone   string `json:"time_zone"`
	LogoBase64 string `json:"logo_base64"`
}

type setupAdministratorRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type setupCompleteRequest struct {
	Code          string                     `json:"code"`
	Company       *setupCompanyRequest       `json:"company"`
	Administrator *setupAdministratorRequest `json:"administrator"`
	Approvals     *int                       `json:"approvals"`
}

func (h *Handler) setupNowUTC() time.Time {
	return h.setupNow().UTC()
}

func (h *Handler) setupCompleted(ctx context.Context) (bool, error) {
	if h.service == nil {
		return false, model.NewError("storage_failed", "setup state unavailable")
	}
	return h.service.SetupCompleted(ctx)
}

func (h *Handler) setupLockRemaining() (int, bool) {
	h.setupMu.Lock()
	defer h.setupMu.Unlock()
	if h.setupLockedUntil.IsZero() {
		return 0, false
	}
	now := h.setupNowUTC()
	if !now.Before(h.setupLockedUntil) {
		return 0, false
	}
	seconds := int(math.Ceil(h.setupLockedUntil.Sub(now).Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return seconds, true
}

func (h *Handler) setupGate(w http.ResponseWriter, r *http.Request) bool {
	completed, err := h.setupCompleted(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return false
	}
	if completed {
		h.clearSetupCode()
		writeServiceError(w, model.NewError("setup_already_done", "setup is already completed"))
		return false
	}
	if retryAfter, locked := h.setupLockRemaining(); locked {
		writeServiceError(w, model.NewErrorWithDetails("setup_code_locked", "setup code is temporarily locked",
			map[string]any{"retry_after_seconds": retryAfter}))
		return false
	}
	return true
}

func (h *Handler) checkSetupCode(input string) (status string, retryAfter int) {
	h.setupMu.Lock()
	defer h.setupMu.Unlock()
	now := h.setupNowUTC()
	if !h.setupLockedUntil.IsZero() {
		if now.Before(h.setupLockedUntil) {
			retryAfter = int(math.Ceil(h.setupLockedUntil.Sub(now).Seconds()))
			if retryAfter < 1 {
				retryAfter = 1
			}
			return "locked", retryAfter
		}
		h.setupLockedUntil = time.Time{}
	}
	normalized := normalizeSetupCode(input)
	candidate := sha256.Sum256([]byte(normalized))
	matches := h.setupCodeSet && subtle.ConstantTimeCompare(candidate[:], h.setupCodeHash[:]) == 1
	if matches {
		h.setupWrong = 0
		return "ok", 0
	}
	h.setupWrong++
	if h.setupWrong >= setupLockLimit {
		h.setupWrong = 0
		h.setupLockedUntil = now.Add(setupLockDuration)
	}
	return "invalid", 0
}

func (h *Handler) clearSetupCode() {
	h.setupMu.Lock()
	defer h.setupMu.Unlock()
	h.setupCodeSet = false
	h.setupCodeHash = [32]byte{}
	h.setupWrong = 0
	h.setupLockedUntil = time.Time{}
}

func (h *Handler) writeSetupCodeFailure(w http.ResponseWriter, status string, retryAfter int) {
	switch status {
	case "locked":
		writeServiceError(w, model.NewErrorWithDetails("setup_code_locked", "setup code is temporarily locked",
			map[string]any{"retry_after_seconds": retryAfter}))
	default:
		writeServiceError(w, model.NewError("invalid_setup_code", "setup code is invalid"))
	}
}

func (h *Handler) getSetup(w http.ResponseWriter, r *http.Request) {
	completed, err := h.setupCompleted(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if !completed {
		writeJSON(w, http.StatusOK, setupStateResponse{State: "required"})
		return
	}
	response := setupStateResponse{State: "done"}
	snapshot := h.service.ServerSettingsSnapshot()
	if snapshot.Settings.Company != nil {
		response.Company = &setupStateCompany{
			Name:    snapshot.Settings.Company.Name,
			HasLogo: snapshot.HasLogo(),
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) getSetupLogo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	snapshot := h.service.ServerSettingsSnapshot()
	if !snapshot.HasLogo() {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	w.Header().Set("Content-Type", snapshot.LogoContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(snapshot.Logo)
}

func (h *Handler) setupChecks(ctx context.Context) map[string]string {
	checks := map[string]string{
		"database": "ok",
		"storage":  "ok",
		"email":    "not_configured",
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if h.db == nil {
		checks["database"] = "error"
	} else if err := h.db.PingContext(checkCtx); err != nil {
		checks["database"] = "error"
		h.logger.Error("setup verify database check failed", "error", err)
	}
	if h.storageCheck != nil {
		if err := h.storageCheck(checkCtx); err != nil {
			checks["storage"] = "error"
			h.logger.Error("setup verify storage check failed", "error", err)
		}
	}
	return checks
}

func (h *Handler) verifySetup(w http.ResponseWriter, r *http.Request) {
	if !h.setupGate(w, r) {
		return
	}
	var req setupVerifyRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	status, retryAfter := h.checkSetupCode(req.Code)
	if status != "ok" {
		if status == "invalid" {
			if completed, err := h.setupCompleted(r.Context()); err == nil && completed {
				writeServiceError(w, model.NewError("setup_already_done", "setup is already completed"))
				return
			}
		}
		h.writeSetupCodeFailure(w, status, retryAfter)
		return
	}
	writeJSON(w, http.StatusOK, setupVerifyResponse{Checks: h.setupChecks(r.Context())})
}

func (h *Handler) completeSetup(w http.ResponseWriter, r *http.Request) {
	if !h.setupGate(w, r) {
		return
	}
	var req setupCompleteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	status, retryAfter := h.checkSetupCode(req.Code)
	if status != "ok" {
		if status == "invalid" {
			if completed, err := h.setupCompleted(r.Context()); err == nil && completed {
				writeServiceError(w, model.NewError("setup_already_done", "setup is already completed"))
				return
			}
		}
		h.writeSetupCodeFailure(w, status, retryAfter)
		return
	}
	input := service.ServerSetupInput{Approvals: req.Approvals}
	if req.Company != nil {
		input.Company = &service.ServerSetupCompanyInput{
			Name: req.Company.Name, TimeZone: req.Company.TimeZone, LogoBase64: req.Company.LogoBase64,
		}
	}
	if req.Administrator != nil {
		input.Administrator = &service.ServerSetupAdministratorInput{
			Username: req.Administrator.Username, Email: req.Administrator.Email, Password: req.Administrator.Password,
		}
	}
	session, err := h.service.CompleteServerSetup(r.Context(), input, requestMeta(r))
	if err != nil {
		if model.Code(err) == "setup_already_done" {
			h.clearSetupCode()
		}
		writeServiceError(w, err)
		return
	}
	h.clearSetupCode()
	writeJSON(w, http.StatusCreated, session)
}
