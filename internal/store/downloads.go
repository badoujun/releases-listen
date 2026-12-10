package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Download statuses.
const (
	StatusAvailable   = "available"   // discovered, auto-download disabled
	StatusQueued      = "queued"      // waiting for a worker
	StatusDownloading = "downloading" // transfer in progress
	StatusVerifying   = "verifying"   // hashing before rename
	StatusPaused      = "paused"
	StatusDone        = "done"
	StatusFailed      = "failed"
)

// Cloudreve upload states.
const (
	UploadUploading = "uploading"
	UploadUploaded  = "uploaded"
	UploadFailed    = "upload_failed"
)

// ErrDuplicateActive is returned when an active download for the same asset
// and digest already exists.
var ErrDuplicateActive = errors.New("download already active")

// Download is one asset transfer attempt.
type Download struct {
	ID           int64
	RepoID       int64
	RuleID       int64
	Owner        string
	Name         string
	Tag          string
	AssetID      int64
	AssetName    string
	Size         int64
	Digest       string
	URL          string
	Path         string
	Status       string
	Bytes        int64
	Error        string
	Attempts     int
	UploadStatus string // "", uploading, uploaded, upload_failed
	UploadError  string
	UploadedAt   *time.Time
	CreatedAt    time.Time
	StartedAt    *time.Time
	FinishedAt   *time.Time
}

// Label is "owner/repo".
func (d Download) Label() string { return d.Owner + "/" + d.Name }

// DownloadFilter selects downloads for listing.
type DownloadFilter struct {
	RepoID int64
	Status string // exact status, or "active"
	Limit  int
	Offset int
}

const downloadColumns = `d.id, d.repo_id, COALESCE(d.rule_id, 0),
	COALESCE(r.owner, ''), COALESCE(r.name, ''),
	d.tag, d.asset_id, d.asset_name, d.size, d.digest, d.url, d.path,
	d.status, d.bytes, d.error, d.attempts, d.created_at, d.started_at, d.finished_at,
	d.upload_status, d.upload_error, d.uploaded_at`

func scanDownload(sc scanner) (Download, error) {
	var (
		d                 Download
		created           string
		started, finished sql.NullString
		uploaded          sql.NullString
	)
	if err := sc.Scan(&d.ID, &d.RepoID, &d.RuleID, &d.Owner, &d.Name,
		&d.Tag, &d.AssetID, &d.AssetName, &d.Size, &d.Digest, &d.URL, &d.Path,
		&d.Status, &d.Bytes, &d.Error, &d.Attempts, &created, &started, &finished,
		&d.UploadStatus, &d.UploadError, &uploaded); err != nil {
		return Download{}, err
	}
	d.CreatedAt, _ = time.Parse(timeLayout, created)
	d.StartedAt = parseTime(started)
	d.FinishedAt = parseTime(finished)
	d.UploadedAt = parseTime(uploaded)
	return d, nil
}

// CreateDownload inserts a new download row. It returns ErrDuplicateActive
// when the partial unique index rejects a concurrent duplicate.
func (s *Store) CreateDownload(d *Download) (int64, error) {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = nowUTC()
	}
	var ruleID any
	if d.RuleID > 0 {
		ruleID = d.RuleID
	}
	res, err := s.db.Exec(`INSERT INTO downloads(
			repo_id, rule_id, tag, asset_id, asset_name, size, digest, url, path,
			status, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.RepoID, ruleID, d.Tag, d.AssetID, d.AssetName, d.Size, d.Digest, d.URL, d.Path,
		d.Status, fmtTime(d.CreatedAt))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, ErrDuplicateActive
		}
		return 0, err
	}
	return res.LastInsertId()
}

// LatestDownload returns the newest row for a repo/asset/digest combination,
// or nil when none exists.
func (s *Store) LatestDownload(repoID, assetID int64, digest string) (*Download, error) {
	d, err := scanDownload(s.db.QueryRow(`SELECT `+downloadColumns+`
		FROM downloads d LEFT JOIN repos r ON r.id = d.repo_id
		WHERE d.repo_id = ? AND d.asset_id = ? AND d.digest = ?
		ORDER BY d.id DESC LIMIT 1`, repoID, assetID, digest))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// ActiveAtPath returns an in-flight or paused download occupying a
// destination path. It prevents two rows with the same filename (for example
// a re-uploaded asset with a new digest) from sharing one .part file.
func (s *Store) ActiveAtPath(repoID int64, path string) (*Download, error) {
	d, err := scanDownload(s.db.QueryRow(`SELECT `+downloadColumns+`
		FROM downloads d LEFT JOIN repos r ON r.id = d.repo_id
		WHERE d.repo_id = ? AND d.path = ?
			AND d.status IN (?, ?, ?, ?)
		ORDER BY d.id DESC LIMIT 1`,
		repoID, path, StatusQueued, StatusDownloading, StatusVerifying, StatusPaused))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Download loads one row by ID.
func (s *Store) Download(id int64) (Download, error) {
	return scanDownload(s.db.QueryRow(`SELECT `+downloadColumns+`
		FROM downloads d LEFT JOIN repos r ON r.id = d.repo_id
		WHERE d.id = ?`, id))
}

func downloadWhere(f DownloadFilter) (string, []any) {
	var conds []string
	var args []any
	if f.RepoID > 0 {
		conds = append(conds, "d.repo_id = ?")
		args = append(args, f.RepoID)
	}
	switch f.Status {
	case "":
	case "active":
		conds = append(conds, "d.status IN ('queued','downloading','verifying')")
	default:
		conds = append(conds, "d.status = ?")
		args = append(args, f.Status)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	return where, args
}

// Downloads lists download rows plus the total matching count.
func (s *Store) Downloads(f DownloadFilter) ([]Download, int, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	where, args := downloadWhere(f)
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM downloads d`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+downloadColumns+`
		FROM downloads d LEFT JOIN repos r ON r.id = d.repo_id`+where+`
		ORDER BY d.id DESC LIMIT ? OFFSET ?`, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Download
	for rows.Next() {
		d, err := scanDownload(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, d)
	}
	return out, total, rows.Err()
}

// BeginDownload marks a row as downloading and returns its current state.
func (s *Store) BeginDownload(id int64) error {
	_, err := s.db.Exec(`UPDATE downloads
		SET status = ?, error = '', started_at = COALESCE(started_at, ?)
		WHERE id = ?`, StatusDownloading, fmtTime(nowUTC()), id)
	return err
}

// SetDownloadProgress persists transferred bytes.
func (s *Store) SetDownloadProgress(id, bytes int64) error {
	_, err := s.db.Exec(`UPDATE downloads SET bytes = ? WHERE id = ?`, bytes, id)
	return err
}

// SetDownloadError stores the latest retry error without changing status.
func (s *Store) SetDownloadError(id int64, msg string) error {
	_, err := s.db.Exec(`UPDATE downloads SET error = ? WHERE id = ?`, msg, id)
	return err
}

// FinishDownload marks a transfer as complete.
func (s *Store) FinishDownload(id, bytes int64) error {
	now := fmtTime(nowUTC())
	_, err := s.db.Exec(`UPDATE downloads
		SET status = ?, bytes = ?, error = '', finished_at = ?
		WHERE id = ?`, StatusDone, bytes, now, id)
	return err
}

// FailDownload marks a transfer as permanently failed.
func (s *Store) FailDownload(id int64, msg string) error {
	now := fmtTime(nowUTC())
	_, err := s.db.Exec(`UPDATE downloads
		SET status = ?, error = ?, finished_at = ?
		WHERE id = ?`, StatusFailed, msg, now, id)
	return err
}

// BeginUpload marks a completed download as being uploaded to Cloudreve.
func (s *Store) BeginUpload(id int64) error {
	_, err := s.db.Exec(`UPDATE downloads
		SET upload_status = ?, upload_error = '', uploaded_at = NULL
		WHERE id = ?`, UploadUploading, id)
	return err
}

// FinishUpload records a successful Cloudreve upload.
func (s *Store) FinishUpload(id int64) error {
	_, err := s.db.Exec(`UPDATE downloads
		SET upload_status = ?, upload_error = '', uploaded_at = ?
		WHERE id = ?`, UploadUploaded, fmtTime(nowUTC()), id)
	return err
}

// FailUpload records a failed Cloudreve upload without touching the download.
func (s *Store) FailUpload(id int64, msg string) error {
	_, err := s.db.Exec(`UPDATE downloads
		SET upload_status = ?, upload_error = ?
		WHERE id = ?`, UploadFailed, msg, id)
	return err
}

// SetDownloadPaused marks a transfer as user-paused, keeping partial data.
func (s *Store) SetDownloadPaused(id int64) error {
	_, err := s.db.Exec(`UPDATE downloads SET status = ?, error = '' WHERE id = ?`,
		StatusPaused, id)
	return err
}

// DeleteDownload removes one download row.
func (s *Store) DeleteDownload(id int64) error {
	_, err := s.db.Exec(`DELETE FROM downloads WHERE id = ?`, id)
	return err
}

// ResumeDownload requeues a paused row without discarding its progress.
func (s *Store) ResumeDownload(id int64) error {
	_, err := s.db.Exec(`UPDATE downloads
		SET status = ?, error = '', started_at = NULL, finished_at = NULL
		WHERE id = ?`, StatusQueued, id)
	return err
}

// QueueDownload resets a row so a worker can (re)start it.
func (s *Store) QueueDownload(id int64) error {
	_, err := s.db.Exec(`UPDATE downloads
		SET status = ?, error = '', attempts = 0, bytes = 0,
			started_at = NULL, finished_at = NULL
		WHERE id = ?`, StatusQueued, id)
	return err
}

// ResetInterrupted moves downloads left in flight by a previous process back
// to the queue and marks interrupted Cloudreve uploads as failed.
func (s *Store) ResetInterrupted() error {
	if _, err := s.db.Exec(`UPDATE downloads SET status = ? WHERE status IN (?, ?)`,
		StatusQueued, StatusDownloading, StatusVerifying); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE downloads
		SET upload_status = ?, upload_error = ?
		WHERE upload_status = ?`,
		UploadFailed, "程序退出，Cloudreve 上传中断", UploadUploading)
	return err
}

// QueuedIDs lists rows waiting for a worker, oldest first.
func (s *Store) QueuedIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM downloads WHERE status = ? ORDER BY id`, StatusQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SetDownloadStatus sets status directly (used for "verifying").
func (s *Store) SetDownloadStatus(id int64, status string) error {
	_, err := s.db.Exec(`UPDATE downloads SET status = ? WHERE id = ?`, status, id)
	return err
}

// PathsForTag returns destination paths of completed downloads for a tag.
func (s *Store) PathsForTag(repoID int64, tag string) ([]string, error) {
	return s.pathsQuery(`SELECT path FROM downloads
		WHERE repo_id = ? AND tag = ? AND status = ?`, repoID, tag, StatusDone)
}

// LatestDoneForRule returns the destination of the most recent completed
// download created by a rule.
func (s *Store) LatestDoneForRule(repoID, ruleID int64) (string, error) {
	var p string
	err := s.db.QueryRow(`SELECT path FROM downloads
		WHERE repo_id = ? AND rule_id = ? AND status = ?
		ORDER BY id DESC LIMIT 1`, repoID, ruleID, StatusDone).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return p, err
}

// LatestDoneDownloads returns the newest completed download per rule, which
// is the set of latest version files retained for a repository.
func (s *Store) LatestDoneDownloads(repoID int64) ([]Download, error) {
	rows, err := s.db.Query(`SELECT `+downloadColumns+`
		FROM downloads d LEFT JOIN repos r ON r.id = d.repo_id
		WHERE d.repo_id = ? AND d.status = ?
			AND d.rule_id IN (SELECT id FROM rules WHERE repo_id = ?)
			AND d.id IN (
				SELECT MAX(id) FROM downloads
				WHERE repo_id = ? AND status = ?
				GROUP BY rule_id
			)
		ORDER BY d.id`, repoID, StatusDone, repoID, repoID, StatusDone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Download
	for rows.Next() {
		d, err := scanDownload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ActivePaths returns destination paths of in-flight downloads for a repo.
func (s *Store) ActivePaths(repoID int64) ([]string, error) {
	return s.pathsQuery(`SELECT path FROM downloads
		WHERE repo_id = ? AND status IN (?, ?, ?, ?)`,
		repoID, StatusQueued, StatusDownloading, StatusVerifying, StatusPaused)
}

func (s *Store) pathsQuery(q string, args ...any) ([]string, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Summary is the dashboard's aggregate state.
type Summary struct {
	Repos       int `json:"repos"`
	Queued      int `json:"queued"`
	Downloading int `json:"downloading"`
	Paused      int `json:"paused"`
	Available   int `json:"available"`
	Failed      int `json:"failed"`
	Done        int `json:"done"`
}

// Summary computes dashboard counters.
func (s *Store) Summary() (Summary, error) {
	var sum Summary
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&sum.Repos); err != nil {
		return sum, err
	}
	row := s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'downloading' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'paused' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'available' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END), 0)
		FROM downloads`)
	if err := row.Scan(&sum.Queued, &sum.Downloading, &sum.Paused, &sum.Available, &sum.Failed, &sum.Done); err != nil {
		return sum, err
	}
	return sum, nil
}

// RecentDownloads returns the newest downloads of one repository.
func (s *Store) RecentDownloads(repoID int64, limit int) ([]Download, error) {
	list, _, err := s.Downloads(DownloadFilter{RepoID: repoID, Limit: limit})
	return list, err
}
