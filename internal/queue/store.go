package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	StatusQueued      = "queued"
	StatusResolving   = "resolving"
	StatusDownloading = "downloading"
	StatusPaused      = "paused"
	StatusDecrypting  = "decrypting"
	StatusDecryptFail = "decrypt_failed"
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusDeleted     = "deleted"
)

type Job struct {
	ID              int64
	URL             string
	Site            string
	OutDir          string
	Name            string
	ArchivePassword sql.NullString
	ResolvedURL     sql.NullString
	Filename        sql.NullString
	SizeBytes       sql.NullInt64
	BytesDone       int64
	DownloadSpeed   sql.NullInt64
	EtaSeconds      sql.NullInt64
	Status          string
	Error           sql.NullString
	ErrorCode       sql.NullString
	Engine          string
	EngineGID       sql.NullString
	Attempts        int
	MaxAttempts     int
	SourceKey       sql.NullString
	NextRetryAt     sql.NullString
	CreatedAt       string
	UpdatedAt       string
	StatusChangedAt sql.NullString
	StartedAt       sql.NullString
	CompletedAt     sql.NullString
	DeletedAt       sql.NullString
}

// Store wraps DB access for jobs and events.
type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

func (s *Store) CreateJob(ctx context.Context, j *Job) (int64, error) {
	j.Site = siteForNewJob(j)
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (url, site, out_dir, name, archive_password, source_key, status, created_at, updated_at, status_changed_at, max_attempts)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, j.URL, j.Site, j.OutDir, j.Name, nullStringValue(j.ArchivePassword), nullStringValue(j.SourceKey), StatusQueued, now, now, now, j.MaxAttempts)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, nil
}

// exclusiveSites run one job at a time: the free tier allows a single
// download per IP.
var exclusiveSites = []string{"fastshare"}

// siteForNewJob stores "fastshare" for an empty-site Fastshare URL so the
// claim gate sees it.
func siteForNewJob(j *Job) string {
	// Lowercase: the claim gate compares sites exactly.
	site := strings.ToLower(strings.TrimSpace(j.Site))
	if site == "" && IsFastshareJob("", j.URL) {
		return "fastshare"
	}
	return site
}

// CreateJobWithSourceKey creates a job once for a durable source key. It
// returns an existing job on a retry, preventing duplicate queue entries when
// a caller crashes after creating a job but before recording its association.
func (s *Store) CreateJobWithSourceKey(ctx context.Context, j *Job, sourceKey string) (int64, bool, error) {
	sourceKey = strings.TrimSpace(sourceKey)
	if sourceKey == "" {
		return 0, false, errors.New("source key is required")
	}
	j.Site = siteForNewJob(j)
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (url, site, out_dir, name, archive_password, source_key, status, created_at, updated_at, status_changed_at, max_attempts)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(source_key) WHERE source_key IS NOT NULL DO NOTHING
`, j.URL, j.Site, j.OutDir, j.Name, nullStringValue(j.ArchivePassword), sourceKey, StatusQueued, now, now, now, j.MaxAttempts)
	if err != nil {
		return 0, false, err
	}
	if inserted, err := res.RowsAffected(); err != nil {
		return 0, false, err
	} else if inserted > 0 {
		id, err := res.LastInsertId()
		return id, true, err
	}
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM jobs WHERE source_key = ?`, sourceKey).Scan(&id); err != nil {
		return 0, false, err
	}
	return id, false, nil
}

func (s *Store) GetJob(ctx context.Context, id int64) (*Job, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, url, site, out_dir, name, archive_password, resolved_url, filename, size_bytes, bytes_done, download_speed, eta_seconds, status, error, error_code,
       engine, engine_gid, attempts, max_attempts, source_key, next_retry_at, created_at, updated_at, status_changed_at, started_at, completed_at, deleted_at
FROM jobs WHERE id = ?
`, id)
	var j Job
	err := row.Scan(
		&j.ID, &j.URL, &j.Site, &j.OutDir, &j.Name, &j.ArchivePassword, &j.ResolvedURL, &j.Filename, &j.SizeBytes, &j.BytesDone, &j.DownloadSpeed, &j.EtaSeconds,
		&j.Status, &j.Error, &j.ErrorCode, &j.Engine, &j.EngineGID, &j.Attempts, &j.MaxAttempts, &j.SourceKey,
		&j.NextRetryAt, &j.CreatedAt, &j.UpdatedAt, &j.StatusChangedAt, &j.StartedAt, &j.CompletedAt, &j.DeletedAt,
	)
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func (s *Store) ListJobs(ctx context.Context, status string, includeDeleted bool) ([]Job, error) {
	query := `
SELECT id, url, site, out_dir, name, archive_password, resolved_url, filename, size_bytes, bytes_done, download_speed, eta_seconds, status, error, error_code,
       engine, engine_gid, attempts, max_attempts, source_key, next_retry_at, created_at, updated_at, status_changed_at, started_at, completed_at, deleted_at
FROM jobs`
	args := []any{}
	where := []string{}
	if !includeDeleted {
		where = append(where, "deleted_at IS NULL")
	}
	if status != "" {
		where = append(where, "status = ?")
		args = append(args, status)
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY id DESC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(
			&j.ID, &j.URL, &j.Site, &j.OutDir, &j.Name, &j.ArchivePassword, &j.ResolvedURL, &j.Filename, &j.SizeBytes, &j.BytesDone, &j.DownloadSpeed, &j.EtaSeconds,
			&j.Status, &j.Error, &j.ErrorCode, &j.Engine, &j.EngineGID, &j.Attempts, &j.MaxAttempts, &j.SourceKey,
			&j.NextRetryAt, &j.CreatedAt, &j.UpdatedAt, &j.StatusChangedAt, &j.StartedAt, &j.CompletedAt, &j.DeletedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListPendingPostprocess returns jobs waiting for post-download processing
// (MEGA content decrypt and/or archive decrypt).
func (s *Store) ListPendingPostprocess(ctx context.Context, limit int) ([]Job, error) {
	query := `
SELECT id, url, site, out_dir, name, archive_password, resolved_url, filename, size_bytes, bytes_done, download_speed, eta_seconds, status, error, error_code,
       engine, engine_gid, attempts, max_attempts, source_key, next_retry_at, created_at, updated_at, status_changed_at, started_at, completed_at, deleted_at
FROM jobs
WHERE deleted_at IS NULL
  AND (
    status = ?
    OR (status = ? AND archive_password IS NOT NULL AND TRIM(archive_password) <> '')
  )
ORDER BY id ASC`
	args := []any{StatusDecrypting, StatusCompleted}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(
			&j.ID, &j.URL, &j.Site, &j.OutDir, &j.Name, &j.ArchivePassword, &j.ResolvedURL, &j.Filename, &j.SizeBytes, &j.BytesDone, &j.DownloadSpeed, &j.EtaSeconds,
			&j.Status, &j.Error, &j.ErrorCode, &j.Engine, &j.EngineGID, &j.Attempts, &j.MaxAttempts, &j.SourceKey,
			&j.NextRetryAt, &j.CreatedAt, &j.UpdatedAt, &j.StatusChangedAt, &j.StartedAt, &j.CompletedAt, &j.DeletedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListPendingArchiveDecrypt is kept as a compatibility alias.
func (s *Store) ListPendingArchiveDecrypt(ctx context.Context, limit int) ([]Job, error) {
	return s.ListPendingPostprocess(ctx, limit)
}

func (s *Store) AddEvent(ctx context.Context, jobID int64, level, msg string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO job_events (job_id, level, message, created_at) VALUES (?, ?, ?, ?)
`, jobID, level, msg, now)
	if err == nil {
		log.Printf("job_event id=%d level=%s message=%q", jobID, level, msg)
	}
	return err
}

func (s *Store) ListEvents(ctx context.Context, jobID int64, limit int) ([]string, error) {
	query := `SELECT created_at || ' ' || level || ' ' || message FROM job_events WHERE job_id = ? ORDER BY id DESC`
	args := []any{jobID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

func (s *Store) ListRetryableFailed(ctx context.Context, limit int) ([]int64, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	query := `
SELECT id
FROM jobs
WHERE status = ? AND deleted_at IS NULL AND next_retry_at IS NOT NULL AND next_retry_at <= ? AND attempts < max_attempts
ORDER BY next_retry_at ASC`
	args := []any{StatusFailed, now}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ClaimNextQueued finds a queued job ready to run and marks it as resolving.
func (s *Store) ClaimNextQueued(ctx context.Context) (*Job, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	// An exclusive-site job waits while a sibling is active or an older
	// sibling is still queued (even if deferred): keeps FIFO order.
	exclusivePlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(exclusiveSites)), ",")
	claimArgs := []any{StatusQueued, now}
	for _, site := range exclusiveSites {
		claimArgs = append(claimArgs, site)
	}
	claimArgs = append(claimArgs, StatusResolving, StatusDownloading, StatusQueued)
	for {
		// Use a transaction for a simple claim.
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		row := tx.QueryRowContext(ctx, `
SELECT id, url, site, out_dir, name, archive_password, resolved_url, filename, size_bytes, bytes_done, status, error, error_code,
       download_speed, eta_seconds, engine, engine_gid, attempts, max_attempts, source_key, next_retry_at, created_at, updated_at, status_changed_at, started_at, completed_at, deleted_at
FROM jobs
WHERE status = ? AND deleted_at IS NULL AND (next_retry_at IS NULL OR next_retry_at <= ?)
  AND (site IS NULL OR site NOT IN (`+exclusivePlaceholders+`) OR NOT EXISTS (
    SELECT 1 FROM jobs o
    WHERE o.site = jobs.site AND o.id <> jobs.id AND o.deleted_at IS NULL
      AND (o.status IN (?, ?) OR (o.status = ? AND o.id < jobs.id))))
ORDER BY id ASC
LIMIT 1
`, claimArgs...)
		var j Job
		if err := row.Scan(
			&j.ID, &j.URL, &j.Site, &j.OutDir, &j.Name, &j.ArchivePassword, &j.ResolvedURL, &j.Filename, &j.SizeBytes, &j.BytesDone,
			&j.Status, &j.Error, &j.ErrorCode, &j.DownloadSpeed, &j.EtaSeconds, &j.Engine, &j.EngineGID, &j.Attempts, &j.MaxAttempts, &j.SourceKey,
			&j.NextRetryAt, &j.CreatedAt, &j.UpdatedAt, &j.StatusChangedAt, &j.StartedAt, &j.CompletedAt, &j.DeletedAt,
		); err != nil {
			_ = tx.Rollback()
			if errors.Is(err, sql.ErrNoRows) {
				return nil, sql.ErrNoRows
			}
			return nil, err
		}
		res, err := tx.ExecContext(ctx, `
UPDATE jobs SET status = ?, updated_at = ?, started_at = ? WHERE id = ? AND status = ?
`, StatusResolving, now, now, j.ID, StatusQueued)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if affected == 0 {
			_ = tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		j.Status = StatusResolving
		return &j, nil
	}
}

func (s *Store) UpdateResolving(ctx context.Context, id int64, resolvedURL, filename string, sizeBytes int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET resolved_url = ?, filename = ?, size_bytes = ?, updated_at = ? WHERE id = ?
`, resolvedURL, filename, sizeBytes, now, id)
	return err
}

func (s *Store) MarkDownloading(ctx context.Context, id int64, engine, gid string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, engine = ?, engine_gid = ?, error = NULL, error_code = NULL, updated_at = ? WHERE id = ?
`, StatusDownloading, engine, gid, now, id)
	return err
}

// RequeueOrphanedResolving returns jobs left in resolving by a restart to
// the queue without using an attempt.
func (s *Store) RequeueOrphanedResolving(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, started_at = NULL, updated_at = ? WHERE status = ? AND deleted_at IS NULL
`, StatusQueued, now, StatusResolving)
	return err
}

// DeferResolving puts a resolving job back to queued until a later time without
// consuming an attempt. It reports false when the job left resolving meanwhile
// (e.g. paused or removed), in which case nothing is changed.
func (s *Store) DeferResolving(ctx context.Context, id int64, code, msg string, until time.Time) (bool, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?, next_retry_at = ?, started_at = NULL, error = ?, error_code = ?, updated_at = ?
WHERE id = ? AND status = ?
`, StatusQueued, until.UTC().Format(time.RFC3339), msg, code, now, id, StatusResolving)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Store) MarkPaused(ctx context.Context, id int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, updated_at = ? WHERE id = ?
`, StatusPaused, now, id)
	return err
}

func (s *Store) MarkDownloadingStatus(ctx context.Context, id int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, updated_at = ? WHERE id = ?
`, StatusDownloading, now, id)
	return err
}

func (s *Store) UpdateProgress(ctx context.Context, id int64, bytesDone int64, status string, speed int64, etaSeconds int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET bytes_done = ?, status = ?, download_speed = ?, eta_seconds = ?, updated_at = ? WHERE id = ?
`, bytesDone, status, speed, etaSeconds, now, id)
	return err
}

// FillUnknownSize records the engine's total length for jobs whose resolver
// could not tell the size (stored as NULL or 0). A known size is kept.
func (s *Store) FillUnknownSize(ctx context.Context, id int64, sizeBytes int64) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET size_bytes = ? WHERE id = ? AND (size_bytes IS NULL OR size_bytes <= 0)
`, sizeBytes, id)
	return err
}

func (s *Store) MarkCompleted(ctx context.Context, id int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?,
    bytes_done = CASE
      WHEN bytes_done = 0 AND size_bytes IS NOT NULL THEN size_bytes
      ELSE bytes_done
    END,
    download_speed = 0,
    eta_seconds = NULL,
    error = NULL,
    error_code = NULL,
    updated_at = ?,
    completed_at = ?
WHERE id = ?
`, StatusCompleted, now, now, id)
	return err
}

func (s *Store) MarkDecrypting(ctx context.Context, id int64, bytesDone int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?,
    bytes_done = CASE
      WHEN ? > 0 THEN ?
      ELSE bytes_done
    END,
    download_speed = 0,
    eta_seconds = NULL,
    error = NULL,
    error_code = NULL,
    updated_at = ?
WHERE id = ?
`, StatusDecrypting, bytesDone, bytesDone, now, id)
	return err
}

func (s *Store) MarkDecryptingRetry(ctx context.Context, id int64, bytesDone int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?,
    bytes_done = CASE
      WHEN ? > 0 THEN ?
      ELSE bytes_done
    END,
    download_speed = 0,
    eta_seconds = NULL,
    updated_at = ?
WHERE id = ?
`, StatusDecrypting, bytesDone, bytesDone, now, id)
	return err
}

func (s *Store) MarkDecryptFailed(ctx context.Context, id int64, msg string) error {
	return s.MarkPostprocessFailed(ctx, id, msg, "archive_decrypt_failed")
}

func (s *Store) MarkPostprocessFailed(ctx context.Context, id int64, msg, code string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(code) == "" {
		code = "archive_decrypt_failed"
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?,
    error = ?,
    error_code = ?,
    download_speed = 0,
    eta_seconds = NULL,
    updated_at = ?,
    completed_at = COALESCE(completed_at, ?)
WHERE id = ?
`, StatusDecryptFail, msg, code, now, now, id)
	return err
}

func (s *Store) ClearArchivePassword(ctx context.Context, id int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET archive_password = NULL, updated_at = ? WHERE id = ?
`, now, id)
	return err
}

func (s *Store) SetArchivePassword(ctx context.Context, id int64, password string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET archive_password = ?, updated_at = ? WHERE id = ?
`, password, now, id)
	return err
}

func (s *Store) MarkFailed(ctx context.Context, id int64, code, msg string, nextRetry time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339)
	var retryStr any = nil
	if !nextRetry.IsZero() {
		retryStr = nextRetry.UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?, error = ?, error_code = ?, download_speed = 0, eta_seconds = NULL, updated_at = ?, next_retry_at = ?, attempts = attempts + 1
WHERE id = ?
`, StatusFailed, msg, code, now, retryStr, id)
	if err != nil {
		return err
	}
	var attempts, maxAttempts int
	row := s.db.QueryRowContext(ctx, `SELECT attempts, max_attempts FROM jobs WHERE id = ?`, id)
	if err := row.Scan(&attempts, &maxAttempts); err != nil {
		return err
	}
	if maxAttempts > 0 && attempts >= maxAttempts {
		// Exhausted attempt budget: ensure UI/API do not advertise a future retry.
		if _, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET next_retry_at = NULL,
    updated_at = ?
WHERE id = ?
`, now, id); err != nil {
			return err
		}
		eventMsg := fmt.Sprintf("max attempts reached (%d); no further retries", maxAttempts)
		if attempts > maxAttempts {
			eventMsg = fmt.Sprintf("attempts exceeded max (%d); no further retries", maxAttempts)
		}
		_ = s.AddEvent(ctx, id, "error", eventMsg)
	}
	return nil
}

func (s *Store) Requeue(ctx context.Context, id int64) error {
	return s.requeue(ctx, id, false)
}

func (s *Store) RequeueResetAttempts(ctx context.Context, id int64) error {
	return s.requeue(ctx, id, true)
}

func (s *Store) requeue(ctx context.Context, id int64, resetAttempts bool) error {
	now := time.Now().UTC().Format(time.RFC3339)
	query := `
UPDATE jobs
SET status = ?,
    error = NULL,
    error_code = NULL,
    next_retry_at = NULL,
    deleted_at = NULL,
    resolved_url = NULL,
    size_bytes = NULL,
    bytes_done = 0,
    download_speed = 0,
    eta_seconds = NULL,
    engine = 'aria2',
    engine_gid = NULL,
    started_at = NULL,
    completed_at = NULL,
    updated_at = ?
WHERE id = ?
`
	args := []any{StatusQueued, now, id}
	if resetAttempts {
		query = `
UPDATE jobs
SET status = ?,
    error = NULL,
    error_code = NULL,
    next_retry_at = NULL,
    deleted_at = NULL,
    resolved_url = NULL,
    size_bytes = NULL,
    bytes_done = 0,
    download_speed = 0,
    eta_seconds = NULL,
    engine = 'aria2',
    engine_gid = NULL,
    attempts = 0,
    started_at = NULL,
    completed_at = NULL,
    updated_at = ?
WHERE id = ?
`
	}
	_, err := s.db.ExecContext(ctx, query, args...)
	return err
}

func (s *Store) Remove(ctx context.Context, id int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, deleted_at = ?, updated_at = ?
WHERE id = ?
`, StatusDeleted, now, now, id)
	return err
}

func (s *Store) ClearCompleted(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET status = ?, deleted_at = ?, updated_at = ?
WHERE status = ?
`, StatusDeleted, now, now, StatusCompleted)
	return err
}

func (s *Store) ClearAll(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_events`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs`); err != nil {
		return err
	}
	// sqlite_sequence is deliberately left alone: resetting it would let a new
	// job reuse an old id, and an unfinished series episode's job_id can still
	// point at it.
	return tx.Commit()
}

func nullStringValue(v sql.NullString) any {
	if v.Valid {
		return v.String
	}
	return nil
}
