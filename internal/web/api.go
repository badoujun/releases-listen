package web

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"time"

	"releases-listen/internal/store"
)

type releaseAssetView struct {
	Name    string   `json:"name"`
	Size    int64    `json:"size"`
	Digest  string   `json:"digest"`
	URL     string   `json:"url"`
	Matched []string `json:"matched"`
}

type releaseResponse struct {
	Owner     string             `json:"owner"`
	Name      string             `json:"name"`
	Tag       string             `json:"tag"`
	Published string             `json:"published"`
	Assets    []releaseAssetView `json:"assets"`
}

func (s *Server) apiSyncUpload(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的仓库 ID")
		return
	}
	queued, err := s.mgr.SyncRepoUpload(id)
	if err != nil {
		apiError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "queued": queued, "message": fmt.Sprintf("已开始上传 %d 个最新版本文件", queued),
	})
}

func (s *Server) apiCheck(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的仓库 ID")
		return
	}
	res := s.svc.CheckRepo(r.Context(), id)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  res.Status,
		"message": res.Message,
		"queued":  res.Queued,
		"skipped": res.Skipped,
	})
}

func (s *Server) apiRelease(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的仓库 ID")
		return
	}
	repo, err := s.st.Repo(id)
	if err != nil {
		apiError(w, http.StatusNotFound, "仓库不存在")
		return
	}
	settings, err := s.st.LoadSettings()
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	client := s.svc.APIClient(settings)
	rel, call, err := client.LatestRelease(r.Context(), repo.Owner, repo.Name)
	s.svc.RecordCall(id, call, err)
	if err != nil {
		apiError(w, http.StatusBadGateway, err.Error())
		return
	}
	rules, err := s.st.Rules(id)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := releaseResponse{
		Owner: repo.Owner,
		Name:  repo.Name,
		Tag:   rel.TagName,
	}
	if !rel.PublishedAt.IsZero() {
		resp.Published = rel.PublishedAt.In(time.Local).Format("2006-01-02 15:04")
	}
	for _, asset := range rel.Assets {
		view := releaseAssetView{
			Name:    asset.Name,
			Size:    asset.Size,
			URL:     asset.BrowserDownloadURL,
			Matched: []string{},
		}
		if h := asset.SHA256(); h != "" {
			view.Digest = "sha256:" + h
		}
		for _, rule := range rules {
			if ok, _ := path.Match(rule.Pattern, asset.Name); ok {
				label := rule.Label
				if label == "" {
					label = rule.Pattern
				}
				view.Matched = append(view.Matched, label)
			}
		}
		resp.Assets = append(resp.Assets, view)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) apiStartDownload(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的下载 ID")
		return
	}
	dl, err := s.st.Download(id)
	if err != nil {
		apiError(w, http.StatusNotFound, "下载记录不存在")
		return
	}
	switch dl.Status {
	case store.StatusDone:
		apiError(w, http.StatusConflict, "该文件已下载完成")
		return
	case store.StatusPaused:
		if err := s.mgr.Resume(id); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已继续下载"})
		return
	case store.StatusQueued, store.StatusDownloading, store.StatusVerifying:
		s.mgr.Enqueue(id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已在下载队列中"})
		return
	}
	if err := s.st.QueueDownload(id); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.mgr.Enqueue(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已加入下载队列"})
}

func (s *Server) apiPauseDownload(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的下载 ID")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.mgr.Pause(ctx, id); err != nil {
		apiError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已暂停，已下载部分保留"})
}

func (s *Server) apiRetryUpload(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的下载 ID")
		return
	}
	if err := s.mgr.RetryUpload(id); err != nil {
		apiError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已开始上传到 Cloudreve"})
}

func (s *Server) apiDeleteDownload(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的下载 ID")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.mgr.Delete(ctx, id); err != nil {
		apiError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已删除记录和本地文件"})
}

func (s *Server) apiReveal(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的下载 ID")
		return
	}
	dl, err := s.st.Download(id)
	if err != nil {
		apiError(w, http.StatusNotFound, "下载记录不存在")
		return
	}
	dir := filepath.Dir(dl.Path)
	if _, err := os.Stat(dir); err != nil {
		apiError(w, http.StatusNotFound, "目录不存在: "+dir)
		return
	}
	cmd := exec.Command("xdg-open", dir)
	if err := cmd.Start(); err != nil {
		apiError(w, http.StatusInternalServerError, "无法打开目录: "+err.Error())
		return
	}
	go cmd.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiSummary(w http.ResponseWriter, r *http.Request) {
	sum, err := s.st.Summary()
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

type activeDownload struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Bytes  int64  `json:"bytes"`
	Size   int64  `json:"size"`
	Speed  int64  `json:"speed"`
	Error  string `json:"error"`
}

func (s *Server) apiActiveDownloads(w http.ResponseWriter, r *http.Request) {
	list, _, err := s.st.Downloads(store.DownloadFilter{Status: "active", Limit: 200})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	progress := s.mgr.Progress()
	speeds := s.mgr.Speed()
	out := make([]activeDownload, 0, len(list))
	for _, dl := range list {
		bytes := dl.Bytes
		if p, ok := progress[dl.ID]; ok && p > bytes {
			bytes = p
		}
		out = append(out, activeDownload{
			ID: dl.ID, Status: dl.Status, Bytes: bytes, Size: dl.Size,
			Speed: speeds[dl.ID], Error: dl.Error,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"downloads": out})
}

func (s *Server) apiTestConnection(w http.ResponseWriter, r *http.Request) {
	settings, err := s.st.LoadSettings()
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	client := s.svc.APIClient(settings)
	call, err := client.RateLimit(r.Context())
	s.svc.RecordCall(0, call, err)
	resp := map[string]any{
		"ok":             err == nil,
		"status":         call.Status,
		"duration_ms":    call.Duration.Milliseconds(),
		"rate_remaining": call.RateRemaining,
		"channel":        call.Channel,
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

type rulesView struct {
	Repo  store.Repo
	Rules []store.Rule
}

func (s *Server) renderRules(w http.ResponseWriter, repoID int64) {
	repo, err := s.st.Repo(repoID)
	if err != nil {
		apiError(w, http.StatusNotFound, "仓库不存在")
		return
	}
	rules, err := s.st.Rules(repoID)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.rulesTpl.ExecuteTemplate(w, "rules", rulesView{Repo: repo, Rules: rules}); err != nil {
		s.log.Error("render rules partial", "repo_id", repoID, "err", err)
	}
}

func (s *Server) apiRules(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的仓库 ID")
		return
	}
	s.renderRules(w, id)
}

func (s *Server) apiAddRule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的仓库 ID")
		return
	}
	if _, err := s.st.AddRule(id, r.FormValue("label"), r.FormValue("platform"), r.FormValue("pattern")); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.renderRules(w, id)
}

func (s *Server) apiDeleteRule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, "无效的规则 ID")
		return
	}
	rule, err := s.st.Rule(id)
	if err != nil {
		apiError(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err := s.st.DeleteRule(id); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.renderRules(w, rule.RepoID)
}
