package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

func TestAuthWaitHTTPLoginPasswordChangeUnknownAndHeaders(t *testing.T) {
	env := newTestEnv(t)
	adminCreateUserHTTP(t, env, map[string]any{
		"username": "waituser", "email": "waituser@example.test", "password": "WaitPass1!",
		"role": "member", "must_change_password": false,
	})
	adminCreateUserHTTP(t, env, map[string]any{
		"username": "chguser", "email": "chguser@example.test", "password": "ChangePass1!",
		"role": "member", "must_change_password": false,
	})

	wrongLogin := func(identifier string) (int, string, int, string) {
		rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
			"username": identifier, "password": "wrong-password",
		})
		code := ""
		seconds := 0
		var body struct {
			Error struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		code = body.Error.Code
		if raw, ok := body.Error.Details["retry_after_seconds"].(float64); ok {
			seconds = int(raw)
		}
		return rec.Code, code, seconds, rec.Header().Get("Retry-After")
	}
	for i := 0; i < 4; i++ {
		status, code, _, _ := wrongLogin("waituser")
		if status != http.StatusUnauthorized || code != "invalid_credentials" {
			t.Fatalf("wrong login %d status=%d code=%q", i+1, status, code)
		}
	}
	status, code, seconds, header := wrongLogin("waituser")
	if status != http.StatusTooManyRequests || code != "too_many_sign_ins" || seconds != 30 || header != "30" {
		t.Fatalf("fifth wrong login status=%d code=%q seconds=%d Retry-After=%q", status, code, seconds, header)
	}
	// A correct password during the wait also returns 429 and the wait does not grow.
	rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "waituser@example.test", "password": "WaitPass1!",
	})
	var waitBody struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &waitBody); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusTooManyRequests || waitBody.Error.Code != "too_many_sign_ins" {
		t.Fatalf("correct login during wait status=%d body=%s", rec.Code, rec.Body.String())
	}
	retry, _ := waitBody.Error.Details["retry_after_seconds"].(float64)
	headerValue, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || retry < 1 || retry > 30 || headerValue != int(retry) {
		t.Fatalf("during wait retry_after=%v Retry-After=%q err=%v", retry, rec.Header().Get("Retry-After"), err)
	}
	var pausedCount int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE action = 'auth.login_paused'`).Scan(&pausedCount); err != nil || pausedCount != 1 {
		t.Fatalf("login_paused audit count=%d err=%v", pausedCount, err)
	}

	// Unknown names have the same fifth answer and headers.
	for i := 0; i < 4; i++ {
		status, code, _, _ := wrongLogin("no-such-user")
		if status != http.StatusUnauthorized || code != "invalid_credentials" {
			t.Fatalf("unknown wrong %d status=%d code=%q", i+1, status, code)
		}
	}
	status, code, seconds, header = wrongLogin("no-such-user")
	if status != http.StatusTooManyRequests || code != "too_many_sign_ins" || seconds != 30 || header != "30" {
		t.Fatalf("unknown fifth status=%d code=%q seconds=%d Retry-After=%q", status, code, seconds, header)
	}

	// Wrong current passwords in /auth/password share the same counter and 429 shape.
	session := loginWithPassword(t, env, "chguser", "ChangePass1!")
	for i := 0; i < 4; i++ {
		rec = env.request(t, http.MethodPost, "/api/v1/auth/password", session.Token, map[string]any{
			"current_password": "wrong-password", "new_password": "ChangedPass2!",
		})
		if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "wrong_password" {
			t.Fatalf("wrong current password %d status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodPost, "/api/v1/auth/password", session.Token, map[string]any{
		"current_password": "wrong-password", "new_password": "ChangedPass2!",
	})
	var changeBody struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &changeBody)
	retry, _ = changeBody.Error.Details["retry_after_seconds"].(float64)
	if rec.Code != http.StatusTooManyRequests || changeBody.Error.Code != "too_many_sign_ins" || retry != 30 || rec.Header().Get("Retry-After") != "30" {
		t.Fatalf("fifth wrong current password status=%d body=%s Retry-After=%q", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
	rec = env.request(t, http.MethodPost, "/api/v1/auth/password", session.Token, map[string]any{
		"current_password": "ChangePass1!", "new_password": "ChangedPass2!",
	})
	if rec.Code != http.StatusTooManyRequests || decodeErrorCode(t, rec) != "too_many_sign_ins" {
		t.Fatalf("correct current password during wait status=%d body=%s", rec.Code, rec.Body.String())
	}
}
