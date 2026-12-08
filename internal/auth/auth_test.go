package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"releases-listen/internal/store"
)

func newManager(t *testing.T) *Manager {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st, t.TempDir())
}

func TestEnsurePasswordOnce(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dir := t.TempDir()
	m := New(st, dir)

	password, generated, err := m.EnsurePassword()
	if err != nil {
		t.Fatal(err)
	}
	if !generated || len(password) != passwordLength {
		t.Fatalf("generated=%v password=%q", generated, password)
	}
	if !m.CheckPassword(password) {
		t.Fatal("generated password does not validate")
	}
	if m.CheckPassword(password + "x") {
		t.Fatal("wrong password accepted")
	}

	data, err := os.ReadFile(filepath.Join(dir, "password.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != password {
		t.Fatalf("password file = %q", data)
	}
	fi, err := os.Stat(filepath.Join(dir, "password.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("password file mode = %v", fi.Mode().Perm())
	}

	again := New(st, dir)
	empty, generatedAgain, err := again.EnsurePassword()
	if err != nil {
		t.Fatal(err)
	}
	if generatedAgain || empty != "" {
		t.Fatalf("second EnsurePassword = %q generated=%v", empty, generatedAgain)
	}
	if !again.CheckPassword(password) {
		t.Fatal("stored password not loaded by a new manager")
	}
}

func TestSessions(t *testing.T) {
	m := newManager(t)
	token := m.NewSession()
	if token == "" || !m.ValidSession(token) {
		t.Fatal("new session not valid")
	}
	if m.ValidSession("bogus") || m.ValidSession("") {
		t.Fatal("bogus session accepted")
	}
	m.DropSession(token)
	if m.ValidSession(token) {
		t.Fatal("dropped session still valid")
	}
}

func TestAttemptLimit(t *testing.T) {
	m := newManager(t)
	ip := "127.0.0.1"
	for range maxAttempts {
		if !m.AllowAttempt(ip) {
			t.Fatal("blocked before limit")
		}
		m.RecordFailure(ip)
	}
	if m.AllowAttempt(ip) {
		t.Fatal("attempt limit not enforced")
	}
	m.ClearFailures(ip)
	if !m.AllowAttempt(ip) {
		t.Fatal("clear failures did not reset limit")
	}
}
