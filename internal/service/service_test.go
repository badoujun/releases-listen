package service

import (
	"testing"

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
