package download

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"releases-listen/internal/store"
)

const (
	probeCacheTTL    = 5 * time.Minute
	probeConcurrency = 8
	probeBytes       = 256 << 10
	probeTimeout     = 5 * time.Second
	probeTotal       = 15 * time.Second
)

// Route is one GitHub download accelerator prefix. An empty Prefix is direct.
type Route struct {
	Name    string
	Prefix  string
	BPS     int64
	RangeOK bool
	Err     string
}

// builtinRoutes mirrors the public route pool used by
// ziyuanhuishequ/release-downloader. Prefix concatenates the original URL.
var builtinRoutes = []Route{
	{Name: "直连", Prefix: ""},
	{Name: "gh-proxy.com", Prefix: "https://gh-proxy.com/"},
	{Name: "ghproxy.net", Prefix: "https://ghproxy.net/"},
	{Name: "ghfast.top", Prefix: "https://ghfast.top/"},
	{Name: "gh-proxy.org", Prefix: "https://gh-proxy.org/"},
	{Name: "moeyy", Prefix: "https://github.moeyy.xyz/"},
	{Name: "ghproxy.cc", Prefix: "https://ghproxy.cc/"},
	{Name: "gh.llkk.cc", Prefix: "https://gh.llkk.cc/"},
	{Name: "gitmirror", Prefix: "https://hub.gitmirror.com/"},
	{Name: "cors.isteed", Prefix: "https://cors.isteed.cc/"},
	{Name: "gh-proxy.net", Prefix: "https://gh-proxy.net/"},
	{Name: "ghproxy.cfd", Prefix: "https://ghproxy.cfd/"},
	{Name: "ghproxy.homeboyc", Prefix: "https://ghproxy.homeboyc.cn/"},
	{Name: "gh.xxooo.cf", Prefix: "https://gh.xxooo.cf/"},
	{Name: "gitproxy.click", Prefix: "https://gitproxy.click/"},
	{Name: "ghp.ci", Prefix: "https://ghp.ci/"},
	{Name: "ghfile.geek", Prefix: "https://ghfile.geekbang.fun/"},
	{Name: "gh.api.99988866", Prefix: "https://gh.api.99988866.xyz/"},
	{Name: "gh.ddlc.top", Prefix: "https://gh.ddlc.top/"},
	{Name: "ghproxy.markxu", Prefix: "https://ghproxy.markxu.icu/"},
}

// routesForSettings returns direct, user routes and the built-in pool in
// preference order. Acceleration disabled means direct only.
func routesForSettings(st store.Settings, pool []Route) []Route {
	routes := []Route{{Name: "直连", Prefix: ""}}
	seen := map[string]bool{"": true}
	add := func(r Route) {
		prefix := r.Prefix
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if seen[prefix] {
			return
		}
		u, err := url.Parse(prefix)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return
		}
		seen[prefix] = true
		if r.Name == "" {
			r.Name = u.Hostname()
		}
		r.Prefix = prefix
		routes = append(routes, r)
	}
	for _, line := range strings.Split(st.CustomRoutes, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		add(Route{Prefix: line})
	}
	if st.AccelEnabled {
		for _, r := range pool {
			if r.Prefix == "" {
				continue
			}
			add(r)
		}
	}
	return routes
}

// probeAll measures all routes concurrently and returns them fastest-first.
// Routes that support Range requests are ranked before single-stream-only ones.
func probeAll(ctx context.Context, client *http.Client, assetURL string, routes []Route) []Route {
	ctx, cancel := context.WithTimeout(ctx, probeTotal)
	defer cancel()

	out := make([]Route, len(routes))
	sem := make(chan struct{}, probeConcurrency)
	var wg sync.WaitGroup
	for i, route := range routes {
		wg.Add(1)
		go func(i int, route Route) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				out[i] = route
				return
			}
			defer func() { <-sem }()
			out[i] = probeRoute(ctx, client, assetURL, route)
		}(i, route)
	}
	wg.Wait()

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.RangeOK != b.RangeOK {
			return a.RangeOK
		}
		if (a.BPS > 0) != (b.BPS > 0) {
			return a.BPS > 0
		}
		return a.BPS > b.BPS
	})
	return out
}

func probeRoute(ctx context.Context, client *http.Client, assetURL string, route Route) Route {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pctx, http.MethodGet, route.Prefix+assetURL, nil)
	if err != nil {
		route.Err = err.Error()
		return route
	}
	req.Header.Set("User-Agent", "releases-listen")
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Range", "bytes=0-262143")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		route.Err = err.Error()
		return route
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		route.Err = resp.Status
		return route
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(ct, "text/html") {
		route.Err = "html"
		return route
	}
	buf := make([]byte, probeBytes)
	n, readErr := io.ReadFull(resp.Body, buf)
	if n == 0 {
		route.Err = "empty"
		if readErr != nil {
			route.Err = readErr.Error()
		}
		return route
	}
	trimmed := bytes.TrimSpace(buf[:n])
	if bytes.HasPrefix(trimmed, []byte("<!DOCTYPE")) || bytes.HasPrefix(trimmed, []byte("<html")) {
		route.Err = "html"
		return route
	}
	elapsed := time.Since(start).Seconds()
	if elapsed < 0.05 {
		elapsed = 0.05
	}
	route.BPS = int64(float64(n) / elapsed)
	route.RangeOK = resp.StatusCode == http.StatusPartialContent
	return route
}

func rangeCapable(routes []Route) []Route {
	var out []Route
	for _, r := range routes {
		if r.RangeOK && r.BPS > 0 {
			out = append(out, r)
		}
	}
	return out
}

// singleStreamURLs returns up to three probed candidates plus direct fallback.
func singleStreamURLs(routes []Route, assetURL string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range routes {
		if r.BPS <= 0 {
			continue
		}
		u := r.Prefix
		if seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, u+assetURL)
		if len(out) >= 3 {
			break
		}
	}
	if !seen[""] {
		out = append(out, assetURL)
	}
	return out
}

func routeSetKey(routes []Route) string {
	parts := make([]string, 0, len(routes))
	for _, r := range routes {
		parts = append(parts, r.Prefix)
	}
	return strings.Join(parts, "|")
}

func routeNames(routes []Route) string {
	names := make([]string, 0, len(routes))
	for _, r := range routes {
		names = append(names, r.Name)
	}
	return strings.Join(names, ",")
}
