package mirror

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

var errTooManyObjects = errors.New("too many objects between the snapshots")

type objectID [20]byte

func parseObjectID(text []byte) (id objectID, err error) {
	if len(text) != 2*len(id) {
		return id, fmt.Errorf("unexpected object ID %q", text)
	}
	_, err = hex.Decode(id[:], text)
	return id, err
}

// usageGraph holds the objects that some ref or snapshot reaches and not all
// of them do, and what these objects point to. Reachability is worked out on
// it rather than by git, which when told to leave out what other history
// reaches still lists a file that was changed and later changed back.
type usageGraph struct {
	index map[objectID]int32
	nodes []usageNode
	edges []int32
	// attachments are what the nodes' attachment fields index.
	attachments []Attachment
	byKey       map[string]int32
	// common is the size of the objects everything reaches.
	common int64
}

type usageNode struct {
	disk int64
	// first and last bound the node's part of edges.
	first, last int32
	// attachment is an index plus one; zero is none.
	attachment int32
	// read says that the content is of interest: a commit, tag or tree, or
	// a file that may stand for an attachment.
	read bool
	// skip marks an object that turned out to be common.
	skip bool
}

func (r *Repo) loadUsageGraph(ctx context.Context, common, tips []string, opts UsageOptions) (*usageGraph, error) {
	g := &usageGraph{index: map[objectID]int32{}, byKey: map[string]int32{}}
	limit := opts.maxObjects
	if limit == 0 {
		limit = maxUsageObjects
	}
	revs := strings.Join(tips, "\n") + "\n"
	if len(common) > 0 {
		revs += "^" + strings.Join(common, "\n^") + "\n"
	}
	err := r.eachObject(ctx, revs, "%(objectname) %(objecttype) %(objectsize) %(objectsize:disk)", func(f [][]byte) error {
		id, err := parseObjectID(f[0])
		if err != nil {
			return err
		}
		size, err := strconv.ParseInt(string(f[2]), 10, 64)
		if err != nil {
			return err
		}
		disk, err := strconv.ParseInt(string(f[3]), 10, 64)
		if err != nil {
			return err
		}
		if len(g.nodes) >= limit {
			return errTooManyObjects
		}
		g.index[id] = int32(len(g.nodes)) //nolint:gosec // G115: bounded by the limit
		blob := string(f[1]) == "blob"
		g.nodes = append(g.nodes, usageNode{disk: disk, read: !blob || (opts.Attachment != nil && size < opts.AttachmentLimit)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(common) > 0 {
		// The list has objects in it that common history reaches by another
		// way. This walk finds them, and the size of the rest.
		err := r.eachObject(ctx, strings.Join(common, "\n")+"\n", "%(objectname) %(objectsize:disk)", func(f [][]byte) error {
			id, err := parseObjectID(f[0])
			if err != nil {
				return err
			}
			disk, err := strconv.ParseInt(string(f[1]), 10, 64)
			if err != nil {
				return err
			}
			g.common += disk
			if i, ok := g.index[id]; ok {
				g.nodes[i].skip = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return g, r.readUsageObjects(ctx, g, opts)
}

// readUsageObjects reads what the objects of g point to.
func (r *Repo) readUsageObjects(ctx context.Context, g *usageGraph, opts UsageOptions) error {
	var in strings.Builder
	order := make([]int32, 0, len(g.nodes))
	for id, i := range g.index {
		if n := g.nodes[i]; n.read && !n.skip {
			in.WriteString(hex.EncodeToString(id[:]) + "\n")
			order = append(order, i)
		}
	}
	if len(order) == 0 {
		return nil
	}
	return r.catObjects(ctx, in.String(), nil, []string{"cat-file", "--batch", "--buffer"}, func(out io.Reader) error {
		br := bufio.NewReader(out)
		var buf []byte
		for _, i := range order {
			line, err := br.ReadString('\n')
			if err != nil {
				return err
			}
			f := strings.Fields(line)
			if len(f) != 3 {
				return errors.New("an object is gone")
			}
			size, err := strconv.Atoi(f[2])
			if err != nil || size < 0 || size > maxBatchOutput {
				return errors.New("unexpected cat-file size")
			}
			if cap(buf) < size+1 {
				buf = make([]byte, size+1)
			}
			buf = buf[:size+1] // and the newline after it
			if _, err := io.ReadFull(br, buf); err != nil {
				return err
			}
			if err := g.read(i, f[1], buf[:size], opts); err != nil {
				return err
			}
		}
		return nil
	})
}

func (g *usageGraph) read(i int32, kind string, content []byte, opts UsageOptions) error {
	n := &g.nodes[i]
	n.first = int32(len(g.edges)) //nolint:gosec // G115: far below 2^31 for the objects held
	switch kind {
	case "commit", "tag":
		for line := range bytes.Lines(content) {
			name, value, _ := bytes.Cut(bytes.TrimSuffix(line, []byte("\n")), []byte(" "))
			if s := string(name); s != "tree" && s != "parent" && s != "object" {
				break // the rest names no objects
			}
			id, err := parseObjectID(value)
			if err != nil {
				return err
			}
			g.link(id)
		}
	case "tree":
		for len(content) > 0 {
			mode, rest, ok := bytes.Cut(content, []byte(" "))
			end := bytes.IndexByte(rest, 0)
			if !ok || end < 0 || len(rest) < end+1+len(objectID{}) {
				return errors.New("unexpected tree")
			}
			rest = rest[end+1:]
			if string(mode) != "160000" { // a submodule's commit is not ours
				g.link(objectID(rest[:len(objectID{})]))
			}
			content = rest[len(objectID{}):]
		}
	case "blob":
		if a, ok := opts.Attachment(content); ok {
			k, known := g.byKey[a.Key]
			if !known {
				g.attachments = append(g.attachments, a)
				k = int32(len(g.attachments)) //nolint:gosec // G115: at most one per node
				g.byKey[a.Key] = k
			}
			n.attachment = k
		}
	}
	n.last = int32(len(g.edges)) //nolint:gosec // G115: as above
	return nil
}

func (g *usageGraph) link(id objectID) {
	if i, ok := g.index[id]; ok && !g.nodes[i].skip {
		g.edges = append(g.edges, i)
	}
}

// walk visits everything reachable from tips; enter says whether to go on at
// a node, and must say no when it has been there.
func (g *usageGraph) walk(tips []string, enter func(int32) bool) {
	var stack []int32
	for _, tip := range tips {
		id, err := parseObjectID([]byte(tip))
		if err != nil {
			continue
		}
		if i, ok := g.index[id]; ok && !g.nodes[i].skip && enter(i) {
			stack = append(stack, i)
		}
	}
	for len(stack) > 0 {
		n := g.nodes[stack[len(stack)-1]]
		stack = stack[:len(stack)-1]
		for _, i := range g.edges[n.first:n.last] {
			if enter(i) {
				stack = append(stack, i)
			}
		}
	}
}

// holder is what is known about who reaches an object or an attachment.
type holder struct {
	live bool
	// other: an archive ref that belongs to no measured snapshot, or an
	// older snapshot, reaches it.
	other bool
	// snaps counts the measured snapshots, of which last was the last.
	snaps, last int32
	// archived is the time of the newest archive ref that reaches it.
	archived int64
}

func (h holder) only() bool { return !h.live && !h.other && h.snaps == 1 }

// attribute tells what each snapshot, the live refs and the archive hold.
func (g *usageGraph) attribute(ctx context.Context, u *Usage, st *refState, snaps []Snapshot, refMaps []RefMap) error {
	objects := make([]holder, len(g.nodes))
	attached := make([]holder, len(g.attachments)+1)

	g.walk(mapTips(st.live), func(i int32) bool {
		if objects[i].live {
			return false
		}
		objects[i].live, attached[g.nodes[i].attachment].live = true, true
		return true
	})
	// The newest archive ref first: it is the one that lets go last.
	archives := append([]archiveRef(nil), st.archives...)
	sort.Slice(archives, func(i, j int) bool { return archives[i].TS > archives[j].TS })
	for _, a := range archives {
		g.walk([]string{a.OID}, func(i int32) bool {
			if objects[i].live || objects[i].archived != 0 {
				return false
			}
			objects[i].archived = max(a.TS, 1)
			return true
		})
	}

	var others []string
	inSnapshot := map[string]bool{}
	for s := range snaps {
		switch {
		case snaps[s].Expired:
		case s >= len(u.Snapshots):
			others = append(others, mapTips(refMaps[s].Refs)...)
		default:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, oid := range refMaps[s].Refs {
				inSnapshot[oid] = true
			}
			g.measureSnapshot(&u.Snapshots[s], int32(s)+1, mapTips(refMaps[s].Refs), objects, attached) //nolint:gosec // G115: at most maxUsageSnapshots
		}
	}
	for _, a := range archives {
		if !inSnapshot[a.OID] {
			others = append(others, a.OID)
		}
	}
	g.walk(others, func(i int32) bool {
		if objects[i].other {
			return false
		}
		objects[i].other, attached[g.nodes[i].attachment].other = true, true
		return true
	})

	u.Live = g.common
	for i, h := range objects {
		switch disk := g.nodes[i].disk; {
		case g.nodes[i].skip:
		case h.live:
			u.Live += disk
		case h.archived != 0:
			u.Retained += disk
			if h.only() {
				u.Snapshots[h.last-1].Exclusive += disk
			}
		}
	}
	for i, a := range g.attachments {
		h := attached[i+1]
		u.Attached += a.Size
		if !h.live {
			u.RetainedKeys = append(u.RetainedKeys, a.Key)
		}
		if h.only() && !a.Shared {
			u.Snapshots[h.last-1].AttachedExclusive += a.Size
		}
	}
	return nil
}

func (g *usageGraph) measureSnapshot(u *SnapshotUsage, number int32, tips []string, objects, attached []holder) {
	u.Referenced = g.common
	var first int64
	g.walk(tips, func(i int32) bool {
		h, n := &objects[i], g.nodes[i]
		if h.last == number {
			return false
		}
		h.last = number
		h.snaps++
		u.Referenced += n.disk
		if !h.live && h.archived != 0 && (first == 0 || h.archived < first) {
			first = h.archived
		}
		if a := &attached[n.attachment]; n.attachment != 0 && a.last != number {
			a.last = number
			a.snaps++
			u.Attached += g.attachments[n.attachment-1].Size
		}
		return true
	})
	if first != 0 {
		u.ArchivedAt = time.Unix(first, 0).UTC()
	}
}

func mapTips(refs map[string]string) []string {
	tips := make([]string, 0, len(refs))
	for _, oid := range refs {
		tips = append(tips, oid)
	}
	return tips
}
