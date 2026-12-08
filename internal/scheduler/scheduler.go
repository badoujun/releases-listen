// Package scheduler triggers checks on the configured interval.
package scheduler

import (
	"context"
	"log/slog"
	"time"

	"releases-listen/internal/service"
	"releases-listen/internal/store"
)

// Scheduler polls due repositories.
type Scheduler struct {
	st  *store.Store
	svc *service.Service
	log *slog.Logger
}

// New creates a scheduler.
func New(st *store.Store, svc *service.Service, log *slog.Logger) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	return &Scheduler{st: st, svc: svc, log: log}
}

// Run checks once at startup and then every 30 seconds for newly due repos.
func (s *Scheduler) Run(ctx context.Context) {
	s.tick(ctx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	settings, err := s.st.LoadSettings()
	if err != nil {
		s.log.Error("load settings", "err", err)
		return
	}
	repos, err := s.st.Repos()
	if err != nil {
		s.log.Error("list repos", "err", err)
		return
	}
	now := time.Now()
	for _, repo := range repos {
		if !repo.Enabled {
			continue
		}
		if repo.LastCheckedAt != nil && now.Sub(*repo.LastCheckedAt) < settings.Interval {
			continue
		}
		go func(id int64) {
			res := s.svc.CheckRepo(ctx, id)
			if res.Status == service.CheckError {
				s.log.Warn("scheduled check failed", "repo", res.Label(), "err", res.Message)
			}
		}(repo.ID)
	}
}
