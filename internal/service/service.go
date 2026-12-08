// Package service coordinates GitHub polling, asset matching and download
// queueing.
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"releases-listen/internal/download"
	"releases-listen/internal/github"
	"releases-listen/internal/store"
)

// Repository check states.
const (
	CheckOK      = "ok"
	CheckWaiting = "waiting" // a rule matches nothing yet (assets not uploaded)
	CheckError   = "error"
	CheckBusy    = "busy"
	CheckOff     = "off"
)

// Result reports the outcome of one repository check.
type Result struct {
	RepoID  int64
	Owner   string
	Name    string
	Status  string
	Message string
	Queued  int
	Skipped int
}

// Label is "owner/repo".
func (r Result) Label() string { return r.Owner + "/" + r.Name }

// Service runs checks and creates download rows.
type Service struct {
	st       *store.Store
	mgr      *download.Manager
	mu       sync.Mutex
	checking map[int64]bool

	apiMu        sync.Mutex
	preferredAPI string
}

// New creates the orchestration service.
func New(st *store.Store, mgr *download.Manager) *Service {
	return &Service{st: st, mgr: mgr, checking: map[int64]bool{}}
}

// CheckAll checks every enabled repository in parallel (bounded).
func (s *Service) CheckAll(ctx context.Context) []Result {
	repos, err := s.st.Repos()
	if err != nil {
		return []Result{{Status: CheckError, Message: err.Error()}}
	}
	results := make([]Result, len(repos))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, repo := range repos {
		if !repo.Enabled {
			results[i] = Result{RepoID: repo.ID, Owner: repo.Owner, Name: repo.Name, Status: CheckOff, Message: "已停用"}
			continue
		}
		wg.Add(1)
		go func(i int, id int64) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = s.CheckRepo(ctx, id)
		}(i, repo.ID)
	}
	wg.Wait()
	return results
}

// CheckRepo polls the latest release, applies the rules and queues downloads.
// Concurrent checks of the same repository collapse into a "busy" result.
func (s *Service) CheckRepo(ctx context.Context, id int64) Result {
	repo, err := s.st.Repo(id)
	if err != nil {
		return Result{RepoID: id, Status: CheckError, Message: "仓库不存在"}
	}
	res := Result{RepoID: id, Owner: repo.Owner, Name: repo.Name}
	if !repo.Enabled {
		res.Status = CheckOff
		res.Message = "已停用"
		return res
	}

	s.mu.Lock()
	if s.checking[id] {
		s.mu.Unlock()
		res.Status = CheckBusy
		res.Message = "正在检查"
		return res
	}
	s.checking[id] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.checking, id)
		s.mu.Unlock()
	}()

	settings, err := s.st.LoadSettings()
	if err != nil {
		msg := "读取设置失败: " + err.Error()
		_ = s.st.SetRepoCheckError(id, CheckError, msg, time.Now())
		res.Status, res.Message = CheckError, msg
		return res
	}
	client := s.APIClient(settings)
	rel, call, err := client.LatestRelease(ctx, repo.Owner, repo.Name)
	s.recordCall(id, call, err)
	if err != nil {
		msg := err.Error()
		_ = s.st.SetRepoCheckError(id, CheckError, msg, time.Now())
		res.Status, res.Message = CheckError, msg
		return res
	}

	rules, err := s.st.Rules(id)
	if err != nil {
		msg := "读取规则失败: " + err.Error()
		_ = s.st.SetRepoCheckResult(id, rel.TagName, &rel.PublishedAt, CheckError, msg, time.Now())
		res.Status, res.Message = CheckError, msg
		return res
	}
	if len(rules) == 0 {
		msg := "未配置资产规则"
		_ = s.st.SetRepoCheckResult(id, rel.TagName, &rel.PublishedAt, CheckError, msg, time.Now())
		res.Status, res.Message = CheckError, msg
		return res
	}

	matched, problems, ambiguous := matchRules(rules, rel.Assets)
	seen := map[int64]bool{}
	for _, m := range matched {
		if seen[m.asset.ID] {
			continue
		}
		seen[m.asset.ID] = true
		action, qerr := s.ensureDownload(repo, settings, rel, m.asset, m.rule.ID)
		if qerr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", m.asset.Name, qerr))
			ambiguous = true
			continue
		}
		switch action {
		case actionQueued:
			res.Queued++
		case actionSkipped, actionFailed:
			res.Skipped++
		}
	}

	status := CheckOK
	if len(problems) > 0 {
		status = CheckWaiting
		if ambiguous {
			status = CheckError
		}
	}
	msg := strings.Join(problems, "；")
	_ = s.st.SetRepoCheckResult(id, rel.TagName, &rel.PublishedAt, status, msg, time.Now())
	res.Status, res.Message = status, msg
	return res
}

type ruleMatch struct {
	rule  store.Rule
	asset github.Asset
}

func matchRules(rules []store.Rule, assets []github.Asset) (matches []ruleMatch, problems []string, ambiguous bool) {
	for _, rule := range rules {
		var hits []github.Asset
		for _, asset := range assets {
			ok, err := path.Match(rule.Pattern, asset.Name)
			if err != nil {
				problems = append(problems, fmt.Sprintf("规则 %q 无效: %v", rule.Pattern, err))
				ambiguous = true
				continue
			}
			if ok {
				hits = append(hits, asset)
			}
		}
		switch len(hits) {
		case 0:
			problems = append(problems, fmt.Sprintf("规则 %q 未匹配到资产", rule.Pattern))
		case 1:
			matches = append(matches, ruleMatch{rule: rule, asset: hits[0]})
		default:
			names := make([]string, 0, len(hits))
			for _, h := range hits {
				names = append(names, h.Name)
			}
			problems = append(problems, fmt.Sprintf("规则 %q 匹配到 %d 个资产（%s），请收紧模式",
				rule.Pattern, len(hits), strings.Join(names, ", ")))
			ambiguous = true
		}
	}
	return matches, problems, ambiguous
}

type action string

const (
	actionQueued  action = "queued"
	actionSkipped action = "skipped"
	actionFailed  action = "failed"
	actionActive  action = "active"
)

func (s *Service) ensureDownload(repo store.Repo, settings store.Settings, rel *github.Release,
	asset github.Asset, ruleID int64) (action, error) {

	if asset.BrowserDownloadURL == "" {
		return actionFailed, errors.New("资产没有下载地址")
	}
	digest := ""
	if h := asset.SHA256(); h != "" {
		digest = "sha256:" + h
	}
	dest := destPath(settings, repo, asset)
	active, err := s.st.ActiveAtPath(repo.ID, dest)
	if err != nil {
		return actionFailed, err
	}
	if active != nil {
		return actionActive, nil
	}

	existing, err := s.st.LatestDownload(repo.ID, asset.ID, digest)
	if err != nil {
		return actionFailed, err
	}
	if existing != nil {
		switch existing.Status {
		case store.StatusQueued, store.StatusDownloading, store.StatusVerifying:
			return actionActive, nil
		case store.StatusPaused:
			return actionSkipped, nil
		case store.StatusAvailable:
			if !repo.AutoDownload {
				return actionSkipped, nil
			}
			if err := s.st.QueueDownload(existing.ID); err != nil {
				return actionFailed, err
			}
			s.mgr.Enqueue(existing.ID)
			return actionQueued, nil
		case store.StatusDone:
			if fi, statErr := os.Stat(existing.Path); statErr == nil && fi.Size() == asset.Size && asset.Size > 0 {
				return actionSkipped, nil
			}
			// File vanished or was truncated: fall through and download again.
		case store.StatusFailed:
			return actionFailed, nil
		}
	}

	status := store.StatusQueued
	if !repo.AutoDownload {
		status = store.StatusAvailable
	}
	row := &store.Download{
		RepoID:    repo.ID,
		RuleID:    ruleID,
		Tag:       rel.TagName,
		AssetID:   asset.ID,
		AssetName: asset.Name,
		Size:      asset.Size,
		Digest:    digest,
		URL:       asset.BrowserDownloadURL,
		Path:      dest,
		Status:    status,
	}
	id, err := s.st.CreateDownload(row)
	if errors.Is(err, store.ErrDuplicateActive) {
		return actionActive, nil
	}
	if err != nil {
		return actionFailed, err
	}
	if status == store.StatusQueued {
		s.mgr.Enqueue(id)
		return actionQueued, nil
	}
	return actionSkipped, nil
}

func destPath(settings store.Settings, repo store.Repo, asset github.Asset) string {
	dir := filepath.Join(settings.DownloadDir, repo.Owner+"__"+repo.Name)
	name := safeAssetName(asset.Name, asset.ID)
	return filepath.Join(dir, name)
}

func safeAssetName(name string, id int64) string {
	n := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if n == "" || n == "." || n == ".." || n == "/" {
		return fmt.Sprintf("asset-%d", id)
	}
	return n
}

func (s *Service) recordCall(repoID int64, call github.Call, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if err == nil && call.ChannelBase != "" {
		s.apiMu.Lock()
		s.preferredAPI = call.ChannelBase
		s.apiMu.Unlock()
	}
	_ = s.st.AddAPICall(&store.APICall{
		RepoID:        repoID,
		Method:        call.Method,
		URL:           call.URL,
		Status:        call.Status,
		DurationMS:    int(call.Duration.Milliseconds()),
		Error:         msg,
		RateRemaining: call.RateRemaining,
		Channel:       call.Channel,
	})
}

// APIClient returns a client that prefers the last successful API channel.
func (s *Service) APIClient(settings store.Settings) *github.Client {
	s.apiMu.Lock()
	preferred := s.preferredAPI
	s.apiMu.Unlock()
	return github.NewClient(settings, preferred)
}

// RecordCall stores one API request in the call log.
func (s *Service) RecordCall(repoID int64, call github.Call, err error) {
	s.recordCall(repoID, call, err)
}
