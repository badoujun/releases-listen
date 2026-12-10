// Package cloudreve uploads downloaded release assets to a Cloudreve v4
// instance over its REST API.
package cloudreve

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apiPrefix       = "/api/v4"
	defaultTimeout  = 3 * time.Hour
	maxResponseSize = 1 << 20
)

// CodeObjectExist is Cloudreve's error code for an existing target file.
const CodeObjectExist = 40004

// Config describes one Cloudreve target.
type Config struct {
	BaseURL  string
	Email    string
	Password string
	Path     string // target directory relative to cloudreve://my, without slashes
}

// APIError is a non-zero Cloudreve response code.
type APIError struct {
	Code int
	Msg  string
}

func (e *APIError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("Cloudreve 返回错误码 %d", e.Code)
	}
	return fmt.Sprintf("Cloudreve 返回错误码 %d: %s", e.Code, e.Msg)
}

// Client talks to one Cloudreve instance. It logs in lazily and reuses the
// access token for the lifetime of the client.
type Client struct {
	cfg  Config
	http *http.Client

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time
}

// New creates a client. BaseURL must include the scheme and host.
func New(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.Email = strings.TrimSpace(cfg.Email)
	cfg.Path = strings.Trim(strings.TrimSpace(cfg.Path), "/")
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: defaultTimeout},
	}
}

// FileURI joins the configured directory and a file name into a Cloudreve
// URI. Each path segment is percent-encoded.
func (c *Client) FileURI(name string) string {
	uri := "cloudreve://my"
	if c.cfg.Path != "" {
		segments := strings.Split(c.cfg.Path, "/")
		for _, segment := range segments {
			uri += "/" + url.PathEscape(segment)
		}
	}
	return uri + "/" + url.PathEscape(filepath.Base(name))
}

// Upload sends localPath to Cloudreve under the configured directory. The
// remote file is replaced when it already exists.
func (c *Client) Upload(ctx context.Context, localPath, remoteName string) error {
	if c.cfg.BaseURL == "" {
		return errors.New("Cloudreve 地址为空")
	}
	if c.cfg.Email == "" || c.cfg.Password == "" {
		return errors.New("Cloudreve 账号或密码为空")
	}
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("打开待上传文件: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("读取待上传文件信息: %w", err)
	}
	if info.IsDir() {
		return errors.New("待上传路径是目录")
	}

	dir := "cloudreve://my"
	if c.cfg.Path != "" {
		for _, segment := range strings.Split(c.cfg.Path, "/") {
			dir += "/" + url.PathEscape(segment)
		}
		if err := c.ensureDir(ctx, dir); err != nil {
			return err
		}
	}

	uri := c.FileURI(remoteName)
	if info.Size() == 0 {
		return c.createEmptyFile(ctx, uri)
	}

	session, err := c.createSession(ctx, uri, info.Size(), "")
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == CodeObjectExist {
		// Overwrite an existing file with the same name. This happens for
		// repositories whose assets do not include the version in the name.
		session, err = c.createSession(ctx, uri, info.Size(), "version")
	}
	if err != nil {
		return err
	}
	if session.SessionID == "" {
		return errors.New("Cloudreve 未返回上传会话")
	}

	if session.StoragePolicy.Relay || session.StoragePolicy.Type == "local" {
		return c.uploadLocal(ctx, f, info.Size(), session)
	}
	switch session.StoragePolicy.Type {
	case "s3", "ks3":
		return c.uploadS3(ctx, f, info.Size(), session)
	default:
		return fmt.Errorf("Cloudreve 存储策略 %q 暂不支持自动上传（仅支持 local/relay、s3、ks3）",
			session.StoragePolicy.Type)
	}
}

type uploadSession struct {
	SessionID      string        `json:"session_id"`
	ChunkSize      int64         `json:"chunk_size"`
	Expires        int64         `json:"expires"`
	UploadURLs     []string      `json:"upload_urls"`
	CompleteURL    string        `json:"completeURL"`
	CallbackSecret string        `json:"callback_secret"`
	StoragePolicy  storagePolicy `json:"storage_policy"`
	URI            string        `json:"uri"`
}

type storagePolicy struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Relay bool   `json:"relay"`
}

func (c *Client) ensureDir(ctx context.Context, uri string) error {
	return c.call(ctx, http.MethodPost, "/file/create", map[string]any{
		"type":            "folder",
		"uri":             uri,
		"err_on_conflict": false,
	}, nil)
}

func (c *Client) createEmptyFile(ctx context.Context, uri string) error {
	return c.call(ctx, http.MethodPost, "/file/create", map[string]any{
		"type":            "file",
		"uri":             uri,
		"err_on_conflict": false,
	}, nil)
}

func (c *Client) createSession(ctx context.Context, uri string, size int64, entityType string) (uploadSession, error) {
	payload := map[string]any{
		"uri":           uri,
		"size":          size,
		"last_modified": time.Now().UnixMilli(),
	}
	if entityType != "" {
		payload["entity_type"] = entityType
	}
	var session uploadSession
	err := c.call(ctx, http.MethodPut, "/file/upload", payload, &session)
	return session, err
}

func (c *Client) uploadLocal(ctx context.Context, f *os.File, size int64, session uploadSession) error {
	chunkSize := session.ChunkSize
	if chunkSize <= 0 {
		chunkSize = size
	}
	for index, offset := int64(0), int64(0); offset < size; index, offset = index+1, offset+chunkSize {
		length := min(chunkSize, size-offset)
		path := "/file/upload/" + url.PathEscape(session.SessionID) + "/" + strconv.FormatInt(index, 10)
		err := c.callStream(ctx, http.MethodPost, path, "application/octet-stream",
			func() (io.Reader, int64, error) {
				return io.NewSectionReader(f, offset, length), length, nil
			}, nil)
		if err != nil {
			return fmt.Errorf("上传分片 %d: %w", index, err)
		}
	}
	return nil
}

type s3Part struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartUpload struct {
	XMLName xml.Name `xml:"CompleteMultipartUpload"`
	Parts   []s3Part `xml:"Part"`
}

func (c *Client) uploadS3(ctx context.Context, f *os.File, size int64, session uploadSession) error {
	chunkSize := session.ChunkSize
	if chunkSize <= 0 {
		chunkSize = size
	}
	var parts []s3Part
	for index, offset := int64(0), int64(0); offset < size; index, offset = index+1, offset+chunkSize {
		if int(index) >= len(session.UploadURLs) {
			return fmt.Errorf("Cloudreve 返回的分片上传地址不足（需要第 %d 个）", index)
		}
		length := min(chunkSize, size-offset)
		etag, err := c.uploadS3Part(ctx, session.UploadURLs[index], f, offset, length,
			session.StoragePolicy.Type == "ks3")
		if err != nil {
			return fmt.Errorf("上传分片 %d: %w", index, err)
		}
		parts = append(parts, s3Part{PartNumber: int(index) + 1, ETag: etag})
	}

	body, err := xml.Marshal(completeMultipartUpload{Parts: parts})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, session.CompleteURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	if session.StoragePolicy.Type == "ks3" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("完成 S3 分片上传: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("完成 S3 分片上传: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}

	return c.call(ctx, http.MethodGet,
		"/callback/"+session.StoragePolicy.Type+"/"+url.PathEscape(session.SessionID)+"/"+
			url.PathEscape(session.CallbackSecret), nil, nil)
}

func (c *Client) uploadS3Part(ctx context.Context, rawURL string, f *os.File, offset, length int64, ks3 bool) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, io.NewSectionReader(f, offset, length))
	if err != nil {
		return "", err
	}
	req.ContentLength = length
	if ks3 {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", errors.New("S3 响应缺少 ETag")
	}
	return etag, nil
}

type envelope struct {
	Code  int             `json:"code"`
	Msg   string          `json:"msg"`
	Error string          `json:"error"`
	Data  json.RawMessage `json:"data"`
}

func (c *Client) call(ctx context.Context, method, apiPath string, payload any, out any) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	return c.do(ctx, method, c.cfg.BaseURL+apiPrefix+apiPath, "application/json",
		func() (io.Reader, int64, error) {
			return bytes.NewReader(body), int64(len(body)), nil
		}, out)
}

func (c *Client) callStream(ctx context.Context, method, apiPath, contentType string,
	body func() (io.Reader, int64, error), out any) error {
	return c.do(ctx, method, c.cfg.BaseURL+apiPrefix+apiPath, contentType, body, out)
}

func (c *Client) do(ctx context.Context, method, rawURL, contentType string,
	body func() (io.Reader, int64, error), out any) error {
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.accessToken(ctx)
		if err != nil {
			return err
		}
		reader, size, err := body()
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
		if err != nil {
			return err
		}
		req.ContentLength = size
		if size > 0 {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Accept", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		var env envelope
		if len(data) > 0 {
			_ = json.Unmarshal(data, &env)
		}
		if resp.StatusCode == http.StatusUnauthorized || env.Code == 401 || env.Code == 40020 {
			c.clearToken()
			if attempt == 0 {
				continue
			}
			return &APIError{Code: env.Code, Msg: "登录状态失效"}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("Cloudreve HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
		}
		if env.Code != 0 {
			return &APIError{Code: env.Code, Msg: env.Msg}
		}
		if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
			if err := json.Unmarshal(env.Data, out); err != nil {
				return fmt.Errorf("解析 Cloudreve 响应: %w", err)
			}
		}
		return nil
	}
	return errors.New("Cloudreve 认证失败")
}

func (c *Client) clearToken() {
	c.mu.Lock()
	c.token = ""
	c.tokenExpiry = time.Time{}
	c.mu.Unlock()
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExpiry) {
		return c.token, nil
	}
	return c.loginLocked(ctx)
}

type loginResponse struct {
	Token struct {
		AccessToken   string `json:"access_token"`
		AccessExpires string `json:"access_expires"`
	} `json:"token"`
}

func (c *Client) loginLocked(ctx context.Context) (string, error) {
	payload, err := json.Marshal(map[string]string{
		"email":    c.cfg.Email,
		"password": c.cfg.Password,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.cfg.BaseURL+apiPrefix+"/session/token", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("Cloudreve 登录: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return "", err
	}
	var env struct {
		envelope
		Data loginResponse `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return "", fmt.Errorf("Cloudreve 登录响应: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Cloudreve 登录 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if env.Code != 0 {
		return "", &APIError{Code: env.Code, Msg: env.Msg}
	}
	if env.Data.Token.AccessToken == "" {
		return "", errors.New("Cloudreve 登录未返回 AccessToken")
	}
	expiry := time.Now().Add(30 * time.Minute)
	if t, err := time.Parse(time.RFC3339Nano, env.Data.Token.AccessExpires); err == nil {
		expiry = t
	}
	c.token = env.Data.Token.AccessToken
	c.tokenExpiry = expiry.Add(-time.Minute)
	return c.token, nil
}
