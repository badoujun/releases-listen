// Package auth manages the generated single-user password and web sessions.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"releases-listen/internal/store"
)

const (
	passwordSetting = "auth_password"
	passwordFile    = "password.txt"

	// SessionTTL is the browser session lifetime.
	SessionTTL  = 7 * 24 * time.Hour
	maxAttempts = 5
	attemptTTL  = time.Minute
)

const passwordAlphabet = "ABCDEFGH" + "JKLMNPQRST" + "UVWXYZ" + "23456789"
const passwordLength = 20

// Manager holds the fixed password hash, in-memory sessions and login
// throttling state.
type Manager struct {
	st           *store.Store
	passwordPath string

	mu       sync.Mutex
	sessions map[string]time.Time
	attempts map[string][]time.Time
}

// New creates an auth manager for the given data directory.
func New(st *store.Store, dataDir string) *Manager {
	return &Manager{
		st:           st,
		passwordPath: filepath.Join(dataDir, passwordFile),
		sessions:     map[string]time.Time{},
		attempts:     map[string][]time.Time{},
	}
}

// PasswordPath is where the generated plaintext password is stored.
func (m *Manager) PasswordPath() string { return m.passwordPath }

// EnsurePassword creates the password on first run and returns it. On later
// runs it returns an empty string and generated=false.
func (m *Manager) EnsurePassword() (string, bool, error) {
	setting, err := m.st.GetSetting(passwordSetting)
	if err != nil {
		return "", false, err
	}
	if _, _, ok := parseSetting(setting); ok {
		return "", false, nil
	}

	password, err := generatePassword()
	if err != nil {
		return "", false, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", false, err
	}
	sum := hashPassword(salt, password)

	// Write the recoverable plaintext first: if the DB write fails, the next
	// start simply generates and overwrites it.
	if err := os.WriteFile(m.passwordPath, []byte(password+"\n"), 0o600); err != nil {
		return "", false, fmt.Errorf("写入 %s: %w", m.passwordPath, err)
	}
	if err := os.Chmod(m.passwordPath, 0o600); err != nil {
		return "", false, fmt.Errorf("设置 %s 权限: %w", m.passwordPath, err)
	}
	value := hex.EncodeToString(salt) + ":" + hex.EncodeToString(sum)
	if err := m.st.SetSetting(passwordSetting, value); err != nil {
		return "", false, err
	}
	return password, true, nil
}

// CheckPassword validates the fixed password.
func (m *Manager) CheckPassword(password string) bool {
	setting, err := m.st.GetSetting(passwordSetting)
	if err != nil {
		return false
	}
	salt, expected, ok := parseSetting(setting)
	if !ok {
		return false
	}
	got := hashPassword(salt, strings.TrimSpace(password))
	return subtle.ConstantTimeCompare(expected, got) == 1
}

// NewSession creates a random session token.
func (m *Manager) NewSession() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	m.mu.Lock()
	m.sessions[token] = time.Now().Add(SessionTTL)
	m.mu.Unlock()
	return token
}

// ValidSession reports whether a non-expired session token is known.
func (m *Manager) ValidSession(token string) bool {
	if token == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	expires, ok := m.sessions[token]
	if !ok {
		return false
	}
	if time.Now().After(expires) {
		delete(m.sessions, token)
		return false
	}
	return true
}

// DropSession invalidates one session token.
func (m *Manager) DropSession(token string) {
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}

// AllowAttempt reports whether the IP may try logging in again.
func (m *Manager) AllowAttempt(ip string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	kept := m.attempts[ip][:0]
	for _, at := range m.attempts[ip] {
		if now.Sub(at) < attemptTTL {
			kept = append(kept, at)
		}
	}
	m.attempts[ip] = kept
	return len(kept) < maxAttempts
}

// RecordFailure records a failed login attempt.
func (m *Manager) RecordFailure(ip string) {
	m.mu.Lock()
	m.attempts[ip] = append(m.attempts[ip], time.Now())
	m.mu.Unlock()
}

// ClearFailures resets the failed-attempt counter for an IP.
func (m *Manager) ClearFailures(ip string) {
	m.mu.Lock()
	delete(m.attempts, ip)
	m.mu.Unlock()
}

func parseSetting(value string) (salt, sum []byte, ok bool) {
	parts := strings.Split(value, ":")
	if len(parts) != 2 {
		return nil, nil, false
	}
	salt, err := hex.DecodeString(parts[0])
	if err != nil || len(salt) < 8 {
		return nil, nil, false
	}
	sum, err = hex.DecodeString(parts[1])
	if err != nil || len(sum) != sha256.Size {
		return nil, nil, false
	}
	return salt, sum, true
}

func hashPassword(salt []byte, password string) []byte {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte(password))
	return h.Sum(nil)
}

func generatePassword() (string, error) {
	buf := make([]byte, passwordLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, passwordLength)
	for i, b := range buf {
		out[i] = passwordAlphabet[int(b)%len(passwordAlphabet)]
	}
	return string(out), nil
}
