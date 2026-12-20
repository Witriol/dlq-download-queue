package queue

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Witriol/dlq-download-queue/internal/db"
	"github.com/Witriol/dlq-download-queue/internal/downloader"
	"github.com/Witriol/dlq-download-queue/internal/notify"
	"github.com/Witriol/dlq-download-queue/internal/resolver"
)

type fakeResolver struct{}

func (r *fakeResolver) CanHandle(rawURL string) bool { return true }
func (r *fakeResolver) Resolve(ctx context.Context, rawURL string) (*resolver.ResolvedTarget, error) {
	return &resolver.ResolvedTarget{
		Kind:     "aria2",
		URL:      "https://example.com/file.bin",
		Filename: "file.bin",
		Size:     10,
	}, nil
}

type fakeDownloader struct {
	status *downloader.Status
}

func (d *fakeDownloader) AddURI(ctx context.Context, uri string, options map[string]string) (string, error) {
	return "gid-1", nil
}
func (d *fakeDownloader) TellStatus(ctx context.Context, gid string) (*downloader.Status, error) {
	return d.status, nil
}
func (d *fakeDownloader) Pause(ctx context.Context, gid string) error   { return nil }
func (d *fakeDownloader) Unpause(ctx context.Context, gid string) error { return nil }
func (d *fakeDownloader) Remove(ctx context.Context, gid string) error  { return nil }

type fakeArchiveDecryptor struct {
	mu          sync.Mutex
	attempted   bool
	err         error
	called      bool
	archivePath string
	outDir      string
	password    string
}

func (d *fakeArchiveDecryptor) MaybeDecrypt(ctx context.Context, archivePath, outDir, password string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.called = true
	d.archivePath = archivePath
	d.outDir = outDir
	d.password = password
	return d.attempted, d.err
}

func (d *fakeArchiveDecryptor) snapshot() (called bool, archivePath, outDir, password string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.called, d.archivePath, d.outDir, d.password
}

type fakeMegaDecryptor struct {
	mu       sync.Mutex
	attempt  bool
	err      error
	called   bool
	site     string
	rawURL   string
	filePath string
}

func (d *fakeMegaDecryptor) MaybeDecrypt(ctx context.Context, site, rawURL, filePath string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.called = true
	d.site = site
	d.rawURL = rawURL
	d.filePath = filePath
	return d.attempt, d.err
}

func (d *fakeMegaDecryptor) snapshot() (called bool, site, rawURL, filePath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.called, d.site, d.rawURL, d.filePath
}

type blockingArchiveDecryptor struct {
	started chan struct{}
	release chan struct{}
}

func (d *blockingArchiveDecryptor) MaybeDecrypt(ctx context.Context, archivePath, outDir, password string) (bool, error) {
	select {
	case d.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-d.release:
		return true, nil
	}
}

func newRunnerStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dlq.db")
	conn, err := db.Open(path)
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})
	return NewStore(conn)
}

func TestRunnerPrepareOutputForStartSkipsControlCleanupWhenOutputInUse(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()

	activeID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/active",
		OutDir:      outDir,
		Name:        "shared.bin",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create active job: %v", err)
	}
	if err := store.MarkDownloading(ctx, activeID, "aria2", "gid-active"); err != nil {
		t.Fatalf("mark active downloading: %v", err)
	}

	currentID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/current",
		OutDir:      outDir,
		Name:        "shared.bin",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create current job: %v", err)
	}
	currentJob, err := store.GetJob(ctx, currentID)
	if err != nil {
		t.Fatalf("get current job: %v", err)
	}

	controlPath := filepath.Join(outDir, "shared.bin.aria2")
	if err := os.WriteFile(controlPath, []byte("state"), 0o644); err != nil {
		t.Fatalf("write control file: %v", err)
	}

	runner := &Runner{Store: store}
	if err := runner.prepareOutputForStart(ctx, currentJob, "shared.bin", map[string]string{"continue": "false"}); err != nil {
		t.Fatalf("prepare output: %v", err)
	}
	if _, err := os.Stat(controlPath); err != nil {
		t.Fatalf("expected control file to stay in place, stat err: %v", err)
	}
}

func TestRunnerPrepareOutputForStartRemovesControlFileWithoutConflict(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()

	currentID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/current",
		OutDir:      outDir,
		Name:        "solo.bin",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create current job: %v", err)
	}
	currentJob, err := store.GetJob(ctx, currentID)
	if err != nil {
		t.Fatalf("get current job: %v", err)
	}

	controlPath := filepath.Join(outDir, "solo.bin.aria2")
	if err := os.WriteFile(controlPath, []byte("state"), 0o644); err != nil {
		t.Fatalf("write control file: %v", err)
	}

	runner := &Runner{Store: store}
	if err := runner.prepareOutputForStart(ctx, currentJob, "solo.bin", map[string]string{"continue": "false"}); err != nil {
		t.Fatalf("prepare output: %v", err)
	}
	if _, err := os.Stat(controlPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected control file to be removed, err: %v", err)
	}
}

func TestRunnerCompletesJob(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	reg := resolver.NewRegistry(&fakeResolver{})
	runner := &Runner{
		Store:       store,
		Resolvers:   reg,
		Downloader:  fakeDL,
		Concurrency: 1,
	}

	runner.tick(ctx)

	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusDownloading {
		t.Fatalf("expected downloading, got %s", job.Status)
	}
	if !job.EngineGID.Valid {
		t.Fatalf("expected engine gid to be set")
	}

	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		current, getErr := store.GetJob(ctx, id)
		return getErr == nil && current.Status == StatusCompleted
	})
	job, err = store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected completed, got %s", job.Status)
	}
	if job.BytesDone != 10 {
		t.Fatalf("expected bytes_done 10, got %d", job.BytesDone)
	}
}

func TestRunnerLogsDownloadErrorEvent(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/file",
		OutDir:      "/data",
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	runner := &Runner{
		Store:       store,
		Resolvers:   resolver.NewRegistry(&fakeResolver{}),
		Downloader:  fakeDL,
		Concurrency: 1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:          "gid-1",
		Status:       "error",
		ErrorMessage: "The response status is not successful. status=500",
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusFailed {
		t.Fatalf("expected failed, got %s", job.Status)
	}
	if !job.ErrorCode.Valid || job.ErrorCode.String != "download_error" {
		t.Fatalf("expected download_error code, got %+v", job.ErrorCode)
	}
	if !job.Error.Valid || job.Error.String != "The response status is not successful. status=500" {
		t.Fatalf("unexpected error message: %+v", job.Error)
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "The response status is not successful. status=500") {
		t.Fatalf("expected download error event, got: %v", events)
	}
}

func TestRunnerMaps509ToQuotaExceeded(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/file",
		OutDir:      "/data",
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	runner := &Runner{
		Store:       store,
		Resolvers:   resolver.NewRegistry(&fakeResolver{}),
		Downloader:  fakeDL,
		Concurrency: 1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:          "gid-1",
		Status:       "error",
		ErrorMessage: "The response status is not successful. status=509",
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusFailed {
		t.Fatalf("expected failed, got %s", job.Status)
	}
	if !job.ErrorCode.Valid || job.ErrorCode.String != "quota_exceeded" {
		t.Fatalf("expected quota_exceeded code, got %+v", job.ErrorCode)
	}
	if !job.NextRetryAt.Valid {
		t.Fatalf("expected next_retry_at to be set")
	}
	nextRetry, err := time.Parse(time.RFC3339, job.NextRetryAt.String)
	if err != nil {
		t.Fatalf("parse next_retry_at: %v", err)
	}
	if time.Until(nextRetry) < 90*time.Minute {
		t.Fatalf("expected retry delay near 2h, got next_retry_at=%s", job.NextRetryAt.String)
	}
}

func TestRunnerDecryptsArchiveOnComplete(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/archive",
		OutDir:          "/data",
		Name:            "archive.zip",
		ArchivePassword: sqlNullString("my-secret"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/archive.zip"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	called, archivePath, outDir, password := fakeDec.snapshot()
	if !called {
		t.Fatalf("expected decryptor to be called")
	}
	if archivePath != "/data/archive.zip" {
		t.Fatalf("archive path = %q", archivePath)
	}
	if outDir != "/data" {
		t.Fatalf("out dir = %q", outDir)
	}
	if password != "my-secret" {
		t.Fatalf("password = %q", password)
	}
	waitFor(t, 2*time.Second, func() bool {
		current, getErr := store.GetJob(ctx, id)
		return getErr == nil && current.Status == StatusCompleted
	})
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected completed, got %s", job.Status)
	}
	if job.ArchivePassword.Valid {
		t.Fatalf("expected archive password to be cleared after decrypt")
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "download finished") {
		t.Fatalf("expected download finished event, got: %v", events)
	}
	if !eventsContain(events, "archive decrypted: archive.zip") {
		t.Fatalf("expected archive decrypted event, got: %v", events)
	}
}

func TestRunnerDecryptsArchiveOnCompleteWithoutPassword(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/archive",
		OutDir:      "/data",
		Name:        "archive.zip",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/archive.zip"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	called, archivePath, outDir, password := fakeDec.snapshot()
	if !called {
		t.Fatalf("expected decryptor to be called")
	}
	if archivePath != "/data/archive.zip" {
		t.Fatalf("archive path = %q", archivePath)
	}
	if outDir != "/data" {
		t.Fatalf("out dir = %q", outDir)
	}
	if password != "" {
		t.Fatalf("password = %q", password)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected completed, got %s", job.Status)
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive decrypted: archive.zip") {
		t.Fatalf("expected archive decrypted event, got: %v", events)
	}
}

func TestRunnerDecryptArchiveErrorMarksDecryptFailed(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/archive",
		OutDir:          "/data",
		Name:            "archive.zip",
		ArchivePassword: sqlNullString("wrong-pass"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{
		attempted: true,
		err:       errors.New("bad password"),
	}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/archive.zip"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusDecryptFail {
		t.Fatalf("expected decrypt_failed, got %s", job.Status)
	}
	if !job.ArchivePassword.Valid {
		t.Fatalf("expected archive password to be kept after decrypt failure")
	}
	if !job.ErrorCode.Valid || job.ErrorCode.String != "archive_decrypt_failed" {
		t.Fatalf("expected archive_decrypt_failed error code, got %+v", job.ErrorCode)
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive decrypt failed:") {
		t.Fatalf("expected archive decrypt failed event, got: %v", events)
	}
}

func TestRunnerMegaDecryptsOnComplete(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	url := "https://mega.nz/file/AbCdEf12#QwErTy123_-"
	id, err := store.CreateJob(ctx, &Job{
		URL:         url,
		OutDir:      "/data",
		Name:        "file.bin",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeMega := &fakeMegaDecryptor{attempt: true}
	runner := &Runner{
		Store:         store,
		Resolvers:     resolver.NewRegistry(&fakeResolver{}),
		Downloader:    fakeDL,
		MegaDecryptor: fakeMega,
		GetAutoDecrypt: func() bool {
			return false
		},
		Concurrency: 1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/file.bin"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeMega.snapshot()
		return called
	})
	called, site, rawURL, filePath := fakeMega.snapshot()
	if !called {
		t.Fatalf("expected mega decryptor to be called")
	}
	if site != "" {
		t.Fatalf("site = %q", site)
	}
	if rawURL != url {
		t.Fatalf("rawURL = %q", rawURL)
	}
	if filePath != "/data/file.bin" {
		t.Fatalf("filePath = %q", filePath)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected completed, got %s", job.Status)
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "mega decrypt started: file.bin") {
		t.Fatalf("expected mega decrypt started event, got: %v", events)
	}
	if !eventsContain(events, "mega decrypted: file.bin") {
		t.Fatalf("expected mega decrypted event, got: %v", events)
	}
}

func TestRunnerMegaDecryptErrorMarksDecryptFailed(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://mega.nz/file/AbCdEf12#QwErTy123_-",
		OutDir:      "/data",
		Name:        "file.bin",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeMega := &fakeMegaDecryptor{
		attempt: true,
		err:     errors.New("mac mismatch"),
	}
	runner := &Runner{
		Store:         store,
		Resolvers:     resolver.NewRegistry(&fakeResolver{}),
		Downloader:    fakeDL,
		MegaDecryptor: fakeMega,
		Concurrency:   1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/file.bin"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeMega.snapshot()
		return called
	})
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusDecryptFail {
		t.Fatalf("expected decrypt_failed, got %s", job.Status)
	}
	if !job.ErrorCode.Valid || job.ErrorCode.String != "mega_decrypt_failed" {
		t.Fatalf("expected mega_decrypt_failed error code, got %+v", job.ErrorCode)
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "mega decrypt failed:") {
		t.Fatalf("expected mega decrypt failed event, got: %v", events)
	}
}

func TestRunnerMarksDecryptingWhileArchiveDecryptInProgress(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/archive",
		OutDir:          "/data",
		Name:            "archive.zip",
		ArchivePassword: sqlNullString("my-secret"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	dec := &blockingArchiveDecryptor{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: dec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/archive.zip"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	select {
	case <-dec.started:
	case <-time.After(2 * time.Second):
		t.Fatalf("decryptor did not start")
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusDecrypting {
		t.Fatalf("expected decrypting, got %s", job.Status)
	}

	close(dec.release)
	waitFor(t, 2*time.Second, func() bool {
		updated, getErr := store.GetJob(ctx, id)
		return getErr == nil && updated.Status == StatusCompleted
	})
}

func TestRunnerWaitsForMultipartSiblingsBeforeArchiveDecrypt(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	part2Path := filepath.Join(outDir, part2Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part1.rar",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/show.part2.rar",
		OutDir:          outDir,
		Name:            part2Name,
		ArchivePassword: sqlNullString("pw"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}
	if err := store.MarkDownloading(ctx, part1ID, "aria2", "gid-part1"); err != nil {
		t.Fatalf("mark part1 downloading: %v", err)
	}
	if err := store.MarkDownloading(ctx, part2ID, "aria2", "gid-part2"); err != nil {
		t.Fatalf("mark part2 downloading: %v", err)
	}

	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	part2Job, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 job: %v", err)
	}
	handled := runner.queueDecryptFromStatus(ctx, *part2Job, &downloader.Status{
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: part2Path},
		},
	}, 123)
	if !handled {
		t.Fatalf("expected queueDecryptFromStatus to handle multipart job")
	}
	time.Sleep(50 * time.Millisecond)
	called, _, _, _ := fakeDec.snapshot()
	if called {
		t.Fatalf("did not expect decryptor call while sibling part is still downloading")
	}
	part2State, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 state: %v", err)
	}
	if part2State.Status != StatusDecrypting {
		t.Fatalf("expected part2 status decrypting while waiting, got %s", part2State.Status)
	}
	events, err := store.ListEvents(ctx, part2ID, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive decrypt waiting: multipart set still downloading") {
		t.Fatalf("expected wait event, got: %v", events)
	}

	if err := store.MarkCompleted(ctx, part1ID); err != nil {
		t.Fatalf("mark part1 completed: %v", err)
	}
	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatchCompletedDecrypt: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	_, archivePath, _, _ := fakeDec.snapshot()
	if archivePath != part1Path {
		t.Fatalf("expected decrypt from first part %q, got %q", part1Path, archivePath)
	}
	waitFor(t, 2*time.Second, func() bool {
		updated, getErr := store.GetJob(ctx, part2ID)
		return getErr == nil && updated.Status == StatusCompleted
	})
}

func TestRunnerRetryArchiveFailureSkipsMegaDecrypt(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	part2Path := filepath.Join(outDir, part2Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://mega.nz/file/AbCdEf12#QwErTy123_-",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:             "https://mega.nz/file/AbCdEf12#QwErTy123_-",
		OutDir:          outDir,
		Name:            part2Name,
		ArchivePassword: sqlNullString("pw"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}
	if err := store.MarkCompleted(ctx, part1ID); err != nil {
		t.Fatalf("mark part1 completed: %v", err)
	}
	if err := store.MarkPostprocessFailed(ctx, part2ID, "archive decrypt failed", "archive_decrypt_failed"); err != nil {
		t.Fatalf("mark part2 postprocess failed: %v", err)
	}
	if err := store.MarkDecryptingRetry(ctx, part2ID, 111); err != nil {
		t.Fatalf("mark part2 decrypting retry: %v", err)
	}

	fakeMega := &fakeMegaDecryptor{attempt: true}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		MegaDecryptor:    fakeMega,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatchCompletedDecrypt: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	megaCalled, _, _, megaPath := fakeMega.snapshot()
	if megaCalled {
		t.Fatalf("expected mega decrypt to be skipped, got call for %q", megaPath)
	}
	decCalled, archivePath, _, _ := fakeDec.snapshot()
	if !decCalled {
		t.Fatalf("expected archive decrypt to be called")
	}
	if archivePath != part1Path {
		t.Fatalf("expected archive path %q, got %q", part1Path, archivePath)
	}
	job, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected part2 completed, got %s", job.Status)
	}
}

func TestRunnerRetryMegaFailureSkipsMegaDecryptForArchive(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	part2Path := filepath.Join(outDir, part2Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://mega.nz/file/AbCdEf12#QwErTy123_-",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:             "https://mega.nz/file/AbCdEf12#QwErTy123_-",
		OutDir:          outDir,
		Name:            part2Name,
		ArchivePassword: sqlNullString("pw"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}
	if err := store.MarkCompleted(ctx, part1ID); err != nil {
		t.Fatalf("mark part1 completed: %v", err)
	}
	if err := store.MarkPostprocessFailed(ctx, part2ID, "mega decrypt failed", "mega_decrypt_failed"); err != nil {
		t.Fatalf("mark part2 postprocess failed: %v", err)
	}
	if err := store.MarkDecryptingRetry(ctx, part2ID, 111); err != nil {
		t.Fatalf("mark part2 decrypting retry: %v", err)
	}

	fakeMega := &fakeMegaDecryptor{attempt: true}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		MegaDecryptor:    fakeMega,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatchCompletedDecrypt: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	megaCalled, _, _, megaPath := fakeMega.snapshot()
	if megaCalled {
		t.Fatalf("expected mega decrypt to be skipped, got call for %q", megaPath)
	}
	decCalled, archivePath, _, _ := fakeDec.snapshot()
	if !decCalled {
		t.Fatalf("expected archive decrypt to be called")
	}
	if archivePath != part1Path {
		t.Fatalf("expected archive path %q, got %q", part1Path, archivePath)
	}
	job, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected part2 completed, got %s", job.Status)
	}
}

func TestRunnerSkipsDecryptWhenAutoDecryptDisabled(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/archive",
		OutDir:          "/data",
		Name:            "archive.zip",
		ArchivePassword: sqlNullString("my-secret"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return false },
		Concurrency:      1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/archive.zip"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	called, _, _, _ := fakeDec.snapshot()
	if called {
		t.Fatalf("expected decryptor not to be called")
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if eventsContain(events, "archive decrypted:") || eventsContain(events, "archive decrypt failed:") {
		t.Fatalf("expected no archive decrypt events, got: %v", events)
	}
}

func TestRunnerDispatchesCompletedDecryptFromWorker(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/archive",
		OutDir:          "/data",
		Name:            "archive.zip",
		ArchivePassword: sqlNullString("my-secret"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkCompleted(ctx, id); err != nil {
		t.Fatalf("mark completed: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	runner.tick(ctx)
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})

	called, archivePath, _, password := fakeDec.snapshot()
	if !called {
		t.Fatalf("expected decryptor to be called")
	}
	if archivePath != "/data/archive.zip" {
		t.Fatalf("archive path = %q", archivePath)
	}
	if password != "my-secret" {
		t.Fatalf("password = %q", password)
	}
	waitFor(t, 2*time.Second, func() bool {
		current, getErr := store.GetJob(ctx, id)
		return getErr == nil && !current.ArchivePassword.Valid
	})
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job after wait: %v", err)
	}
	if job.ArchivePassword.Valid {
		t.Fatalf("expected archive password to be cleared")
	}
}

func TestRunnerWaitsForRetryableFailedMultipartSiblingBeforeArchiveDecrypt(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	part2Path := filepath.Join(outDir, part2Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part1.rar",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part2.rar",
		OutDir:      outDir,
		Name:        part2Name,
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}

	// part1 is downloading and completes; part2 failed with quota (retryable)
	if err := store.MarkDownloading(ctx, part1ID, "aria2", "gid-part1"); err != nil {
		t.Fatalf("mark part1 downloading: %v", err)
	}
	if err := store.MarkDownloading(ctx, part2ID, "aria2", "gid-part2"); err != nil {
		t.Fatalf("mark part2 downloading: %v", err)
	}
	if err := store.MarkFailed(ctx, part2ID, "quota_exceeded", "quota exceeded; retry later", time.Now().UTC().Add(2*time.Hour)); err != nil {
		t.Fatalf("mark part2 failed: %v", err)
	}

	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	// part1 finishes – should NOT decrypt because part2 is still retryable
	part1Job, err := store.GetJob(ctx, part1ID)
	if err != nil {
		t.Fatalf("get part1 job: %v", err)
	}
	handled := runner.queueDecryptFromStatus(ctx, *part1Job, &downloader.Status{
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: part1Path},
		},
	}, 123)
	if !handled {
		t.Fatalf("expected queueDecryptFromStatus to handle multipart job")
	}
	time.Sleep(50 * time.Millisecond)
	called, _, _, _ := fakeDec.snapshot()
	if called {
		t.Fatalf("did not expect decryptor call while sibling part is retryable-failed")
	}
	part1State, err := store.GetJob(ctx, part1ID)
	if err != nil {
		t.Fatalf("get part1 state: %v", err)
	}
	if part1State.Status != StatusDecrypting {
		t.Fatalf("expected part1 status decrypting while waiting, got %s", part1State.Status)
	}
	events, err := store.ListEvents(ctx, part1ID, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive decrypt waiting: multipart set still downloading") {
		t.Fatalf("expected wait event, got: %v", events)
	}

	// part2 eventually retries and completes; now part1 should decrypt
	if err := store.Requeue(ctx, part2ID); err != nil {
		t.Fatalf("requeue part2: %v", err)
	}
	if err := store.MarkCompleted(ctx, part2ID); err != nil {
		t.Fatalf("mark part2 completed: %v", err)
	}
	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatchCompletedDecrypt: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	_, archivePath, _, _ := fakeDec.snapshot()
	if archivePath != part1Path {
		t.Fatalf("expected decrypt from first part %q, got %q", part1Path, archivePath)
	}
	waitFor(t, 2*time.Second, func() bool {
		updated, getErr := store.GetJob(ctx, part1ID)
		return getErr == nil && updated.Status == StatusCompleted
	})
}

func TestRunnerWaitsForNonRetryableFailedMultipartSiblingBeforeArchiveDecrypt(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	part2Path := filepath.Join(outDir, part2Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part1.rar",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part2.rar",
		OutDir:      outDir,
		Name:        part2Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}

	// part1 finishes, part2 failed and exhausted attempts (non-retryable).
	if err := store.MarkDownloading(ctx, part1ID, "aria2", "gid-part1"); err != nil {
		t.Fatalf("mark part1 downloading: %v", err)
	}
	if err := store.MarkDownloading(ctx, part2ID, "aria2", "gid-part2"); err != nil {
		t.Fatalf("mark part2 downloading: %v", err)
	}
	if err := store.MarkFailed(ctx, part2ID, "quota_exceeded", "quota exceeded; retry later", time.Now().UTC().Add(2*time.Hour)); err != nil {
		t.Fatalf("mark part2 failed: %v", err)
	}

	failedPart2, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 failed state: %v", err)
	}
	if failedPart2.Attempts < failedPart2.MaxAttempts {
		t.Fatalf("expected part2 to be non-retryable; attempts=%d max_attempts=%d", failedPart2.Attempts, failedPart2.MaxAttempts)
	}

	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	part1Job, err := store.GetJob(ctx, part1ID)
	if err != nil {
		t.Fatalf("get part1 job: %v", err)
	}
	handled := runner.queueDecryptFromStatus(ctx, *part1Job, &downloader.Status{
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: part1Path},
		},
	}, 123)
	if !handled {
		t.Fatalf("expected queueDecryptFromStatus to handle multipart job")
	}
	time.Sleep(50 * time.Millisecond)
	called, _, _, _ := fakeDec.snapshot()
	if called {
		t.Fatalf("did not expect decryptor call while sibling part is failed")
	}
	part1State, err := store.GetJob(ctx, part1ID)
	if err != nil {
		t.Fatalf("get part1 state: %v", err)
	}
	if part1State.Status != StatusDecrypting {
		t.Fatalf("expected part1 status decrypting while waiting, got %s", part1State.Status)
	}
	events, err := store.ListEvents(ctx, part1ID, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive decrypt waiting: multipart set still downloading") {
		t.Fatalf("expected wait event, got: %v", events)
	}
}

func TestRunnerWaitsForQueuedWebshareMultipartSiblingAfterRequeue(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Path := filepath.Join(outDir, "show.part1.rar")
	part2Path := filepath.Join(outDir, "show.part2.rar")
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://webshare.cz/#/file/abcde/show-part1-rar",
		OutDir:      outDir,
		Site:        "webshare",
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://webshare.cz/#/file/fghij/show-part2-rar",
		OutDir:      outDir,
		Site:        "webshare",
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}

	if err := store.UpdateResolving(ctx, part1ID, "https://download.local/part1", "show.part1.rar", 111); err != nil {
		t.Fatalf("update resolving part1: %v", err)
	}
	if err := store.UpdateResolving(ctx, part2ID, "https://download.local/part2", "show.part2.rar", 222); err != nil {
		t.Fatalf("update resolving part2: %v", err)
	}
	if err := store.MarkFailed(ctx, part1ID, "resolve_failed", "resolver timeout", time.Now().UTC().Add(30*time.Minute)); err != nil {
		t.Fatalf("mark failed part1: %v", err)
	}
	if err := store.Requeue(ctx, part1ID); err != nil {
		t.Fatalf("requeue part1: %v", err)
	}
	if err := store.MarkDownloading(ctx, part2ID, "aria2", "gid-part2"); err != nil {
		t.Fatalf("mark downloading part2: %v", err)
	}

	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	part2Job, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 job: %v", err)
	}
	handled := runner.queueDecryptFromStatus(ctx, *part2Job, &downloader.Status{
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: part2Path},
		},
	}, 222)
	if !handled {
		t.Fatalf("expected queueDecryptFromStatus to handle multipart webshare job")
	}
	time.Sleep(50 * time.Millisecond)
	called, _, _, _ := fakeDec.snapshot()
	if called {
		t.Fatalf("did not expect decryptor call while requeued sibling is still queued")
	}
	events, err := store.ListEvents(ctx, part2ID, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive decrypt waiting: multipart set still downloading") {
		t.Fatalf("expected wait event, got: %v", events)
	}
}

func TestRunnerIgnoresSupersededFailedMultipartSiblingBeforeArchiveDecrypt(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}

	oldPart2ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part2.rar",
		OutDir:      outDir,
		Name:        part2Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create old part2 job: %v", err)
	}
	if err := store.MarkFailed(ctx, oldPart2ID, "quota_exceeded", "quota exceeded; retry later", time.Now().UTC().Add(2*time.Hour)); err != nil {
		t.Fatalf("mark old part2 failed: %v", err)
	}

	newPart2ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part2.rar",
		OutDir:      outDir,
		Name:        part2Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create new part2 job: %v", err)
	}
	if err := store.MarkCompleted(ctx, newPart2ID); err != nil {
		t.Fatalf("mark new part2 completed: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part1.rar",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	if err := store.MarkDownloading(ctx, part1ID, "aria2", "gid-part1"); err != nil {
		t.Fatalf("mark part1 downloading: %v", err)
	}

	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	part1Job, err := store.GetJob(ctx, part1ID)
	if err != nil {
		t.Fatalf("get part1 job: %v", err)
	}
	handled := runner.queueDecryptFromStatus(ctx, *part1Job, &downloader.Status{
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: part1Path},
		},
	}, 123)
	if !handled {
		t.Fatalf("expected queueDecryptFromStatus to handle multipart job")
	}

	waitFor(t, 2*time.Second, func() bool {
		called, _, _, _ := fakeDec.snapshot()
		return called
	})
	events, err := store.ListEvents(ctx, part1ID, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if eventsContain(events, "archive decrypt waiting: multipart set still downloading") {
		t.Fatalf("did not expect wait event for superseded failed sibling, got: %v", events)
	}
}

func TestRunnerDispatchSkipsCompletedNoPasswordToAvoidLoop(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/archive",
		OutDir:      "/data",
		Name:        "archive.zip",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkCompleted(ctx, id); err != nil {
		t.Fatalf("mark completed: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatchCompletedDecrypt: %v", err)
	}
	called, _, _, _ := fakeDec.snapshot()
	if called {
		t.Fatalf("expected completed no-password archive job to be skipped by dispatch worker")
	}
}

func TestRunnerDeletesArchiveAfterExtraction(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	archiveName := "archive.rar"
	archivePath := filepath.Join(outDir, archiveName)
	if err := os.WriteFile(archivePath, []byte("data"), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/archive.rar",
		OutDir:      outDir,
		Name:        archiveName,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:          "gid-1",
		Status:       "complete",
		TotalLength:  "4",
		CompletedLen: "4",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: archivePath},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		job, err := store.GetJob(ctx, id)
		return err == nil && job.Status == StatusCompleted
	})

	if _, err := os.Stat(archivePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected archive to be deleted after extraction, stat err: %v", err)
	}
	events, err := store.ListEvents(ctx, id, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive cleanup: removed 1 file(s)") {
		t.Fatalf("expected cleanup event, got: %v", events)
	}
}

func TestArchivePathForJobUsesURLFilenameHint(t *testing.T) {
	job := Job{
		URL:    "https://example.com/files/show.part1.rar",
		OutDir: "/data",
	}
	got := archivePathForJob(job)
	want := filepath.Join("/data", "show.part1.rar")
	if got != want {
		t.Fatalf("archivePathForJob(url-only) = %q, want %q", got, want)
	}
}

func TestRunnerDeletesAllPartsAndSiblingSkipsGracefully(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	part1Name := "show.part1.rar"
	part2Name := "show.part2.rar"
	part1Path := filepath.Join(outDir, part1Name)
	part2Path := filepath.Join(outDir, part2Name)
	if err := os.WriteFile(part1Path, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2Path, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	part1ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part1.rar",
		OutDir:      outDir,
		Name:        part1Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part1 job: %v", err)
	}
	part2ID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/show.part2.rar",
		OutDir:      outDir,
		Name:        part2Name,
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create part2 job: %v", err)
	}

	// part2 finishes first and waits; part1 finishes last and triggers extraction
	if err := store.MarkDownloading(ctx, part1ID, "aria2", "gid-1"); err != nil {
		t.Fatalf("mark part1 downloading: %v", err)
	}
	if err := store.MarkDownloading(ctx, part2ID, "aria2", "gid-2"); err != nil {
		t.Fatalf("mark part2 downloading: %v", err)
	}

	fakeDec := &fakeArchiveDecryptor{attempted: true}
	runner := &Runner{
		Store:            store,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
	}

	// part2 finishes: waits for part1
	part2Job, err := store.GetJob(ctx, part2ID)
	if err != nil {
		t.Fatalf("get part2 job: %v", err)
	}
	runner.queueDecryptFromStatus(ctx, *part2Job, &downloader.Status{
		Files: []struct {
			Path string `json:"path"`
		}{{Path: part2Path}},
	}, 5)

	time.Sleep(50 * time.Millisecond)
	if called, _, _, _ := fakeDec.snapshot(); called {
		t.Fatalf("expected no extraction while part1 still pending")
	}

	// part1 finishes: dispatches extraction (part2 is waiting sibling, not blocking)
	if err := store.MarkCompleted(ctx, part1ID); err != nil {
		t.Fatalf("mark part1 completed: %v", err)
	}
	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatchCompletedDecrypt: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		job, err := store.GetJob(ctx, part2ID)
		return err == nil && job.Status == StatusCompleted
	})

	// Both archive files must be deleted
	if _, err := os.Stat(part1Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected part1 to be deleted")
	}
	if _, err := os.Stat(part2Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected part2 to be deleted")
	}

	// Verify the cleanup event was logged and part2 did not end up in decrypt_failed
	events, err := store.ListEvents(ctx, part2ID, 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !eventsContain(events, "archive cleanup: removed 2 file(s)") {
		t.Fatalf("expected cleanup event for 2 files, got: %v", events)
	}
}

func TestRunnerNotifiesCompletedForSingleJob(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	var items []notify.Item
	runner := &Runner{
		Store: store,
		Notify: func(it notify.Item) {
			items = append(items, it)
		},
	}

	if err := runner.markCompleted(ctx, id); err != nil {
		t.Fatalf("markCompleted: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected exactly one notify item, got %d: %+v", len(items), items)
	}
	if items[0].Event != notify.EventCompleted {
		t.Fatalf("expected completed event, got %s", items[0].Event)
	}
	if len(items[0].JobIDs) != 1 || items[0].JobIDs[0] != id {
		t.Fatalf("expected job ids [%d], got %v", id, items[0].JobIDs)
	}
	if items[0].GroupKey != "" {
		t.Fatalf("expected no group key, got %q", items[0].GroupKey)
	}
}

func TestRunnerNotifiesCompletedGroupOnceForAllParts(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()

	names := []string{"show.part1.rar", "show.part2.rar", "show.part3.rar"}
	ids := make([]int64, len(names))
	for i, name := range names {
		id, err := store.CreateJob(ctx, &Job{
			URL:         "https://example.com/" + name,
			OutDir:      outDir,
			Name:        name,
			MaxAttempts: 1,
		})
		if err != nil {
			t.Fatalf("create job %s: %v", name, err)
		}
		if err := store.UpdateResolving(ctx, id, "https://example.com/"+name, name, 100); err != nil {
			t.Fatalf("update resolving %s: %v", name, err)
		}
		ids[i] = id
	}

	var items []notify.Item
	runner := &Runner{
		Store: store,
		Notify: func(it notify.Item) {
			items = append(items, it)
		},
	}

	for i, id := range ids {
		if err := runner.markCompleted(ctx, id); err != nil {
			t.Fatalf("markCompleted %d: %v", id, err)
		}
		if last := i == len(ids)-1; !last && len(items) != 0 {
			t.Fatalf("expected no notify item before all parts complete, got %d after part %d", len(items), i+1)
		}
	}

	if len(items) != 1 {
		t.Fatalf("expected exactly one notify item for the group, got %d: %+v", len(items), items)
	}
	item := items[0]
	if item.Event != notify.EventCompleted {
		t.Fatalf("expected completed event, got %s", item.Event)
	}
	if item.Parts != 3 {
		t.Fatalf("expected 3 parts, got %d", item.Parts)
	}
	if item.SizeBytes != 300 {
		t.Fatalf("expected summed size 300, got %d", item.SizeBytes)
	}
	if len(item.JobIDs) != 3 {
		t.Fatalf("expected 3 job ids, got %v", item.JobIDs)
	}
	if item.GroupKey == "" {
		t.Fatalf("expected non-empty group key")
	}
}

func TestRunnerNotifiesFailedWhenAttemptsExhausted(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	var items []notify.Item
	runner := &Runner{
		Store: store,
		Notify: func(it notify.Item) {
			items = append(items, it)
		},
	}

	if err := runner.markFailed(ctx, id, "download_error", "boom", time.Time{}); err != nil {
		t.Fatalf("markFailed: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected exactly one notify item, got %d: %+v", len(items), items)
	}
	if items[0].Event != notify.EventFailed {
		t.Fatalf("expected failed event, got %s", items[0].Event)
	}
	if items[0].Error != "boom" {
		t.Fatalf("expected error message, got %q", items[0].Error)
	}
}

func TestRunnerNotifiesRetryingWhenAttemptsRemain(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	var items []notify.Item
	runner := &Runner{
		Store: store,
		Notify: func(it notify.Item) {
			items = append(items, it)
		},
	}

	if err := runner.markFailed(ctx, id, "download_error", "boom", time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatalf("markFailed: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected exactly one notify item, got %d: %+v", len(items), items)
	}
	if items[0].Event != notify.EventRetrying {
		t.Fatalf("expected retrying event, got %s", items[0].Event)
	}
}

func TestRunnerNotifiesExtractFailed(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/archive",
		OutDir:      "/data",
		Name:        "archive.zip",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	var items []notify.Item
	runner := &Runner{
		Store: store,
		Notify: func(it notify.Item) {
			items = append(items, it)
		},
	}

	if err := runner.markPostprocessFailed(ctx, id, "bad password", "archive_decrypt_failed"); err != nil {
		t.Fatalf("markPostprocessFailed: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected exactly one notify item, got %d: %+v", len(items), items)
	}
	if items[0].Event != notify.EventExtractFailed {
		t.Fatalf("expected extract_failed event, got %s", items[0].Event)
	}
	if items[0].ErrorCode != "archive_decrypt_failed" {
		t.Fatalf("expected error code, got %q", items[0].ErrorCode)
	}
}

func TestRunnerNotifiesCompletedWithSourceKey(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, _, err := store.CreateJobWithSourceKey(ctx, &Job{
		URL:         "https://example.com/file",
		OutDir:      "/data",
		MaxAttempts: 1,
	}, "series:watch:episode:42")
	if err != nil {
		t.Fatalf("create job with source key: %v", err)
	}

	var items []notify.Item
	runner := &Runner{
		Store: store,
		Notify: func(it notify.Item) {
			items = append(items, it)
		},
	}

	if err := runner.markCompleted(ctx, id); err != nil {
		t.Fatalf("markCompleted: %v", err)
	}

	if len(items) != 1 {
		t.Fatalf("expected exactly one notify item, got %d: %+v", len(items), items)
	}
	if items[0].SourceKey != "series:watch:episode:42" {
		t.Fatalf("expected source key on notify item, got %q", items[0].SourceKey)
	}
}

// TestRunnerCompleteDoesNotExposeCompletedStatusBeforeMarkCompleted guards
// against a multipart double-notify: updateActive's "complete" case must not
// let a sibling's markCompleted (which holds completeMu) observe this job as
// completed before this job's own markCompleted runs under the same mutex.
func TestRunnerCompleteDoesNotExposeCompletedStatusBeforeMarkCompleted(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkDownloading(ctx, id, "aria2", "gid-1"); err != nil {
		t.Fatalf("mark downloading: %v", err)
	}

	fakeDL := &fakeDownloader{status: &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
	}}
	runner := &Runner{Store: store, Downloader: fakeDL}

	// Hold completeMu as a sibling decrypt worker's markCompleted would,
	// then let updateActive run concurrently up to the point it needs the
	// same lock.
	runner.completeMu.Lock()

	done := make(chan error, 1)
	go func() {
		done <- runner.updateActive(ctx)
	}()

	waitFor(t, 2*time.Second, func() bool {
		job, getErr := store.GetJob(ctx, id)
		return getErr == nil && job.BytesDone == 10
	})

	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status == StatusCompleted {
		t.Fatalf("job status leaked as completed before markCompleted acquired completeMu")
	}

	runner.completeMu.Unlock()

	if err := <-done; err != nil {
		t.Fatalf("updateActive: %v", err)
	}

	waitFor(t, 2*time.Second, func() bool {
		job, getErr := store.GetJob(ctx, id)
		return getErr == nil && job.Status == StatusCompleted
	})
	job, err = store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusCompleted {
		t.Fatalf("expected completed, got %s", job.Status)
	}
	if job.BytesDone != 10 {
		t.Fatalf("expected bytes_done 10, got %d", job.BytesDone)
	}
}

// TestRunnerClearsArchivePasswordBeforeNotifyingCompleted guards against
// dispatchCompletedDecrypt re-running decrypt on a job whose completed
// notification already fired: runDecrypt must clear the archive password
// before markCompleted (and its Notify call), not after.
func TestRunnerClearsArchivePasswordBeforeNotifyingCompleted(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/archive",
		OutDir:          "/data",
		Name:            "archive.zip",
		ArchivePassword: sqlNullString("my-secret"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	fakeDL := &fakeDownloader{}
	fakeDec := &fakeArchiveDecryptor{attempted: true}
	var notifyErr error
	var passwordCleared bool
	notifyDone := make(chan struct{})
	runner := &Runner{
		Store:            store,
		Resolvers:        resolver.NewRegistry(&fakeResolver{}),
		Downloader:       fakeDL,
		ArchiveDecryptor: fakeDec,
		GetAutoDecrypt:   func() bool { return true },
		Concurrency:      1,
		Notify: func(it notify.Item) {
			defer close(notifyDone)
			job, getErr := store.GetJob(ctx, id)
			if getErr != nil {
				notifyErr = getErr
				return
			}
			passwordCleared = !job.ArchivePassword.Valid
		},
	}

	runner.tick(ctx)
	fakeDL.status = &downloader.Status{
		GID:           "gid-1",
		Status:        "complete",
		TotalLength:   "10",
		CompletedLen:  "10",
		DownloadSpeed: "0",
		Files: []struct {
			Path string `json:"path"`
		}{
			{Path: "/data/archive.zip"},
		},
	}

	if err := runner.updateActive(ctx); err != nil {
		t.Fatalf("updateActive: %v", err)
	}

	// notifyDone establishes happens-before with the Notify callback so
	// reading passwordCleared/notifyErr below is race-free.
	select {
	case <-notifyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Notify")
	}

	if notifyErr != nil {
		t.Fatalf("notify get job: %v", notifyErr)
	}
	if !passwordCleared {
		t.Fatalf("expected archive password to be cleared before Notify fired")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("condition not met within %s", timeout)
	}
}

func eventsContain(events []string, contains string) bool {
	for _, e := range events {
		if strings.Contains(e, contains) {
			return true
		}
	}
	return false
}

type errResolver struct{ err error }

func (r *errResolver) CanHandle(rawURL string) bool { return true }
func (r *errResolver) Resolve(ctx context.Context, rawURL string) (*resolver.ResolvedTarget, error) {
	return nil, r.err
}

func TestRunnerDefersSlotBusyWithoutUsingAttempts(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	runner := &Runner{
		Store:       store,
		Resolvers:   resolver.NewRegistry(&errResolver{err: resolver.ErrSlotBusy}),
		Downloader:  &fakeDownloader{},
		Concurrency: 1,
	}

	for i := 0; i < 2; i++ {
		runner.tick(ctx)

		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatalf("get job: %v", err)
		}
		if job.Status != StatusQueued {
			t.Fatalf("round %d: expected queued, got %s", i, job.Status)
		}
		if job.Attempts != 0 {
			t.Fatalf("round %d: attempts consumed: %d", i, job.Attempts)
		}
		if job.ErrorCode.String != "slot_busy" {
			t.Fatalf("round %d: error code %q", i, job.ErrorCode.String)
		}
		next, err := time.Parse(time.RFC3339, job.NextRetryAt.String)
		if err != nil || !next.After(time.Now().Add(slotBusyDelay-30*time.Second)) {
			t.Fatalf("round %d: next_retry_at not deferred: %q (%v)", i, job.NextRetryAt.String, err)
		}
		if _, err := store.ClaimNextQueued(ctx); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("round %d: deferred job claimable, err=%v", i, err)
		}

		// Make it due again so the second round resolves once more.
		past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET next_retry_at = ? WHERE id = ?`, past, id); err != nil {
			t.Fatalf("rewind: %v", err)
		}
	}

	events, err := store.ListEvents(ctx, id, 50)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event after two deferrals, got %d: %v", len(events), events)
	}
}

func TestRunnerDefersWebshareTooManyDownloads(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	runner := &Runner{
		Store:       store,
		Resolvers:   resolver.NewRegistry(&errResolver{err: resolver.ErrTooManyDownloads}),
		Downloader:  &fakeDownloader{},
		Concurrency: 1,
	}

	runner.tick(ctx)

	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusQueued || job.Attempts != 0 || job.ErrorCode.String != "too_many_downloads" {
		t.Fatalf("unexpected job: status=%s attempts=%d code=%q", job.Status, job.Attempts, job.ErrorCode.String)
	}
	// Webshare jobs are not serialized, so each polls on its own: slower.
	retryAt, err := time.Parse(time.RFC3339, job.NextRetryAt.String)
	if err != nil {
		t.Fatalf("parse next_retry_at %q: %v", job.NextRetryAt.String, err)
	}
	if wait := time.Until(retryAt); wait < tooManyDownloadsDelay-30*time.Second {
		t.Fatalf("next retry in %s, want about %s", wait, tooManyDownloadsDelay)
	}
}

func TestRunnerDefersFreeTierClosed(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	runner := &Runner{
		Store:       store,
		Resolvers:   resolver.NewRegistry(&errResolver{err: resolver.ErrFreeTierClosed}),
		Downloader:  &fakeDownloader{},
		Concurrency: 1,
	}

	runner.tick(ctx)

	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusQueued || job.Attempts != 0 || job.ErrorCode.String != "free_tier_closed" {
		t.Fatalf("unexpected job: status=%s attempts=%d code=%q", job.Status, job.Attempts, job.ErrorCode.String)
	}
	next, err := time.Parse(time.RFC3339, job.NextRetryAt.String)
	if err != nil || !next.After(time.Now().Add(freeTierClosedDelay-time.Minute)) {
		t.Fatalf("next_retry_at not deferred: %q (%v)", job.NextRetryAt.String, err)
	}
}

func TestRunnerClearsDeferralErrorWhenDownloadStarts(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if _, err := store.ClaimNextQueued(ctx); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if ok, err := store.DeferResolving(ctx, id, "slot_busy", "busy", time.Now().Add(-time.Minute)); err != nil || !ok {
		t.Fatalf("defer: ok=%v err=%v", ok, err)
	}
	runner := &Runner{
		Store:       store,
		Resolvers:   resolver.NewRegistry(&fakeResolver{}),
		Downloader:  &fakeDownloader{},
		Concurrency: 1,
	}

	runner.tick(ctx)

	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusDownloading || job.Error.Valid || job.ErrorCode.Valid {
		t.Fatalf("expected clean downloading job, got status=%s error=%v code=%v", job.Status, job.Error, job.ErrorCode)
	}
}

func TestRunnerKeepsPasswordOnArchiveFailureAndRetryUsesIt(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	outDir := t.TempDir()
	name := "show.rar"
	if err := os.WriteFile(filepath.Join(outDir, name), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/show.rar", OutDir: outDir, Name: name, ArchivePassword: sqlNullString("pw"), MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.MarkCompleted(ctx, id); err != nil {
		t.Fatalf("complete: %v", err)
	}
	dec := &fakeArchiveDecryptor{err: errors.New("wrong password")}
	runner := &Runner{Store: store, ArchiveDecryptor: dec, GetAutoDecrypt: func() bool { return true }}

	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		j, e := store.GetJob(ctx, id)
		return e == nil && j.Status == StatusDecryptFail
	})
	job, _ := store.GetJob(ctx, id)
	if job.ArchivePassword.String != "pw" {
		t.Fatalf("expected password kept after failure, got %q", job.ArchivePassword.String)
	}

	// New password via Retry reaches the decryptor.
	svc := NewService(store, &serviceTestDownloader{}, []string{outDir})
	if err := svc.Retry(ctx, id, "pw2"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	dec.mu.Lock()
	dec.err = nil
	dec.attempted = true
	dec.mu.Unlock()
	if err := runner.dispatchCompletedDecrypt(ctx); err != nil {
		t.Fatalf("dispatch 2: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		j, e := store.GetJob(ctx, id)
		return e == nil && j.Status == StatusCompleted
	})
	_, _, _, pw := dec.snapshot()
	if pw != "pw2" {
		t.Fatalf("decryptor saw %q, want pw2", pw)
	}
	job, _ = store.GetJob(ctx, id)
	if job.ArchivePassword.Valid && job.ArchivePassword.String != "" {
		t.Fatalf("expected password cleared on success, got %q", job.ArchivePassword.String)
	}
}
