// Package store persists repositories, asset rules, downloads and API call
// history in SQLite.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const timeLayout = time.RFC3339Nano

const (
	keyInterval     = "interval_seconds"
	keyProxyURL     = "proxy_url"
	keyAPIBase      = "api_base"
	keyAPIAccel     = "api_accel"
	keyToken        = "token"
	keyDownloadDir  = "download_dir"
	keyConcurrency  = "concurrency"
	keyAccelEnabled = "accel_enabled"
	keyThreads      = "threads"
	keyCustomRoutes = "custom_routes"
)

const (
	DefaultInterval    = 6 * time.Hour
	DefaultAPIBase     = "https://api.github.com"
	DefaultConcurrency = 2
	DefaultThreads     = 6
)

// Settings are the global runtime options edited from the web UI.
type Settings struct {
	Interval     time.Duration
	ProxyURL     string
	APIBase      string
	APIAccel     bool
	Token        string
	DownloadDir  string
	Concurrency  int
	AccelEnabled bool
	Threads      int
	CustomRoutes string
}

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS repos (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		owner TEXT NOT NULL,
		name TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		auto_download INTEGER NOT NULL DEFAULT 1,
		last_checked_at TEXT,
		last_check_status TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		last_tag TEXT NOT NULL DEFAULT '',
		last_published_at TEXT,
		cloudreve_url TEXT NOT NULL DEFAULT '',
		cloudreve_email TEXT NOT NULL DEFAULT '',
		cloudreve_password TEXT NOT NULL DEFAULT '',
		cloudreve_path TEXT NOT NULL DEFAULT '',
		cloudreve_auto_upload INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		UNIQUE(owner, name)
	)`,
	`CREATE TABLE IF NOT EXISTS rules (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
		label TEXT NOT NULL DEFAULT '',
		platform TEXT NOT NULL DEFAULT '',
		pattern TEXT NOT NULL,
		UNIQUE(repo_id, pattern)
	)`,
	`CREATE TABLE IF NOT EXISTS downloads (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
		rule_id INTEGER,
		tag TEXT NOT NULL,
		asset_id INTEGER NOT NULL,
		asset_name TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT 0,
		digest TEXT NOT NULL DEFAULT '',
		url TEXT NOT NULL,
		path TEXT NOT NULL,
		status TEXT NOT NULL,
		bytes INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 0,
		upload_status TEXT NOT NULL DEFAULT '',
		upload_error TEXT NOT NULL DEFAULT '',
		uploaded_at TEXT,
		created_at TEXT NOT NULL,
		started_at TEXT,
		finished_at TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_downloads_repo ON downloads(repo_id, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_downloads_status ON downloads(status)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_downloads_active
		ON downloads(repo_id, asset_id, digest)
		WHERE status IN ('queued','downloading','verifying')`,
	`CREATE TABLE IF NOT EXISTS api_calls (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_id INTEGER,
		method TEXT NOT NULL,
		url TEXT NOT NULL,
		status INTEGER NOT NULL DEFAULT 0,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		rate_remaining INTEGER NOT NULL DEFAULT -1,
		channel TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_calls_created ON api_calls(created_at)`,
}

// Open opens (creating if needed) the database inside dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	path := filepath.Join(dir, "app.db")
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	s := &Store{db: db}
	for _, stmt := range schema {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	// Additive migrations for databases created by older versions.
	if err := addColumn(db, "api_calls", "channel TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate api_calls.channel: %w", err)
	}
	for _, ddl := range []string{
		"upload_status TEXT NOT NULL DEFAULT ''",
		"upload_error TEXT NOT NULL DEFAULT ''",
		"uploaded_at TEXT",
	} {
		if err := addColumn(db, "downloads", ddl); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate downloads.%s: %w", strings.Fields(ddl)[0], err)
		}
	}
	for _, ddl := range []string{
		"cloudreve_url TEXT NOT NULL DEFAULT ''",
		"cloudreve_email TEXT NOT NULL DEFAULT ''",
		"cloudreve_password TEXT NOT NULL DEFAULT ''",
		"cloudreve_path TEXT NOT NULL DEFAULT ''",
		"cloudreve_auto_upload INTEGER NOT NULL DEFAULT 0",
	} {
		if err := addColumn(db, "repos", ddl); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate repos.%s: %w", strings.Fields(ddl)[0], err)
		}
	}
	return s, nil
}

// addColumn applies an additive column migration. The table and column names
// are constants so the SQL string concatenation is safe.
func addColumn(db *sql.DB, table, ddl string) error {
	_, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + ddl)
	if err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// ---------------------------------------------------------------------------
// settings

// DefaultDownloadDir is ~/Downloads/releases-listen, falling back to a
// relative directory when $HOME is unavailable.
func DefaultDownloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "downloads"
	}
	return filepath.Join(home, "Downloads", "releases-listen")
}

// LoadSettings returns the stored settings, filling in defaults.
func (s *Store) LoadSettings() (Settings, error) {
	st := Settings{
		Interval:     DefaultInterval,
		APIBase:      DefaultAPIBase,
		APIAccel:     true,
		DownloadDir:  DefaultDownloadDir(),
		Concurrency:  DefaultConcurrency,
		AccelEnabled: true,
		Threads:      DefaultThreads,
	}
	rows, err := s.db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	vals := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return st, err
		}
		vals[k] = v
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if v, ok := vals[keyInterval]; ok {
		if n, err := strconv.Atoi(v); err == nil && time.Duration(n)*time.Second >= time.Minute {
			st.Interval = time.Duration(n) * time.Second
		}
	}
	if v, ok := vals[keyProxyURL]; ok {
		st.ProxyURL = strings.TrimSpace(v)
	}
	if v, ok := vals[keyAPIBase]; ok && strings.TrimSpace(v) != "" {
		st.APIBase = strings.TrimSpace(v)
	}
	st.APIBase = strings.TrimRight(st.APIBase, "/")
	if v, ok := vals[keyAPIAccel]; ok {
		st.APIAccel = parseBool(v, true)
	}
	if v, ok := vals[keyToken]; ok {
		st.Token = strings.TrimSpace(v)
	}
	if v, ok := vals[keyDownloadDir]; ok && strings.TrimSpace(v) != "" {
		st.DownloadDir = strings.TrimSpace(v)
	}
	if v, ok := vals[keyConcurrency]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 8 {
			st.Concurrency = n
		}
	}
	if v, ok := vals[keyAccelEnabled]; ok {
		st.AccelEnabled = parseBool(v, true)
	}
	if v, ok := vals[keyThreads]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 16 {
			st.Threads = n
		}
	}
	if v, ok := vals[keyCustomRoutes]; ok {
		st.CustomRoutes = v
	}
	return st, nil
}

func parseBool(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	}
	return def
}

// SaveSettings validates and persists settings.
func (s *Store) SaveSettings(st Settings) error {
	st.APIBase = strings.TrimRight(strings.TrimSpace(st.APIBase), "/")
	st.ProxyURL = strings.TrimSpace(st.ProxyURL)
	if st.Threads == 0 {
		st.Threads = DefaultThreads
	}
	st.Token = strings.TrimSpace(st.Token)
	customRoutes, err := NormalizeCustomRoutes(st.CustomRoutes)
	if err != nil {
		return err
	}
	st.CustomRoutes = customRoutes
	st.DownloadDir = expandHome(strings.TrimSpace(st.DownloadDir))
	if st.APIBase == "" {
		st.APIBase = DefaultAPIBase
	}
	if st.DownloadDir == "" {
		st.DownloadDir = DefaultDownloadDir()
	}
	if err := ValidateSettings(st); err != nil {
		return err
	}
	abs, err := filepath.Abs(st.DownloadDir)
	if err != nil {
		return fmt.Errorf("下载目录无效: %w", err)
	}
	st.DownloadDir = abs
	if err := os.MkdirAll(st.DownloadDir, 0o755); err != nil {
		return fmt.Errorf("无法创建下载目录: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	vals := map[string]string{
		keyInterval:     strconv.Itoa(int(st.Interval / time.Second)),
		keyProxyURL:     st.ProxyURL,
		keyAPIBase:      st.APIBase,
		keyAPIAccel:     strconv.FormatBool(st.APIAccel),
		keyToken:        st.Token,
		keyDownloadDir:  st.DownloadDir,
		keyConcurrency:  strconv.Itoa(st.Concurrency),
		keyAccelEnabled: strconv.FormatBool(st.AccelEnabled),
		keyThreads:      strconv.Itoa(st.Threads),
		keyCustomRoutes: st.CustomRoutes,
	}
	for k, v := range vals {
		if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ValidateSettings checks user supplied values without touching the database.
func ValidateSettings(st Settings) error {
	if st.Interval < time.Minute {
		return errors.New("检查间隔不能小于 1 分钟")
	}
	if st.Concurrency < 1 || st.Concurrency > 8 {
		return errors.New("并发下载数必须在 1 到 8 之间")
	}
	if st.Threads < 1 || st.Threads > 16 {
		return errors.New("分片线程数必须在 1 到 16 之间")
	}
	if u, err := url.Parse(st.APIBase); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("API 地址必须是 http(s) URL")
	}
	if st.ProxyURL != "" {
		u, err := url.Parse(st.ProxyURL)
		if err != nil || u.Host == "" {
			return errors.New("代理地址无效")
		}
		switch u.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return errors.New("代理仅支持 http/https/socks5")
		}
	}
	return nil
}

// NormalizeCustomRoutes validates one prefix per line and ensures each ends
// with "/". Blank lines and "#" comments are ignored.
func NormalizeCustomRoutes(text string) (string, error) {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return "", fmt.Errorf("加速线路无效: %s", line)
		}
		if !strings.HasSuffix(line, "/") {
			line += "/"
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~/"))
		}
	}
	return p
}

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t, err := time.Parse(timeLayout, v.String)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

func nowUTC() time.Time { return time.Now().UTC() }

// GetSetting returns a single setting value, or "" when absent.
func (s *Store) GetSetting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSetting stores a single setting value.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
