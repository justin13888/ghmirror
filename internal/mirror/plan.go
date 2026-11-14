package mirror

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// ChangeKind classifies one change of a live ref.
type ChangeKind string

// The four kinds of change a snapshot records.
const (
	// KindCreate is a ref that did not exist before.
	KindCreate ChangeKind = "create"
	// KindUpdate is a branch fast-forward: nothing was discarded.
	KindUpdate ChangeKind = "update"
	// KindForce is a non-fast-forward branch update or any tag move; the
	// old tip is archived.
	KindForce ChangeKind = "force"
	// KindDelete is a removed ref; the old tip is archived.
	KindDelete ChangeKind = "delete"
)

// Change is one change of a live ref between two observations.
type Change struct {
	Kind ChangeKind
	// Ref is the full live ref name.
	Ref string
	// Old and New are object IDs; "" when the ref did not or does not exist.
	Old string
	New string
	// Archive is the archive ref now holding Old, for force and delete.
	Archive string
}

// String renders the change as a snapshot message line:
// `<kind> <refname> <old-sha|-> <new-sha|-> [<archive-ref>]`.
func (c Change) String() string {
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	line := fmt.Sprintf("%s %s %s %s", c.Kind, c.Ref, dash(c.Old), dash(c.New))
	if c.Archive != "" {
		line += " " + c.Archive
	}
	return line
}

// parseChange reads one snapshot message line; ok is false for anything
// that is not a change line.
func parseChange(line string) (Change, bool) {
	f := strings.Split(line, " ")
	if len(f) != 4 && len(f) != 5 {
		return Change{}, false
	}
	c := Change{Kind: ChangeKind(f[0]), Ref: f[1]}
	switch c.Kind {
	case KindCreate, KindUpdate, KindForce, KindDelete:
	default:
		return Change{}, false
	}
	if !validRefName(c.Ref) {
		return Change{}, false
	}
	for i, dst := range []*string{&c.Old, &c.New} {
		v := f[2+i]
		switch {
		case v == "-":
		case validOID(v):
			*dst = v
		default:
			return Change{}, false
		}
	}
	if len(f) == 5 {
		if !strings.HasPrefix(f[4], archivePrefix) {
			return Change{}, false
		}
		c.Archive = f[4]
	}
	return c, true
}

// needsArchive reports whether the change discards its old tip.
func (c Change) needsArchive() bool {
	return c.Kind == KindForce || c.Kind == KindDelete
}

type changeKey struct{ ref, old, new string }

// diff computes the changes that turn the ref map `from` into `to`, sorted
// by ref name. Classifications already known (from the sync plan) are taken
// from hints, so the ancestry check runs once per change.
func (r *Repo) diff(ctx context.Context, from, to map[string]string, hints []Change) ([]Change, error) {
	known := make(map[changeKey]ChangeKind, len(hints))
	for _, h := range hints {
		known[changeKey{h.Ref, h.Old, h.New}] = h.Kind
	}
	var changes []Change
	for name, oldOID := range from {
		newOID, ok := to[name]
		switch {
		case !ok:
			changes = append(changes, Change{Kind: KindDelete, Ref: name, Old: oldOID})
		case newOID != oldOID:
			kind, hinted := known[changeKey{name, oldOID, newOID}]
			if !hinted {
				var err error
				if kind, err = r.classifyUpdate(ctx, name, oldOID, newOID); err != nil {
					return nil, err
				}
			}
			changes = append(changes, Change{Kind: kind, Ref: name, Old: oldOID, New: newOID})
		}
	}
	for name, newOID := range to {
		if _, ok := from[name]; !ok {
			changes = append(changes, Change{Kind: KindCreate, Ref: name, New: newOID})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Ref < changes[j].Ref })
	return changes, nil
}

// classifyUpdate decides whether moving a ref from old to new discards
// history. A branch update is a fast-forward when old is an ancestor of
// new; any tag change is not. When ancestry cannot be established the
// answer is KindForce: archiving a tip that did not need it costs a ref,
// the opposite mistake costs a commit.
func (r *Repo) classifyUpdate(ctx context.Context, name, oldOID, newOID string) (ChangeKind, error) {
	if !strings.HasPrefix(name, headsPrefix) {
		return KindForce, nil
	}
	_, err := r.git(ctx, "merge-base", "--is-ancestor", "--end-of-options", oldOID, newOID)
	if err == nil {
		return KindUpdate, nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("check ancestry of %s: %w", name, err)
	}
	if code := gitx.ExitCode(err); code != 1 {
		r.store.log.WarnContext(ctx, "ancestry check failed; treating the update as a force-push",
			"repo_id", r.id, "ref", name, "exit_code", code)
	}
	return KindForce, nil
}
