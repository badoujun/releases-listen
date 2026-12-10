package cloudreve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockAuth struct {
	t      *testing.T
	token  string
	mu     sync.Mutex
	logins int
}

func (m *mockAuth) check(w http.ResponseWriter, r *http.Request) {
	m.t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer "+m.token {
		m.t.Errorf("authorization = %q", got)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
}

func (m *mockAuth) login(w http.ResponseWriter, r *http.Request) {
	m.t.Helper()
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.t.Fatal(err)
	}
	if body.Email != "user@example.com" || body.Password != "secret" {
		m.t.Errorf("login body = %+v", body)
	}
	m.mu.Lock()
	m.logins++
	m.mu.Unlock()
	writeEnvelope(w, map[string]any{
		"token": map[string]any{
			"access_token":   m.token,
			"access_expires": time.Now().Add(time.Hour).Format(time.RFC3339Nano),
		},
	})
}

func writeEnvelope(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data, "msg": ""})
}

func writeCode(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": msg})
}

func testFile(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tool.zip")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUploadLocalChunks(t *testing.T) {
	data := []byte("0123456789")
	auth := &mockAuth{t: t, token: "tok"}
	var (
		mu          sync.Mutex
		folderURI   string
		sessionURI  string
		entityTypes []string
		chunks      [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/session/token":
			auth.login(w, r)
		case r.URL.Path == "/api/v4/file/create":
			auth.check(w, r)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			folderURI = body["uri"].(string)
			mu.Unlock()
			writeEnvelope(w, map[string]any{})
		case r.URL.Path == "/api/v4/file/upload" && r.Method == http.MethodPut:
			auth.check(w, r)
			var body struct {
				URI        string `json:"uri"`
				Size       int64  `json:"size"`
				EntityType string `json:"entity_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sessionURI = body.URI
			entityTypes = append(entityTypes, body.EntityType)
			mu.Unlock()
			writeEnvelope(w, map[string]any{
				"session_id": "sess",
				"chunk_size": 3,
				"expires":    time.Now().Add(time.Hour).Unix(),
				"storage_policy": map[string]any{
					"id": "p1", "name": "local", "type": "local", "relay": true,
				},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v4/file/upload/sess/"):
			auth.check(w, r)
			if r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("chunk content type = %q", r.Header.Get("Content-Type"))
			}
			body, _ := io.ReadAll(r.Body)
			if int64(len(body)) != r.ContentLength {
				t.Errorf("content length = %d, body = %d", r.ContentLength, len(body))
			}
			mu.Lock()
			chunks = append(chunks, body)
			mu.Unlock()
			writeEnvelope(w, nil)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := New(Config{BaseURL: srv.URL, Email: "user@example.com", Password: "secret", Path: "backups/releases"})
	if err := client.Upload(context.Background(), testFile(t, data), "tool 1.0 x64.zip"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if folderURI != "cloudreve://my/backups/releases" {
		t.Errorf("folder uri = %q", folderURI)
	}
	if want := "cloudreve://my/backups/releases/tool%201.0%20x64.zip"; sessionURI != want {
		t.Errorf("session uri = %q, want %q", sessionURI, want)
	}
	if len(entityTypes) != 1 || entityTypes[0] != "" {
		t.Errorf("entity types = %v", entityTypes)
	}
	if got := string(bytes.Join(chunks, nil)); got != string(data) {
		t.Errorf("uploaded = %q", got)
	}
	if len(chunks) != 4 {
		t.Errorf("chunks = %d, want 4", len(chunks))
	}
}

func TestUploadOverwritesExistingFile(t *testing.T) {
	auth := &mockAuth{t: t, token: "tok"}
	var (
		mu          sync.Mutex
		entityTypes []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/session/token":
			auth.login(w, r)
		case r.URL.Path == "/api/v4/file/create":
			writeEnvelope(w, map[string]any{})
		case r.URL.Path == "/api/v4/file/upload" && r.Method == http.MethodPut:
			var body struct {
				EntityType string `json:"entity_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			entityTypes = append(entityTypes, body.EntityType)
			mu.Unlock()
			if body.EntityType == "" {
				writeCode(w, CodeObjectExist, "object existed")
				return
			}
			writeEnvelope(w, map[string]any{
				"session_id": "sess", "chunk_size": 0,
				"storage_policy": map[string]any{"type": "local", "relay": true},
			})
		case r.URL.Path == "/api/v4/file/upload/sess/0":
			writeEnvelope(w, nil)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := New(Config{BaseURL: srv.URL, Email: "user@example.com", Password: "secret", Path: "a"})
	if err := client.Upload(context.Background(), testFile(t, []byte("data")), "tool.zip"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(entityTypes) != 2 || entityTypes[0] != "" || entityTypes[1] != "version" {
		t.Errorf("entity types = %v", entityTypes)
	}
}

func TestUploadS3PartsAndCallback(t *testing.T) {
	data := []byte("abcdef")
	auth := &mockAuth{t: t, token: "tok"}
	var (
		mu         sync.Mutex
		complete   string
		callback   string
		partBodies []string
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/session/token":
			auth.login(w, r)
		case r.URL.Path == "/api/v4/file/create":
			auth.check(w, r)
			writeEnvelope(w, map[string]any{})
		case r.URL.Path == "/api/v4/file/upload":
			auth.check(w, r)
			writeEnvelope(w, map[string]any{
				"session_id":      "sess",
				"chunk_size":      3,
				"upload_urls":     []string{srv.URL + "/s3/0", srv.URL + "/s3/1"},
				"completeURL":     srv.URL + "/s3/complete",
				"callback_secret": "cb",
				"storage_policy":  map[string]any{"type": "s3"},
			})
		case strings.HasPrefix(r.URL.Path, "/s3/"):
			body, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/s3/complete":
				mu.Lock()
				complete = string(body)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				mu.Lock()
				partBodies = append(partBodies, string(body))
				mu.Unlock()
				w.Header().Set("ETag", `"etag-`+r.URL.Path+`"`)
				w.WriteHeader(http.StatusOK)
			}
		case strings.HasPrefix(r.URL.Path, "/api/v4/callback/s3/"):
			auth.check(w, r)
			mu.Lock()
			callback = r.URL.Path
			mu.Unlock()
			writeEnvelope(w, nil)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := New(Config{BaseURL: srv.URL, Email: "user@example.com", Password: "secret", Path: "a"})
	if err := client.Upload(context.Background(), testFile(t, data), "tool.zip"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(partBodies, "") != string(data) {
		t.Errorf("part bodies = %q", partBodies)
	}
	if !strings.Contains(complete, "<PartNumber>1</PartNumber>") ||
		!strings.Contains(complete, "etag-/s3/0") ||
		!strings.Contains(complete, "<PartNumber>2</PartNumber>") ||
		!strings.Contains(complete, "etag-/s3/1") {
		t.Errorf("complete body = %s", complete)
	}
	if callback != "/api/v4/callback/s3/sess/cb" {
		t.Errorf("callback = %q", callback)
	}
}
