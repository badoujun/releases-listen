// Package web serves the management UI and JSON API.
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"releases-listen/internal/auth"
	"releases-listen/internal/download"
	"releases-listen/internal/service"
	"releases-listen/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Server holds the HTTP layer.
type Server struct {
	st       *store.Store
	svc      *service.Service
	mgr      *download.Manager
	auth     *auth.Manager
	log      *slog.Logger
	pages    map[string]*template.Template
	rulesTpl *template.Template
	loginTpl *template.Template
}

// New parses embedded templates and returns a server.
func New(st *store.Store, svc *service.Service, mgr *download.Manager, authMgr *auth.Manager, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{st: st, svc: svc, mgr: mgr, auth: authMgr, log: log, pages: map[string]*template.Template{}}
	funcs := templateFuncs()
	for _, page := range []string{"dashboard", "repo", "downloads", "calls", "settings"} {
		files := []string{"templates/layout.html", "templates/" + page + ".html"}
		if page == "repo" {
			files = append(files, "templates/rules.html")
		}
		t, err := template.New("layout").Funcs(funcs).ParseFS(assets, files...)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", page, err)
		}
		s.pages[page] = t
	}
	rulesTpl, err := template.New("rules").Funcs(funcs).ParseFS(assets, "templates/rules.html")
	if err != nil {
		return nil, fmt.Errorf("parse rules template: %w", err)
	}
	s.rulesTpl = rulesTpl
	loginTpl, err := template.New("login").Funcs(funcs).ParseFS(assets, "templates/login.html")
	if err != nil {
		return nil, fmt.Errorf("parse login template: %w", err)
	}
	s.loginTpl = loginTpl
	return s, nil
}

// Handler builds the router with middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("POST /logout", s.logout)

	mux.HandleFunc("GET /", s.dashboard)
	mux.HandleFunc("GET /repos/{id}", s.repoPage)
	mux.HandleFunc("GET /downloads", s.downloadsPage)
	mux.HandleFunc("GET /calls", s.callsPage)
	mux.HandleFunc("GET /settings", s.settingsPage)

	mux.HandleFunc("POST /repos", s.addRepo)
	mux.HandleFunc("POST /repos/{id}/update", s.updateRepo)
	mux.HandleFunc("POST /repos/{id}/cloudreve", s.updateRepoCloudreve)
	mux.HandleFunc("POST /repos/{id}/delete", s.deleteRepo)
	mux.HandleFunc("POST /repos/{id}/rules", s.addRule)
	mux.HandleFunc("POST /rules/{id}/delete", s.deleteRule)
	mux.HandleFunc("POST /settings", s.saveSettings)

	mux.HandleFunc("GET /api/summary", s.apiSummary)
	mux.HandleFunc("GET /api/downloads/active", s.apiActiveDownloads)
	mux.HandleFunc("GET /api/repos/{id}/release", s.apiRelease)
	mux.HandleFunc("GET /api/repos/{id}/rules", s.apiRules)
	mux.HandleFunc("POST /api/repos/{id}/rules", s.apiAddRule)
	mux.HandleFunc("POST /api/rules/{id}/delete", s.apiDeleteRule)
	mux.HandleFunc("POST /api/repos/{id}/check", s.apiCheck)
	mux.HandleFunc("POST /api/repos/{id}/upload", s.apiSyncUpload)
	mux.HandleFunc("POST /api/downloads/{id}/start", s.apiStartDownload)
	mux.HandleFunc("POST /api/downloads/{id}/pause", s.apiPauseDownload)
	mux.HandleFunc("POST /api/downloads/{id}/upload", s.apiRetryUpload)
	mux.HandleFunc("POST /api/downloads/{id}/delete", s.apiDeleteDownload)
	mux.HandleFunc("POST /api/downloads/{id}/reveal", s.apiReveal)
	mux.HandleFunc("POST /api/test-connection", s.apiTestConnection)

	return s.middleware(s.authMiddleware(mux))
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic serving request", "path", r.URL.Path, "panic", rec)
				http.Error(sw, "internal server error", http.StatusInternalServerError)
			}
			if !strings.HasPrefix(r.URL.Path, "/static/") {
				s.log.Info("request", "method", r.Method, "path", r.URL.Path,
					"status", sw.status, "duration", time.Since(start).Round(time.Millisecond))
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"humanBytes": humanBytes,
		"localTime":  localTime,
		"timeAgo":    timeAgo,
		"statusText": statusText,
		"statusClass": func(status string) string {
			return statusClass(status)
		},
		"pct":  pct,
		"add":  func(a, b int) int { return a + b },
		"sub":  func(a, b int) int { return a - b },
		"trim": func(s string, n int) string { return truncate(s, n) },
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func localTime(v any) string {
	t, ok := asTime(v)
	if !ok {
		return "—"
	}
	return t.In(time.Local).Format("2006-01-02 15:04")
}

func timeAgo(v any) string {
	t, ok := asTime(v)
	if !ok {
		return "从未"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
}

func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case *time.Time:
		if t == nil {
			return time.Time{}, false
		}
		return *t, true
	}
	return time.Time{}, false
}

func statusText(status string) string {
	switch status {
	case "ok":
		return "正常"
	case "waiting":
		return "等待资产"
	case "error":
		return "错误"
	case "busy":
		return "检查中"
	case "off":
		return "已停用"
	case "queued":
		return "排队中"
	case "downloading":
		return "下载中"
	case "verifying":
		return "校验中"
	case "paused":
		return "已暂停"
	case "done":
		return "完成"
	case "failed":
		return "失败"
	case "available":
		return "待下载"
	case "uploading":
		return "上传中"
	case "uploaded":
		return "已上传"
	case "upload_failed":
		return "上传失败"
	case "":
		return "待检查"
	}
	return status
}

func statusClass(status string) string {
	switch status {
	case "ok", "done", "uploaded":
		return "ok"
	case "error", "failed", "upload_failed":
		return "bad"
	case "waiting", "available", "paused":
		return "warn"
	case "downloading", "verifying", "busy", "uploading":
		return "info"
	default:
		return "muted"
	}
}

func pct(bytes, size int64) int {
	if size <= 0 {
		return 0
	}
	p := int(bytes * 100 / size)
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, data any) {
	t, ok := s.pages[page]
	if !ok {
		http.Error(w, "unknown page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		s.log.Error("render template", "page", page, "err", err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		_ = err
	}
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func pathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (s *Server) baseData(r *http.Request, page, title string) pageBase {
	q := r.URL.Query()
	return pageBase{
		Nav:   page,
		Title: title,
		Flash: q.Get("msg"),
		Error: q.Get("err"),
	}
}

func redirectMsg(w http.ResponseWriter, r *http.Request, path, key, msg string) {
	q := url.Values{}
	q.Set(key, msg)
	http.Redirect(w, r, path+"?"+q.Encode(), http.StatusSeeOther)
}

// pageBase is embedded in every page view.
type pageBase struct {
	Nav   string
	Title string
	Flash string
	Error string
}
