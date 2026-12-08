package service

import (
	"path/filepath"
	"testing"
	"time"

	"releases-listen/internal/download"
	"releases-listen/internal/github"
	"releases-listen/internal/store"
)

func TestMatchRulesSelectsExactlyOneAsset(t *testing.T) {
	rules := []store.Rule{
		{ID: 1, Label: "Windows", Platform: "windows", Pattern: "OpenIDEA_*_x64-setup.exe"},
		{ID: 2, Label: "Linux", Platform: "linux", Pattern: "OpenIDEA_*_amd64.AppImage"},
	}
	assets := []github.Asset{
		{ID: 10, Name: "OpenIDEA_0.1.58_x64-setup.exe"},
		{ID: 11, Name: "OpenIDEA_0.1.58_arm64-setup.exe"},
		{ID: 12, Name: "OpenIDEA_0.1.58_x64-setup.exe.sig"},
		{ID: 13, Name: "OpenIDEA_0.1.58_amd64.AppImage"},
		{ID: 14, Name: "OpenIDEA_0.1.58_arm64.AppImage"},
	}
	matches, problems, ambiguous := matchRules(rules, assets)
	if len(problems) != 0 || ambiguous {
		t.Fatalf("unexpected problems=%v ambiguous=%v", problems, ambiguous)
	}
	if len(matches) != 2 {
		t.Fatalf("matches = %+v, want 2", matches)
	}
	got := map[int64]int64{matches[0].asset.ID: matches[0].rule.ID, matches[1].asset.ID: matches[1].rule.ID}
	if got[10] != 1 || got[13] != 2 {
		t.Fatalf("matched assets = %v", got)
	}
}

func TestMatchRulesReportsMissingAndAmbiguous(t *testing.T) {
	rules := []store.Rule{
		{ID: 1, Pattern: "omp-*.AppImage"},
		{ID: 2, Pattern: "*.zip"},
	}
	assets := []github.Asset{
		{ID: 1, Name: "omp-1.4.0.AppImage"},
		{ID: 2, Name: "omp-1.4.1.AppImage"},
	}
	matches, problems, ambiguous := matchRules(rules, assets)
	if len(matches) != 0 {
		t.Fatalf("matches = %+v, want none", matches)
	}
	if !ambiguous {
		t.Fatal("expected ambiguity to be reported")
	}
	if len(problems) != 2 {
		t.Fatalf("problems = %v, want 2", problems)
	}
}

func TestMatchRulesMissingOnly(t *testing.T) {
	rules := []store.Rule{{ID: 1, Pattern: "orca-*.zip"}}
	assets := []github.Asset{{ID: 1, Name: "orca-linux.AppImage"}}
	matches, problems, ambiguous := matchRules(rules, assets)
	if len(matches) != 0 || len(problems) != 1 || ambiguous {
		t.Fatalf("matches=%v problems=%v ambiguous=%v", matches, problems, ambiguous)
	}
}

func TestSafeAssetName(t *testing.T) {
	cases := map[string]string{
		"tool-1.0.exe":     "tool-1.0.exe",
		"../escape":        "escape",
		"dir/sub/file.bin": "file.bin",
		"":                 "asset-9",
		".":                "asset-9",
	}
	for in, want := range cases {
		if got := safeAssetName(in, 9); got != want {
			t.Errorf("safeAssetName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnsureDownloadSkipsActivePath(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	repoID, _, err := st.AddRepo("acme", "tool")
	if err != nil {
		t.Fatal(err)
	}
	ruleID, err := st.AddRule(repoID, "Windows", "windows", "tool-*.exe")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	settings := store.Settings{Interval: time.Hour, APIBase: store.DefaultAPIBase, DownloadDir: dir, Concurrency: 1, Threads: 1}
	dest := filepath.Join(dir, "acme__tool", "tool-1.0.0.exe")
	if _, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v0", AssetID: 1, AssetName: "tool-1.0.0.exe",
		Size: 10, Digest: "sha256:old", URL: "http://old", Path: dest, Status: store.StatusDownloading,
	}); err != nil {
		t.Fatal(err)
	}
	repo, err := st.Repo(repoID)
	if err != nil {
		t.Fatal(err)
	}
	mgr := download.New(st)
	svc := New(st, mgr)
	rel := &github.Release{TagName: "v1"}
	asset := github.Asset{ID: 2, Name: "tool-1.0.0.exe", Size: 10, Digest: "sha256:new", BrowserDownloadURL: "http://new"}
	if _, err := svc.ensureDownload(repo, settings, rel, asset, ruleID); err != nil {
		t.Fatal(err)
	}
	list, total, err := st.Downloads(store.DownloadFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(list) != 1 {
		t.Fatalf("created duplicate rows: total=%d list=%+v", total, list)
	}
}
