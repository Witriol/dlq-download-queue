package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	downloadclient "github.com/Witriol/dlq-download-queue/internal/downloader"
)

var (
	ErrDownloaderNotConfigured = errors.New("downloader_not_configured")
	ErrMissingEngineGID        = errors.New("missing_engine_gid")
	ErrActionNotAllowed        = errors.New("action_not_allowed")
	ErrInvalidArchiveGroupID   = errors.New("invalid_archive_group_id")
	ErrArchiveGroupBlocked     = errors.New("archive_group_blocked")
	ErrArchiveGroupNoDecrypt   = errors.New("archive_group_no_decrypt_failed_jobs")
)

type Service struct {
	store        *Store
	downloader   Downloader
	allowedRoots []string
}

func NewService(store *Store, dl Downloader, allowedRoots []string) *Service {
	roots := make([]string, 0, len(allowedRoots))
	roots = append(roots, allowedRoots...)
	return &Service{store: store, downloader: dl, allowedRoots: roots}
}

func (s *Service) CreateJob(ctx context.Context, url, outDir, name, site, archivePassword string, maxAttempts int) (int64, error) {
	return s.createJob(ctx, url, outDir, name, site, archivePassword, maxAttempts, "")
}

// CreateJobWithSourceKey has the same validation as CreateJob, but returns an
// existing job when sourceKey has already been accepted. It is intended for
// durable integrations which may need to retry after a partial failure.
func (s *Service) CreateJobWithSourceKey(ctx context.Context, url, outDir, name, site, archivePassword string, maxAttempts int, sourceKey string) (int64, error) {
	if strings.TrimSpace(sourceKey) == "" {
		return 0, errors.New("source key is required")
	}
	return s.createJob(ctx, url, outDir, name, site, archivePassword, maxAttempts, sourceKey)
}

func (s *Service) createJob(ctx context.Context, url, outDir, name, site, archivePassword string, maxAttempts int, sourceKey string) (int64, error) {
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	cleanOut, err := cleanOutDir(outDir, s.allowedRoots)
	if err != nil {
		return 0, err
	}
	cleanName, err := cleanUserFilename(name)
	if err != nil {
		return 0, err
	}
	archivePassword = strings.TrimSpace(archivePassword)
	job := &Job{URL: url, OutDir: cleanOut, Name: cleanName, Site: site, MaxAttempts: maxAttempts}
	if archivePassword != "" {
		job.ArchivePassword = sqlNullString(archivePassword)
	}
	var id int64
	var inserted bool
	if sourceKey != "" {
		id, inserted, err = s.store.CreateJobWithSourceKey(ctx, job, sourceKey)
	} else {
		id, err = s.store.CreateJob(ctx, job)
		inserted = err == nil
	}
	if err != nil {
		return 0, err
	}
	if !inserted {
		return id, nil
	}
	msg := "added url=" + redactURLForLog(url) + " out=" + cleanOut
	if cleanName != "" {
		msg += " name=" + cleanName
	}
	if site != "" {
		msg += " site=" + site
	}
	if archivePassword != "" {
		msg += " archive_password=***"
	}
	msg += " max_attempts=" + strconv.Itoa(maxAttempts)
	_ = s.store.AddEvent(ctx, id, "info", msg)
	return id, nil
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

func (s *Service) ListJobs(ctx context.Context, status string, includeDeleted bool) ([]JobView, error) {
	jobs, err := s.store.ListJobs(ctx, status, includeDeleted)
	if err != nil {
		return nil, err
	}
	groupJobs := jobs
	if status != "" {
		groupJobs, err = s.store.ListJobs(ctx, "", includeDeleted)
		if err != nil {
			return nil, err
		}
	}
	out := make([]JobView, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, toView(j))
	}
	enrichArchiveGroupViews(groupJobs, out)
	return out, nil
}

func (s *Service) GetJob(ctx context.Context, id int64) (*JobView, error) {
	j, err := s.store.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	groupJobs, err := s.store.ListJobs(ctx, "", j.DeletedAt.Valid)
	if err != nil {
		return nil, err
	}
	views := []JobView{toView(*j)}
	enrichArchiveGroupViews(groupJobs, views)
	return &views[0], nil
}

func (s *Service) ListEvents(ctx context.Context, id int64, limit int) ([]string, error) {
	return s.store.ListEvents(ctx, id, limit)
}

func (s *Service) Retry(ctx context.Context, id int64, password string) error {
	job, err := s.store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(password) != "" {
		if err := s.store.SetArchivePassword(ctx, id, password); err != nil {
			return err
		}
	}
	if job.Status == StatusDecryptFail {
		if err := s.store.MarkDecryptingRetry(ctx, id, job.BytesDone); err != nil {
			return err
		}
		return s.store.AddEvent(ctx, id, "info", "retry decrypt queued")
	}
	if job.EngineGID.Valid && s.downloader != nil {
		if err := s.removeEngineTask(ctx, job.EngineGID.String); err != nil {
			return err
		}
	}
	if err := s.store.RequeueResetAttempts(ctx, id); err != nil {
		return err
	}
	return s.store.AddEvent(ctx, id, "info", "retried")
}

func (s *Service) RetryDecryptGroup(ctx context.Context, groupID, password string) error {
	jobs, err := s.listArchiveGroupJobs(ctx, groupID)
	if err != nil {
		return err
	}

	for _, job := range jobs {
		switch job.Status {
		case StatusQueued, StatusResolving, StatusDownloading, StatusPaused:
			return fmt.Errorf("%w: group still downloading; retry decrypt unavailable", ErrArchiveGroupBlocked)
		case StatusFailed:
			return fmt.Errorf("%w: group has failed downloads; retry those files first", ErrArchiveGroupBlocked)
		case StatusDecrypting:
			return fmt.Errorf("%w: group decrypt already in progress", ErrArchiveGroupBlocked)
		}
	}

	var queued int
	for _, job := range jobs {
		if job.Status != StatusDecryptFail {
			continue
		}
		if strings.TrimSpace(password) != "" {
			if err := s.store.SetArchivePassword(ctx, job.ID, password); err != nil {
				return err
			}
		}
		if err := s.store.MarkDecryptingRetry(ctx, job.ID, job.BytesDone); err != nil {
			return err
		}
		_ = s.store.AddEvent(ctx, job.ID, "info", "retry decrypt queued (group)")
		queued++
	}
	if queued == 0 {
		return fmt.Errorf("%w: group has no decrypt_failed jobs", ErrArchiveGroupNoDecrypt)
	}
	return nil
}

func (s *Service) RemoveGroup(ctx context.Context, groupID string) error {
	jobs, err := s.listArchiveGroupJobs(ctx, groupID)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if err := s.Remove(ctx, job.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) listArchiveGroupJobs(ctx context.Context, groupID string) ([]Job, error) {
	groupKey, err := archiveGroupKeyFromID(groupID)
	if err != nil {
		return nil, err
	}
	jobs, err := s.store.ListJobs(ctx, "", false)
	if err != nil {
		return nil, err
	}
	matched := make([]Job, 0)
	for _, job := range jobs {
		if archiveGroupMatchesJob(job, groupKey) {
			matched = append(matched, job)
		}
	}
	matched = latestArchiveJobsByPart(matched)
	if len(matched) == 0 {
		return nil, sql.ErrNoRows
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].ID < matched[j].ID
	})
	return matched, nil
}

func (s *Service) Remove(ctx context.Context, id int64) error {
	job, err := s.store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if job.EngineGID.Valid && s.downloader != nil {
		if err := s.removeEngineTask(ctx, job.EngineGID.String); err != nil {
			return err
		}
	}
	if err := s.store.Remove(ctx, id); err != nil {
		return err
	}
	return s.store.AddEvent(ctx, id, "info", "removed")
}

func (s *Service) Clear(ctx context.Context) error {
	return s.store.ClearCompleted(ctx)
}

func (s *Service) Purge(ctx context.Context) error {
	return s.store.ClearAll(ctx)
}

func (s *Service) Pause(ctx context.Context, id int64) error {
	job, err := s.store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	eventMessage := DisplayStatus(StatusPaused, job.Site, job.URL)
	if job.Status == StatusQueued || job.Status == StatusResolving {
		if err := s.store.MarkPaused(ctx, id); err != nil {
			return err
		}
		return s.store.AddEvent(ctx, id, "info", eventMessage)
	}
	if s.downloader == nil {
		return ErrDownloaderNotConfigured
	}
	if !job.EngineGID.Valid {
		return ErrMissingEngineGID
	}
	if err := s.downloader.Pause(ctx, job.EngineGID.String); err != nil {
		if errors.Is(err, downloadclient.ErrActionNotAllowed) {
			return fmt.Errorf("%w: %v", ErrActionNotAllowed, err)
		}
		return err
	}
	if err := s.store.MarkPaused(ctx, id); err != nil {
		return err
	}
	return s.store.AddEvent(ctx, id, "info", eventMessage)
}

func (s *Service) Resume(ctx context.Context, id int64) error {
	job, err := s.store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if IsRestartOnlyJob(job.Site, job.URL) {
		if job.EngineGID.Valid && s.downloader != nil {
			if err := s.removeEngineTask(ctx, job.EngineGID.String); err != nil {
				return err
			}
		}
		if err := s.store.Requeue(ctx, id); err != nil {
			return err
		}
		return s.store.AddEvent(ctx, id, "info", "resume requeued")
	}
	if s.downloader == nil {
		return ErrDownloaderNotConfigured
	}
	if !job.EngineGID.Valid {
		if err := s.store.Requeue(ctx, id); err != nil {
			return err
		}
		return s.store.AddEvent(ctx, id, "info", "resume requeued")
	}
	if err := s.downloader.Unpause(ctx, job.EngineGID.String); err != nil {
		if errors.Is(err, downloadclient.ErrGIDNotFound) {
			if err := s.store.Requeue(ctx, id); err != nil {
				return err
			}
			return s.store.AddEvent(ctx, id, "info", "resume requeued")
		}
		if errors.Is(err, downloadclient.ErrActionNotAllowed) {
			return fmt.Errorf("%w: %v", ErrActionNotAllowed, err)
		}
		return err
	}
	if err := s.store.MarkDownloadingStatus(ctx, id); err != nil {
		return err
	}
	return s.store.AddEvent(ctx, id, "info", "resumed")
}

func (s *Service) removeEngineTask(ctx context.Context, gid string) error {
	if s.downloader == nil || strings.TrimSpace(gid) == "" {
		return nil
	}
	if err := s.downloader.Remove(ctx, gid); err != nil {
		if errors.Is(err, downloadclient.ErrGIDNotFound) {
			return nil
		}
		if errors.Is(err, downloadclient.ErrActionNotAllowed) {
			return fmt.Errorf("%w: %v", ErrActionNotAllowed, err)
		}
		return err
	}
	return nil
}

// JobView is a light view for API/CLI.
type JobView struct {
	ID                 int64  `json:"id"`
	URL                string `json:"url"`
	Site               string `json:"site"`
	OutDir             string `json:"out_dir"`
	Name               string `json:"name"`
	Status             string `json:"status"`
	Filename           string `json:"filename,omitempty"`
	SizeBytes          int64  `json:"size_bytes,omitempty"`
	BytesDone          int64  `json:"bytes_done"`
	DownloadSpeed      int64  `json:"download_speed"`
	EtaSeconds         int64  `json:"eta_seconds"`
	Error              string `json:"error,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	NextRetryAt        string `json:"next_retry_at,omitempty"`
	ArchiveGroupID     string `json:"archive_group_id,omitempty"`
	ArchiveGroupLabel  string `json:"archive_group_label,omitempty"`
	ArchivePartNumber  int    `json:"archive_part_number,omitempty"`
	ArchiveIsMultipart bool   `json:"archive_is_multipart,omitempty"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
	StatusChangedAt    string `json:"status_changed_at"`
}

func toView(j Job) JobView {
	v := JobView{
		ID:        j.ID,
		URL:       j.URL,
		Site:      j.Site,
		OutDir:    j.OutDir,
		Name:      j.Name,
		Status:    j.Status,
		BytesDone: j.BytesDone,
		CreatedAt: j.CreatedAt,
		UpdatedAt: j.UpdatedAt,
	}
	if j.StatusChangedAt.Valid {
		v.StatusChangedAt = j.StatusChangedAt.String
	} else {
		v.StatusChangedAt = j.UpdatedAt
	}
	if j.Filename.Valid {
		v.Filename = j.Filename.String
	}
	if j.SizeBytes.Valid {
		v.SizeBytes = j.SizeBytes.Int64
	}
	if j.Error.Valid {
		v.Error = j.Error.String
	}
	if j.ErrorCode.Valid {
		v.ErrorCode = j.ErrorCode.String
	}
	if j.NextRetryAt.Valid {
		v.NextRetryAt = j.NextRetryAt.String
	}
	if j.DownloadSpeed.Valid {
		v.DownloadSpeed = j.DownloadSpeed.Int64
	}
	if j.EtaSeconds.Valid {
		v.EtaSeconds = j.EtaSeconds.Int64
	}
	return v
}

func enrichArchiveGroupViews(jobs []Job, views []JobView) {
	if len(jobs) == 0 || len(views) == 0 {
		return
	}
	viewIndexByID := make(map[int64]int, len(views))
	for i := range views {
		viewIndexByID[views[i].ID] = i
	}

	type archiveGroupCandidate struct {
		Explicit bool
		Jobs     []Job
	}
	groups := make(map[string]archiveGroupCandidate)
	for _, job := range jobs {
		path := archivePathForJob(job)
		groupKey, explicit := multipartArchiveGroupKey(path)
		if groupKey == "" {
			continue
		}
		candidate := groups[groupKey]
		candidate.Explicit = candidate.Explicit || explicit
		candidate.Jobs = append(candidate.Jobs, job)
		groups[groupKey] = candidate
	}

	for groupKey, candidate := range groups {
		latest := latestArchiveJobsByPart(candidate.Jobs)
		if len(latest) < 2 || !candidate.Explicit {
			continue
		}
		groupID := archiveGroupIDFromKey(groupKey)
		groupLabel := archiveGroupLabelFromKey(groupKey)
		for _, job := range latest {
			label, part := archiveGroupLabelAndPartForJob(job)
			if label != "" {
				groupLabel = label
				break
			}
			if part > 0 {
				// keep scanning for readable label
				continue
			}
		}
		if groupID == "" {
			continue
		}
		for _, job := range latest {
			i, ok := viewIndexByID[job.ID]
			if !ok {
				continue
			}
			_, part := archiveGroupLabelAndPartForJob(job)
			views[i].ArchiveGroupID = groupID
			views[i].ArchiveGroupLabel = groupLabel
			views[i].ArchivePartNumber = part
			views[i].ArchiveIsMultipart = true
		}
	}
}

var _ interface {
	CreateJob(context.Context, string, string, string, string, string, int) (int64, error)
	ListJobs(context.Context, string, bool) ([]JobView, error)
	GetJob(context.Context, int64) (*JobView, error)
	ListEvents(context.Context, int64, int) ([]string, error)
	Retry(context.Context, int64, string) error
	RetryDecryptGroup(context.Context, string, string) error
	Remove(context.Context, int64) error
	RemoveGroup(context.Context, string) error
	Clear(context.Context) error
	Purge(context.Context) error
	Pause(context.Context, int64) error
	Resume(context.Context, int64) error
} = (*Service)(nil)

func sqlNullString(v string) sql.NullString {
	if v == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}
