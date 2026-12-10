package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// CloudreveConfig is one repository's independent Cloudreve upload target.
type CloudreveConfig struct {
	URL        string
	Email      string
	Password   string
	Path       string // directory relative to cloudreve://my
	AutoUpload bool
}

// Repo is a watched GitHub repository.
type Repo struct {
	ID              int64
	Owner           string
	Name            string
	Enabled         bool
	AutoDownload    bool
	Cloudreve       CloudreveConfig
	LastCheckedAt   *time.Time
	LastCheckStatus string // "", "ok", "waiting", "error"
	LastError       string
	LastTag         string
	LastPublishedAt *time.Time
	CreatedAt       time.Time
}

// Rule selects release assets by glob pattern.
type Rule struct {
	ID       int64
	RepoID   int64
	Label    string
	Platform string // windows | linux | other
	Pattern  string
}

const repoColumns = `id, owner, name, enabled, auto_download,
	cloudreve_url, cloudreve_email, cloudreve_password, cloudreve_path, cloudreve_auto_upload,
	last_checked_at, last_check_status, last_error, last_tag, last_published_at, created_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanRepo(sc scanner) (Repo, error) {
	var (
		r                        Repo
		enabled, auto, cloudreve int
		lastChecked, published   sql.NullString
		created                  string
	)
	if err := sc.Scan(&r.ID, &r.Owner, &r.Name, &enabled, &auto,
		&r.Cloudreve.URL, &r.Cloudreve.Email, &r.Cloudreve.Password, &r.Cloudreve.Path, &cloudreve,
		&lastChecked, &r.LastCheckStatus, &r.LastError, &r.LastTag, &published, &created); err != nil {
		return Repo{}, err
	}
	r.Enabled = enabled != 0
	r.AutoDownload = auto != 0
	r.Cloudreve.AutoUpload = cloudreve != 0
	r.LastCheckedAt = parseTime(lastChecked)
	r.LastPublishedAt = parseTime(published)
	if t, err := time.Parse(timeLayout, created); err == nil {
		r.CreatedAt = t
	}
	return r, nil
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ParseRepoRef accepts "owner/repo" or a github.com URL and returns a
// normalized owner and name.
func ParseRepoRef(input string) (string, string, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return "", "", errors.New("仓库地址不能为空")
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", fmt.Errorf("无法解析仓库地址: %w", err)
		}
		if !strings.EqualFold(u.Host, "github.com") && !strings.EqualFold(u.Host, "www.github.com") {
			return "", "", errors.New("只支持 github.com 仓库")
		}
		raw = strings.Trim(u.Path, "/")
	} else {
		raw = strings.TrimPrefix(raw, "github.com/")
	}
	raw = strings.TrimSuffix(raw, ".git")
	raw = strings.Trim(raw, "/")
	parts := strings.Split(raw, "/")
	if len(parts) != 2 {
		return "", "", errors.New("格式应为 owner/repo 或 https://github.com/owner/repo")
	}
	owner, name := strings.ToLower(parts[0]), strings.ToLower(parts[1])
	if !nameRe.MatchString(owner) || !nameRe.MatchString(name) {
		return "", "", errors.New("仓库名包含非法字符")
	}
	return owner, name, nil
}

// AddRepo inserts a repository. It returns the existing ID when the repo is
// already watched.
func (s *Store) AddRepo(owner, name string) (int64, bool, error) {
	owner = strings.ToLower(strings.TrimSpace(owner))
	name = strings.ToLower(strings.TrimSpace(name))
	res, err := s.db.Exec(`INSERT INTO repos(owner, name, enabled, auto_download, created_at)
		VALUES(?, ?, 1, 1, ?)`, owner, name, fmtTime(nowUTC()))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			var id int64
			if qerr := s.db.QueryRow(`SELECT id FROM repos WHERE owner = ? AND name = ?`, owner, name).Scan(&id); qerr != nil {
				return 0, false, qerr
			}
			return id, false, nil
		}
		return 0, false, err
	}
	id, err := res.LastInsertId()
	return id, err == nil, err
}

// Repos lists all watched repositories.
func (s *Store) Repos() ([]Repo, error) {
	rows, err := s.db.Query(`SELECT ` + repoColumns + ` FROM repos ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Repo loads one repository.
func (s *Store) Repo(id int64) (Repo, error) {
	return scanRepo(s.db.QueryRow(`SELECT `+repoColumns+` FROM repos WHERE id = ?`, id))
}

// SetRepoOptions toggles the repository check and auto-download flags.
func (s *Store) SetRepoOptions(id int64, enabled, autoDownload bool) error {
	_, err := s.db.Exec(`UPDATE repos SET enabled = ?, auto_download = ? WHERE id = ?`,
		boolInt(enabled), boolInt(autoDownload), id)
	return err
}

// SetRepoCloudreve saves one repository's independent Cloudreve target.
func (s *Store) SetRepoCloudreve(id int64, cr CloudreveConfig) error {
	cr, err := NormalizeCloudreveConfig(cr)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE repos
		SET cloudreve_url = ?, cloudreve_email = ?, cloudreve_password = ?,
			cloudreve_path = ?, cloudreve_auto_upload = ?
		WHERE id = ?`,
		cr.URL, cr.Email, cr.Password, cr.Path, boolInt(cr.AutoUpload), id)
	return err
}

// NormalizeCloudreveConfig trims and validates one repository's Cloudreve
// configuration. URL, credentials and path are only required when auto upload
// is enabled.
func NormalizeCloudreveConfig(cr CloudreveConfig) (CloudreveConfig, error) {
	cr.URL = strings.TrimRight(strings.TrimSpace(cr.URL), "/")
	cr.Email = strings.TrimSpace(cr.Email)
	path, err := NormalizeCloudrevePath(cr.Path)
	if err != nil {
		return cr, err
	}
	cr.Path = path
	if cr.URL != "" {
		u, err := url.Parse(cr.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return cr, errors.New("Cloudreve 地址必须是 http(s) URL")
		}
	}
	if cr.AutoUpload {
		if cr.URL == "" {
			return cr, errors.New("启用 Cloudreve 自动上传时必须填写地址")
		}
		if cr.Email == "" || cr.Password == "" {
			return cr, errors.New("启用 Cloudreve 自动上传时必须填写账号和密码")
		}
		if cr.Path == "" {
			return cr, errors.New("启用 Cloudreve 自动上传时必须填写目标目录")
		}
	}
	return cr, nil
}

// NormalizeCloudrevePath validates a Cloudreve target directory and reduces
// it to a slash-free relative form ("a/b"). A full cloudreve://my/... URI is
// accepted as input.
func NormalizeCloudrevePath(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	switch {
	case p == "":
		return "", nil
	case p == "cloudreve://my", p == "cloudreve://my/":
		return "", nil
	case strings.HasPrefix(p, "cloudreve://my/"):
		p = strings.TrimPrefix(p, "cloudreve://my/")
	case strings.HasPrefix(p, "cloudreve://"):
		return "", errors.New("Cloudreve 目标目录仅支持 cloudreve://my 下的路径")
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return "", nil
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", errors.New("Cloudreve 目标目录包含无效路径")
		}
	}
	return p, nil
}

// SetRepoCheckError records a failed check without touching the last good tag.
func (s *Store) SetRepoCheckError(id int64, status, msg string, checkedAt time.Time) error {
	_, err := s.db.Exec(`UPDATE repos
		SET last_checked_at = ?, last_check_status = ?, last_error = ?
		WHERE id = ?`, fmtTime(checkedAt), status, msg, id)
	return err
}

// SetRepoCheckResult records a successful API fetch plus rule evaluation.
func (s *Store) SetRepoCheckResult(id int64, tag string, published *time.Time, status, msg string, checkedAt time.Time) error {
	var publishedVal any
	if published != nil {
		publishedVal = fmtTime(*published)
	}
	_, err := s.db.Exec(`UPDATE repos
		SET last_checked_at = ?, last_check_status = ?, last_error = ?,
			last_tag = ?, last_published_at = ?
		WHERE id = ?`, fmtTime(checkedAt), status, msg, tag, publishedVal, id)
	return err
}

// DeleteRepo removes a repository, its rules and download history. Files on
// disk are intentionally left alone.
func (s *Store) DeleteRepo(id int64) error {
	_, err := s.db.Exec(`DELETE FROM repos WHERE id = ?`, id)
	return err
}

// ---------------------------------------------------------------------------
// rules

func validPlatform(p string) bool {
	switch p {
	case "windows", "linux", "other", "":
		return true
	}
	return false
}

func (s *Store) AddRule(repoID int64, label, platform, pattern string) (int64, error) {
	label = strings.TrimSpace(label)
	platform = strings.TrimSpace(strings.ToLower(platform))
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return 0, errors.New("glob 模式不能为空")
	}
	if _, err := path.Match(pattern, "probe"); err != nil {
		return 0, fmt.Errorf("glob 模式无效: %w", err)
	}
	if !validPlatform(platform) {
		return 0, errors.New("平台只能是 windows、linux 或 other")
	}
	res, err := s.db.Exec(`INSERT INTO rules(repo_id, label, platform, pattern) VALUES(?, ?, ?, ?)`,
		repoID, label, platform, pattern)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, errors.New("该仓库已存在相同的 glob 模式")
		}
		return 0, err
	}
	return res.LastInsertId()
}

// Rules lists the asset rules of a repository.
func (s *Store) Rules(repoID int64) ([]Rule, error) {
	rows, err := s.db.Query(`SELECT id, repo_id, label, platform, pattern FROM rules WHERE repo_id = ? ORDER BY id`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Rule
	for rows.Next() {
		var r Rule
		if err := rows.Scan(&r.ID, &r.RepoID, &r.Label, &r.Platform, &r.Pattern); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Rule loads one rule.
func (s *Store) Rule(id int64) (Rule, error) {
	var r Rule
	err := s.db.QueryRow(`SELECT id, repo_id, label, platform, pattern FROM rules WHERE id = ?`, id).
		Scan(&r.ID, &r.RepoID, &r.Label, &r.Platform, &r.Pattern)
	return r, err
}

// DeleteRule removes one rule.
func (s *Store) DeleteRule(id int64) error {
	_, err := s.db.Exec(`DELETE FROM rules WHERE id = ?`, id)
	return err
}

// RuleCounts returns rule counts keyed by repository ID.
func (s *Store) RuleCounts() (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT repo_id, COUNT(*) FROM rules GROUP BY repo_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
