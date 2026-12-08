package web

import (
	"net"
	"net/http"
	"strings"
	"time"

	"releases-listen/internal/auth"
)

const sessionCookieName = "rl_session"

type loginView struct {
	Error string
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && s.auth.ValidSession(c.Value) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view := loginView{}
	switch r.URL.Query().Get("err") {
	case "1":
		view.Error = "密码错误，请重试"
	case "locked":
		view.Error = "尝试次数过多，请稍后再试"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.loginTpl.ExecuteTemplate(w, "login", view); err != nil {
		s.log.Error("render login page", "err", err)
	}
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.auth.AllowAttempt(ip) {
		http.Redirect(w, r, "/login?err=locked", http.StatusSeeOther)
		return
	}
	if !s.auth.CheckPassword(r.FormValue("password")) {
		s.auth.RecordFailure(ip)
		time.Sleep(300 * time.Millisecond)
		http.Redirect(w, r, "/login?err=1", http.StatusSeeOther)
		return
	}
	s.auth.ClearFailures(ip)
	token := s.auth.NewSession()
	if token == "" {
		http.Error(w, "无法创建会话", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(auth.SessionTTL.Seconds()),
		Expires:  time.Now().Add(auth.SessionTTL),
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		s.auth.DropSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/login" || strings.HasPrefix(path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(sessionCookieName); err == nil && s.auth.ValidSession(c.Value) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(path, "/api/") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "请先登录"})
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
