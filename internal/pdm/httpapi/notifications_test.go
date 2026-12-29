package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func TestNotificationsListReadFiltersAndSSEStreamHTTP(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	users := map[string]model.User{}
	for _, username := range []string{"alice", "bob", "carol", "dave"} {
		user, err := env.st.CreateUser(ctx, username, username+"@example.test", false)
		if err != nil {
			t.Fatalf("CreateUser(%s): %v", username, err)
		}
		users[username] = user
		tokens[username+"-token"] = user
	}
	alice, bob, carol := users["alice"], users["bob"], users["carol"]
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	for team, userID := range map[string]int64{"mechanical": alice.ID, "product-team": bob.ID, "managers": carol.ID} {
		if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/"+team+"/members", env.token, map[string]any{
			"user_ids": []int64{userID},
		}); rec.Code != http.StatusOK {
			t.Fatalf("assign %s: %d %s", team, rec.Code, rec.Body.String())
		}
	}
	_ = seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "notify-http-seed", []byte("alpha\n"))
	if _, err := env.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	if _, err := env.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
		t.Fatalf("clear notifications: %v", err)
	}
	dispatch := func(now time.Time) {
		t.Helper()
		result, err := env.service.DispatchNotifications(ctx, now, 100)
		if err != nil {
			t.Fatalf("DispatchNotifications: %v", err)
		}
		if result.Failed != 0 {
			t.Fatalf("dispatch failures: %+v", result)
		}
	}

	// Create two issues via API as carol; hooks dispatch to alice (mechanical) and exclude actor carol.
	rec := env.request(t, http.MethodPost, repoPath+"/work-items", "carol-token", map[string]any{
		"issue_type": "defect", "title": "Notify issue one", "body": "body one",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create issue 1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/work-items", "carol-token", map[string]any{
		"issue_type": "defect", "title": "Notify issue two", "body": "body two",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create issue 2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	dispatch(time.Now().UTC().Add(time.Hour))

	// Alice receives both; bob (not a recipient of default issue-updates) and dave receive none.
	rec = env.request(t, http.MethodGet, "/api/v1/notifications", "alice-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list notifications status=%d body=%s", rec.Code, rec.Body.String())
	}
	var aliceList notificationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &aliceList); err != nil {
		t.Fatalf("decode notifications: %v", err)
	}
	if len(aliceList.Notifications) != 2 || aliceList.Notifications[0].EventType != "issue.opened" ||
		aliceList.Notifications[0].TargetType != "work_item" {
		t.Fatalf("alice notifications = %+v", aliceList.Notifications)
	}
	if aliceList.Notifications[0].ID <= aliceList.Notifications[1].ID {
		t.Fatalf("notifications not newest-first: %+v", aliceList.Notifications)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/notifications", "bob-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("bob list status=%d", rec.Code)
	}
	var bobList notificationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &bobList); err != nil || len(bobList.Notifications) != 0 {
		t.Fatalf("bob notifications = %+v err=%v", bobList, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/notifications", "dave-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("dave list status=%d", rec.Code)
	}
	var daveList notificationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &daveList); err != nil || len(daveList.Notifications) != 0 {
		t.Fatalf("dave notifications = %+v err=%v", daveList, err)
	}
	// Carol is the actor for both issue creations, so her own notifications
	// are excluded while alice (mechanical) still receives them.
	rec = env.request(t, http.MethodGet, "/api/v1/notifications", "carol-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("carol list status=%d", rec.Code)
	}
	var carolList notificationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &carolList); err != nil || len(carolList.Notifications) != 0 {
		t.Fatalf("carol actor notifications = %+v err=%v", carolList, err)
	}

	// Filters and pagination.
	rec = env.request(t, http.MethodGet, "/api/v1/notifications?event_type=issue.opened&read=false&limit=1&offset=0&project_id="+strconv.FormatInt(aliceList.Notifications[0].ProjectID, 10), "alice-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var filtered notificationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil || len(filtered.Notifications) != 1 {
		t.Fatalf("filtered notifications = %+v err=%v", filtered, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/notifications?read=maybe", "alice-token", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid read filter status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/notifications?limit=0", "alice-token", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit status=%d", rec.Code)
	}

	// Mark read one then all.
	firstID := aliceList.Notifications[0].ID
	rec = env.request(t, http.MethodPost, "/api/v1/notifications/read", "alice-token", map[string]any{"ids": []int64{firstID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("mark one read status=%d body=%s", rec.Code, rec.Body.String())
	}
	var readResult struct {
		Updated int64 `json:"updated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &readResult); err != nil || readResult.Updated != 1 {
		t.Fatalf("mark one read = %+v err=%v", readResult, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/notifications?read=true", "alice-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("read=true status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil || len(filtered.Notifications) != 1 || filtered.Notifications[0].ID != firstID || !filtered.Notifications[0].IsRead || filtered.Notifications[0].ReadAt == nil {
		t.Fatalf("read notifications = %+v err=%v", filtered, err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/notifications/read", "alice-token", map[string]any{"all": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("mark all read status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &readResult); err != nil || readResult.Updated != 1 {
		t.Fatalf("mark all read = %+v err=%v", readResult, err)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/notifications/read", "alice-token", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty mark read status=%d", rec.Code)
	}

	// SSE stream: connect as alice, create an issue, dispatch, receive notification event.
	server := httptest.NewServer(env.handler)
	defer server.Close()
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streamReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, server.URL+"/api/v1/notifications/stream", nil)
	if err != nil {
		t.Fatalf("new stream request: %v", err)
	}
	streamReq.Header.Set("Authorization", "Bearer alice-token")
	streamResp, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK || !strings.HasPrefix(streamResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE stream status=%d content-type=%q", streamResp.StatusCode, streamResp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(streamResp.Body)
	connected := false
	for i := 0; i < 3; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE handshake: %v", err)
		}
		if strings.HasPrefix(line, ": connected") {
			connected = true
			break
		}
	}
	if !connected {
		t.Fatal("SSE stream did not send connected handshake")
	}
	dataChannel := make(chan string, 1)
	readErrChannel := make(chan error, 1)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				readErrChannel <- err
				return
			}
			if strings.HasPrefix(line, "data: ") {
				dataChannel <- strings.TrimSpace(strings.TrimPrefix(line, "data: "))
				return
			}
		}
	}()
	rec = env.request(t, http.MethodPost, repoPath+"/work-items", "carol-token", map[string]any{
		"issue_type": "defect", "title": "Notify issue stream",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create stream issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	dispatch(time.Now().UTC().Add(time.Hour))
	select {
	case data := <-dataChannel:
		var notification model.Notification
		if err := json.Unmarshal([]byte(data), &notification); err != nil {
			t.Fatalf("decode SSE notification: %v (data=%s)", err, data)
		}
		if notification.EventType != "issue.opened" || notification.RecipientUserID != alice.ID ||
			notification.TargetType != "work_item" || notification.IsRead {
			t.Fatalf("unexpected SSE notification: %+v", notification)
		}
	case err := <-readErrChannel:
		t.Fatalf("SSE read error: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE notification")
	}
	cancel()
	// Unauthorized SSE request still rejected.
	rec = env.request(t, http.MethodGet, "/api/v1/notifications/stream", "bad-token", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized stream status=%d, want 401", rec.Code)
	}
}
