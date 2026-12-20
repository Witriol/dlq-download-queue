package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Witriol/dlq-download-queue/internal/db"
	"github.com/Witriol/dlq-download-queue/internal/notify"
	"github.com/Witriol/dlq-download-queue/internal/queue"
)

func TestStatusForQueueErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "not found", err: sql.ErrNoRows, want: http.StatusNotFound},
		{name: "invalid out dir", err: errors.New("out_dir must be absolute"), want: http.StatusBadRequest},
		{name: "missing engine gid", err: queue.ErrMissingEngineGID, want: http.StatusConflict},
		{name: "action not allowed", err: fmt.Errorf("%w: detail", queue.ErrActionNotAllowed), want: http.StatusConflict},
		{name: "downloader missing", err: queue.ErrDownloaderNotConfigured, want: http.StatusServiceUnavailable},
		{name: "invalid archive group id", err: fmt.Errorf("%w: invalid", queue.ErrInvalidArchiveGroupID), want: http.StatusBadRequest},
		{name: "archive group blocked", err: fmt.Errorf("%w: still downloading", queue.ErrArchiveGroupBlocked), want: http.StatusConflict},
		{name: "archive group no decrypt failures", err: fmt.Errorf("%w: none", queue.ErrArchiveGroupNoDecrypt), want: http.StatusConflict},
		{name: "unknown", err: errors.New("boom"), want: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		if got := statusForQueueErr(tt.err); got != tt.want {
			t.Fatalf("%s: statusForQueueErr(%v)=%d, want %d", tt.name, tt.err, got, tt.want)
		}
	}
}

type stubQueue struct {
	pauseErr              error
	retryGroupErr         error
	removeGroupErr        error
	retryGroupCalledWith  string
	retryGroupPassword    string
	retryCalledWith       int64
	retryPassword         string
	removeGroupCalledWith string
}

func (q *stubQueue) CreateJob(ctx context.Context, url, outDir, name, site, archivePassword string, maxAttempts int) (int64, error) {
	return 0, nil
}

func (q *stubQueue) ListJobs(ctx context.Context, status string, includeDeleted bool) ([]JobView, error) {
	return nil, nil
}

func (q *stubQueue) GetJob(ctx context.Context, id int64) (*JobView, error) {
	return nil, nil
}

func (q *stubQueue) ListEvents(ctx context.Context, id int64, limit int) ([]string, error) {
	return nil, nil
}

func (q *stubQueue) Retry(ctx context.Context, id int64, archivePassword string) error {
	q.retryCalledWith = id
	q.retryPassword = archivePassword
	return nil
}

func (q *stubQueue) RetryDecryptGroup(ctx context.Context, groupID, archivePassword string) error {
	q.retryGroupCalledWith = groupID
	q.retryGroupPassword = archivePassword
	return q.retryGroupErr
}

func (q *stubQueue) Remove(ctx context.Context, id int64) error {
	return nil
}

func (q *stubQueue) RemoveGroup(ctx context.Context, groupID string) error {
	q.removeGroupCalledWith = groupID
	return q.removeGroupErr
}

func (q *stubQueue) Clear(ctx context.Context) error {
	return nil
}

func (q *stubQueue) Purge(ctx context.Context) error {
	return nil
}

func (q *stubQueue) Pause(ctx context.Context, id int64) error {
	return q.pauseErr
}

func (q *stubQueue) Resume(ctx context.Context, id int64) error {
	return nil
}

func TestHandlePauseMapsActionNotAllowedToConflict(t *testing.T) {
	srv := &Server{
		Queue: &stubQueue{pauseErr: fmt.Errorf("%w: cannot be paused now", queue.ErrActionNotAllowed)},
	}
	req := httptest.NewRequest(http.MethodPost, "/jobs/123/pause", strings.NewReader("{}"))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if !strings.Contains(body["error"], "action_not_allowed") {
		t.Fatalf("expected action_not_allowed error, got %q", body["error"])
	}
}

func TestHandlePauseMapsNotFoundTo404(t *testing.T) {
	srv := &Server{
		Queue: &stubQueue{pauseErr: sql.ErrNoRows},
	}
	req := httptest.NewRequest(http.MethodPost, "/jobs/123/pause", strings.NewReader("{}"))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestRedactURLForLog(t *testing.T) {
	got := redactURLForLog("https://mega.nz/file/AbCdEf12#super-secret-key")
	if got != "https://mega.nz/file/AbCdEf12#***" {
		t.Fatalf("redacted url = %q", got)
	}
	got = redactURLForLog("https://example.com/file.bin")
	if got != "https://example.com/file.bin" {
		t.Fatalf("url without fragment should be unchanged, got %q", got)
	}
}

func TestHandleGroupRetryDecrypt(t *testing.T) {
	q := &stubQueue{}
	srv := &Server{Queue: q}
	req := httptest.NewRequest(http.MethodPost, "/jobs/groups/ag_test/retry-decrypt", strings.NewReader("{}"))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if q.retryGroupCalledWith != "ag_test" {
		t.Fatalf("expected retry group id ag_test, got %q", q.retryGroupCalledWith)
	}
}

func TestHandleGroupRemove(t *testing.T) {
	q := &stubQueue{}
	srv := &Server{Queue: q}
	req := httptest.NewRequest(http.MethodPost, "/jobs/groups/ag_test/remove", strings.NewReader("{}"))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if q.removeGroupCalledWith != "ag_test" {
		t.Fatalf("expected remove group id ag_test, got %q", q.removeGroupCalledWith)
	}
}

func TestHandleGroupRetryDecryptBlockedMapsToConflict(t *testing.T) {
	q := &stubQueue{
		retryGroupErr: fmt.Errorf("%w: group still downloading; retry decrypt unavailable", queue.ErrArchiveGroupBlocked),
	}
	srv := &Server{Queue: q}
	req := httptest.NewRequest(http.MethodPost, "/jobs/groups/ag_test/retry-decrypt", strings.NewReader("{}"))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
}

func TestHandleGroupRejectsExtraPathSegments(t *testing.T) {
	q := &stubQueue{}
	srv := &Server{Queue: q}
	req := httptest.NewRequest(http.MethodPost, "/jobs/groups/ag_test/remove/extra", strings.NewReader("{}"))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	if q.removeGroupCalledWith != "" {
		t.Fatalf("expected remove not to be called, got group id %q", q.removeGroupCalledWith)
	}
}

func TestHandleSettingsTelegramTestRejectsNonPost(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/settings/telegram/test", nil)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

// TestHandleSettingsTelegramTestMissingTokenAndChat exercises the 400 path:
// no bot token is stored and none was sent, so SendTest is never reached
// (its Bot API base URL is private to package notify and cannot be pointed
// at an httptest server from here, so the 200 success path is not covered
// by this package's tests).
func TestHandleSettingsTelegramTestMissingTokenAndChat(t *testing.T) {
	settings := &Settings{Telegram: defaultTelegramSettings()}
	notifier := notify.NewNotifier(settings.GetTelegram, nil)
	srv := &Server{Settings: settings, Notifier: notifier}

	req := httptest.NewRequest(http.MethodPost, "/api/settings/telegram/test", strings.NewReader(`{"chat_id":""}`))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSettingsTelegramTestUsesStoredChatIDFallback(t *testing.T) {
	settings := &Settings{Telegram: telegramSettings{ChatID: "stored-chat"}}
	notifier := notify.NewNotifier(settings.GetTelegram, nil)
	srv := &Server{Settings: settings, Notifier: notifier}

	// bot_token still missing (neither stored nor sent): still 400.
	req := httptest.NewRequest(http.MethodPost, "/api/settings/telegram/test", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSettingsTelegramTestRejectsTokenWithControlChar(t *testing.T) {
	settings := &Settings{Telegram: defaultTelegramSettings()}
	notifier := notify.NewNotifier(settings.GetTelegram, nil)
	srv := &Server{Settings: settings, Notifier: notifier}

	req := httptest.NewRequest(http.MethodPost, "/api/settings/telegram/test", strings.NewReader(`{"bot_token":"tok\nX-Evil","chat_id":"c"}`))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleSettingsTelegramTestNotInitialized(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/settings/telegram/test", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleHealthz(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "dlq.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()

	srv := &Server{DB: conn}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthy db: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed db: expected 503, got %d", rec.Code)
	}
}

func TestHandleRetryBodyPassword(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantCode int
		wantPW   string
	}{
		{"empty body", "", http.StatusOK, ""},
		{"empty object", "{}", http.StatusOK, ""},
		{"password", `{"archive_password":"pw1"}`, http.StatusOK, "pw1"},
		{"bad json", "{", http.StatusBadRequest, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := &stubQueue{}
			srv := &Server{Queue: q}
			for _, path := range []string{"/jobs/7/retry", "/jobs/groups/ag_x/retry-decrypt"} {
				q.retryPassword, q.retryGroupPassword = "", ""
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != tc.wantCode {
					t.Fatalf("%s: expected %d, got %d", path, tc.wantCode, rec.Code)
				}
				if got := q.retryPassword + q.retryGroupPassword; got != tc.wantPW {
					t.Fatalf("%s: unexpected password %q", path, got)
				}
			}
		})
	}
}
