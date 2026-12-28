//go:build unix

package sched

import (
	"context"
	"errors"

	"github.com/justin13888/ghmirror/internal/github"
)

// readArchive starts reading the issues, pull requests and releases of a
// repository that has just been synced, if any of them is due and it is not
// still going on. It does not wait, and a failure is not one of the
// repository's sync: archive.Archive records it and tries again.
func (s *Scheduler) readArchive(ctx context.Context, c *cycle, id int64) {
	if s.archive == nil {
		return
	}
	due, err := s.archive.Due(ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			c.log.ErrorContext(ctx, "archive: cannot tell what is due", "repo_id", id, "error", err.Error())
		}
		return
	}
	s.mu.Lock()
	start := due && !s.archiving[id]
	if start {
		s.archiving[id] = true
	}
	s.mu.Unlock()
	if !start {
		return
	}
	c.after.Add(1)
	s.jobs.Go(func() {
		defer c.after.Done()
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.archiving, id)
			s.usageChanged = true
		}()
		select {
		case s.archiveSem <- struct{}{}:
			defer func() { <-s.archiveSem }()
		case <-ctx.Done():
			return
		}
		row, err := s.state.GetRepo(ctx, id)
		if err != nil {
			c.log.ErrorContext(ctx, "archive: cannot read the repository's state", "repo_id", id, "error", err.Error())
			return
		}
		err = s.archive.Sync(ctx, id, github.RepoRef{Installation: row.InstallationID, FullName: row.FullName})
		var limited *github.RateLimitError
		switch {
		case err == nil, ctx.Err() != nil:
		case errors.As(err, &limited):
			c.log.DebugContext(ctx, "archive: waiting for GitHub's rate limit", "repo_id", id, "error", err.Error())
		default:
			c.log.WarnContext(ctx, "archive: reading issues, pull requests or releases failed", "repo_id", id, "name", row.FullName, "error", err.Error())
		}
	})
}
