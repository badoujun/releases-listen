package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestParseRepoRef(t *testing.T) {
	cases := []struct {
		in          string
		owner, name string
		wantErr     bool
	}{
		{"stablyai/orca", "stablyai", "orca", false},
		{"https://github.com/BurntSushi/ripgrep.git", "burntsushi", "ripgrep", false},
		{"github.com/foo/bar/", "foo", "bar", false},
		{"  Foo/Bar  ", "foo", "bar", false},
		{"https://gitlab.com/foo/bar", "", "", true},
		{"foo", "", "", true},
		{"foo/bar/baz", "", "", true},
		{"foo/b ar", "", "", true},
		{"", "", "", true},
	}
	for _, tc := range cases {
		owner, name, err := ParseRepoRef(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseRepoRef(%q): expected error, got %s/%s", tc.in, owner, name)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseRepoRef(%q): %v", tc.in, err)
			continue
		}
		if owner != tc.owner || name != tc.name {
			t.Errorf("ParseRepoRef(%q) = %s/%s, want %s/%s", tc.in, owner, name, tc.owner, tc.name)
		}
	}
}

func TestSettingsRoundTripAndValidation(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()

	settings := Settings{
		Interval:     90 * time.Minute,
		ProxyURL:     "socks5://127.0.0.1:1080",
		APIBase:      "https://api.github.com/",
		APIAccel:     true,
		Token:        "  secret  ",
		DownloadDir:  dir,
		Concurrency:  3,
		AccelEnabled: true,
		Threads:      5,
		CustomRoutes: "https://worker.example.com",
	}
	if err := st.SaveSettings(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	got, err := st.LoadSettings()
	if err != nil {
		t.Fatalf("load settings: %v", err)
	}
	if got.Interval != 90*time.Minute || got.Concurrency != 3 {
		t.Errorf("interval/concurrency = %v/%d", got.Interval, got.Concurrency)
	}
	if got.APIBase != "https://api.github.com" {
		t.Errorf("api base not trimmed: %q", got.APIBase)
	}
	if got.Token != "secret" {
		t.Errorf("token = %q", got.Token)
	}
	if got.DownloadDir != filepath.Clean(dir) {
		t.Errorf("download dir = %q, want %q", got.DownloadDir, dir)
	}
	if !got.APIAccel || !got.AccelEnabled || got.Threads != 5 {
		t.Errorf("accel settings = %+v", got)
	}
	if got.CustomRoutes != "https://worker.example.com/" {
		t.Errorf("custom routes = %q", got.CustomRoutes)
	}

	bad := settings
	bad.Interval = 30 * time.Second
	if err := st.SaveSettings(bad); err == nil {
		t.Error("expected interval validation error")
	}
	bad = settings
	bad.Concurrency = 9
	if err := st.SaveSettings(bad); err == nil {
		t.Error("expected concurrency validation error")
	}
	bad = settings
	bad.ProxyURL = "ftp://127.0.0.1:21"
	if err := st.SaveSettings(bad); err == nil {
		t.Error("expected proxy validation error")
	}
	bad = settings
	bad.Threads = 17
	if err := st.SaveSettings(bad); err == nil {
		t.Error("expected threads validation error")
	}
	bad = settings
	bad.CustomRoutes = "ftp://mirror.example.com/"
	if err := st.SaveSettings(bad); err == nil {
		t.Error("expected custom route validation error")
	}
}

func TestRepoAndRuleLifecycle(t *testing.T) {
	st := openTestStore(t)

	id, created, err := st.AddRepo("StablyAI", "Orca")
	if err != nil || !created {
		t.Fatalf("add repo: id=%d created=%v err=%v", id, created, err)
	}
	again, created, err := st.AddRepo("stablyai", "orca")
	if err != nil || created || again != id {
		t.Fatalf("duplicate add: id=%d created=%v err=%v", again, created, err)
	}

	ruleID, err := st.AddRule(id, "Windows", "windows", "orca-windows-setup.exe")
	if err != nil {
		t.Fatalf("add rule: %v", err)
	}
	if _, err := st.AddRule(id, "dup", "windows", "orca-windows-setup.exe"); err == nil {
		t.Error("expected duplicate rule error")
	}
	if _, err := st.AddRule(id, "bad", "windows", "["); err == nil {
		t.Error("expected bad glob error")
	}
	if _, err := st.AddRule(id, "bad", "moon", "*"); err == nil {
		t.Error("expected platform validation error")
	}
	rules, err := st.Rules(id)
	if err != nil || len(rules) != 1 || rules[0].ID != ruleID {
		t.Fatalf("rules = %+v err=%v", rules, err)
	}
	counts, err := st.RuleCounts()
	if err != nil || counts[id] != 1 {
		t.Fatalf("rule counts = %v err=%v", counts, err)
	}

	cr := CloudreveConfig{
		URL: "https://pan.example.com/", Email: "  user@example.com  ",
		Password: "secret", Path: "cloudreve://my/releases/listen/", AutoUpload: true,
	}
	if err := st.SetRepoOptions(id, false, false); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRepoCloudreve(id, cr); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRepoCloudreve(id, CloudreveConfig{AutoUpload: true}); err == nil {
		t.Error("expected missing Cloudreve URL validation error")
	}
	if err := st.SetRepoCloudreve(id, CloudreveConfig{
		URL: "https://pan.example.com", Email: "user@example.com",
		Password: "secret", AutoUpload: true,
	}); err == nil {
		t.Error("expected missing Cloudreve path validation error")
	}
	if _, err := NormalizeCloudrevePath("cloudreve://other/foo"); err == nil {
		t.Error("expected non-my Cloudreve path error")
	}
	if _, err := NormalizeCloudrevePath("a/../b"); err == nil {
		t.Error("expected traversing Cloudreve path error")
	}
	published := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := st.SetRepoCheckResult(id, "v1.0.0", &published, "ok", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	repo, err := st.Repo(id)
	if err != nil {
		t.Fatal(err)
	}
	if repo.Enabled || repo.AutoDownload || repo.LastTag != "v1.0.0" || repo.LastPublishedAt == nil {
		t.Fatalf("repo after update = %+v", repo)
	}
	if repo.Cloudreve.URL != "https://pan.example.com" || repo.Cloudreve.Email != "user@example.com" ||
		repo.Cloudreve.Password != "secret" || repo.Cloudreve.Path != "releases/listen" ||
		!repo.Cloudreve.AutoUpload {
		t.Fatalf("repo Cloudreve config = %+v", repo.Cloudreve)
	}

	d := &Download{RepoID: id, RuleID: ruleID, Tag: "v1.0.0", AssetID: 1, AssetName: "orca-windows-setup.exe",
		Size: 10, Digest: "sha256:abc", URL: "http://x", Path: filepath.Join(t.TempDir(), "orca-windows-setup.exe"),
		Status: StatusQueued}
	if _, err := st.CreateDownload(d); err != nil {
		t.Fatalf("create download: %v", err)
	}
	if err := st.DeleteRepo(id); err != nil {
		t.Fatal(err)
	}
	if rules, err := st.Rules(id); err != nil || len(rules) != 0 {
		t.Fatalf("rules after delete = %+v err=%v", rules, err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM downloads WHERE repo_id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("downloads after cascade = %d", n)
	}
}

func TestDownloadsAndCalls(t *testing.T) {
	st := openTestStore(t)
	repoID, _, err := st.AddRepo("acme", "tool")
	if err != nil {
		t.Fatal(err)
	}
	ruleID, err := st.AddRule(repoID, "Linux", "linux", "tool-*.AppImage")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tool-1.0.0.AppImage")
	d := &Download{RepoID: repoID, RuleID: ruleID, Tag: "v1.0.0", AssetID: 7,
		AssetName: "tool-1.0.0.AppImage", Size: 5, Digest: "sha256:aa", URL: "http://x", Path: path, Status: StatusQueued}
	id, err := st.CreateDownload(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDownload(d); !errors.Is(err, ErrDuplicateActive) {
		t.Fatalf("duplicate active download err = %v", err)
	}

	list, total, err := st.Downloads(DownloadFilter{Status: "active"})
	if err != nil || total != 1 || len(list) != 1 {
		t.Fatalf("active list = %+v total=%d err=%v", list, total, err)
	}
	if list[0].Owner != "acme" || list[0].Name != "tool" {
		t.Fatalf("join labels = %+v", list[0])
	}
	if err := st.BeginDownload(id); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDownloadProgress(id, 3); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishDownload(id, 5); err != nil {
		t.Fatal(err)
	}
	got, err := st.Download(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusDone || got.Bytes != 5 || got.StartedAt == nil || got.FinishedAt == nil {
		t.Fatalf("download after finish = %+v", got)
	}
	if p, err := st.LatestDoneForRule(repoID, ruleID); err != nil || p != path {
		t.Fatalf("latest done = %q err=%v", p, err)
	}
	if paths, err := st.PathsForTag(repoID, "v1.0.0"); err != nil || len(paths) != 1 || paths[0] != path {
		t.Fatalf("paths for tag = %v err=%v", paths, err)
	}
	sum, err := st.Summary()
	if err != nil || sum.Done != 1 || sum.Repos != 1 {
		t.Fatalf("summary = %+v err=%v", sum, err)
	}

	if err := st.AddAPICall(&APICall{RepoID: repoID, Method: "GET", URL: "http://api", Status: 200,
		DurationMS: 12, RateRemaining: 4999}); err != nil {
		t.Fatal(err)
	}
	calls, total, err := st.APICalls(0, 10, 0)
	if err != nil || total != 1 || len(calls) != 1 || calls[0].Owner != "acme" {
		t.Fatalf("calls = %+v total=%d err=%v", calls, total, err)
	}
}

func TestActiveAtPath(t *testing.T) {
	st := openTestStore(t)
	repoID, _, err := st.AddRepo("acme", "tool")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "tool.exe")
	id, err := st.CreateDownload(&Download{
		RepoID: repoID, Tag: "v1", AssetID: 1, AssetName: "tool.exe", Size: 1,
		Digest: "sha256:aa", URL: "http://x", Path: path, Status: StatusDownloading,
	})
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.ActiveAtPath(repoID, path)
	if err != nil || active == nil || active.ID != id {
		t.Fatalf("active at path = %+v err=%v", active, err)
	}
	if err := st.SetDownloadPaused(id); err != nil {
		t.Fatal(err)
	}
	if active, err := st.ActiveAtPath(repoID, path); err != nil || active == nil {
		t.Fatalf("paused row not found: %+v err=%v", active, err)
	}
	if err := st.FinishDownload(id, 1); err != nil {
		t.Fatal(err)
	}
	if active, err := st.ActiveAtPath(repoID, path); err != nil || active != nil {
		t.Fatalf("finished row still active: %+v err=%v", active, err)
	}
}
