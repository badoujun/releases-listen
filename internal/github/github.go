// Package github implements the subset of the GitHub REST API this app needs
// plus a multi-channel client that falls back to domestic mirrors.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"releases-listen/internal/store"
)

// Asset is a release asset.
type Asset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
	BrowserDownloadURL string `json:"browser_download_url"`
	ContentType        string `json:"content_type"`
}

// SHA256 returns the lowercase hex digest when GitHub reports one.
func (a Asset) SHA256() string { return ParseDigest(a.Digest) }

// ParseDigest normalizes "sha256:<hex>" (or a bare hex digest) to hex.
func ParseDigest(digest string) string {
	d := strings.ToLower(strings.TrimSpace(digest))
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) != 64 {
		return ""
	}
	for _, r := range d {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	return d
}

// Release is a GitHub release.
type Release struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	PublishedAt time.Time `json:"published_at"`
	Prerelease  bool      `json:"prerelease"`
	Draft       bool      `json:"draft"`
	HTMLURL     string    `json:"html_url"`
	Assets      []Asset   `json:"assets"`
}

// Call describes one API request for the call log.
type Call struct {
	Method        string
	URL           string
	Status        int
	Duration      time.Duration
	RateRemaining int
	Channel       string
	ChannelBase   string
	Err           error
}

const (
	apiAttemptTimeout = 12 * time.Second
	apiStagger        = 350 * time.Millisecond
)

type apiChannel struct {
	Name string
	Base string
}

// Client calls the GitHub REST API, racing direct access with domestic API
// mirrors when enabled.
type Client struct {
	settings store.Settings
	http     *http.Client
	channels []apiChannel
}

// NewClient builds an API client. The optional preferred channel base is
// tried first when it is still part of the current channel set.
func NewClient(st store.Settings, preferred ...string) *Client {
	channels := apiChannels(st)
	if len(preferred) > 0 && preferred[0] != "" {
		for i, ch := range channels {
			if ch.Base == preferred[0] {
				if i > 0 {
					pick := channels[i]
					copy(channels[1:i+1], channels[0:i])
					channels[0] = pick
				}
				break
			}
		}
	}
	return &Client{
		settings: st,
		http: &http.Client{
			Transport: NewTransport(st),
			Timeout:   45 * time.Second,
		},
		channels: channels,
	}
}

func apiChannels(st store.Settings) []apiChannel {
	if st.APIBase != store.DefaultAPIBase {
		return []apiChannel{{Name: "自定义", Base: st.APIBase}}
	}
	list := []apiChannel{{Name: "直连", Base: st.APIBase}}
	// Never hand a token to public third-party proxies.
	if st.APIAccel && st.Token == "" {
		list = append(list,
			apiChannel{Name: "gh-proxy.org", Base: "https://gh-proxy.org/" + st.APIBase},
			apiChannel{Name: "gh-proxy.com", Base: "https://gh-proxy.com/" + st.APIBase},
			apiChannel{Name: "ghproxy.net", Base: "https://ghproxy.net/" + st.APIBase},
		)
	}
	return list
}

// NewTransport builds an HTTP transport honoring the configured proxy (or
// HTTPS_PROXY when unset).
func NewTransport(st store.Settings) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if st.ProxyURL != "" {
		if u, err := url.Parse(st.ProxyURL); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	tr.ResponseHeaderTimeout = 60 * time.Second
	tr.TLSHandshakeTimeout = 20 * time.Second
	tr.IdleConnTimeout = 90 * time.Second
	return tr
}

// NewDownloadClient returns a client without an overall timeout; callers
// bound each transfer with a context.
func NewDownloadClient(st store.Settings) *http.Client {
	return &http.Client{Transport: NewTransport(st)}
}

type attemptResult struct {
	body  []byte
	call  Call
	err   error
	fatal bool
}

// do races all API channels (staggered) and returns the first valid JSON
// response. Fatal client errors (401/404) stop the race immediately.
func (c *Client) do(ctx context.Context, path string) ([]byte, Call, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan attemptResult, len(c.channels))
	for i, ch := range c.channels {
		go func(i int, ch apiChannel) {
			if i > 0 {
				timer := time.NewTimer(apiStagger * time.Duration(i))
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					return
				}
			}
			body, call, err, fatal := c.try(ctx, ch, path)
			select {
			case results <- attemptResult{body: body, call: call, err: err, fatal: fatal}:
			case <-ctx.Done():
			}
		}(i, ch)
	}

	var lastCall Call
	var lastErr error
	for range c.channels {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return nil, lastCall, lastErr
			}
			return nil, lastCall, ctx.Err()
		case res := <-results:
			if res.call.URL != "" {
				lastCall = res.call
			}
			if res.err == nil {
				cancel()
				return res.body, res.call, nil
			}
			lastErr = res.err
			if res.fatal {
				cancel()
				return nil, lastCall, res.err
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("GitHub API 没有可用通道")
	}
	return nil, lastCall, lastErr
}

func (c *Client) try(ctx context.Context, ch apiChannel, path string) (body []byte, call Call, err error, fatal bool) {
	actx, cancel := context.WithTimeout(ctx, apiAttemptTimeout)
	defer cancel()

	u := ch.Base + path
	call = Call{Method: http.MethodGet, URL: u, Channel: ch.Name, ChannelBase: ch.Base, RateRemaining: -1}
	start := time.Now()
	defer func() { call.Duration = time.Since(start) }()

	req, err := http.NewRequestWithContext(actx, http.MethodGet, u, nil)
	if err != nil {
		call.Err = err
		return nil, call, err, false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "releases-listen")
	if c.settings.Token != "" && (ch.Name == "自定义" || ch.Base == c.settings.APIBase) {
		req.Header.Set("Authorization", "Bearer "+c.settings.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		call.Err = err
		return nil, call, err, false
	}
	defer resp.Body.Close()
	call.Status = resp.StatusCode
	if v := resp.Header.Get("X-RateLimit-Remaining"); v != "" {
		if n, convErr := strconv.Atoi(v); convErr == nil {
			call.RateRemaining = n
		}
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		call.Err = err
		return nil, call, fmt.Errorf("读取响应失败: %w", err), false
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		var apiErr struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &apiErr) == nil && apiErr.Message != "" {
			msg = apiErr.Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		err = fmt.Errorf("GitHub API %d: %s", resp.StatusCode, msg)
		call.Err = err
		// 401/404 from the direct/custom endpoint is definitive. A public
		// mirror's 4xx (rate limit, proxy glitch) must not cancel the race.
		fatal = (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound) &&
			ch.Base == c.settings.APIBase
		return nil, call, err, fatal
	}
	if !json.Valid(body) {
		err = errors.New("通道返回内容不是 JSON")
		call.Err = err
		return nil, call, err, false
	}
	return body, call, nil, false
}

// LatestRelease fetches /repos/{owner}/{repo}/releases/latest.
func (c *Client) LatestRelease(ctx context.Context, owner, repo string) (*Release, Call, error) {
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/releases/latest"
	body, call, err := c.do(ctx, path)
	if err != nil {
		return nil, call, err
	}
	var rel Release
	if err := json.Unmarshal(body, &rel); err != nil {
		call.Err = err
		return nil, call, fmt.Errorf("解析 release JSON 失败: %w", err)
	}
	if rel.TagName == "" {
		call.Err = errors.New("release 缺少 tag_name")
		return nil, call, call.Err
	}
	return &rel, call, nil
}

// RateLimit checks connectivity and authentication.
func (c *Client) RateLimit(ctx context.Context) (Call, error) {
	body, call, err := c.do(ctx, "/rate_limit")
	if err != nil {
		return call, err
	}
	var payload struct {
		Resources struct {
			Core struct {
				Limit     int `json:"limit"`
				Remaining int `json:"remaining"`
			} `json:"core"`
		} `json:"resources"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Resources.Core.Limit > 0 {
		call.RateRemaining = payload.Resources.Core.Remaining
	}
	return call, nil
}
