// Package download runs queued asset transfers with route probing, resumable
// segmented range requests, digest verification and retention cleanup.
package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"releases-listen/internal/cloudreve"
	"releases-listen/internal/github"
	"releases-listen/internal/store"
)

const (
	maxAttempts       = 3
	attemptTimeout    = 3 * time.Hour
	progressInterval  = 2 * time.Second
	defaultRetryDelay = 5 * time.Second
	copyBufferSize    = 256 << 10
	segmentThreshold  = 8 << 20
)

var errPaused = errors.New("paused by user")

// Option customizes a Manager (used by tests to speed up retries).
type Option func(*Manager)

// WithRetryDelay overrides the base delay between transfer attempts.
func WithRetryDelay(d time.Duration) Option {
	return func(m *Manager) { m.retryDelay = d }
}

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option {
	return func(m *Manager) { m.log = l }
}

// WithRoutePool replaces the built-in accelerator pool (tests, private pools).
func WithRoutePool(routes []Route) Option {
	return func(m *Manager) { m.routePool = append([]Route(nil), routes...) }
}

type runningDownload struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

type probeCacheEntry struct {
	at     time.Time
	ttl    time.Duration
	routes []Route
}

type speedSample struct {
	bytes int64
	at    time.Time
}

// Manager owns the download worker pool and live progress counters.
type Manager struct {
	st  *store.Store
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	cond      *sync.Cond
	queue     []int64
	known     map[int64]bool
	paused    map[int64]bool
	running   map[int64]runningDownload
	active    int
	limit     int
	progress  map[int64]int64
	speeds    map[int64]int64
	speedPrev map[int64]speedSample
	uploading map[int64]bool

	wg         sync.WaitGroup
	uploadWG   sync.WaitGroup
	retryDelay time.Duration

	retention sync.Map // repoID -> *sync.Mutex

	probeMu    sync.Mutex
	probeCache map[string]probeCacheEntry
	routePool  []Route
}

// New creates a manager. Call Start to load the queue and spawn workers.
func New(st *store.Store, opts ...Option) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		st:         st,
		log:        slog.Default(),
		ctx:        ctx,
		cancel:     cancel,
		known:      map[int64]bool{},
		paused:     map[int64]bool{},
		running:    map[int64]runningDownload{},
		progress:   map[int64]int64{},
		speeds:     map[int64]int64{},
		speedPrev:  map[int64]speedSample{},
		uploading:  map[int64]bool{},
		limit:      store.DefaultConcurrency,
		retryDelay: defaultRetryDelay,
		probeCache: map[string]probeCacheEntry{},
		routePool:  append([]Route(nil), builtinRoutes...),
	}
	m.cond = sync.NewCond(&m.mu)
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Start resets interrupted rows, enqueues pending rows and launches the
// dispatcher.
func (m *Manager) Start(limit int) error {
	m.SetLimit(limit)
	if err := m.st.ResetInterrupted(); err != nil {
		return fmt.Errorf("reset interrupted downloads: %w", err)
	}
	ids, err := m.st.QueuedIDs()
	if err != nil {
		return fmt.Errorf("load download queue: %w", err)
	}
	for _, id := range ids {
		m.Enqueue(id)
	}
	m.wg.Add(2)
	go func() {
		defer m.wg.Done()
		m.dispatch()
	}()
	go func() {
		defer m.wg.Done()
		m.sampleSpeeds()
	}()
	return nil
}

// Stop cancels in-flight transfers and waits for workers and uploads.
func (m *Manager) Stop() {
	m.mu.Lock()
	m.cancel()
	m.cond.Broadcast()
	m.mu.Unlock()
	m.wg.Wait()
	m.uploadWG.Wait()
}

// SetLimit changes the number of concurrently processed downloads.
func (m *Manager) SetLimit(n int) {
	if n < 1 {
		n = 1
	}
	if n > 8 {
		n = 8
	}
	m.mu.Lock()
	m.limit = n
	m.cond.Broadcast()
	m.mu.Unlock()
}

// Enqueue schedules a download row once. Duplicate calls are ignored until the
// row finishes.
func (m *Manager) Enqueue(id int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.known[id] {
		return
	}
	m.known[id] = true
	m.queue = append(m.queue, id)
	m.cond.Broadcast()
}

// WaitIdle blocks until the queue and all workers are empty.
func (m *Manager) WaitIdle() { m.WaitIdleContext(context.Background()) }

// WaitIdleContext blocks until the queue empties or ctx is canceled.
func (m *Manager) WaitIdleContext(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			m.cond.Broadcast()
			m.mu.Unlock()
		case <-done:
		}
	}()
	defer close(done)
	m.mu.Lock()
	defer m.mu.Unlock()
	for (len(m.queue) > 0 || m.active > 0) && ctx.Err() == nil {
		m.cond.Wait()
	}
}

// Progress returns a snapshot of live byte counters keyed by download ID.
func (m *Manager) Progress() map[int64]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[int64]int64, len(m.progress))
	for k, v := range m.progress {
		out[k] = v
	}
	return out
}

func (m *Manager) setProgress(id, n int64) {
	m.mu.Lock()
	m.progress[id] = n
	m.mu.Unlock()
}

func (m *Manager) currentProgress(id int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.progress[id]
}

// Speed returns the latest sampled bytes-per-second for active downloads.
func (m *Manager) Speed() map[int64]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[int64]int64, len(m.speeds))
	for id, v := range m.speeds {
		out[id] = v
	}
	return out
}

func (m *Manager) sampleSpeeds() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			m.sampleSpeedsOnce(now)
		}
	}
}

func (m *Manager) sampleSpeedsOnce(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, bytes := range m.progress {
		if prev, ok := m.speedPrev[id]; ok {
			elapsed := now.Sub(prev.at)
			if elapsed > 0 {
				delta := bytes - prev.bytes
				if delta < 0 {
					delta = 0
				}
				m.speeds[id] = int64(float64(delta) / elapsed.Seconds())
			}
		}
		m.speedPrev[id] = speedSample{bytes: bytes, at: now}
	}
	for id := range m.speedPrev {
		if _, ok := m.progress[id]; !ok {
			delete(m.speedPrev, id)
			delete(m.speeds, id)
		}
	}
}

func (m *Manager) isPaused(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused[id]
}

// Pause stops a queued or running transfer, keeping partial data for resume.
func (m *Manager) Pause(ctx context.Context, id int64) error {
	dl, err := m.st.Download(id)
	if err != nil {
		return err
	}
	switch dl.Status {
	case store.StatusPaused:
		return nil
	case store.StatusQueued, store.StatusDownloading, store.StatusVerifying:
	default:
		return fmt.Errorf("当前状态不能暂停")
	}

	m.mu.Lock()
	m.paused[id] = true
	r, running := m.running[id]
	m.mu.Unlock()

	if err := m.st.SetDownloadPaused(id); err != nil {
		return err
	}
	if !running {
		return nil
	}
	r.cancel(errPaused)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Resume requeues a paused transfer. Completed chunks are reused.
func (m *Manager) Resume(id int64) error {
	m.mu.Lock()
	delete(m.paused, id)
	m.mu.Unlock()
	if err := m.st.ResumeDownload(id); err != nil {
		return err
	}
	m.Enqueue(id)
	return nil
}

// Delete stops a transfer if needed and removes its files and history row.
func (m *Manager) Delete(ctx context.Context, id int64) error {
	dl, err := m.st.Download(id)
	if err != nil {
		return err
	}
	switch dl.Status {
	case store.StatusQueued, store.StatusDownloading, store.StatusVerifying:
		if err := m.Pause(ctx, id); err != nil {
			cur, reloadErr := m.st.Download(id)
			if reloadErr != nil {
				return reloadErr
			}
			if cur.Status != store.StatusDone && cur.Status != store.StatusFailed && cur.Status != store.StatusPaused {
				return err
			}
		}
	}
	if err := removeDownloadFiles(dl.Path); err != nil {
		return err
	}
	return m.st.DeleteDownload(id)
}

func removeDownloadFiles(finalPath string) error {
	if finalPath == "" {
		return nil
	}
	for _, p := range []string{finalPath, finalPath + ".part", finalPath + ".part.json", finalPath + ".part.json.tmp"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除 %s: %w", p, err)
		}
	}
	return nil
}

// ClearRouteCache drops cached probe results (called after settings change).
func (m *Manager) ClearRouteCache() {
	m.probeMu.Lock()
	m.probeCache = map[string]probeCacheEntry{}
	m.probeMu.Unlock()
}

func (m *Manager) dispatch() {
	for {
		m.mu.Lock()
		for len(m.queue) == 0 || m.active >= m.limit {
			if m.ctx.Err() != nil {
				m.mu.Unlock()
				return
			}
			m.cond.Wait()
		}
		if m.ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		id := m.queue[0]
		m.queue = m.queue[1:]
		m.active++
		dlCtx, cancel := context.WithCancelCause(m.ctx)
		done := make(chan struct{})
		m.running[id] = runningDownload{cancel: cancel, done: done}
		m.wg.Add(1)
		m.mu.Unlock()

		go func(id int64, ctx context.Context, done chan struct{}, cancel context.CancelCauseFunc) {
			defer m.wg.Done()
			defer func() {
				// Clean up before signalling pause/delete waiters: a resume
				// immediately after Pause must be able to enqueue the row.
				cancel(nil)
				m.mu.Lock()
				delete(m.running, id)
				delete(m.known, id)
				delete(m.progress, id)
				delete(m.paused, id)
				delete(m.speeds, id)
				delete(m.speedPrev, id)
				m.active--
				m.cond.Broadcast()
				m.mu.Unlock()
				close(done)
			}()
			m.process(ctx, id)
		}(id, dlCtx, done, cancel)
	}
}

func (m *Manager) process(ctx context.Context, id int64) {
	dl, err := m.st.Download(id)
	if err != nil {
		m.log.Warn("load download row", "id", id, "err", err)
		return
	}
	if dl.Status != store.StatusQueued {
		return
	}
	if m.isPaused(id) || ctx.Err() != nil {
		m.requeueOrPause(ctx, id)
		return
	}
	settings, err := m.st.LoadSettings()
	if err != nil {
		m.st.FailDownload(id, "读取设置失败: "+err.Error())
		return
	}
	if err := m.st.BeginDownload(id); err != nil {
		m.log.Warn("mark download started", "id", id, "err", err)
		return
	}
	if m.isPaused(id) || ctx.Err() != nil {
		m.requeueOrPause(ctx, id)
		return
	}
	m.setProgress(id, 0)

	tickCtx, tickCancel := context.WithCancel(ctx)
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		m.persistProgress(tickCtx, id)
	}()
	var tickOnce sync.Once
	stopTicker := func() {
		tickOnce.Do(func() {
			tickCancel()
			<-tickDone
		})
	}
	defer stopTicker()

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			break
		}
		lastErr = m.transfer(ctx, dl, settings)
		if lastErr == nil {
			break
		}
		if m.isPaused(id) || errors.Is(context.Cause(ctx), errPaused) {
			break
		}
		m.log.Warn("download attempt failed", "id", id, "asset", dl.AssetName, "attempt", attempt, "err", lastErr)
		if attempt == maxAttempts {
			break
		}
		_ = m.st.SetDownloadError(id, fmt.Sprintf("第 %d 次尝试失败，重试中: %v", attempt, lastErr))
		select {
		case <-time.After(m.retryDelay * time.Duration(attempt)):
		case <-ctx.Done():
		}
	}

	if lastErr != nil {
		stopTicker()
		if m.isPaused(id) || errors.Is(context.Cause(ctx), errPaused) {
			m.markPaused(id)
			return
		}
		if m.ctx.Err() != nil {
			// Keep the row resumable instead of marking a shutdown as failure.
			_ = m.st.SetDownloadProgress(id, m.currentProgress(id))
			_ = m.st.QueueDownload(id)
			return
		}
		_ = m.st.FailDownload(id, lastErr.Error())
		return
	}
	stopTicker()

	size := dl.Size
	if fi, statErr := os.Stat(dl.Path); statErr == nil {
		size = fi.Size()
	}
	if err := m.st.FinishDownload(id, size); err != nil {
		m.log.Warn("mark download done", "id", id, "err", err)
	}
	m.log.Info("downloaded", "id", id, "asset", dl.AssetName, "path", dl.Path, "bytes", size)
	m.uploadToCloudreve(ctx, dl)
	if err := m.cleanup(dl); err != nil {
		m.log.Warn("retention cleanup", "repo", dl.Label(), "err", err)
	}
}

// uploadToCloudreve sends a freshly completed file to the repository's
// Cloudreve target when auto upload is enabled. Upload failures never change
// the download status.
func (m *Manager) uploadToCloudreve(ctx context.Context, dl store.Download) {
	if ctx.Err() != nil {
		return
	}
	repo, err := m.st.Repo(dl.RepoID)
	if err != nil {
		m.log.Warn("read repository for Cloudreve upload", "id", dl.ID, "err", err)
		return
	}
	if !repo.Cloudreve.AutoUpload {
		return
	}
	if !m.beginUploadTask(dl.ID, false) {
		return
	}
	defer m.endUploadTask(dl.ID)
	if err := m.st.BeginUpload(dl.ID); err != nil {
		m.log.Warn("mark Cloudreve upload started", "id", dl.ID, "err", err)
	}
	m.sendCloudreve(ctx, dl, repo.Cloudreve)
}

// RetryUpload starts a manual Cloudreve upload for a completed download. The
// transfer runs in the background so the HTTP request returns immediately.
func (m *Manager) RetryUpload(id int64) error {
	dl, err := m.st.Download(id)
	if err != nil {
		return errors.New("下载记录不存在")
	}
	if dl.Status != store.StatusDone {
		return errors.New("只能上传已完成的下载")
	}
	if _, err := os.Stat(dl.Path); err != nil {
		return fmt.Errorf("本地文件不存在: %w", err)
	}
	repo, err := m.st.Repo(dl.RepoID)
	if err != nil {
		return errors.New("仓库不存在")
	}
	cr := repo.Cloudreve
	cr.AutoUpload = true
	cr, err = store.NormalizeCloudreveConfig(cr)
	if err != nil {
		return fmt.Errorf("该仓库的 Cloudreve 上传配置不完整: %w", err)
	}
	if !m.beginUploadTask(id, true) {
		return errors.New("该文件正在上传")
	}
	if err := m.st.BeginUpload(id); err != nil {
		m.endUploadTask(id)
		m.uploadWG.Done()
		return err
	}
	m.log.Info("manual Cloudreve upload started", "id", id, "asset", dl.AssetName, "path", cr.Path)
	go func() {
		defer m.uploadWG.Done()
		defer m.endUploadTask(id)
		m.sendCloudreve(m.ctx, dl, cr)
	}()
	return nil
}

// SyncRepoUpload starts uploads for the newest completed download of every
// rule in a repository. It returns how many transfers were started.
func (m *Manager) SyncRepoUpload(repoID int64) (int, error) {
	repo, err := m.st.Repo(repoID)
	if err != nil {
		return 0, errors.New("仓库不存在")
	}
	cr := repo.Cloudreve
	cr.AutoUpload = true
	cr, err = store.NormalizeCloudreveConfig(cr)
	if err != nil {
		return 0, fmt.Errorf("该仓库的 Cloudreve 上传配置不完整: %w", err)
	}
	list, err := m.st.LatestDoneDownloads(repoID)
	if err != nil {
		return 0, err
	}
	started, busy := 0, 0
	for _, dl := range list {
		if _, err := os.Stat(dl.Path); err != nil {
			continue
		}
		if !m.beginUploadTask(dl.ID, true) {
			busy++
			continue
		}
		if err := m.st.BeginUpload(dl.ID); err != nil {
			m.endUploadTask(dl.ID)
			m.uploadWG.Done()
			continue
		}
		started++
		m.log.Info("sync Cloudreve upload started", "id", dl.ID, "asset", dl.AssetName, "path", cr.Path)
		go func(dl store.Download) {
			defer m.uploadWG.Done()
			defer m.endUploadTask(dl.ID)
			m.sendCloudreve(m.ctx, dl, cr)
		}(dl)
	}
	if started > 0 {
		return started, nil
	}
	if busy > 0 {
		return 0, errors.New("最新版本文件正在上传")
	}
	return 0, errors.New("没有可上传的最新版本文件")
}

// beginUploadTask reserves the upload slot for one download. Manual uploads
// also register on uploadWG so Stop waits for them.
func (m *Manager) beginUploadTask(id int64, tracked bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil || m.uploading[id] {
		return false
	}
	m.uploading[id] = true
	if tracked {
		m.uploadWG.Add(1)
	}
	return true
}

func (m *Manager) endUploadTask(id int64) {
	m.mu.Lock()
	delete(m.uploading, id)
	m.mu.Unlock()
}

func (m *Manager) sendCloudreve(ctx context.Context, dl store.Download, cr store.CloudreveConfig) {
	client := cloudreve.New(cloudreve.Config{
		BaseURL:  cr.URL,
		Email:    cr.Email,
		Password: cr.Password,
		Path:     cr.Path,
	})
	if err := client.Upload(ctx, dl.Path, filepath.Base(dl.Path)); err != nil {
		m.log.Warn("Cloudreve upload failed", "id", dl.ID, "asset", dl.AssetName, "err", err)
		_ = m.st.FailUpload(dl.ID, err.Error())
		return
	}
	if err := m.st.FinishUpload(dl.ID); err != nil {
		m.log.Warn("mark Cloudreve upload done", "id", dl.ID, "err", err)
	}
	m.log.Info("uploaded to Cloudreve", "id", dl.ID, "asset", dl.AssetName, "path", cr.Path)
}

func (m *Manager) requeueOrPause(ctx context.Context, id int64) {
	if m.isPaused(id) || errors.Is(context.Cause(ctx), errPaused) {
		m.markPaused(id)
		return
	}
	_ = m.st.QueueDownload(id)
}

func (m *Manager) markPaused(id int64) {
	_ = m.st.SetDownloadProgress(id, m.currentProgress(id))
	_ = m.st.SetDownloadPaused(id)
}

func (m *Manager) persistProgress(ctx context.Context, id int64) {
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n := m.currentProgress(id); n > 0 {
				_ = m.st.SetDownloadProgress(id, n)
			}
		}
	}
}

func (m *Manager) transfer(ctx context.Context, dl store.Download, settings store.Settings) error {
	if dl.Path == "" {
		return errors.New("下载路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(dl.Path), 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	part := dl.Path + ".part"
	hasSegmentState := false
	if _, err := os.Stat(part + ".json"); err == nil {
		if validSegmentState(part+".json", part, dl) {
			hasSegmentState = true
		} else {
			m.log.Warn("discarded stale segment checkpoint", "asset", dl.AssetName)
			for _, p := range []string{part, part + ".json", part + ".json.tmp"} {
				if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("清理失效分片断点 %s: %w", p, err)
				}
			}
		}
	}
	hasCustomRoutes := strings.TrimSpace(settings.CustomRoutes) != ""
	canAccel := settings.AccelEnabled || hasCustomRoutes

	var probed []Route
	// Probe every non-trivial asset once (5 min cache). Files below 1 MiB go
	// straight to GitHub: probing costs more traffic than the file itself.
	// A segmented checkpoint always probes so it can resume with the same
	// on-disk layout instead of falling back to single-stream.
	if (canAccel && dl.Size >= 1<<20) || hasSegmentState {
		probed = m.probeRoutes(ctx, settings, dl.URL)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
	}
	segRoutes := rangeCapable(probed)
	threads := settings.Threads
	if threads < 2 {
		threads = 2
	}
	if hasSegmentState {
		if len(segRoutes) == 0 {
			return errors.New("存在分片断点，但当前没有支持 Range 的线路；断点已保留，稍后重试")
		}
		m.log.Info("resume segmented download", "asset", dl.AssetName, "routes", routeNames(segRoutes), "threads", threads)
		return m.downloadSegmented(ctx, dl, settings, part, segRoutes, threads)
	}
	if canAccel && dl.Size >= segmentThreshold && len(segRoutes) > 0 {
		m.log.Info("segmented download", "asset", dl.AssetName, "routes", routeNames(segRoutes), "threads", threads)
		return m.downloadSegmented(ctx, dl, settings, part, segRoutes, threads)
	}

	urls := []string{dl.URL}
	if len(probed) > 0 {
		urls = singleStreamURLs(probed, dl.URL)
	}
	m.log.Info("single-stream download", "asset", dl.AssetName, "route", hostOf(urls[0]), "candidates", len(urls))
	client := github.NewDownloadClient(settings)
	var lastErr error
	for _, raw := range urls {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err := m.fetchSingle(ctx, client, dl, raw, part); err != nil {
			lastErr = fmt.Errorf("%s: %w", hostOf(raw), err)
			continue
		}
		_ = os.Remove(part + ".json")
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载地址")
	}
	return lastErr
}

func (m *Manager) probeRoutes(ctx context.Context, settings store.Settings, assetURL string) []Route {
	routes := routesForSettings(settings, m.routePool)
	key := routeSetKey(routes)
	m.probeMu.Lock()
	if entry, ok := m.probeCache[key]; ok {
		ttl := entry.ttl
		if ttl == 0 {
			ttl = probeCacheTTL
		}
		if time.Since(entry.at) < ttl {
			out := append([]Route(nil), entry.routes...)
			m.probeMu.Unlock()
			return out
		}
	}
	m.probeMu.Unlock()

	probed := probeAll(ctx, github.NewDownloadClient(settings), assetURL, routes)
	if ctx.Err() != nil {
		return probed
	}
	ttl := probeCacheTTL
	if len(rangeCapable(probed)) == 0 {
		ttl = 90 * time.Second
	}
	m.probeMu.Lock()
	m.probeCache[key] = probeCacheEntry{at: time.Now(), ttl: ttl, routes: probed}
	m.probeMu.Unlock()
	return probed
}

func (m *Manager) fetchSingle(ctx context.Context, client *http.Client, dl store.Download, rawURL, part string) error {
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()

	expected := github.ParseDigest(dl.Digest)
	var offset int64
	if fi, err := os.Stat(part); err == nil {
		offset = fi.Size()
	}
	if dl.Size > 0 && offset > dl.Size {
		_ = os.Remove(part)
		offset = 0
	}
	if dl.Size > 0 && offset == dl.Size && offset > 0 {
		if err := verifyFile(part, expected); err != nil {
			_ = os.Remove(part)
			offset = 0
		} else {
			return os.Rename(part, dl.Path)
		}
	}

	var hasher hash.Hash
	if expected != "" {
		hasher = sha256.New()
	}
	if offset > 0 && hasher != nil {
		f, err := os.Open(part)
		if err != nil {
			return err
		}
		if _, err := io.Copy(hasher, f); err != nil {
			f.Close()
			return fmt.Errorf("读取已下载部分失败: %w", err)
		}
		f.Close()
	}
	m.setProgress(dl.ID, offset)

	flags := os.O_WRONLY | os.O_CREATE
	if offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return fmt.Errorf("打开临时文件失败: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "releases-listen")
	req.Header.Set("Accept", "application/octet-stream")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		if offset > 0 {
			if err := f.Truncate(0); err != nil {
				return fmt.Errorf("重置临时文件失败: %w", err)
			}
			offset = 0
			if hasher != nil {
				hasher.Reset()
			}
			m.setProgress(dl.ID, 0)
		}
	case http.StatusPartialContent:
		if offset == 0 {
			return errors.New("服务器返回 206 但未请求断点续传")
		}
		if cr := resp.Header.Get("Content-Range"); !strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", offset)) {
			return fmt.Errorf("Content-Range 不匹配: %q", cr)
		}
	case http.StatusRequestedRangeNotSatisfiable:
		return errors.New("服务器拒绝了断点续传 (416)")
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	sink := io.Writer(f)
	if hasher != nil {
		sink = io.MultiWriter(f, hasher)
	}
	cw := &countingWriter{
		w:  sink,
		n:  offset,
		cb: func(n int64) { m.setProgress(dl.ID, n) },
	}
	if _, err := io.CopyBuffer(cw, resp.Body, make([]byte, copyBufferSize)); err != nil {
		_ = f.Sync()
		return fmt.Errorf("传输中断: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("写入磁盘失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	closed = true

	total := cw.n
	if expected != "" {
		got := hex.EncodeToString(hasher.Sum(nil))
		if got != expected {
			_ = os.Remove(part)
			return fmt.Errorf("sha256 校验失败: 期望 %s，实际 %s", expected, got)
		}
	}
	if dl.Size > 0 && total != dl.Size {
		return fmt.Errorf("文件大小不符: 期望 %d，实际 %d", dl.Size, total)
	}
	if err := os.Rename(part, dl.Path); err != nil {
		return fmt.Errorf("重命名失败: %w", err)
	}
	m.setProgress(dl.ID, total)
	return nil
}

// cleanup deletes older files selected by the repository's rules, keeping
// every completed or in-flight download for the same tag.
func (m *Manager) cleanup(dl store.Download) error {
	lockAny, _ := m.retention.LoadOrStore(dl.RepoID, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()

	rules, err := m.st.Rules(dl.RepoID)
	if err != nil || len(rules) == 0 {
		return err
	}
	keep := map[string]bool{filepath.Clean(dl.Path): true}
	// Keep the newest completed file per rule even when the current release
	// does not ship that asset anymore.
	for _, rule := range rules {
		p, err := m.st.LatestDoneForRule(dl.RepoID, rule.ID)
		if err != nil || p == "" {
			continue
		}
		if _, statErr := os.Stat(p); statErr == nil {
			keep[filepath.Clean(p)] = true
		}
	}
	if paths, err := m.st.PathsForTag(dl.RepoID, dl.Tag); err == nil {
		for _, p := range paths {
			if _, statErr := os.Stat(p); statErr == nil {
				keep[filepath.Clean(p)] = true
			}
		}
	}
	if paths, err := m.st.ActivePaths(dl.RepoID); err == nil {
		for _, p := range paths {
			keep[filepath.Clean(p)] = true
			keep[filepath.Clean(p)+".part"] = true
			keep[filepath.Clean(p)+".part.json"] = true
		}
	}

	dir := filepath.Dir(dl.Path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		for _, entry := range entries {
			if entry.IsDir() || strings.HasSuffix(entry.Name(), ".part") || strings.HasSuffix(entry.Name(), ".part.json") {
				continue
			}
			ok, matchErr := path.Match(rule.Pattern, entry.Name())
			if matchErr != nil || !ok {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			if keep[filepath.Clean(full)] {
				continue
			}
			if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("删除旧版本 %s: %w", entry.Name(), err)
			}
		}
	}
	return nil
}

func verifyFile(file, expected string) error {
	if expected == "" {
		return nil
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != expected {
		return fmt.Errorf("sha256 校验失败")
	}
	return nil
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}

type countingWriter struct {
	w  io.Writer
	n  int64
	cb func(int64)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.cb != nil && n > 0 {
		c.cb(c.n)
	}
	return n, err
}
