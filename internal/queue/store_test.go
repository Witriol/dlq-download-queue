package queue

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Witriol/dlq-download-queue/internal/db"
)

func newTestStore(t *testing.T) *Store {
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

func TestStoreRequeueClearsFields(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	job := &Job{
		URL:             "https://example.com/file",
		OutDir:          "/data",
		Name:            "file.bin",
		Site:            "http",
		ArchivePassword: sqlNullString("pass-1"),
		MaxAttempts:     3,
	}
	id, err := store.CreateJob(ctx, job)
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.UpdateResolving(ctx, id, "https://resolved", "file.bin", 123); err != nil {
		t.Fatalf("update resolving: %v", err)
	}
	if err := store.MarkDownloading(ctx, id, "aria2", "gid-1"); err != nil {
		t.Fatalf("mark downloading: %v", err)
	}
	if err := store.UpdateProgress(ctx, id, 77, StatusDownloading, 10, 1); err != nil {
		t.Fatalf("update progress: %v", err)
	}
	if err := store.MarkFailed(ctx, id, "download_error", "fail", time.Now().UTC()); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	if err := store.Requeue(ctx, id); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	updated, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if updated.Status != StatusQueued {
		t.Fatalf("expected status queued, got %s", updated.Status)
	}
	if updated.Engine == "" {
		t.Fatalf("expected engine to be set after requeue")
	}
	if updated.EngineGID.Valid {
		t.Fatalf("expected engine_gid to be cleared")
	}
	if updated.ResolvedURL.Valid {
		t.Fatalf("expected resolved_url to be cleared")
	}
	if !updated.Filename.Valid || updated.Filename.String != "file.bin" {
		t.Fatalf("expected filename to persist across requeue, got %+v", updated.Filename)
	}
	if updated.SizeBytes.Valid {
		t.Fatalf("expected size_bytes to be cleared")
	}
	if updated.BytesDone != 0 {
		t.Fatalf("expected bytes_done to be reset, got %d", updated.BytesDone)
	}
	if updated.Attempts != 1 {
		t.Fatalf("expected attempts to stay unchanged on Requeue, got %d", updated.Attempts)
	}
	if !updated.ArchivePassword.Valid || updated.ArchivePassword.String != "pass-1" {
		t.Fatalf("expected archive password to persist")
	}
}

func TestStatusChangedAtIgnoresStatusNeutralUpdates(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	const original = "2000-01-02T03:04:05Z"
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET status_changed_at = ? WHERE id = ?`, original, id); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateResolving(ctx, id, "https://resolved", "file.bin", 42); err != nil {
		t.Fatal(err)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !job.StatusChangedAt.Valid || job.StatusChangedAt.String != original {
		t.Fatalf("metadata update changed status timestamp to %q", job.StatusChangedAt.String)
	}
	if err := store.MarkDownloading(ctx, id, "aria2", "gid"); err != nil {
		t.Fatal(err)
	}
	transitioned, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !transitioned.StatusChangedAt.Valid || transitioned.StatusChangedAt.String == original {
		t.Fatalf("status transition did not update timestamp: %+v", transitioned.StatusChangedAt)
	}
	changedAt := transitioned.StatusChangedAt.String
	if err := store.UpdateProgress(ctx, id, 10, StatusDownloading, 1, 2); err != nil {
		t.Fatal(err)
	}
	progressed, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if progressed.StatusChangedAt.String != changedAt {
		t.Fatalf("progress update changed status timestamp from %q to %q", changedAt, progressed.StatusChangedAt.String)
	}
}

func TestStoreRequeueResetAttemptsClearsAttempts(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/file",
		OutDir:      "/data",
		Name:        "file.bin",
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkFailed(ctx, id, "download_error", "fail", time.Now().UTC().Add(10*time.Minute)); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	if err := store.RequeueResetAttempts(ctx, id); err != nil {
		t.Fatalf("requeue reset attempts: %v", err)
	}
	updated, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if updated.Status != StatusQueued {
		t.Fatalf("expected status queued, got %s", updated.Status)
	}
	if updated.Attempts != 0 {
		t.Fatalf("expected attempts reset to 0, got %d", updated.Attempts)
	}
}

func TestStoreSoftDeleteList(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.Remove(ctx, id); err != nil {
		t.Fatalf("remove: %v", err)
	}
	jobs, err := store.ListJobs(ctx, "", false)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected 0 jobs, got %d", len(jobs))
	}
	jobs, err = store.ListJobs(ctx, "", true)
	if err != nil {
		t.Fatalf("list jobs include deleted: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	if jobs[0].Status != StatusDeleted {
		t.Fatalf("expected deleted status, got %s", jobs[0].Status)
	}
}

func TestMarkCompletedSetsBytes(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.UpdateResolving(ctx, id, "https://resolved", "file.bin", 42); err != nil {
		t.Fatalf("update resolving: %v", err)
	}
	if err := store.MarkCompleted(ctx, id); err != nil {
		t.Fatalf("mark completed: %v", err)
	}
	updated, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if updated.BytesDone != 42 {
		t.Fatalf("expected bytes_done 42, got %d", updated.BytesDone)
	}
}

func TestListRetryableFailed(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	idRetry, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file1", OutDir: "/data", MaxAttempts: 2})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkFailed(ctx, idRetry, "resolve_failed", "fail", time.Now().UTC().Add(-1*time.Minute)); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	idNoRetry, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file2", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkFailed(ctx, idNoRetry, "resolve_failed", "fail", time.Now().UTC().Add(-1*time.Minute)); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	ids, err := store.ListRetryableFailed(ctx, 10)
	if err != nil {
		t.Fatalf("list retryable: %v", err)
	}
	foundRetry := false
	foundNoRetry := false
	for _, id := range ids {
		if id == idRetry {
			foundRetry = true
		}
		if id == idNoRetry {
			foundNoRetry = true
		}
	}
	if !foundRetry {
		t.Fatalf("expected retryable job to be listed")
	}
	if foundNoRetry {
		t.Fatalf("did not expect max-attempts job to be listed")
	}
}

func TestMarkFailedLogsMaxAttempts(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.MarkFailed(ctx, id, "download_error", "fail", time.Now().UTC().Add(1*time.Hour)); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	updated, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if updated.NextRetryAt.Valid {
		t.Fatalf("expected next_retry_at to be cleared when attempts exhausted, got %q", updated.NextRetryAt.String)
	}
	lines, err := store.ListEvents(ctx, id, 10)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	found := false
	for _, line := range lines {
		if strings.Contains(line, "max attempts reached") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected max attempts event to be logged")
	}
}

func TestListPendingArchiveDecryptAndClear(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	withPassID, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/a.zip",
		OutDir:          "/data",
		Name:            "a.zip",
		ArchivePassword: sqlNullString("pw-a"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create job with password: %v", err)
	}
	if err := store.MarkCompleted(ctx, withPassID); err != nil {
		t.Fatalf("mark completed with password: %v", err)
	}

	decryptingID, err := store.CreateJob(ctx, &Job{
		URL:             "https://example.com/c.zip",
		OutDir:          "/data",
		Name:            "c.zip",
		ArchivePassword: sqlNullString("pw-c"),
		MaxAttempts:     1,
	})
	if err != nil {
		t.Fatalf("create decrypting job: %v", err)
	}
	if err := store.MarkDecrypting(ctx, decryptingID, 11); err != nil {
		t.Fatalf("mark decrypting: %v", err)
	}

	noPassID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/b.zip",
		OutDir:      "/data",
		Name:        "b.zip",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create job without password: %v", err)
	}
	if err := store.MarkCompleted(ctx, noPassID); err != nil {
		t.Fatalf("mark completed without password: %v", err)
	}

	nonArchiveID, err := store.CreateJob(ctx, &Job{
		URL:         "https://example.com/d.txt",
		OutDir:      "/data",
		Name:        "d.txt",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("create non-archive job: %v", err)
	}
	if err := store.MarkCompleted(ctx, nonArchiveID); err != nil {
		t.Fatalf("mark completed non-archive: %v", err)
	}

	pending, err := store.ListPendingArchiveDecrypt(ctx, 0)
	if err != nil {
		t.Fatalf("list pending archive decrypt: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending jobs, got %+v", pending)
	}
	ids := map[int64]bool{
		withPassID:   false,
		decryptingID: false,
	}
	for _, j := range pending {
		if _, ok := ids[j.ID]; ok {
			ids[j.ID] = true
		}
		if j.ID == noPassID {
			t.Fatalf("expected completed no-password archive job %d to be excluded from pending list", noPassID)
		}
		if j.ID == nonArchiveID {
			t.Fatalf("expected non-archive job %d to be excluded from pending list", nonArchiveID)
		}
	}
	if !ids[withPassID] || !ids[decryptingID] {
		t.Fatalf("expected jobs %d and %d in pending list, got %+v", withPassID, decryptingID, pending)
	}

	if err := store.ClearArchivePassword(ctx, withPassID); err != nil {
		t.Fatalf("clear archive password: %v", err)
	}
	updated, err := store.GetJob(ctx, withPassID)
	if err != nil {
		t.Fatalf("get updated job: %v", err)
	}
	if updated.ArchivePassword.Valid {
		t.Fatalf("expected archive password to be cleared")
	}
}

func TestGetJobReturnsSourceKey(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	id, created, err := store.CreateJobWithSourceKey(ctx, &Job{
		URL:         "https://example.com/file",
		OutDir:      "/data",
		MaxAttempts: 1,
	}, "series:watch:episode:42")
	if err != nil {
		t.Fatalf("create job with source key: %v", err)
	}
	if !created {
		t.Fatalf("expected job to be newly created")
	}

	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if !job.SourceKey.Valid || job.SourceKey.String != "series:watch:episode:42" {
		t.Fatalf("expected source key to be set, got %+v", job.SourceKey)
	}
}

func TestClearAllDoesNotReuseJobIDs(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	firstID, err := store.CreateJob(ctx, &Job{URL: "https://example.com/a", OutDir: "/data", Name: "a", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create first job: %v", err)
	}
	if err := store.ClearAll(ctx); err != nil {
		t.Fatalf("clear all: %v", err)
	}
	secondID, err := store.CreateJob(ctx, &Job{URL: "https://example.com/b", OutDir: "/data", Name: "b", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("create second job: %v", err)
	}
	if secondID <= firstID {
		t.Fatalf("job id reused after purge: first=%d second=%d", firstID, secondID)
	}
}

func TestStoreDeferResolvingSkipsJobsNoLongerResolving(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://example.com/file", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if _, err := store.ClaimNextQueued(ctx); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := store.MarkPaused(ctx, id); err != nil {
		t.Fatalf("pause: %v", err)
	}

	changed, err := store.DeferResolving(ctx, id, "slot_busy", "busy", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("defer: %v", err)
	}
	if changed {
		t.Fatalf("expected no change for paused job")
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Status != StatusPaused || job.ErrorCode.Valid {
		t.Fatalf("paused job overwritten: status=%s code=%v", job.Status, job.ErrorCode)
	}
}

func TestStoreFillUnknownSize(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	unknown, err := store.CreateJob(ctx, &Job{URL: "https://example.com/a", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	known, err := store.CreateJob(ctx, &Job{URL: "https://example.com/b", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := store.UpdateResolving(ctx, unknown, "https://resolved/a", "a", 0); err != nil {
		t.Fatalf("update resolving: %v", err)
	}
	if err := store.UpdateResolving(ctx, known, "https://resolved/b", "b", 500); err != nil {
		t.Fatalf("update resolving: %v", err)
	}

	for _, id := range []int64{unknown, known} {
		if err := store.FillUnknownSize(ctx, id, 900); err != nil {
			t.Fatalf("fill size: %v", err)
		}
	}

	for id, want := range map[int64]int64{unknown: 900, known: 500} {
		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatalf("get job: %v", err)
		}
		if !job.SizeBytes.Valid || job.SizeBytes.Int64 != want {
			t.Fatalf("job %d size = %v, want %d", id, job.SizeBytes, want)
		}
	}
}

func createFastshareJob(t *testing.T, store *Store, path string) int64 {
	t.Helper()
	id, err := store.CreateJob(context.Background(), &Job{URL: "https://fastshare.cloud/" + path, OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	return id
}

func TestCreateJobStoresFastshareSite(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id := createFastshareJob(t, store, "1/a.zip")
	keyed, _, err := store.CreateJobWithSourceKey(ctx, &Job{URL: "https://fastshare.cz/2/b.zip", OutDir: "/data", MaxAttempts: 3}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	for _, jid := range []int64{id, keyed} {
		job, err := store.GetJob(ctx, jid)
		if err != nil {
			t.Fatal(err)
		}
		if job.Site != "fastshare" {
			t.Fatalf("job %d site = %q", jid, job.Site)
		}
	}
}

func TestClaimFastshareOneAtATime(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	createFastshareJob(t, store, "1/a.zip")
	createFastshareJob(t, store, "2/b.zip")

	first, err := store.ClaimNextQueued(ctx)
	if err != nil {
		t.Fatalf("claim first: %v", err)
	}
	if _, err := store.ClaimNextQueued(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second claimed while first resolving: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET status = ? WHERE id = ?`, StatusDownloading, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimNextQueued(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second claimed while first downloading: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET status = ? WHERE id = ?`, StatusCompleted, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimNextQueued(ctx); err != nil {
		t.Fatalf("second not claimed after first completed: %v", err)
	}
}

func TestClaimFastshareKeepsFIFOWhenHeadDeferred(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	head := createFastshareJob(t, store, "1/a.zip")
	createFastshareJob(t, store, "2/b.zip")
	other, err := store.CreateJob(ctx, &Job{URL: "https://example.com/f", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET next_retry_at = ? WHERE id = ?`, future, head); err != nil {
		t.Fatal(err)
	}

	got, err := store.ClaimNextQueued(ctx)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if got.ID != other {
		t.Fatalf("claimed %d, want non-fastshare job %d", got.ID, other)
	}
	if _, err := store.ClaimNextQueued(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("newer fastshare job jumped the deferred head: %v", err)
	}
}

func TestCreateJobNormalizesSite(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	id, err := store.CreateJob(ctx, &Job{URL: "https://fastshare.cloud/1/a.zip", Site: " Fastshare ", OutDir: "/data", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if job.Site != "fastshare" {
		t.Fatalf("site = %q, want fastshare", job.Site)
	}
}

func TestRequeueOrphanedResolving(t *testing.T) {
	store := newRunnerStore(t)
	ctx := context.Background()
	createFastshareJob(t, store, "1/a.zip")
	waiting := createFastshareJob(t, store, "2/b.zip")
	orphan, err := store.ClaimNextQueued(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.RequeueOrphanedResolving(ctx); err != nil {
		t.Fatal(err)
	}

	job, err := store.GetJob(ctx, orphan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != StatusQueued || job.Attempts != 0 {
		t.Fatalf("orphan status=%s attempts=%d, want queued 0", job.Status, job.Attempts)
	}
	next, err := store.ClaimNextQueued(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != orphan.ID || next.ID == waiting {
		t.Fatalf("claimed %d, want orphan %d first", next.ID, orphan.ID)
	}
}
