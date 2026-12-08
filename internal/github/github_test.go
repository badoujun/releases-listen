package github

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"releases-listen/internal/store"
)

func TestParseDigest(t *testing.T) {
	hex := strings.Repeat("ab", 32)
	cases := map[string]string{
		"sha256:" + hex:                  hex,
		strings.ToUpper("SHA256:" + hex): hex,
		hex:                              hex,
		"":                               "",
		"sha256:xyz":                     "",
		"md5:abcd":                       "",
	}
	for in, want := range cases {
		if got := ParseDigest(in); got != want {
			t.Errorf("ParseDigest(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAPIChannels(t *testing.T) {
	st := store.Settings{APIBase: store.DefaultAPIBase, APIAccel: true}
	if got := apiChannels(st); len(got) != 4 || got[0].Name != "直连" {
		t.Fatalf("default channels = %+v", got)
	}

	st.APIAccel = false
	if got := apiChannels(st); len(got) != 1 {
		t.Fatalf("accel off channels = %+v", got)
	}

	st.APIAccel = true
	st.Token = "secret"
	if got := apiChannels(st); len(got) != 1 || got[0].Name != "直连" {
		t.Fatalf("token channels = %+v", got)
	}

	st = store.Settings{APIBase: "https://api.example.com", APIAccel: true}
	if got := apiChannels(st); len(got) != 1 || got[0].Name != "自定义" {
		t.Fatalf("custom base channels = %+v", got)
	}
}

func TestPreferredChannelFirst(t *testing.T) {
	st := store.Settings{APIBase: store.DefaultAPIBase, APIAccel: true}
	client := NewClient(st, "https://gh-proxy.com/"+store.DefaultAPIBase)
	if len(client.channels) == 0 || client.channels[0].Name != "gh-proxy.com" {
		t.Fatalf("preferred channels = %+v", client.channels)
	}
}

func TestClientFallsBackToMirrorWithoutLeakingToken(t *testing.T) {
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "direct down", http.StatusBadGateway)
	}))
	defer direct.Close()

	var sawAuth string
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/repos/acme/tool/releases/latest" {
			t.Errorf("mirror path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v1.0.0","published_at":"2026-01-01T00:00:00Z","assets":[]}`)
	}))
	defer mirror.Close()

	client := &Client{
		settings: store.Settings{APIBase: direct.URL, Token: "secret"},
		http:     &http.Client{Timeout: 5 * time.Second},
		channels: []apiChannel{
			{Name: "直连", Base: direct.URL},
			{Name: "mirror", Base: mirror.URL},
		},
	}
	rel, call, err := client.LatestRelease(context.Background(), "acme", "tool")
	if err != nil {
		t.Fatalf("latest release: %v", err)
	}
	if rel.TagName != "v1.0.0" || call.Channel != "mirror" {
		t.Fatalf("release=%+v call=%+v", rel, call)
	}
	if sawAuth != "" {
		t.Fatalf("token leaked to mirror: %q", sawAuth)
	}
}

func TestClientStopsOnNotFound(t *testing.T) {
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer direct.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "should not be used", http.StatusInternalServerError)
	}))
	defer mirror.Close()

	client := &Client{
		settings: store.Settings{APIBase: direct.URL},
		http:     &http.Client{Timeout: 5 * time.Second},
		channels: []apiChannel{
			{Name: "直连", Base: direct.URL},
			{Name: "mirror", Base: mirror.URL},
		},
	}
	if _, _, err := client.LatestRelease(context.Background(), "acme", "missing"); err == nil {
		t.Fatal("expected 404 error")
	} else if !strings.Contains(err.Error(), "404") {
		t.Fatalf("error = %v, want 404", err)
	}
}

func TestMirrorNotFoundDoesNotStopRace(t *testing.T) {
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer direct.Close()
	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer badMirror.Close()
	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v2.0.0","published_at":"2026-02-01T00:00:00Z","assets":[]}`)
	}))
	defer goodMirror.Close()

	client := &Client{
		settings: store.Settings{APIBase: direct.URL},
		http:     &http.Client{Timeout: 5 * time.Second},
		channels: []apiChannel{
			{Name: "直连", Base: direct.URL},
			{Name: "bad-mirror", Base: badMirror.URL},
			{Name: "good-mirror", Base: goodMirror.URL},
		},
	}
	rel, call, err := client.LatestRelease(context.Background(), "acme", "tool")
	if err != nil {
		t.Fatalf("latest release: %v", err)
	}
	if rel.TagName != "v2.0.0" || call.Channel != "good-mirror" {
		t.Fatalf("release=%+v call=%+v", rel, call)
	}
}
