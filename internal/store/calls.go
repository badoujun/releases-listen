package store

import (
	"database/sql"
	"time"
)

// APICall is one outbound GitHub API request.
type APICall struct {
	ID            int64
	RepoID        int64
	Owner         string
	Name          string
	Method        string
	URL           string
	Status        int
	DurationMS    int
	Error         string
	RateRemaining int
	Channel       string
	CreatedAt     time.Time
}

// AddAPICall records an API request and prunes old history.
func (s *Store) AddAPICall(c *APICall) error {
	var repoID any
	if c.RepoID > 0 {
		repoID = c.RepoID
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = nowUTC()
	}
	if _, err := s.db.Exec(`INSERT INTO api_calls(
			repo_id, method, url, status, duration_ms, error, rate_remaining, channel, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		repoID, c.Method, c.URL, c.Status, c.DurationMS, c.Error,
		c.RateRemaining, c.Channel, fmtTime(c.CreatedAt)); err != nil {
		return err
	}
	// Bounded history: 30 days and at most 5000 rows.
	cutoff := fmtTime(nowUTC().AddDate(0, 0, -30))
	if _, err := s.db.Exec(`DELETE FROM api_calls WHERE created_at < ?`, cutoff); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM api_calls
		WHERE id <= (SELECT MAX(id) - 5000 FROM api_calls)`)
	return err
}

// APICalls lists API calls, newest first, plus the total count.
func (s *Store) APICalls(repoID int64, limit, offset int) ([]APICall, int, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	var (
		total int
		rows  *sql.Rows
		err   error
	)
	if repoID > 0 {
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM api_calls WHERE repo_id = ?`, repoID).Scan(&total); err != nil {
			return nil, 0, err
		}
		rows, err = s.db.Query(`SELECT c.id, COALESCE(c.repo_id, 0), COALESCE(r.owner, ''), COALESCE(r.name, ''),
			c.method, c.url, c.status, c.duration_ms, c.error, c.rate_remaining, c.channel, c.created_at
			FROM api_calls c LEFT JOIN repos r ON r.id = c.repo_id
			WHERE c.repo_id = ? ORDER BY c.id DESC LIMIT ? OFFSET ?`, repoID, limit, offset)
	} else {
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM api_calls`).Scan(&total); err != nil {
			return nil, 0, err
		}
		rows, err = s.db.Query(`SELECT c.id, COALESCE(c.repo_id, 0), COALESCE(r.owner, ''), COALESCE(r.name, ''),
			c.method, c.url, c.status, c.duration_ms, c.error, c.rate_remaining, c.channel, c.created_at
			FROM api_calls c LEFT JOIN repos r ON r.id = c.repo_id
			ORDER BY c.id DESC LIMIT ? OFFSET ?`, limit, offset)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []APICall
	for rows.Next() {
		var (
			c       APICall
			created string
		)
		if err := rows.Scan(&c.ID, &c.RepoID, &c.Owner, &c.Name, &c.Method, &c.URL,
			&c.Status, &c.DurationMS, &c.Error, &c.RateRemaining, &c.Channel, &created); err != nil {
			return nil, 0, err
		}
		c.CreatedAt, _ = time.Parse(timeLayout, created)
		out = append(out, c)
	}
	return out, total, rows.Err()
}
