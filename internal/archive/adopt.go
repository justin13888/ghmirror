package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/justin13888/ghmirror/internal/state"
)

// adopt rebuilds the index of a repository from its files, after the state DB
// was lost. A file is current until the next version of the same item; what
// upstream has deleted is found again by the next full read. What the index
// has already is left as it is: a first read that was cut short comes here
// again. All versions of an item are indexed at once, so that one that is
// known is known whole.
func (a *Archive) adopt(ctx context.Context, repoID int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	owner := map[int64]int64{} // the release of each asset
	names := map[int64]string{}
	adopted := 0
	for _, kind := range []state.ArchiveKind{state.ArchiveIssue, state.ArchivePull, state.ArchiveRelease} {
		dir := filepath.Join(a.dir.repo(repoID), string(kind))
		numbers, err := numbersIn(dir, "")
		if err != nil {
			return err
		}
		for _, number := range numbers {
			_, err := a.state.ArchiveItem(ctx, repoID, kind, number)
			known := err == nil
			if err != nil && !errors.Is(err, state.ErrNotFound) {
				return err
			}
			if known && kind != state.ArchiveRelease {
				continue // a release still says whose the assets are
			}
			versions, err := numbersIn(filepath.Join(dir, num(number)), ".json")
			if err != nil {
				return err
			}
			var items []state.ArchiveItem
			var sizes []int64
			for _, version := range versions {
				path := a.dir.version(repoID, kind, number, int(version))
				doc, err := a.dir.Read(repoID, kind, number, int(version))
				if err != nil {
					a.log.WarnContext(ctx, "archive: left a file alone that is not a document", "repo_id", repoID, "error", err.Error())
					continue
				}
				info, err := os.Stat(path)
				if err != nil {
					return fmt.Errorf("archive: adopt: %w", err)
				}
				item := itemOf(doc)
				item.Version, item.FetchedAt = int(version), doc.FetchedAt
				items, sizes = append(items, item), append(sizes, info.Size())
				if doc.Release != nil {
					for _, f := range doc.Release.Assets {
						owner[f.ID], names[f.ID] = number, f.Name
					}
				}
			}
			if known {
				continue
			}
			if err := a.state.PutArchiveVersions(ctx, repoID, items, sizes); err != nil {
				return err
			}
			adopted += len(items)
		}
	}
	indexed, err := a.state.ArchiveAssets(ctx, repoID)
	if err != nil {
		return err
	}
	assets, err := numbersIn(filepath.Join(a.dir.repo(repoID), "assets"), "")
	if err != nil {
		return err
	}
	for _, id := range assets {
		if _, ok := indexed[id]; ok {
			continue
		}
		info, err := os.Stat(a.dir.asset(repoID, id))
		if err != nil {
			return fmt.Errorf("archive: adopt: %w", err)
		}
		if err := a.state.PutArchiveAsset(ctx, repoID, state.ArchiveAsset{
			ID: id, ReleaseID: owner[id], Name: names[id], Size: info.Size(), StoredAt: info.ModTime(),
		}); err != nil {
			return err
		}
		adopted++
	}
	if adopted > 0 {
		a.log.InfoContext(ctx, "archive: adopted the files of a repository", "repo_id", repoID, "files", adopted)
	}
	return nil
}

// numbersIn returns the entries of a directory that are a number followed by
// the suffix, in order; none when there is no directory.
func numbersIn(dir, suffix string) ([]int64, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("archive: adopt: %w", err)
	}
	var out []int64
	for _, e := range entries {
		n, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), suffix), 10, 64)
		if err == nil && n > 0 && num(n)+suffix == e.Name() {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}
