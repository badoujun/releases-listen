package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"releases-listen/internal/store"
)

const (
	listPageSize  = 50
	callsPageSize = 100
)

type repoRow struct {
	Repo      store.Repo
	RuleCount int
}

type dashboardView struct {
	pageBase
	Repos    []repoRow
	Summary  store.Summary
	Interval string
}

type repoPageView struct {
	pageBase
	Repo     store.Repo
	Rules    []store.Rule
	Recent   []store.Download
	Progress map[int64]int64
}

type downloadsView struct {
	pageBase
	Downloads    []store.Download
	Total        int
	Page, Pages  int
	PrevURL      string
	NextURL      string
	HasPrev      bool
	HasNext      bool
	Repos        []store.Repo
	FilterRepo   int64
	FilterStatus string
	Statuses     []string
	Progress     map[int64]int64
	Speeds       map[int64]int64
}

type callsView struct {
	pageBase
	Calls       []store.APICall
	Total       int
	Page, Pages int
	PrevURL     string
	NextURL     string
	HasPrev     bool
	HasNext     bool
	Repos       []store.Repo
	FilterRepo  int64
}

type settingsView struct {
	pageBase
	Settings        store.Settings
	IntervalMinutes int
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	repos, err := s.st.Repos()
	if err != nil {
		http.Error(w, "读取仓库失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	counts, err := s.st.RuleCounts()
	if err != nil {
		http.Error(w, "读取规则失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	summary, err := s.st.Summary()
	if err != nil {
		http.Error(w, "读取统计失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	settings, err := s.st.LoadSettings()
	if err != nil {
		http.Error(w, "读取设置失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	view := dashboardView{
		pageBase: s.baseData(r, "dashboard", "概览"),
		Summary:  summary,
		Interval: formatInterval(settings.Interval),
	}
	for _, repo := range repos {
		view.Repos = append(view.Repos, repoRow{Repo: repo, RuleCount: counts[repo.ID]})
	}
	s.render(w, r, "dashboard", view)
}

func (s *Server) repoPage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "无效的仓库 ID", http.StatusBadRequest)
		return
	}
	repo, err := s.st.Repo(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rules, err := s.st.Rules(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	recent, err := s.st.RecentDownloads(id, 15)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	progress := s.mgr.Progress()
	mergeProgress(recent, progress)
	s.render(w, r, "repo", repoPageView{
		pageBase: s.baseData(r, "dashboard", repo.Owner+"/"+repo.Name),
		Repo:     repo,
		Rules:    rules,
		Recent:   recent,
		Progress: progress,
	})
}

func (s *Server) downloadsPage(w http.ResponseWriter, r *http.Request) {
	repoID, _ := strconv.ParseInt(r.URL.Query().Get("repo"), 10, 64)
	status := r.URL.Query().Get("status")
	switch status {
	case "", store.StatusAvailable, store.StatusQueued, store.StatusDownloading,
		store.StatusVerifying, store.StatusPaused, store.StatusDone, store.StatusFailed:
	default:
		status = ""
	}
	page := queryPage(r)
	filter := store.DownloadFilter{RepoID: repoID, Status: status, Limit: listPageSize, Offset: (page - 1) * listPageSize}
	list, total, err := s.st.Downloads(filter)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	pages := pageCount(total, listPageSize)
	if page > pages {
		page = pages
		filter.Offset = (page - 1) * listPageSize
		if list, total, err = s.st.Downloads(filter); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	progress := s.mgr.Progress()
	mergeProgress(list, progress)
	repos, _ := s.st.Repos()

	view := downloadsView{
		pageBase:     s.baseData(r, "downloads", "下载记录"),
		Downloads:    list,
		Total:        total,
		Page:         page,
		Pages:        pages,
		Repos:        repos,
		FilterRepo:   repoID,
		FilterStatus: status,
		Statuses: []string{store.StatusAvailable, store.StatusQueued, store.StatusDownloading,
			store.StatusVerifying, store.StatusPaused, store.StatusDone, store.StatusFailed},
		Progress: progress,
		Speeds:   s.mgr.Speed(),
	}
	view.PrevURL = downloadPageURL(repoID, status, page-1)
	view.NextURL = downloadPageURL(repoID, status, page+1)
	view.HasPrev = page > 1
	view.HasNext = page < pages
	s.render(w, r, "downloads", view)
}

func (s *Server) callsPage(w http.ResponseWriter, r *http.Request) {
	repoID, _ := strconv.ParseInt(r.URL.Query().Get("repo"), 10, 64)
	page := queryPage(r)
	list, total, err := s.st.APICalls(repoID, callsPageSize, (page-1)*callsPageSize)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	pages := pageCount(total, callsPageSize)
	if page > pages {
		page = pages
		if list, total, err = s.st.APICalls(repoID, callsPageSize, (page-1)*callsPageSize); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	repos, _ := s.st.Repos()
	view := callsView{
		pageBase:   s.baseData(r, "calls", "调用记录"),
		Calls:      list,
		Total:      total,
		Page:       page,
		Pages:      pages,
		Repos:      repos,
		FilterRepo: repoID,
	}
	view.PrevURL = callsPageURL(repoID, page-1)
	view.NextURL = callsPageURL(repoID, page+1)
	view.HasPrev = page > 1
	view.HasNext = page < pages
	s.render(w, r, "calls", view)
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	settings, err := s.st.LoadSettings()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "settings", settingsView{
		pageBase:        s.baseData(r, "settings", "设置"),
		Settings:        settings,
		IntervalMinutes: int(settings.Interval.Minutes()),
	})
}

// ---------------------------------------------------------------------------
// form handlers

func (s *Server) addRepo(w http.ResponseWriter, r *http.Request) {
	owner, name, err := store.ParseRepoRef(r.FormValue("repo"))
	if err != nil {
		redirectMsg(w, r, "/", "err", err.Error())
		return
	}
	id, created, err := s.st.AddRepo(owner, name)
	if err != nil {
		redirectMsg(w, r, "/", "err", err.Error())
		return
	}
	msg := "已添加 " + owner + "/" + name
	if !created {
		msg = "仓库已在列表中"
	}
	if created {
		// Kick off the first check immediately; the logic is idempotent.
		go func(id int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			s.svc.CheckRepo(ctx, id)
		}(id)
	}
	redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "msg", msg)
}

func (s *Server) updateRepo(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "无效的仓库 ID", http.StatusBadRequest)
		return
	}
	enabled := r.FormValue("enabled") != ""
	auto := r.FormValue("auto_download") != ""
	if err := s.st.SetRepoOptions(id, enabled, auto); err != nil {
		redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "err", err.Error())
		return
	}
	redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "msg", "仓库设置已保存")
}

func (s *Server) updateRepoCloudreve(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "无效的仓库 ID", http.StatusBadRequest)
		return
	}
	cr := store.CloudreveConfig{
		URL:        r.FormValue("cloudreve_url"),
		Email:      r.FormValue("cloudreve_email"),
		Password:   r.FormValue("cloudreve_password"),
		Path:       r.FormValue("cloudreve_path"),
		AutoUpload: r.FormValue("cloudreve_auto_upload") != "",
	}
	if err := s.st.SetRepoCloudreve(id, cr); err != nil {
		redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "err", err.Error())
		return
	}
	redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "msg", "Cloudreve 上传设置已保存")
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "无效的仓库 ID", http.StatusBadRequest)
		return
	}
	repo, err := s.st.Repo(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.st.DeleteRepo(id); err != nil {
		redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "err", err.Error())
		return
	}
	redirectMsg(w, r, "/", "msg", "已删除 "+repo.Owner+"/"+repo.Name+"（磁盘文件保留）")
}

func (s *Server) addRule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "无效的仓库 ID", http.StatusBadRequest)
		return
	}
	_, err = s.st.AddRule(id, r.FormValue("label"), r.FormValue("platform"), r.FormValue("pattern"))
	if err != nil {
		redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "err", err.Error())
		return
	}
	redirectMsg(w, r, fmt.Sprintf("/repos/%d", id), "msg", "规则已添加，下次检查生效")
}

func (s *Server) deleteRule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "无效的规则 ID", http.StatusBadRequest)
		return
	}
	rule, err := s.st.Rule(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.st.DeleteRule(id); err != nil {
		redirectMsg(w, r, fmt.Sprintf("/repos/%d", rule.RepoID), "err", err.Error())
		return
	}
	redirectMsg(w, r, fmt.Sprintf("/repos/%d", rule.RepoID), "msg", "规则已删除")
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	minutes, err := strconv.Atoi(r.FormValue("interval_minutes"))
	if err != nil {
		redirectMsg(w, r, "/settings", "err", "检查间隔必须是整数分钟")
		return
	}
	concurrency, err := strconv.Atoi(r.FormValue("concurrency"))
	if err != nil {
		redirectMsg(w, r, "/settings", "err", "并发数必须是整数")
		return
	}
	threads, err := strconv.Atoi(r.FormValue("threads"))
	if err != nil {
		redirectMsg(w, r, "/settings", "err", "分片线程数必须是整数")
		return
	}
	st := store.Settings{
		Interval:     time.Duration(minutes) * time.Minute,
		ProxyURL:     r.FormValue("proxy_url"),
		APIBase:      r.FormValue("api_base"),
		APIAccel:     r.FormValue("api_accel") != "",
		Token:        r.FormValue("token"),
		DownloadDir:  r.FormValue("download_dir"),
		Concurrency:  concurrency,
		AccelEnabled: r.FormValue("accel_enabled") != "",
		Threads:      threads,
		CustomRoutes: r.FormValue("custom_routes"),
	}
	if err := s.st.SaveSettings(st); err != nil {
		redirectMsg(w, r, "/settings", "err", err.Error())
		return
	}
	if saved, err := s.st.LoadSettings(); err == nil {
		s.mgr.SetLimit(saved.Concurrency)
	}
	s.mgr.ClearRouteCache()
	redirectMsg(w, r, "/settings", "msg", "设置已保存，立即生效")
}

// ---------------------------------------------------------------------------
// helpers

func formatInterval(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%d 小时", int(d.Hours()))
	}
	return fmt.Sprintf("%d 分钟", int(d.Minutes()))
}

func queryPage(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

func pageCount(total, size int) int {
	if total <= 0 {
		return 1
	}
	pages := (total + size - 1) / size
	if pages < 1 {
		return 1
	}
	return pages
}

func mergeProgress(list []store.Download, progress map[int64]int64) {
	for i := range list {
		if p, ok := progress[list[i].ID]; ok && p > list[i].Bytes {
			list[i].Bytes = p
		}
	}
}

func downloadPageURL(repoID int64, status string, page int) string {
	q := url.Values{}
	if repoID > 0 {
		q.Set("repo", strconv.FormatInt(repoID, 10))
	}
	if status != "" {
		q.Set("status", status)
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if len(q) == 0 {
		return "/downloads"
	}
	return "/downloads?" + q.Encode()
}

func callsPageURL(repoID int64, page int) string {
	q := url.Values{}
	if repoID > 0 {
		q.Set("repo", strconv.FormatInt(repoID, 10))
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if len(q) == 0 {
		return "/calls"
	}
	return "/calls?" + q.Encode()
}
