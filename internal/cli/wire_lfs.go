//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/retention"
)

// wireLFS sets up the storage of LFS objects and, in the writer, what
// mirrors them. Both are nil when LFS is off: objects stored earlier then
// stay where they are and are neither served nor removed.
func wireLFS(ctx context.Context, c *Components) (*lfs.Mirror, error) {
	cfg := c.Config
	if !cfg.LFS {
		return nil, nil
	}
	dir := lfs.NewDir(cfg.LFSDir)
	c.LFS = dir
	if !c.Writer() {
		return nil, nil
	}
	if err := dir.Prepare(); err != nil {
		return nil, err
	}
	m, err := lfs.New(lfs.Options{
		State: c.State, Mirrors: c.Mirrors, Storage: dir,
		Guard: retention.NewGuard(retention.GuardOptions{
			Path: cfg.LFSDir, MinFree: cfg.LFSMinFree, LFS: true, Logger: c.Logger, Metrics: c.Metrics,
		}),
		MaxObject: cfg.LFSMaxObject, MaxTotal: cfg.LFSMaxTotal, Clock: c.Clock, Logger: c.Logger, Metrics: c.Metrics,
	})
	if err != nil {
		return nil, err
	}
	return m, m.Recover(ctx)
}

// checkLFSDir proves that LFS objects can be stored, and reads the free
// space their guard will be judging.
func checkLFSDir(_ context.Context, cc *CheckContext) (string, error) {
	cfg, err := cc.NeedConfig()
	if err != nil {
		return "", err
	}
	if !cfg.LFS {
		return "off (GHM_LFS)", nil
	}
	if err := lfs.NewDir(cfg.LFSDir).Prepare(); err != nil {
		return "", err
	}
	probe, err := os.CreateTemp(cfg.LFSDir, "check-*")
	if err != nil {
		return "", fmt.Errorf("%s is not writable: %w", cfg.LFSDir, err)
	}
	_, werr := probe.WriteString("ghmirror check\n")
	if err := errors.Join(werr, probe.Sync(), probe.Close(), os.Remove(probe.Name())); err != nil {
		return "", fmt.Errorf("%s is not writable: %w", cfg.LFSDir, err)
	}
	free, total, err := retention.Statfs(cfg.LFSDir)
	if err != nil {
		return "", err
	}
	detail := fmt.Sprintf("%s writable; %s free of %s (%.1f%%), minimum %s; object cap %s, total cap %s", cfg.LFSDir,
		humanBytes(free), humanBytes(total), percent(free, total), minFreeString(cfg.LFSMinFree), capString(cfg.LFSMaxObject), capString(cfg.LFSMaxTotal))
	if cfg.LFSMinFree.Below(free, total) {
		return "", fmt.Errorf("%s: below the minimum, so no object would be fetched", detail)
	}
	return detail, nil
}

func capString(n int64) string {
	if n <= 0 {
		return "none"
	}
	return humanBytes(uint64(n))
}
