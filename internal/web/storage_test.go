package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

const (
	mib = 1 << 20
	gib = 1 << 30
)

// usageEnv is a state DB with measurements written straight into it; nothing
// is mirrored but Acme/Widget, for whose pages there must be data.
type usageEnv struct {
	*env
}

func (e *usageEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *usageEnv) repo(id int64, name string) {
	e.t.Helper()
	_, _, err := e.State.UpsertRepo(context.Background(), state.Discovered{ID: id, InstallationID: 1, FullName: name}, state.StatusOK, e.Clock.Now())
	e.must(err)
}

func (e *usageEnv) measured(id int64, b state.UsageBytes, snaps ...state.SnapshotUsage) {
	e.t.Helper()
	e.must(e.State.RecordUsage(context.Background(), id, state.RepoUsage{
		UsageBytes: b, MeasuredAt: e.Clock.Now(), Key: "k", Snapshots: len(snaps),
	}, snaps))
}

func (e *usageEnv) stored(id int64, digit string, size int64) state.LFSObject {
	e.t.Helper()
	ctx := context.Background()
	o := state.LFSObject{OID: strings.Repeat(digit, 64), Size: size}
	e.must(e.State.RecordLFSScan(ctx, id, state.LFSRepo{}, []state.LFSObject{o}, false))
	_, err := e.State.RecordLFSStored(ctx, o, e.Clock.Now())
	e.must(err)
	return o
}

func (e *usageEnv) sum() {
	e.t.Helper()
	_, err := e.State.SummariseUsage(context.Background(), e.Clock.Now(), true)
	e.must(err)
}

var (
	anySVG  = regexp.MustCompile(`<svg class="chart (\w+)`)
	badSVG  = regexp.MustCompile(`NaN|Inf|(?:width|height|x|y)="-`)
	storage = []string{"/-/storage", "/-/storage/Acme", "/Acme/Widget/-/storage"}
)

// chartsOf counts the charts of a page by kind and checks what every chart
// must have.
func chartsOf(t *testing.T, target, body string) map[string]int {
	t.Helper()
	kinds := map[string]int{}
	for _, m := range anySVG.FindAllStringSubmatch(body, -1) {
		kinds[m[1]]++
	}
	if bad := badSVG.FindString(body); bad != "" {
		t.Errorf("%s: a chart has %q in it", target, bad)
	}
	for _, tag := range regexp.MustCompile(`<svg class="chart[^>]*>`).FindAllString(body, -1) {
		if !strings.Contains(tag, `role="`) || !strings.Contains(tag, `aria-label="`) || strings.Contains(tag, `aria-label=""`) {
			t.Errorf("%s: a chart without a name: %s", target, tag)
		}
	}
	if kinds["trend"] > 0 && !strings.Contains(body, `aria-label="Storage used by day"`) {
		t.Errorf("%s: the growth chart has no table", target)
	}
	if kinds["columns"] > 0 && !strings.Contains(body, `aria-label="What each snapshot holds"`) {
		t.Errorf("%s: the snapshot charts have no table", target)
	}
	if n := strings.Count(body, `aria-label="Figures of the chart above"`); n != strings.Count(body, `height="28"`) {
		t.Errorf("%s: %d tables for the wide bars", target, n)
	}
	if kinds["treemap"] > 0 && !strings.Contains(body, `aria-label="Sizes in the chart"`) {
		t.Errorf("%s: the treemap has no table", target)
	}
	return kinds
}

// cells is a run of figures in a table row, by the name of their column.
func cells(pairs ...string) string {
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		fmt.Fprintf(&b, `<td class="num" data-label="%s">%s</td>`, pairs[i], pairs[i+1])
	}
	return b.String()
}

// The pages show the figures of the state DB, by organisation, repository and
// snapshot, as charts with a table each and without a script.
func TestAcceptance_StoragePages(t *testing.T) {
	e := &usageEnv{newEnv(t, Options{LFS: true})}
	for _, target := range storage {
		wantPage(t, target+" before a measurement", e.get(target), http.StatusOK, "Not measured yet.")
	}

	e.repo(2, "Acme/gadget")
	e.repo(3, "other/thing")
	e.repo(4, "other/waiting")
	e.must(e.State.RecordSuccess(context.Background(), 4, e.Clock.Now(), 1))
	now := e.Clock.Now()
	e.measured(1, state.UsageBytes{GitLive: 10 * mib})
	e.sum()
	wantPage(t, "one day of figures", e.get("/-/storage"), http.StatusOK, "The chart starts with the second.")

	e.Clock.Advance(24 * time.Hour)
	shared := e.stored(1, "a", 100*mib)
	e.stored(3, "a", shared.Size)
	old := e.stored(1, "b", 7*mib)
	e.must(e.State.SetLFSRetained(context.Background(), 1, []string{old.OID}))
	e.measured(1, state.UsageBytes{GitLive: 20 * mib, GitRetained: 5 * mib, GitOther: mib},
		state.SnapshotUsage{TakenAt: now, Git: 20 * mib, LFS: 100 * mib},
		state.SnapshotUsage{TakenAt: now.Add(-time.Hour), Git: 23 * mib, GitOwn: 3 * mib, LFS: 107 * mib, LFSOwn: 7 * mib, ArchivedAt: now},
		state.SnapshotUsage{TakenAt: now.Add(-100 * 24 * time.Hour), Git: 22 * mib, ArchivedAt: now.Add(-99 * 24 * time.Hour)},
		state.SnapshotUsage{TakenAt: now.Add(-400 * 24 * time.Hour), Expired: true})
	e.measured(2, state.UsageBytes{GitLive: 2 * mib})
	e.measured(3, state.UsageBytes{GitLive: 300 * mib})
	e.sum()
	e.must(e.State.SetStorage(context.Background(), state.Storage{
		LFS: true, LFSMaxTotal: 200 * mib, Retention: 90 * 24 * time.Hour,
		Volumes: []state.StorageVolume{{Git: true, LFS: true, Free: 3 * gib, Total: 10 * gib, MinFree: gib}},
	}))

	target := storage[0]
	w := e.get(target)
	wantPage(t, target, w, http.StatusOK,
		"435.0 MiB", // everything: 328 MiB of git, each LFS object once
		"1 mirrored repository has not been measured", // other/waiting
		"7.0 GiB used, 3.0 GiB free of 10.0 GiB.", "with less than 1.0 GiB free, fetching pauses: that is 2.0 GiB from now",
		"107.0 MiB of 200.0 MiB used (54%)", "+425.0 MiB in a day",
		"Free</td><td class=\"num\">3.0 GiB", "Minimum to keep free, from the line on</td><td class=\"num\">1.0 GiB", "Left</td><td class=\"num\">93.0 MiB",
		// Every part of the bar in the row has its column.
		cells("Live git", "22.0 MiB", "Retained git", "5.0 MiB", "Git LFS", "107.0 MiB", "Overhead", "1.0 MiB", "Repositories", "2"),
		`href="/-/storage/acme"`, `href="/Acme/Widget/-/storage"`)
	if got := chartsOf(t, target, w.Body.String()); got["treemap"] != 2 || got["trend"] != 1 || got["bar"] < 4 || got["spark"] != 1 {
		t.Errorf("%s: charts %v", target, got)
	}

	target = storage[1]
	w = e.get(target)
	wantPage(t, target, w, http.StatusOK, "<h1>Acme</h1>", "135.0 MiB", "133.0 MiB", "12.0 MiB", "100.0 MiB", "Acme/gadget",
		cells("Live git", "20.0 MiB", "Retained git", "5.0 MiB", "Git LFS", "107.0 MiB", "Shared LFS", "100.0 MiB", "Overhead", "1.0 MiB"),
		"+123.0 MiB in a day", "one day so far")
	if body := w.Body.String(); strings.Contains(body, "other/thing") || strings.Index(body, "Acme/Widget") > strings.Index(body, "Acme/gadget") {
		t.Errorf("%s: not the repositories of the organisation by size", target)
	}
	chartsOf(t, target, w.Body.String())
	wantPage(t, "past the last repository", e.get(target+"?page=9"), http.StatusOK, `colspan="9">There are no more.`)

	target = storage[2]
	w = e.get(target)
	wantPage(t, target, w, http.StatusOK, "Retained Git LFS", "Shared Git LFS",
		cells("References, git", "23.0 MiB", "References, LFS", "107.0 MiB", "Alone, git", "3.0 MiB", "Alone, LFS", "7.0 MiB")+
			`<td class="when" data-label="Expires">after 2026-04-01, in 89 days</td>`,
		// What the bar draws, as a table.
		"Live git history</td><td class=\"num\">20.0 MiB", "Retained git history</td><td class=\"num\">5.0 MiB", "Live Git LFS</td><td class=\"num\">100.0 MiB",
		"Retained Git LFS</td><td class=\"num\">7.0 MiB", "Git overhead</td><td class=\"num\">1.0 MiB",
		"never: upstream still has all of it", "at the next retention pass", "a part of it has been removed",
		"Git 3.0 MiB, Git LFS 7.0 MiB held by it alone")
	if got := chartsOf(t, target, w.Body.String()); got["columns"] != 2 || got["trend"] != 1 || got["bar"] != 1 {
		t.Errorf("%s: charts %v", target, got)
	}
	wantPage(t, "the list leads there", e.get("/"), http.StatusOK, `<a href="/Acme/Widget/-/storage">`)
	wantPage(t, "a repository without data", e.get("/other/waiting/-/storage"), http.StatusNotFound)
	wantPage(t, "an unknown owner", e.get("/-/storage/nobody"), http.StatusNotFound, "Organisation not found")
}

// With thousands of repositories, organisations and snapshots a page shows a
// part and stays small.
func TestStoragePagesAreBounded(t *testing.T) {
	e := &usageEnv{newEnv(t, Options{LFS: true})}
	const repos, orgs = 2000, 150
	for i := range int64(repos) {
		org := i % orgs
		if i%2 == 0 {
			org = 0 // half of all in one
		}
		e.repo(i+10, fmt.Sprintf("organisation-with-a-long-name-%d/repository-with-a-long-name-%d", org, i))
		e.measured(i+10, state.UsageBytes{GitLive: (i + 1) * mib, GitRetained: i * mib / 7})
	}
	snaps := make([]state.SnapshotUsage, 500)
	for i := range snaps {
		at := e.Clock.Now().Add(-time.Duration(i) * time.Hour)
		snaps[i] = state.SnapshotUsage{TakenAt: at, Git: gib, GitOwn: int64(i) * mib, ArchivedAt: at}
	}
	e.measured(1, state.UsageBytes{GitLive: gib}, snaps...)
	for range 40 {
		e.sum()
		e.Clock.Advance(24 * time.Hour)
	}
	for _, target := range []string{
		"/-/storage", "/-/storage?page=2", "/-/storage/organisation-with-a-long-name-0", "/-/storage/organisation-with-a-long-name-0?page=20",
		"/Acme/Widget/-/storage", "/Acme/Widget/-/storage?page=10",
	} {
		w := e.get(target)
		chartsOf(t, target, w.Body.String())
		if w.Code != http.StatusOK || w.Body.Len() > 256<<10 {
			t.Errorf("%s: status %d, %d KiB", target, w.Code, w.Body.Len()>>10)
		}
	}
	wantPage(t, "first page of organisations", e.get("/-/storage"), http.StatusOK, `href="/-/storage?page=2" rel="next"`, "other organisations", "other repositories")
	wantPage(t, "last page of repositories", e.get("/-/storage/organisation-with-a-long-name-0?page=20"), http.StatusOK,
		"/repository-with-a-long-name-0<", `href="/-/storage/organisation-with-a-long-name-0?page=19" rel="prev"`)
	for _, target := range []string{"/-/storage?page=9999", "/-/storage/Acme?page=9999", "/Acme/Widget/-/storage?page=9999"} {
		wantPage(t, "past the end: "+target, e.get(target), http.StatusOK)
	}
}

func TestStorageStates(t *testing.T) {
	e := &usageEnv{newEnv(t, Options{})}
	ctx := context.Background()
	set := func(v state.Storage) {
		t.Helper()
		e.must(e.State.SetStorage(ctx, v))
	}
	// The volume is known before anything has been measured.
	set(state.Storage{Volumes: []state.StorageVolume{{Git: true, Free: 5, Total: 100, MinFree: 10}}})
	wantPage(t, "low on space", e.get("/-/storage"), http.StatusOK, "Not measured yet. 1 mirrored repository waits",
		"Below the minimum of 10 B free: fetching pauses until there is more.")
	set(state.Storage{LFS: true, Volumes: []state.StorageVolume{{Git: true, Free: 5, Total: 100}, {LFS: true, Free: 1, Total: 100, MinFree: 2}}})
	wantPage(t, "two volumes", e.get("/-/storage"), http.StatusOK, "Volume of the repositories", "Volume of the Git LFS objects",
		"Below the minimum of 2 B free: fetching Git LFS objects pauses")

	// Without LFS nothing speaks of it.
	set(state.Storage{})
	e.measured(1, state.UsageBytes{GitLive: 10},
		state.SnapshotUsage{TakenAt: e.Clock.Now(), Git: 10}, state.SnapshotUsage{TakenAt: e.Clock.Now().Add(-time.Hour), Git: 9, ArchivedAt: e.Clock.Now()})
	e.sum()
	w := e.get("/Acme/Widget/-/storage")
	wantPage(t, "retention of forever", w, http.StatusOK, "never: retention is forever", "No snapshot here holds anything alone")
	if strings.Contains(w.Body.String(), "LFS") {
		t.Error("the page of a repository mentions LFS though it is off")
	}
	for target, want := range map[string]string{
		"/-/storage":             cells("Live git", "10 B", "Retained git", "0 B", "Overhead", "0 B"),
		"/-/storage/Acme":        cells("Live git", "10 B", "Retained git", "0 B", "Overhead", "0 B"),
		"/-/storage/Acme?page=9": `colspan="7">There are no more.`,
	} {
		w := e.get(target)
		wantPage(t, target+" with LFS off", w, http.StatusOK, want)
		body := w.Body.String()
		if strings.Contains(body, "LFS") {
			t.Errorf("%s mentions LFS though it is off", target)
		}
	}

	e.must(e.State.RecordUsage(ctx, 1, state.RepoUsage{MeasuredAt: e.Clock.Now(), Snapshots: 900},
		[]state.SnapshotUsage{{TakenAt: e.Clock.Now(), Git: 10}}))
	wantPage(t, "more snapshots than measured", e.get("/Acme/Widget/-/storage"), http.StatusOK, "Only the newest 1 of 900 snapshots are measured one by one.")

	e.must(e.State.RecordUsage(ctx, 1, state.RepoUsage{MeasuredAt: e.Clock.Now(), Snapshots: 900, Unattributed: true},
		[]state.SnapshotUsage{{TakenAt: e.Clock.Now()}}))
	w = e.get("/Acme/Widget/-/storage")
	wantPage(t, "unattributed", w, http.StatusOK, "Too much history separates the snapshots", "not attributed", "Only the newest 1 of 900 snapshots are listed.")
	if strings.Contains(w.Body.String(), "measured one by one") {
		t.Error("the page says snapshots without figures are measured")
	}
	if got := chartsOf(t, "unattributed", w.Body.String()); got["columns"] != 0 {
		t.Error("a chart of figures there are not")
	}
}

// The tables of repositories have the columns of Git LFS and of the archive only
// where there is something of them, and the empty row spans what there is.
func TestStorageRepositoryColumns(t *testing.T) {
	const archive = "Issues, PRs, releases"
	e := &usageEnv{newEnv(t, Options{})}
	check := func(columns int, lfs, archived bool) {
		t.Helper()
		for _, target := range []string{"/-/storage", "/-/storage/Acme", "/-/storage/Acme?page=9"} {
			w := e.get(target)
			wantPage(t, target, w, http.StatusOK)
			// The table of repositories is the last of a page.
			_, table, _ := strings.Cut(w.Body.String(), `aria-label="Repositories by size"`)
			head, rows, _ := strings.Cut(table, "</thead>")
			if n := strings.Count(head, "<th") - 1; n != columns || // but <thead>
				strings.Contains(head, "Git LFS") != lfs || strings.Contains(head, archive) != archived {
				t.Errorf("%s: %d columns, want %d, LFS %t, archive %t: %s", target, n, columns, lfs, archived, head)
			}
			row, _, _ := strings.Cut(rows, "</tr>")
			empty := strings.Contains(row, fmt.Sprintf(`colspan="%d">There are no more.`, columns))
			if n := strings.Count(row, "<td"); !empty && (n != columns || strings.Contains(row, archive) != archived) {
				t.Errorf("%s: %d cells, want %d, archive %t: %s", target, n, columns, archived, row)
			}
		}
	}
	e.measured(1, state.UsageBytes{GitLive: 10})
	e.sum()
	check(7, false, false)

	at := e.Clock.Now()
	e.must(e.State.PutArchiveItem(context.Background(), 1, state.ArchiveItem{
		Kind: state.ArchiveIssue, Number: 1, Version: 1, CreatedAt: at, UpdatedAt: at, ActivityAt: at, FetchedAt: at,
	}, 5))
	e.sum()
	check(8, false, true)

	e.stored(1, "a", 7) // shown though LFS is off
	e.sum()
	check(10, true, true)
}

// Names come from upstream.
func TestChartsEscape(t *testing.T) {
	bad := `"><script>alert(1)</script>`
	nodes := []treeNode{{Name: bad, URL: `/"onfocus="x`, Bytes: 100, Children: []treeNode{{Name: bad, URL: bad, Bytes: 100}}}}
	segments := []segment{{"s-live", bad, 5}}
	for name, svg := range map[string]string{
		"treemap": string(treemap("wide", bad, nodes, 760, 420)),
		"bar":     string(barChart(bad, segments, 10, 5, 10)),
		"columns": string(columnChart(bad, []column{{bad, segments}}, bad, bad)),
		"spark":   string(sparkline(bad, make([]state.UsageSample, 2))),
	} {
		if strings.Contains(svg, "<script") || strings.Contains(svg, `"onfocus`) || !strings.Contains(svg, "&lt;script&gt;") {
			t.Errorf("%s does not escape: %s", name, svg)
		}
	}
}

// The rectangles have the area of their sizes, and fill the space.
func TestSquarify(t *testing.T) {
	area := box{10, 20, 300, 200}
	nodes := []treeNode{{Bytes: 500}, {Bytes: 300}, {Bytes: 100}, {Bytes: 60}, {Bytes: 39}, {Bytes: 1}, {}}
	boxes := squarify(nodes, area)
	if len(boxes) != len(nodes) {
		t.Fatalf("%d rectangles for %d nodes", len(boxes), len(nodes))
	}
	for i, b := range boxes {
		if want := area.w * area.h * float64(nodes[i].Bytes) / 1000; math.Abs(b.w*b.h-want) > 0.01 {
			t.Errorf("rectangle %d has area %f, want %f", i, b.w*b.h, want)
		}
		if b.x < area.x-0.01 || b.y < area.y-0.01 || b.x+b.w > area.x+area.w+0.01 || b.y+b.h > area.y+area.h+0.01 {
			t.Errorf("rectangle %d sticks out: %+v", i, b)
		}
		for j, o := range boxes[:i] {
			if min(b.x+b.w, o.x+o.w)-max(b.x, o.x) > 0.01 && min(b.y+b.h, o.y+o.h)-max(b.y, o.y) > 0.01 {
				t.Errorf("rectangles %d and %d overlap", i, j)
			}
		}
	}
	if got := squarify([]treeNode{{}, {}}, area); len(got) != 2 {
		t.Errorf("nothing to show: %v", got)
	}
}

// An organisation too small to show its repositories looks like data, not
// like the header of one that does.
func TestTreemapCollapsed(t *testing.T) {
	child := []treeNode{{Name: "r", Bytes: 1}}
	got := string(treemap("wide", "x", []treeNode{{Name: "big", Bytes: 1000, Children: []treeNode{{Name: "r", Bytes: 1000}}}, {Name: "tiny", Bytes: 1, Children: child}}, 760, 420))
	if !strings.Contains(got, `class="cell whole" width="100%" height="100%"><title>tiny:`) || !strings.Contains(got, `class="cell org" width="100%" height="100%"><title>big:`) {
		t.Errorf("the treemap: %s", got)
	}
}

func TestThin(t *testing.T) {
	samples := make([]state.UsageSample, 400)
	for i := range samples {
		samples[i].Repos = i
	}
	got := thin(samples, 60)
	if len(got) != 60 || got[0].Repos != 0 || got[59].Repos != 399 {
		t.Errorf("%d samples from %d to %d", len(got), got[0].Repos, got[len(got)-1].Repos)
	}
	if got := thin(samples[:5], 60); len(got) != 5 {
		t.Errorf("few samples were thinned to %d", len(got))
	}
}

func TestAxis(t *testing.T) {
	for _, tc := range []struct {
		most      int64
		top, step float64
	}{{0, 1, 1}, {4, 4, 1}, {5, 6, 2}, {3 * gib, 3 * gib, gib}, {5*gib + 1, 6 * gib, 2 * gib}} {
		if top, step := axisTop(tc.most); top != tc.top || step != tc.step {
			t.Errorf("axis for %d ends at %v by %v, want %v by %v", tc.most, top, step, tc.top, tc.step)
		}
	}
}
