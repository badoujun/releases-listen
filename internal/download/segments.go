package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"releases-listen/internal/github"
	"releases-listen/internal/store"
)

const (
	stallTimeout = 20 * time.Second
	minChunkSize = 256 << 10
	maxChunkSize = 2 << 20
)

type segmentState struct {
	Size      int64     `json:"size"`
	Digest    string    `json:"digest"`
	ChunkSize int64     `json:"chunk_size"`
	Completed []int     `json:"completed"`
	Updated   time.Time `json:"updated"`
}

func chooseChunkSize(size int64, threads int) int64 {
	chunk := int64(maxChunkSize)
	want := size / int64(threads*2)
	if want < chunk {
		chunk = want
	}
	if chunk < minChunkSize {
		chunk = minChunkSize
	}
	if chunk > size {
		chunk = size
	}
	return chunk
}

func chunkLength(size, chunkSize int64, idx int) int64 {
	start := int64(idx) * chunkSize
	end := start + chunkSize
	if end > size {
		end = size
	}
	return end - start
}

func loadSegmentState(statePath string, dl store.Download) (map[int]bool, int64, bool) {
	if dl.Size <= 0 {
		return nil, 0, false
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil, 0, false
	}
	var st segmentState
	if json.Unmarshal(data, &st) != nil {
		return nil, 0, false
	}
	if st.Size != dl.Size || st.Digest != dl.Digest {
		return nil, 0, false
	}
	if st.ChunkSize < 64<<10 || st.ChunkSize > 16<<20 || st.ChunkSize > dl.Size {
		return nil, 0, false
	}
	chunks := int((dl.Size + st.ChunkSize - 1) / st.ChunkSize)
	out := map[int]bool{}
	for _, idx := range st.Completed {
		if idx < 0 || idx >= chunks {
			return nil, 0, false
		}
		out[idx] = true
	}
	return out, st.ChunkSize, true
}

// validSegmentState reports whether the checkpoint belongs to this download
// and has a matching preallocated file. Stale or foreign checkpoints must not
// block a fresh single-stream attempt.
func validSegmentState(statePath, partPath string, dl store.Download) bool {
	if _, _, ok := loadSegmentState(statePath, dl); !ok {
		return false
	}
	fi, err := os.Stat(partPath)
	return err == nil && fi.Size() == dl.Size
}

// downloadSegmented downloads missing chunks in parallel over multiple
// accelerator routes. Completed chunks are tracked in a JSON sidecar so pause,
// crash and route rotation never restart finished work.
func (m *Manager) downloadSegmented(ctx context.Context, dl store.Download, settings store.Settings,
	part string, routes []Route, threads int) error {

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if dl.Size <= 0 {
		return errors.New("未知文件大小，无法分片")
	}
	if threads < 2 {
		threads = 2
	}
	if len(routes) == 0 {
		return errors.New("没有支持分片的线路")
	}
	chunkSize := chooseChunkSize(dl.Size, threads)
	statePath := part + ".json"

	completed, savedChunkSize, stateOK := loadSegmentState(statePath, dl)
	if stateOK && savedChunkSize > 0 {
		// Resume with the checkpoint's layout even if the thread count changed.
		chunkSize = savedChunkSize
	} else {
		completed = map[int]bool{}
	}
	if fi, err := os.Stat(part); err != nil || fi.Size() != dl.Size {
		completed = map[int]bool{}
	}
	chunks := int((dl.Size + chunkSize - 1) / chunkSize)
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("打开分片文件失败: %w", err)
	}
	defer f.Close()
	if err := f.Truncate(dl.Size); err != nil {
		return fmt.Errorf("预分配文件失败: %w", err)
	}

	state := segmentState{Size: dl.Size, Digest: dl.Digest, ChunkSize: chunkSize}
	var mu sync.Mutex
	persist := func() error {
		state.Completed = make([]int, 0, len(completed))
		for idx := range completed {
			state.Completed = append(state.Completed, idx)
		}
		sort.Ints(state.Completed)
		state.Updated = time.Now().UTC()
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		tmp := statePath + ".tmp"
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, statePath)
	}
	if err := persist(); err != nil {
		return fmt.Errorf("写入分片状态失败: %w", err)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	var baseBytes int64
	for idx := range completed {
		baseBytes += chunkLength(dl.Size, chunkSize, idx)
	}
	var written atomic.Int64
	written.Store(baseBytes)
	m.setProgress(dl.ID, baseBytes)

	var remaining []int
	for idx := range chunks {
		if !completed[idx] {
			remaining = append(remaining, idx)
		}
	}
	if len(remaining) == 0 {
		return m.finishSegmented(ctx, f, dl, part, statePath)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := github.NewDownloadClient(settings)
	chunkCh := make(chan int)
	errCh := make(chan error, threads)
	var wg sync.WaitGroup
	workers := threads
	if workers > len(remaining) {
		workers = len(remaining)
	}
	for lane := range workers {
		wg.Add(1)
		go func(lane int) {
			defer wg.Done()
			for idx := range chunkCh {
				if runCtx.Err() != nil {
					return
				}
				if err := m.fetchChunk(runCtx, client, f, dl, routes, idx, chunkSize, &written, lane); err != nil {
					select {
					case errCh <- err:
					default:
					}
					cancel()
					return
				}
				mu.Lock()
				completed[idx] = true
				perr := persist()
				mu.Unlock()
				if perr != nil {
					select {
					case errCh <- perr:
					default:
					}
					cancel()
					return
				}
				m.setProgress(dl.ID, written.Load())
			}
		}(lane)
	}
	go func() {
		defer close(chunkCh)
		for _, idx := range remaining {
			select {
			case <-runCtx.Done():
				return
			case chunkCh <- idx:
			}
		}
	}()
	wg.Wait()

	// The in-flight chunk bytes are discarded on pause/failure, so expose only
	// the sum of completed chunks.
	var doneBytes int64
	for idx := range completed {
		doneBytes += chunkLength(dl.Size, chunkSize, idx)
	}
	m.setProgress(dl.ID, doneBytes)

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	select {
	case err := <-errCh:
		return err
	default:
	}
	return m.finishSegmented(ctx, f, dl, part, statePath)
}

func (m *Manager) fetchChunk(ctx context.Context, client *http.Client, f *os.File, dl store.Download,
	routes []Route, idx int, chunkSize int64, written *atomic.Int64, lane int) error {

	start := int64(idx) * chunkSize
	end := start + chunkLength(dl.Size, chunkSize, idx) - 1
	var lastErr error
	// Two passes over the route list: transient mirror hiccups should not
	// abort the whole task and force a full manager retry.
	for pass := 0; pass < 2; pass++ {
		for attempt := range len(routes) {
			route := routes[(lane+attempt+pass)%len(routes)]
			n, err := m.fetchRange(ctx, client, f, dl, route, start, end, written)
			if err != nil {
				written.Add(-n) // only undo this attempt's in-flight bytes
				lastErr = err
				if ctx.Err() != nil {
					return context.Cause(ctx)
				}
				continue
			}
			return nil
		}
	}
	return fmt.Errorf("分片 %d 所有线路失败: %w", idx, lastErr)
}

func (m *Manager) fetchRange(ctx context.Context, client *http.Client, f *os.File, dl store.Download,
	route Route, start, end int64, written *atomic.Int64) (int64, error) {

	length := end - start + 1
	timeout := chunkTimeout(length, route)
	chunkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(chunkCtx, http.MethodGet, route.Prefix+dl.URL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "releases-listen")
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return 0, fmt.Errorf("%s 返回 HTTP %d: %s", route.Name, resp.StatusCode, string(body))
	}
	if cr := resp.Header.Get("Content-Range"); !hasContentRange(cr, start) {
		return 0, fmt.Errorf("%s Content-Range 不匹配: %q", route.Name, cr)
	}

	stall := time.AfterFunc(stallTimeout, cancel)
	defer stall.Stop()
	reader := &watchdogReader{r: resp.Body, timer: stall}
	progress := &progressReader{r: reader, onRead: func(n int64) {
		written.Add(n)
		m.setProgress(dl.ID, written.Load())
	}}
	writer := &offsetWriter{f: f, off: start}
	n, err := io.CopyN(writer, progress, length)
	if err != nil {
		return n, fmt.Errorf("%s 分片读取失败: %w", route.Name, err)
	}
	if n != length {
		return n, fmt.Errorf("%s 分片长度不足: %d/%d", route.Name, n, length)
	}
	return n, nil
}

func chunkTimeout(length int64, route Route) time.Duration {
	bps := route.BPS
	if bps <= 0 {
		bps = 64 << 10
	}
	// Allow three times the expected transfer time at the probed speed.
	// The 20s stall watchdog aborts genuinely dead routes much sooner.
	d := time.Duration(float64(length)/float64(bps)*3) * time.Second
	if d < 5*time.Minute {
		d = 5 * time.Minute
	}
	if d > 20*time.Minute {
		d = 20 * time.Minute
	}
	return d
}

func hasContentRange(cr string, start int64) bool {
	return strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", start))
}

func (m *Manager) finishSegmented(ctx context.Context, f *os.File, dl store.Download, part, statePath string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if expected := github.ParseDigest(dl.Digest); expected != "" {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != expected {
			_ = os.Remove(part)
			_ = os.Remove(statePath)
			return fmt.Errorf("sha256 校验失败: 期望 %s，实际 %s", expected, got)
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(part, dl.Path); err != nil {
		return err
	}
	_ = os.Remove(statePath)
	m.setProgress(dl.ID, dl.Size)
	return nil
}

type offsetWriter struct {
	f   *os.File
	off int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

type progressReader struct {
	r      io.Reader
	onRead func(int64)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 && p.onRead != nil {
		p.onRead(int64(n))
	}
	return n, err
}

type watchdogReader struct {
	r     io.Reader
	timer *time.Timer
}

func (w *watchdogReader) Read(buf []byte) (int, error) {
	n, err := w.r.Read(buf)
	if n > 0 {
		w.timer.Reset(stallTimeout)
	}
	return n, err
}
