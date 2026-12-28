package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/state"
)

// releases reads the whole listing each time: it is short, and has no time
// of the last change.
func (r *reader) releases(ctx context.Context) error {
	list, err := r.gh.Releases(ctx, r.ref)
	if err != nil {
		return err
	}
	assets, err := r.state.ArchiveAssets(ctx, r.repoID)
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	// listed are the assets of the releases there are, those of a release that
	// could not be read included.
	listed := map[int64]bool{}
	var wanted []state.ArchiveAsset
	files := map[int64]Asset{}
	for _, up := range list {
		if up.ID <= 0 || up.Draft || seen[up.ID] {
			continue
		}
		seen[up.ID] = true
		doc := releaseOf(&up)
		if err := r.tolerate(ctx, "release "+doc.Tag, r.put(ctx, &Document{Release: doc})); err != nil {
			return err
		}
		for _, f := range doc.Assets {
			listed[f.ID] = true
			have := assets[f.ID]
			want := state.ArchiveAsset{ID: f.ID, ReleaseID: doc.ID, Name: f.Name, Size: f.Size, StoredAt: have.StoredAt, LastError: have.LastError}
			if want != have {
				if err := r.state.PutArchiveAsset(ctx, r.repoID, want); err != nil {
					return err
				}
			}
			if want.StoredAt.IsZero() {
				wanted, files[f.ID] = append(wanted, want), f
			}
		}
	}
	if err := r.goneReleases(ctx, seen, listed, assets); err != nil {
		return err
	}
	for _, a := range wanted {
		if err := r.download(ctx, a, files[a.ID]); err != nil {
			return err
		}
	}
	return nil
}

// goneReleases notes which releases and assets upstream has no more. The
// listing may have changed while it was read, so a missing release is asked
// for.
func (r *reader) goneReleases(ctx context.Context, seen, listed map[int64]bool, assets map[int64]state.ArchiveAsset) error {
	items, err := r.state.ArchiveItems(ctx, r.repoID, r.kind, "", 0, -1)
	if err != nil {
		return err
	}
	unsure := map[int64]bool{}
	for _, i := range items {
		if seen[i.Number] || !i.DeletedAt.IsZero() {
			continue
		}
		there, err := r.gh.HasRelease(ctx, r.ref, i.Number)
		if err != nil || there {
			unsure[i.Number] = true
			if err := r.tolerate(ctx, "release "+i.Title, err); err != nil {
				return err
			}
			continue
		}
		if err := r.deleted(ctx, i.Number); err != nil {
			return err
		}
	}
	for id, a := range assets {
		if listed[id] || !a.GoneAt.IsZero() || unsure[a.ReleaseID] {
			continue
		}
		a.GoneAt = r.clock.Now()
		if err := r.state.PutArchiveAsset(ctx, r.repoID, a); err != nil {
			return err
		}
	}
	return nil
}

// download stores the content of an asset. One that fails, or does not fit,
// does not stop the others.
func (r *reader) download(ctx context.Context, a state.ArchiveAsset, file Asset) error {
	err := ErrNoRoom
	if file.Size >= 0 && r.room(uint64(file.Size)) {
		err = r.receive(ctx, file)
	}
	var limited *github.RateLimitError
	if ctx.Err() != nil || errors.As(err, &limited) {
		return err
	}
	if err == nil {
		a.StoredAt, a.LastError = r.clock.Now(), ""
		r.metrics.ArchiveAssetBytes.Add(float64(a.Size))
	} else {
		a.LastError = shorten(err.Error())
	}
	if err := r.state.PutArchiveAsset(ctx, r.repoID, a); err != nil {
		return err
	}
	if errors.Is(err, ErrNoRoom) {
		err = fmt.Errorf("%d bytes: not enough free space on the volume", a.Size) // a smaller one may fit
	}
	return r.tolerate(ctx, "asset "+a.Name, err)
}

func (r *reader) receive(ctx context.Context, file Asset) (err error) {
	content, err := r.gh.Asset(ctx, r.ref, file.ID)
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	return r.dir.receive(ctx, r.repoID, file, io.Reader(content))
}

// Removed is what Expire removed.
type Removed struct {
	// Items is the number of versions and assets.
	Items int
	Bytes int64
}

// Expire removes the versions and assets that upstream has replaced or
// deleted before the cutoff, of every repository, whichever kinds are on.
func (a *Archive) Expire(ctx context.Context, cutoff time.Time) (Removed, error) {
	var out Removed
	// Held throughout: an item that upstream has again is not to be removed.
	a.mu.Lock()
	defer a.mu.Unlock()
	expired, err := a.state.ExpiredArchive(ctx, cutoff)
	if err != nil {
		return out, err
	}
	for _, v := range expired {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// The file first: a row without one is found by the next pass.
		if err := a.dir.remove(v); err != nil {
			return out, err
		}
		if err := a.state.ForgetArchived(ctx, v); err != nil {
			return out, err
		}
		out.Items++
		out.Bytes += v.Bytes
	}
	a.metrics.ArchiveRemovedBytes.Add(float64(out.Bytes))
	return out, nil
}

// Remove removes everything of a repository.
func (a *Archive) Remove(ctx context.Context, repoID int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.dir.removeRepo(repoID); err != nil {
		return err
	}
	return a.state.ForgetArchive(ctx, repoID)
}
