//go:build unix

package sched

import (
	"context"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
)

// fetchLFS starts mirroring the LFS objects of a repository that has just
// been synced, unless that is still going on from an earlier cycle. It does
// not wait, and a failure is not one of the repository's sync: its git
// history is mirrored and served, and lfs.Mirror records and retries. It
// reports whether it did start; then the repository is measured at the end.
func (s *Scheduler) fetchLFS(ctx context.Context, c *cycle, id int64) bool {
	if s.lfs == nil || !s.claimLFS(id) {
		return false
	}
	c.after.Add(1)
	s.jobs.Go(func() {
		defer c.after.Done()
		defer s.measure(ctx, c, id, false)
		defer s.releaseLFS(id)
		select {
		case s.lfsSem <- struct{}{}:
			defer func() { <-s.lfsSem }()
		case <-ctx.Done():
			return
		}
		row, err := s.state.GetRepo(ctx, id)
		if err != nil {
			c.log.ErrorContext(ctx, "lfs: cannot read the repository's state", "repo_id", id, "error", err.Error())
			return
		}
		err = s.lfs.Sync(ctx, id, lfs.Remote{
			URL: s.gh.RemoteURL(row.FullName),
			Credentials: func(ctx context.Context, stale *gitx.Credentials) (*gitx.Credentials, error) {
				if stale == nil {
					return s.gh.Credentials(ctx, row.InstallationID)
				}
				return s.gh.RefreshCredentials(ctx, row.InstallationID, stale)
			},
		})
		if err != nil && ctx.Err() == nil {
			c.log.WarnContext(ctx, "lfs: mirroring the objects failed", "repo_id", id, "name", row.FullName, "error", err.Error())
		}
	})
	return true
}

func (s *Scheduler) claimLFS(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lfsInflight[id] {
		return false
	}
	s.lfsInflight[id] = true
	return true
}

func (s *Scheduler) releaseLFS(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lfsInflight, id)
}
