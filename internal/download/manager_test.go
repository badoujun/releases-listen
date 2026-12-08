package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"releases-listen/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func testSettings(t *testing.T, st *store.Store, dir string, concurrency int) {
	t.Helper()
	err := st.SaveSettings(store.Settings{
		Interval:     time.Hour,
		APIBase:      store.DefaultAPIBase,
		DownloadDir:  dir,
		Concurrency:  concurrency,
		AccelEnabled: false,
		Threads:      1,
	})
	if err != nil {
		t.Fatalf("save settings: %v", err)
	}
}

func seedRepo(t *testing.T, st *store.Store) (int64, int64) {
	t.Helper()
	repoID, _, err := st.AddRepo("acme", "tool")
	if err != nil {
		t.Fatal(err)
	}
	ruleID, err := st.AddRule(repoID, "Windows", "windows", "tool-*-setup.exe")
	if err != nil {
		t.Fatal(err)
	}
	return repoID, ruleID
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// assetServer serves data with Range support and records Range headers.
func assetServer(t *testing.T, data []byte) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		http.ServeContent(w, r, "asset.bin", time.Unix(1700000000, 0), bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ranges...)
	}
}

func newTestManager(t *testing.T, st *store.Store) *Manager {
	t.Helper()
	mgr := New(st, WithRetryDelay(time.Millisecond))
	if err := mgr.Start(2); err != nil {
		t.Fatalf("start manager: %v", err)
	}
	t.Cleanup(mgr.Stop)
	return mgr
}

func TestManagerDownloadsAndVerifiesDigest(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	testSettings(t, st, dir, 2)

	data := bytes.Repeat([]byte("download-test-"), 5000)
	srv, _ := assetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-1.0.0-setup.exe")

	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v1.0.0", AssetID: 1,
		AssetName: "tool-1.0.0-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr := newTestManager(t, st)
	mgr.WaitIdle()

	row, err := st.Download(id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != store.StatusDone {
		t.Fatalf("status = %s, error = %s", row.Status, row.Error)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("downloaded %d bytes, want %d", len(got), len(data))
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatalf("part file still exists: %v", err)
	}
}

func TestManagerResumesPartialFile(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	testSettings(t, st, dir, 2)

	data := bytes.Repeat([]byte("0123456789"), 1000)
	srv, ranges := assetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-2.0.0-setup.exe")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	offset := 1234
	if err := os.WriteFile(dest+".part", data[:offset], 0o644); err != nil {
		t.Fatal(err)
	}

	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v2.0.0", AssetID: 2,
		AssetName: "tool-2.0.0-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, st)
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusDone {
		t.Fatalf("status = %s, error = %s", row.Status, row.Error)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("resumed file content mismatch")
	}
	var sawRange bool
	for _, r := range ranges() {
		if strings.HasPrefix(r, "bytes=1234-") {
			sawRange = true
		}
	}
	if !sawRange {
		t.Fatalf("no resumed Range request, saw %v", ranges())
	}
}

func TestManagerFailsOnDigestMismatch(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	testSettings(t, st, dir, 1)

	data := []byte("payload")
	srv, _ := assetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-3.0.0-setup.exe")

	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v3.0.0", AssetID: 3,
		AssetName: "tool-3.0.0-setup.exe", Size: int64(len(data)),
		Digest: digestOf([]byte("different")), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, st)
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusFailed {
		t.Fatalf("status = %s, want failed", row.Status)
	}
	if !strings.Contains(row.Error, "sha256") {
		t.Fatalf("error = %q, want sha256 mismatch", row.Error)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("destination should not exist after digest failure")
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatal("part file should be removed after digest failure")
	}
}

func TestManagerRetentionKeepsLatestPerRule(t *testing.T) {
	st := testStore(t)
	repoID, _ := seedRepo(t, st)
	_, err := st.AddRule(repoID, "Linux", "linux", "tool-*.AppImage")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := st.Rules(repoID)
	if err != nil || len(rules) != 2 {
		t.Fatalf("rules = %+v err=%v", rules, err)
	}
	var winRule, linuxRule int64
	for _, r := range rules {
		if r.Platform == "windows" {
			winRule = r.ID
		} else {
			linuxRule = r.ID
		}
	}

	dir := t.TempDir()
	testSettings(t, st, dir, 1)
	repoDir := filepath.Join(dir, "acme__tool")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSetup := filepath.Join(repoDir, "tool-0.9.0-setup.exe")
	oldAppImage := filepath.Join(repoDir, "tool-0.9.0.AppImage")
	notes := filepath.Join(repoDir, "notes.txt")
	for _, p := range []string{oldSetup, oldAppImage, notes} {
		if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The Linux file is the latest completed download for its rule and must
	// survive even though the current release only ships a Windows asset.
	if _, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: linuxRule, Tag: "v0.9.0", AssetID: 90,
		AssetName: "tool-0.9.0.AppImage", Size: 3, Digest: "sha256:old",
		URL: "http://old", Path: oldAppImage, Status: store.StatusDone,
	}); err != nil {
		t.Fatal(err)
	}

	data := []byte("new setup binary")
	srv, _ := assetServer(t, data)
	dest := filepath.Join(repoDir, "tool-1.0.0-setup.exe")
	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: winRule, Tag: "v1.0.0", AssetID: 100,
		AssetName: "tool-1.0.0-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, st)
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusDone {
		t.Fatalf("status = %s, error = %s", row.Status, row.Error)
	}
	if _, err := os.Stat(oldSetup); !os.IsNotExist(err) {
		t.Error("old Windows asset should be removed")
	}
	if _, err := os.Stat(oldAppImage); err != nil {
		t.Errorf("last Linux asset should be kept: %v", err)
	}
	if _, err := os.Stat(notes); err != nil {
		t.Errorf("unrelated file should be kept: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("new asset missing: %v", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

// slowAssetServer sends a prefix then blocks until the client disconnects.
// Once fast is set it serves the full data with Range support.
func slowAssetServer(t *testing.T, data []byte) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var fast atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fast.Load() {
			http.ServeContent(w, r, "asset.bin", time.Unix(1700000000, 0), bytes.NewReader(data))
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		cut := 64 << 10
		if cut > len(data) {
			cut = len(data)
		}
		_, _ = w.Write(data[:cut])
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv, &fast
}

func TestPauseResumeSingleStream(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	testSettings(t, st, dir, 1)

	data := bytes.Repeat([]byte("pause-resume-"), 50_000)
	srv, fast := slowAssetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-pause-setup.exe")
	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v9", AssetID: 91,
		AssetName: "tool-pause-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, st)
	waitFor(t, 5*time.Second, func() bool { return mgr.Progress()[id] > 0 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mgr.Pause(ctx, id); err != nil {
		t.Fatalf("pause: %v", err)
	}
	row, err := st.Download(id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != store.StatusPaused {
		t.Fatalf("status after pause = %s", row.Status)
	}
	if fi, err := os.Stat(dest + ".part"); err != nil || fi.Size() == 0 {
		t.Fatalf("partial file missing after pause: %v", err)
	}
	if row.Bytes <= 0 {
		t.Fatalf("paused progress not persisted: %d", row.Bytes)
	}

	fast.Store(true)
	if err := mgr.Resume(id); err != nil {
		t.Fatalf("resume: %v", err)
	}
	mgr.WaitIdle()

	row, _ = st.Download(id)
	if row.Status != store.StatusDone {
		t.Fatalf("status after resume = %s (%s)", row.Status, row.Error)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("resumed file content mismatch")
	}
}

func TestDeleteActiveDownloadRemovesFiles(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	testSettings(t, st, dir, 1)

	data := bytes.Repeat([]byte("delete-me-"), 50_000)
	srv, _ := slowAssetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-delete-setup.exe")
	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v10", AssetID: 92,
		AssetName: "tool-delete-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, st)
	waitFor(t, 5*time.Second, func() bool { return mgr.Progress()[id] > 0 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mgr.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.Download(id); err == nil {
		t.Fatal("download row still exists")
	}
	for _, p := range []string{dest, dest + ".part", dest + ".part.json"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be gone: %v", p, err)
		}
	}
}

func TestSegmentedDownloadUsesMultipleRoutes(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	if err := st.SaveSettings(store.Settings{
		Interval: time.Hour, APIBase: store.DefaultAPIBase, DownloadDir: dir,
		Concurrency: 1, AccelEnabled: true, Threads: 4,
	}); err != nil {
		t.Fatal(err)
	}

	data := bytes.Repeat([]byte("0123456789abcdef"), 700_000) // 11.2 MB
	direct, directRanges := assetServer(t, data)
	mirror, mirrorRanges := assetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-seg-setup.exe")
	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v11", AssetID: 93,
		AssetName: "tool-seg-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: direct.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr := New(st, WithRetryDelay(time.Millisecond),
		WithRoutePool([]Route{{Name: "mirror", Prefix: mirror.URL + "/p/"}}))
	if err := mgr.Start(1); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusDone {
		t.Fatalf("status = %s (%s)", row.Status, row.Error)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("segmented content mismatch")
	}
	if _, err := os.Stat(dest + ".part.json"); !os.IsNotExist(err) {
		t.Fatal("segment state should be removed after success")
	}
	countSegments := func(ranges []string) int {
		n := 0
		for _, r := range ranges {
			if r != "" && r != "bytes=0-262143" {
				n++
			}
		}
		return n
	}
	if countSegments(directRanges()) == 0 || countSegments(mirrorRanges()) == 0 {
		t.Fatalf("expected both routes to serve chunks, direct=%v mirror=%v", directRanges(), mirrorRanges())
	}
}

func TestSegmentedResumeSkipsCompletedChunks(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	threads := 4
	if err := st.SaveSettings(store.Settings{
		Interval: time.Hour, APIBase: store.DefaultAPIBase, DownloadDir: dir,
		Concurrency: 1, AccelEnabled: true, Threads: threads,
	}); err != nil {
		t.Fatal(err)
	}

	data := bytes.Repeat([]byte("abcdefghijklmnop"), 700_000) // 11.2 MB
	srv, ranges := assetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-resume-setup.exe")
	// Deliberately use a chunk size that differs from what the current
	// thread count would choose: resume must adopt the checkpoint layout.
	chunkSize := int64(4 << 20)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	part := make([]byte, len(data))
	copy(part, data[:2*chunkSize])
	if err := os.WriteFile(dest+".part", part, 0o644); err != nil {
		t.Fatal(err)
	}
	state := segmentState{
		Size: int64(len(data)), Digest: digestOf(data), ChunkSize: chunkSize,
		Completed: []int{0, 1}, Updated: time.Now().UTC(),
	}
	stateData, _ := json.Marshal(state)
	if err := os.WriteFile(dest+".part.json", stateData, 0o644); err != nil {
		t.Fatal(err)
	}

	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v12", AssetID: 94,
		AssetName: "tool-resume-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := New(st, WithRetryDelay(time.Millisecond), WithRoutePool(nil))
	if err := mgr.Start(1); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusDone {
		t.Fatalf("status = %s (%s)", row.Status, row.Error)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("resumed segmented content mismatch")
	}
	for _, r := range ranges() {
		if r == "" || r == "bytes=0-262143" {
			continue
		}
		if strings.HasPrefix(r, "bytes=0-") || strings.HasPrefix(r, fmt.Sprintf("bytes=%d-", chunkSize)) {
			t.Fatalf("completed chunk was re-requested: %s", r)
		}
	}
}

func TestSegmentedStateKeptWhenNoRangeRoute(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	if err := st.SaveSettings(store.Settings{
		Interval: time.Hour, APIBase: store.DefaultAPIBase, DownloadDir: dir,
		Concurrency: 1, AccelEnabled: false, Threads: 2,
	}); err != nil {
		t.Fatal(err)
	}

	data := bytes.Repeat([]byte("z"), 9<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ignore Range: a 200 response cannot be used for segmented resume.
		_, _ = w.Write(data[:256<<10])
	}))
	defer srv.Close()

	dest := filepath.Join(dir, "acme__tool", "tool-keep-setup.exe")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part", make([]byte, len(data)), 0o644); err != nil {
		t.Fatal(err)
	}
	state := segmentState{
		Size: int64(len(data)), Digest: digestOf(data),
		ChunkSize: chooseChunkSize(int64(len(data)), 2), Completed: []int{0},
	}
	stateData, _ := json.Marshal(state)
	if err := os.WriteFile(dest+".part.json", stateData, 0o644); err != nil {
		t.Fatal(err)
	}

	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v13", AssetID: 95,
		AssetName: "tool-keep-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := New(st, WithRetryDelay(time.Millisecond), WithRoutePool(nil))
	if err := mgr.Start(1); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusFailed {
		t.Fatalf("status = %s, want failed", row.Status)
	}
	if !strings.Contains(row.Error, "断点") {
		t.Fatalf("error = %q, want checkpoint hint", row.Error)
	}
	if _, err := os.Stat(dest + ".part.json"); err != nil {
		t.Fatalf("segment state was removed: %v", err)
	}
	if _, err := os.Stat(dest + ".part"); err != nil {
		t.Fatalf("partial file was removed: %v", err)
	}
}

func TestSpeedSampler(t *testing.T) {
	st := testStore(t)
	mgr := New(st)
	t0 := time.Now()

	mgr.mu.Lock()
	mgr.progress[1] = 1000
	mgr.mu.Unlock()
	mgr.sampleSpeedsOnce(t0)
	if got := mgr.Speed()[1]; got != 0 {
		t.Fatalf("first sample speed = %d, want 0", got)
	}

	mgr.mu.Lock()
	mgr.progress[1] = 3000
	mgr.mu.Unlock()
	mgr.sampleSpeedsOnce(t0.Add(time.Second))
	if got := mgr.Speed()[1]; got != 2000 {
		t.Fatalf("speed = %d, want 2000", got)
	}

	// A retry can move the byte counter backwards; speed must clamp to zero.
	mgr.mu.Lock()
	mgr.progress[1] = 2500
	mgr.mu.Unlock()
	mgr.sampleSpeedsOnce(t0.Add(2 * time.Second))
	if got := mgr.Speed()[1]; got != 0 {
		t.Fatalf("speed after decrease = %d, want 0", got)
	}

	mgr.mu.Lock()
	delete(mgr.progress, 1)
	mgr.mu.Unlock()
	mgr.sampleSpeedsOnce(t0.Add(3 * time.Second))
	if _, ok := mgr.Speed()[1]; ok {
		t.Fatal("speed entry not removed with progress")
	}
}

func TestStaleSegmentStateIsDiscarded(t *testing.T) {
	st := testStore(t)
	repoID, ruleID := seedRepo(t, st)
	dir := t.TempDir()
	testSettings(t, st, dir, 1)

	data := bytes.Repeat([]byte("stale-state-"), 800_000) // 9.6 MB
	srv, _ := assetServer(t, data)
	dest := filepath.Join(dir, "acme__tool", "tool-stale-setup.exe")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part", []byte("wrong partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := segmentState{
		Size: 123, Digest: "sha256:wrong", ChunkSize: 1 << 20,
		Completed: []int{0},
	}
	stateData, _ := json.Marshal(state)
	if err := os.WriteFile(dest+".part.json", stateData, 0o644); err != nil {
		t.Fatal(err)
	}

	id, err := st.CreateDownload(&store.Download{
		RepoID: repoID, RuleID: ruleID, Tag: "v14", AssetID: 96,
		AssetName: "tool-stale-setup.exe", Size: int64(len(data)),
		Digest: digestOf(data), URL: srv.URL + "/asset", Path: dest, Status: store.StatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, st)
	mgr.WaitIdle()

	row, _ := st.Download(id)
	if row.Status != store.StatusDone {
		t.Fatalf("status = %s (%s)", row.Status, row.Error)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("fresh download content mismatch")
	}
	for _, p := range []string{dest + ".part", dest + ".part.json"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s should be gone: %v", p, err)
		}
	}
}
