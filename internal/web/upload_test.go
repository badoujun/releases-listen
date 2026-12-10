package web_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"releases-listen/internal/auth"
	"releases-listen/internal/download"
	"releases-listen/internal/service"
	"releases-listen/internal/store"
	"releases-listen/internal/web"
)

func TestManualCloudreveUploadRetry(t *testing.T) {
	cloudMux := http.NewServeMux()
	cloudMux.HandleFunc("/api/v4/session/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"token": map[string]any{
				"access_token":   "tok",
				"access_expires": time.Now().Add(time.Hour).Format(time.RFC3339Nano),
			}},
		})
	})
	cloudMux.HandleFunc("/api/v4/file/create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	cloudMux.HandleFunc("/api/v4/file/upload", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"session_id":     "sess",
				"chunk_size":     0,
				"storage_policy": map[string]any{"type": "local", "relay": true},
			},
		})
	})
	cloudMux.HandleFunc("/api/v4/file/upload/sess/0", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	cloudSrv := httptest.NewServer(cloudMux)
	defer cloudSrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	downloadDir := t.TempDir()
	if err := st.SaveSettings(store.Settings{
		Interval: time.Hour, APIBase: store.DefaultAPIBase,
		DownloadDir: downloadDir, Concurrency: 1, Threads: 1,
	}); err != nil {
		t.Fatal(err)
	}
	repoID, _, err := st.AddRepo("acme", "tool")
	if err != nil {
		t.Fatal(err)
	}
	ruleID, err := st.AddRule(repoID, "all", "other", "tool-*")
	if err != nil {
		t.Fatal(err)
	}
	// Auto upload stays off: the manual retry must still use the repo config.
	if err := st.SetRepoCloudreve(repoID, store.CloudreveConfig{
		URL: cloudSrv.URL, Email: "user@example.com", Password: "secret",
		Path: "releases", AutoUpload: false,
	}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(downloadDir, "acme__tool", "tool-1.0.0.zip")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v1.0.0", AssetID: 1, AssetName: "tool-1.0.0.zip",
		Size: 7, URL: "http://example.invalid/asset", Path: dest, Status: store.StatusDone,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FailUpload(id, "previous failure"); err != nil {
		t.Fatal(err)
	}

	mgr := download.New(st)
	if err := mgr.Start(1); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	svc := service.New(st, mgr)
	authMgr := auth.New(st, t.TempDir())
	password, _, err := authMgr.EnsurePassword()
	if err != nil {
		t.Fatal(err)
	}
	handler, err := web.New(st, svc, mgr, authMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	ui := httptest.NewServer(handler.Handler())
	defer ui.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.PostForm(ui.URL+"/login", url.Values{"password": {password}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	repoBody := getBody(t, client, ui.URL+"/repos/"+strconv.FormatInt(repoID, 10))
	if !strings.Contains(repoBody, "Cloudreve 上传") || !strings.Contains(repoBody, "同步上传最新版本") {
		t.Fatal("repo page missing Cloudreve module or sync button")
	}
	repoURL := ui.URL + "/repos/" + strconv.FormatInt(repoID, 10)
	resp, err = client.PostForm(repoURL+"/update", url.Values{
		"enabled": {"on"}, "auto_download": {"on"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if repo, err := st.Repo(repoID); err != nil || repo.Cloudreve.URL != cloudSrv.URL {
		t.Fatalf("general repo update cleared Cloudreve config: %+v err=%v", repo.Cloudreve, err)
	}
	resp, err = client.PostForm(repoURL+"/cloudreve", url.Values{
		"cloudreve_url": {cloudSrv.URL}, "cloudreve_email": {"user@example.com"},
		"cloudreve_password": {"secret"}, "cloudreve_path": {"releases/listen"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if repo, err := st.Repo(repoID); err != nil || repo.Cloudreve.Path != "releases/listen" {
		t.Fatalf("Cloudreve config not saved: %+v err=%v", repo.Cloudreve, err)
	}
	body := getBody(t, client, ui.URL+"/downloads")
	if !strings.Contains(body, "重试上传") {
		t.Fatal("downloads page missing retry button")
	}
	resp, err = client.Post(ui.URL+"/api/downloads/"+strconv.FormatInt(id, 10)+"/upload", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry upload status = %d", resp.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		row, err := st.Download(id)
		if err != nil {
			t.Fatal(err)
		}
		if row.UploadStatus == store.UploadUploaded {
			body = getBody(t, client, ui.URL+"/downloads")
			if !strings.Contains(body, "已上传") {
				t.Fatal("downloads page missing uploaded status")
			}
			resp, err = client.Post(ui.URL+"/api/repos/"+strconv.FormatInt(repoID, 10)+"/upload", "application/json", nil)
			if err != nil {
				t.Fatal(err)
			}
			var syncResp struct {
				Queued int `json:"queued"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&syncResp); err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || syncResp.Queued != 1 {
				t.Fatalf("sync response status=%d queued=%d", resp.StatusCode, syncResp.Queued)
			}
			deadline = time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				row, err := st.Download(id)
				if err != nil {
					t.Fatal(err)
				}
				if row.UploadStatus == store.UploadUploaded {
					return
				}
				if row.UploadStatus == store.UploadFailed {
					t.Fatalf("sync upload failed: %s", row.UploadError)
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("sync upload did not finish")
		}
		if row.UploadStatus == store.UploadFailed {
			t.Fatalf("retry failed: %s", row.UploadError)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("retry upload did not finish")
}

func getBody(t *testing.T, client *http.Client, rawURL string) string {
	t.Helper()
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
