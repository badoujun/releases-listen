package web_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"releases-listen/internal/auth"
	"releases-listen/internal/download"
	"releases-listen/internal/service"
	"releases-listen/internal/store"
	"releases-listen/internal/web"
)

func waitFor(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestEndToEndAddCheckDownload(t *testing.T) {
	data := []byte("fake asset bytes for e2e")
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "tool-1.0.0-x64-setup.exe", time.Unix(1700000000, 0), bytes.NewReader(data))
	}))
	defer assetSrv.Close()

	ghMux := http.NewServeMux()
	ghMux.HandleFunc("/repos/acme/tool/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v1.0.0",
			"published_at": "2026-01-01T00:00:00Z",
			"assets": []map[string]any{
				{
					"id":                   1,
					"name":                 "tool-1.0.0-x64-setup.exe",
					"size":                 len(data),
					"digest":               digest,
					"browser_download_url": assetSrv.URL + "/setup.exe",
				},
				{
					"id":                   2,
					"name":                 "tool-1.0.0-arm64-setup.exe",
					"size":                 1,
					"digest":               "sha256:00",
					"browser_download_url": assetSrv.URL + "/arm.exe",
				},
			},
		})
	})
	ghMux.HandleFunc("/rate_limit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4999")
		_, _ = io.WriteString(w, `{"resources":{"core":{"limit":5000,"remaining":4999}}}`)
	})
	ghSrv := httptest.NewServer(ghMux)
	defer ghSrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	downloadDir := t.TempDir()
	if err := st.SaveSettings(store.Settings{
		Interval:    time.Hour,
		APIBase:     ghSrv.URL,
		DownloadDir: downloadDir,
		Concurrency: 2,
	}); err != nil {
		t.Fatal(err)
	}

	mgr := download.New(st)
	if err := mgr.Start(2); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	svc := service.New(st, mgr)
	authMgr := auth.New(st, t.TempDir())
	password, generated, err := authMgr.EnsurePassword()
	if err != nil || !generated {
		t.Fatalf("ensure password: generated=%v err=%v", generated, err)
	}
	handler, err := web.New(st, svc, mgr, authMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	ui := httptest.NewServer(handler.Handler())
	defer ui.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	postForm := func(path string, values url.Values) *http.Response {
		t.Helper()
		resp, err := client.PostForm(ui.URL+path, values)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	get := func(path string) *http.Response {
		t.Helper()
		resp, err := client.Get(ui.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Authentication is required for pages and APIs.
	anon := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := anon.Get(ui.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("anonymous page status = %d location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, err = anon.Get(ui.URL + "/api/summary")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous api status = %d", resp.StatusCode)
	}
	resp, err = anon.Get(ui.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	loginBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(loginBody), `name="password"`) {
		t.Fatalf("login page status=%d body=%s", resp.StatusCode, loginBody)
	}

	resp, err = client.PostForm(ui.URL+"/login", url.Values{"password": {"wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("wrong login status = %d", resp.StatusCode)
	}
	resp, err = client.PostForm(ui.URL+"/login", url.Values{"password": {password}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("login status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Add the repository through the form; it starts a background check
	// which fails because there are no rules yet.
	resp = postForm("/repos", url.Values{"repo": {"acme/tool"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("add repo status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	waitFor(t, 5*time.Second, func() bool {
		repo, err := st.Repo(1)
		return err == nil && repo.LastCheckedAt != nil
	})

	// Add the Windows rule through the form.
	resp = postForm("/repos/1/rules", url.Values{
		"label":    {"Windows"},
		"platform": {"windows"},
		"pattern":  {"tool-*-x64-setup.exe"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("add rule status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Manual check must queue exactly one asset and finish the download.
	var checkResp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Queued  int    `json:"queued"`
	}
	for range 100 {
		resp = postForm("/api/repos/1/check", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("check status = %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&checkResp); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if checkResp.Status != service.CheckBusy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if checkResp.Status != service.CheckOK || checkResp.Queued != 1 {
		t.Fatalf("check = %+v, want ok with 1 queued", checkResp)
	}

	waitFor(t, 5*time.Second, func() bool {
		list, _, err := st.Downloads(store.DownloadFilter{})
		return err == nil && len(list) == 1 && list[0].Status == store.StatusDone
	})

	dest := filepath.Join(downloadDir, "acme__tool", "tool-1.0.0-x64-setup.exe")
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded file content mismatch")
	}

	// Release asset listing marks the matching rule.
	resp = get("/api/repos/1/release")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("release status = %d", resp.StatusCode)
	}
	var release struct {
		Tag    string `json:"tag"`
		Assets []struct {
			Name    string   `json:"name"`
			Matched []string `json:"matched"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if release.Tag != "v1.0.0" || len(release.Assets) != 2 {
		t.Fatalf("release = %+v", release)
	}
	if len(release.Assets[0].Matched) != 1 || release.Assets[0].Matched[0] != "Windows" {
		t.Fatalf("matched rules = %+v", release.Assets[0].Matched)
	}
	if len(release.Assets[1].Matched) != 0 {
		t.Fatalf("arm64 asset should not match: %+v", release.Assets[1].Matched)
	}

	// Pages render the repository and the completed download.
	body := readBody(t, get("/repos/1"))
	if !strings.Contains(body, "acme/tool") || !strings.Contains(body, "tool-1.0.0-x64-setup.exe") {
		t.Fatalf("repo page missing content")
	}
	body = readBody(t, get("/downloads"))
	if !strings.Contains(body, "tool-1.0.0-x64-setup.exe") || !strings.Contains(body, "完成") {
		t.Fatalf("downloads page missing completed row")
	}

	// Dashboard exposes a delete action for each repository.
	body = readBody(t, get("/"))
	if !strings.Contains(body, "/repos/1/delete") {
		t.Fatal("dashboard missing repository delete action")
	}

	// The rules partial can be added and deleted without a full page reload.
	resp = postForm("/api/repos/1/rules", url.Values{
		"label":    {"Temp"},
		"platform": {"other"},
		"pattern":  {"never-*.zip"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api add rule status = %d", resp.StatusCode)
	}
	partial, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(partial), "never-*.zip") || !strings.Contains(string(partial), "data-delete-rule") {
		t.Fatalf("rules partial missing new rule: %s", partial)
	}
	rules, err := st.Rules(1)
	if err != nil {
		t.Fatal(err)
	}
	var tempRuleID int64
	for _, rule := range rules {
		if rule.Pattern == "never-*.zip" {
			tempRuleID = rule.ID
		}
	}
	if tempRuleID == 0 {
		t.Fatal("temp rule not persisted")
	}
	resp = postForm(fmt.Sprintf("/api/rules/%d/delete", tempRuleID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api delete rule status = %d", resp.StatusCode)
	}
	partial, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(partial), "never-*.zip") || !strings.Contains(string(partial), "tool-*-x64-setup.exe") {
		t.Fatalf("rules partial after delete = %s", partial)
	}

	var summary store.Summary
	body = readBody(t, get("/api/summary"))
	if err := json.Unmarshal([]byte(body), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Done != 1 || summary.Repos != 1 {
		t.Fatalf("summary = %+v", summary)
	}

	// Delete removes both the history row and the downloaded file.
	resp = postForm("/api/downloads/1/delete", nil)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("delete status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()
	if _, err := st.Download(1); err == nil {
		t.Fatal("download row still exists after delete")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("downloaded file still exists after delete: %v", err)
	}

	// Logout invalidates the session cookie.
	resp = postForm("/logout", nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = get("/api/summary")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api after logout status = %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET returned %d", resp.StatusCode)
	}
	var sb strings.Builder
	if _, err := io.Copy(&sb, resp.Body); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}
