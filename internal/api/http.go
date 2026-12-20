package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Witriol/dlq-download-queue/internal/notify"
	"github.com/Witriol/dlq-download-queue/internal/queue"
	"github.com/Witriol/dlq-download-queue/internal/series"
)

const maxRequestBodyBytes = 1 << 20

const healthCheckTimeout = 5 * time.Second

type Queue interface {
	CreateJob(ctx context.Context, url, outDir, name, site, archivePassword string, maxAttempts int) (int64, error)
	ListJobs(ctx context.Context, status string, includeDeleted bool) ([]JobView, error)
	GetJob(ctx context.Context, id int64) (*JobView, error)
	ListEvents(ctx context.Context, id int64, limit int) ([]string, error)
	Retry(ctx context.Context, id int64, archivePassword string) error
	RetryDecryptGroup(ctx context.Context, groupID, archivePassword string) error
	Remove(ctx context.Context, id int64) error
	RemoveGroup(ctx context.Context, groupID string) error
	Clear(ctx context.Context) error
	Purge(ctx context.Context) error
	Pause(ctx context.Context, id int64) error
	Resume(ctx context.Context, id int64) error
}

type JobView = queue.JobView

type Server struct {
	Queue    Queue
	Meta     *Meta
	Settings *Settings
	Series   *series.Manager
	Notifier *notify.Notifier
	DB       *sql.DB
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/meta", s.handleMeta)
	mux.HandleFunc("/jobs", s.handleJobs)
	mux.HandleFunc("/jobs/clear", s.handleJobsClear)
	mux.HandleFunc("/jobs/purge", s.handleJobsPurge)
	mux.HandleFunc("/jobs/groups/", s.handleGroup)
	mux.HandleFunc("/jobs/", s.handleJob)
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/api/settings/telegram/test", s.handleSettingsTelegramTest)
	mux.HandleFunc("/api/browse/mkdir", s.handleBrowseMkdir)
	mux.HandleFunc("/api/browse", s.handleBrowse)
	mux.HandleFunc("/series", s.handleSeries)
	mux.HandleFunc("/series/preview", s.handleSeriesPreview)
	mux.HandleFunc("/series/refresh", s.handleSeriesRefresh)
	mux.HandleFunc("/series/issues", s.handleSeriesIssues)
	mux.HandleFunc("/series/", s.handleSeriesItem)
	mux.HandleFunc("/tvmaze/search", s.handleTVMazeSearch)
	return withRequestLimit(mux, maxRequestBodyBytes)
}

type Meta struct {
	OutDirPresets []string `json:"out_dir_presets"`
	Version       string   `json:"version,omitempty"`
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	meta := s.Meta
	if meta == nil {
		meta = &Meta{}
	}
	writeJSON(w, http.StatusOK, meta)
}

// handleHealthz reads a real table: a broken WAL fails page reads while the
// HTTP side and /meta keep answering.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "db_not_configured"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), healthCheckTimeout)
	defer cancel()

	var one int
	err := s.DB.QueryRowContext(ctx, "SELECT 1 FROM jobs LIMIT 1").Scan(&one)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type addJobRequest struct {
	URL             string `json:"url"`
	OutDir          string `json:"out_dir"`
	Name            string `json:"name"`
	Site            string `json:"site"`
	ArchivePassword string `json:"archive_password"`
	MaxAttempts     int    `json:"max_attempts"`
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		status := r.URL.Query().Get("status")
		includeDeleted := r.URL.Query().Get("include_deleted") == "1"
		jobs, err := s.Queue.ListJobs(r.Context(), status, includeDeleted)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, jobs)
	case http.MethodPost:
		var req addJobRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeErr(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
				return
			}
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if req.URL == "" || req.OutDir == "" {
			writeErr(w, http.StatusBadRequest, errors.New("missing url or out_dir"))
			return
		}
		maxAttempts := req.MaxAttempts
		if maxAttempts <= 0 && s.Settings != nil {
			if v := s.Settings.GetMaxAttempts(); v > 0 {
				maxAttempts = v
			}
		}
		id, err := s.Queue.CreateJob(r.Context(), req.URL, req.OutDir, req.Name, req.Site, req.ArchivePassword, maxAttempts)
		if err != nil {
			writeQueueErr(w, err)
			return
		}
		log.Printf("action=add id=%d url=%q out=%q name=%q site=%q archive_password_set=%t max_attempts=%d",
			id, redactURLForLog(req.URL), req.OutDir, req.Name, req.Site, strings.TrimSpace(req.ArchivePassword) != "", maxAttempts)
		writeJSON(w, http.StatusOK, map[string]any{"id": id})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func redactURLForLog(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	if u.Fragment == "" {
		return u.String()
	}
	u.Fragment = "***"
	return u.String()
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/jobs/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		job, err := s.Queue.GetJob(r.Context(), id)
		if err != nil {
			writeQueueErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, job)
		return
	}
	switch parts[1] {
	case "events":
		limit := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			if parsed, err := strconv.Atoi(v); err == nil {
				limit = parsed
			}
		}
		events, err := s.Queue.ListEvents(r.Context(), id, limit)
		if err != nil {
			writeQueueErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, events)
	case "retry":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		password, ok := decodeRetryPassword(w, r)
		if !ok {
			return
		}
		if err := s.Queue.Retry(r.Context(), id, password); err != nil {
			writeQueueErr(w, err)
			return
		}
		log.Printf("action=retry id=%d archive_password_set=%t", id, strings.TrimSpace(password) != "")
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case "remove":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := s.Queue.Remove(r.Context(), id); err != nil {
			writeQueueErr(w, err)
			return
		}
		log.Printf("action=remove id=%d", id)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case "pause":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		isWebshare := false
		if job, err := s.Queue.GetJob(r.Context(), id); err == nil && job != nil {
			isWebshare = queue.IsRestartOnlyJob(job.Site, job.URL)
		}
		if err := s.Queue.Pause(r.Context(), id); err != nil {
			writeQueueErr(w, err)
			return
		}
		actionName := "pause"
		if isWebshare {
			actionName = "stop"
		}
		log.Printf("action=%s id=%d", actionName, id)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case "resume":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := s.Queue.Resume(r.Context(), id); err != nil {
			writeQueueErr(w, err)
			return
		}
		log.Printf("action=resume id=%d", id)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *Server) handleGroup(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/jobs/groups/")
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	groupID, err := url.PathUnescape(parts[0])
	if err != nil || strings.TrimSpace(groupID) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("invalid group id"))
		return
	}
	action := strings.TrimSpace(parts[1])
	if action == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	switch action {
	case "retry-decrypt":
		password, ok := decodeRetryPassword(w, r)
		if !ok {
			return
		}
		if err := s.Queue.RetryDecryptGroup(r.Context(), groupID, password); err != nil {
			writeQueueErr(w, err)
			return
		}
		log.Printf("action=retry-decrypt-group group=%q archive_password_set=%t", groupID, strings.TrimSpace(password) != "")
	case "remove":
		if err := s.Queue.RemoveGroup(r.Context(), groupID); err != nil {
			writeQueueErr(w, err)
			return
		}
		log.Printf("action=remove-group group=%q", groupID)
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleJobsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := s.Queue.Clear(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	log.Printf("action=clear_completed")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleJobsPurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := s.Queue.Purge(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	log.Printf("action=purge")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("settings not initialized"))
		return
	}

	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.Settings.Get())
	case http.MethodPost:
		var updates map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeErr(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
				return
			}
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Settings.Update(updates); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Settings.Save(); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		log.Printf("action=settings_update")
		writeJSON(w, http.StatusOK, s.Settings.Get())
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type telegramTestRequest struct {
	BotToken          string `json:"bot_token"`
	ChatID            string `json:"chat_id"`
	CompletedTemplate string `json:"completed_template"`
}

// handleSettingsTelegramTest sends a one-off Telegram message using the
// given (or stored, if empty) token/chat id. It never logs the token or the
// request body.
func (s *Server) handleSettingsTelegramTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.Notifier == nil || s.Settings == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("notifier not initialized"))
		return
	}

	var req telegramTestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	// Resolve the fallback ourselves so a missing token/chat id is a 400,
	// distinct from a 502 once SendTest actually talks to Telegram.
	cfg := s.Settings.GetTelegram()
	token, chatID := strings.TrimSpace(req.BotToken), req.ChatID
	if token == "" {
		token = cfg.BotToken
	}
	if chatID == "" {
		chatID = cfg.ChatID
	}
	if token == "" || chatID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("missing bot token or chat id"))
		return
	}
	if containsWhitespaceOrControl(token) {
		writeErr(w, http.StatusBadRequest, errors.New("bot token must not contain whitespace or control characters"))
		return
	}

	if err := s.Notifier.SendTest(r.Context(), token, chatID, req.CompletedTemplate); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type browseResponse struct {
	Path   string   `json:"path"`
	Parent string   `json:"parent"`
	Dirs   []string `json:"dirs"`
	IsRoot bool     `json:"is_root"`
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	path := r.URL.Query().Get("path")
	if path == "" {
		// Return root presets if no path specified
		if s.Meta == nil || len(s.Meta.OutDirPresets) == 0 {
			writeJSON(w, http.StatusOK, browseResponse{
				Path:   "",
				Parent: "",
				Dirs:   []string{},
				IsRoot: true,
			})
			return
		}
		writeJSON(w, http.StatusOK, browseResponse{
			Path:   "",
			Parent: "",
			Dirs:   s.Meta.OutDirPresets,
			IsRoot: true,
		})
		return
	}

	// Validate path is under an allowed root
	if !s.isAllowedPath(path) {
		writeErr(w, http.StatusForbidden, errors.New("path not allowed"))
		return
	}

	// Check if path exists and is a directory
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, errors.New("path not found"))
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !info.IsDir() {
		writeErr(w, http.StatusBadRequest, errors.New("path is not a directory"))
		return
	}

	// List directories
	entries, err := os.ReadDir(path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	dirs := []string{}
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}
	sort.Strings(dirs)

	parent := filepath.Dir(path)
	if parent == path {
		parent = ""
	}

	writeJSON(w, http.StatusOK, browseResponse{
		Path:   path,
		Parent: parent,
		Dirs:   dirs,
		IsRoot: s.isRootPreset(path),
	})
}

type mkdirRequest struct {
	Path string `json:"path"`
}

type mkdirResponse struct {
	OK   bool   `json:"ok"`
	Path string `json:"path"`
}

func (s *Server) handleBrowseMkdir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	var req mkdirRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	if req.Path == "" {
		writeErr(w, http.StatusBadRequest, errors.New("path required"))
		return
	}

	// Validate path is under an allowed root
	if !s.isAllowedPath(req.Path) {
		writeErr(w, http.StatusForbidden, errors.New("path not allowed"))
		return
	}

	// Create directory; the process umask (UMASK) narrows the mode.
	if err := os.MkdirAll(req.Path, 0777); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	log.Printf("action=mkdir path=%s", req.Path)
	writeJSON(w, http.StatusOK, mkdirResponse{
		OK:   true,
		Path: req.Path,
	})
}

// isAllowedPath checks if the path is under one of the allowed root directories
func (s *Server) isAllowedPath(path string) bool {
	if s.Meta == nil || len(s.Meta.OutDirPresets) == 0 {
		return false
	}

	cleanPath := filepath.Clean(path)
	for _, root := range s.Meta.OutDirPresets {
		cleanRoot := filepath.Clean(root)
		if cleanPath == cleanRoot || strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// isRootPreset checks if the path is one of the root presets
func (s *Server) isRootPreset(path string) bool {
	if s.Meta == nil || len(s.Meta.OutDirPresets) == 0 {
		return false
	}

	cleanPath := filepath.Clean(path)
	for _, root := range s.Meta.OutDirPresets {
		if cleanPath == filepath.Clean(root) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func writeQueueErr(w http.ResponseWriter, err error) {
	writeErr(w, statusForQueueErr(err), err)
}

func statusForQueueErr(err error) int {
	if err == nil {
		return http.StatusInternalServerError
	}
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound
	}
	if errors.Is(err, queue.ErrMissingEngineGID) {
		return http.StatusConflict
	}
	if errors.Is(err, queue.ErrActionNotAllowed) {
		return http.StatusConflict
	}
	if errors.Is(err, queue.ErrDownloaderNotConfigured) {
		return http.StatusServiceUnavailable
	}
	if errors.Is(err, queue.ErrInvalidArchiveGroupID) {
		return http.StatusBadRequest
	}
	if errors.Is(err, queue.ErrArchiveGroupBlocked) {
		return http.StatusConflict
	}
	if errors.Is(err, queue.ErrArchiveGroupNoDecrypt) {
		return http.StatusConflict
	}
	switch err.Error() {
	case "missing out_dir",
		"no DATA_* volumes configured",
		"out_dir must be absolute",
		"out_dir is not within an allowed DATA_* volume",
		"name must not contain path separators",
		"invalid name":
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func withRequestLimit(next http.Handler, limit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

type retryRequest struct {
	ArchivePassword string `json:"archive_password"`
}

// decodeRetryPassword reads the optional retry body; empty body and {} mean
// "keep the stored password". On a bad body it writes the error and returns false.
func decodeRetryPassword(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req retryRequest
	err := json.NewDecoder(r.Body).Decode(&req)
	if err == nil || errors.Is(err, io.EOF) {
		return req.ArchivePassword, true
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeErr(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
		return "", false
	}
	writeErr(w, http.StatusBadRequest, err)
	return "", false
}
