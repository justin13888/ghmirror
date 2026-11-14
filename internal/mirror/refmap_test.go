package mirror

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

const (
	oidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oidB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestRefMapCodec(t *testing.T) {
	m := RefMap{Head: "refs/heads/main", Refs: map[string]string{
		"refs/tags/v1":    oidB,
		"refs/heads/main": oidA,
		"refs/heads/a/b":  oidB,
	}}
	want := "HEAD refs/heads/main\n" +
		oidB + " refs/heads/a/b\n" +
		oidA + " refs/heads/main\n" +
		oidB + " refs/tags/v1\n"
	if got := string(m.Encode()); got != want {
		t.Fatalf("Encode =\n%s\nwant\n%s", got, want)
	}
	back, err := ParseRefMap([]byte(want))
	if err != nil || !back.Equal(m) {
		t.Fatalf("ParseRefMap = %v, %v", back, err)
	}
	if !reflect.DeepEqual(m.Names(), []string{"refs/heads/a/b", "refs/heads/main", "refs/tags/v1"}) {
		t.Fatalf("Names = %v", m.Names())
	}

	empty, err := ParseRefMap(nil)
	if err != nil || !empty.Empty() || len(empty.Encode()) != 0 {
		t.Fatalf("empty map: %v, %v", empty, err)
	}
	if m.Equal(empty) || m.Empty() {
		t.Fatal("a populated map compares equal to the empty one")
	}
	other := RefMap{Head: "refs/heads/dev", Refs: m.Refs}
	if m.Equal(other) {
		t.Fatal("maps with different HEAD compare equal")
	}
}

func TestParseRefMapRejects(t *testing.T) {
	for name, data := range map[string]string{
		"no final newline":   oidA + " refs/heads/main",
		"no separator":       oidA + "\n",
		"blank line":         "\n",
		"short oid":          "abc refs/heads/main\n",
		"upper-case oid":     strings.ToUpper(oidA) + " refs/heads/main\n",
		"not under refs":     oidA + " heads/main\n",
		"bare refs/":         oidA + " refs/\n",
		"space in name":      oidA + " refs/heads/a b\n",
		"control character":  oidA + " refs/heads/a\tb\n",
		"unsorted":           oidA + " refs/heads/b\n" + oidA + " refs/heads/a\n",
		"duplicate":          oidA + " refs/heads/a\n" + oidB + " refs/heads/a\n",
		"HEAD not first":     oidA + " refs/heads/a\nHEAD refs/heads/a\n",
		"HEAD without refs/": "HEAD main\n",
	} {
		if m, err := ParseRefMap([]byte(data)); err == nil {
			t.Errorf("%s: accepted as %v", name, m)
		}
	}
}

// The codec is a bijection on what it accepts, and never panics.
func FuzzRefMapCodec(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("HEAD refs/heads/main\n" + oidA + " refs/heads/main\n"))
	f.Add([]byte(oidA + " refs/heads/a\n" + oidB + " refs/tags/v1\n"))
	f.Add([]byte(oidA + " refs/heads/\xff\xfe\n"))
	f.Add([]byte("HEAD refs/heads/x\n"))
	f.Add([]byte(strings.Repeat("c", 64) + " refs/heads/sha256\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := ParseRefMap(data)
		if err != nil {
			return
		}
		enc := m.Encode()
		if !bytes.Equal(enc, data) {
			t.Fatalf("Encode(Parse(x)) != x:\n x  %q\n got %q", data, enc)
		}
		again, err := ParseRefMap(enc)
		if err != nil || !again.Equal(m) {
			t.Fatalf("re-parse differs: %v, %v", again, err)
		}
	})
}

func TestChangeLineCodec(t *testing.T) {
	for _, c := range []Change{
		{Kind: KindCreate, Ref: "refs/heads/main", New: oidA},
		{Kind: KindUpdate, Ref: "refs/heads/main", Old: oidA, New: oidB},
		{Kind: KindForce, Ref: "refs/tags/v1", Old: oidA, New: oidB, Archive: "refs/ghmirror/archive/17/tags/v1"},
		{Kind: KindDelete, Ref: "refs/heads/a/b", Old: oidB, Archive: "refs/ghmirror/archive/17/heads/a/b"},
		{Kind: KindDelete, Ref: "refs/heads/unarchived", Old: oidB},
	} {
		got, ok := parseChange(c.String())
		if !ok || got != c {
			t.Errorf("parseChange(%q) = %+v, %v", c.String(), got, ok)
		}
	}
	for _, line := range []string{
		"", "snapshot", "create refs/heads/main",
		"rename refs/heads/a " + oidA + " " + oidB,
		"create heads/main - " + oidA,
		"update refs/heads/main xyz " + oidA,
		"update refs/heads/main " + oidA + " " + oidB + " refs/heads/not-an-archive",
		"update refs/heads/main " + oidA + " " + oidB + " refs/ghmirror/archive/1/heads/main extra",
	} {
		if c, ok := parseChange(line); ok {
			t.Errorf("parseChange(%q) accepted: %+v", line, c)
		}
	}
}

func FuzzParseChange(f *testing.F) {
	f.Add("create refs/heads/main - " + oidA)
	f.Add("force refs/tags/v1 " + oidA + " " + oidB + " refs/ghmirror/archive/1/tags/v1")
	f.Add("snapshot")
	f.Fuzz(func(t *testing.T, line string) {
		c, ok := parseChange(line)
		if !ok {
			return
		}
		if c.String() != line {
			t.Fatalf("String(parse(x)) != x: %q vs %q", c.String(), line)
		}
	})
}

func TestParseLsRemote(t *testing.T) {
	out := "ref: refs/heads/main\tHEAD\n" +
		oidA + "\tHEAD\n" +
		oidA + "\trefs/heads/main\n" +
		oidB + "\trefs/heads/a/b\n" +
		oidB + "\trefs/tags/v1\n" +
		oidA + "\trefs/tags/v1^{}\n" +
		oidA + "\trefs/pull/1/head\n"
	rs, err := parseLsRemote([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"refs/heads/main": oidA, "refs/heads/a/b": oidB, "refs/tags/v1": oidB}
	if rs.head != "refs/heads/main" || !reflect.DeepEqual(rs.refs, want) {
		t.Fatalf("parseLsRemote = %+v", rs)
	}

	// A HEAD that is not a branch is unknown, not an error.
	rs, err = parseLsRemote([]byte("ref: refs/remotes/origin/x\tHEAD\n"))
	if err != nil || rs.head != "" || len(rs.refs) != 0 {
		t.Fatalf("detached-ish HEAD: %+v, %v", rs, err)
	}
	if rs, err = parseLsRemote(nil); err != nil || rs.head != "" || len(rs.refs) != 0 {
		t.Fatalf("empty listing: %+v, %v", rs, err)
	}
	for _, bad := range []string{"garbage\n", "nothex\trefs/heads/main\n", oidA + "\trefs/heads/a b\n"} {
		if _, err := parseLsRemote([]byte(bad)); err == nil {
			t.Errorf("parseLsRemote accepted %q", bad)
		}
	}
}

func FuzzParseLsRemote(f *testing.F) {
	f.Add([]byte("ref: refs/heads/main\tHEAD\n" + oidA + "\trefs/heads/main\n"))
	f.Add([]byte(oidA + "\trefs/tags/v1^{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		rs, err := parseLsRemote(data)
		if err != nil {
			return
		}
		// Whatever is accepted must be storable in a snapshot.
		m := RefMap{Head: rs.head, Refs: rs.refs}
		if _, err := ParseRefMap(m.Encode()); err != nil {
			t.Fatalf("accepted listing does not round-trip: %v", err)
		}
	})
}

func TestParseArchiveRef(t *testing.T) {
	a, ok := parseArchiveRef("refs/ghmirror/archive/1700000000/heads/feat/x", oidA)
	if !ok || a.TS != 1700000000 || a.Name != "refs/heads/feat/x" || a.OID != oidA {
		t.Fatalf("parseArchiveRef = %+v, %v", a, ok)
	}
	if got := archiveRefName(a.TS, a.Name); got != a.Ref {
		t.Fatalf("archiveRefName = %s", got)
	}
	for _, ref := range []string{
		"refs/heads/main",
		"refs/ghmirror/archive/",
		"refs/ghmirror/archive/12",
		"refs/ghmirror/archive/12/heads/",
		"refs/ghmirror/archive/12/pull/1",
		"refs/ghmirror/archive/x/heads/a",
		"refs/ghmirror/archive/012/heads/a",
		"refs/ghmirror/archive/+12/heads/a",
	} {
		if a, ok := parseArchiveRef(ref, oidA); ok {
			t.Errorf("parseArchiveRef(%q) accepted: %+v", ref, a)
		}
	}
}
