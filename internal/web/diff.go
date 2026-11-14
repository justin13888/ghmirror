package web

import (
	"strings"
)

// diffLine is one line of a patch with the class that colours it.
type diffLine struct {
	// Class is add, del, hunk, meta or ctx.
	Class string
	Text  string
}

// diffFile is the part of a patch about one file.
type diffFile struct {
	// Name is what follows "diff --git" on the header line, as git printed
	// it (quoted when the name has unusual bytes).
	Name  string
	Lines []diffLine
}

// parseDiff splits unified diff text into files and classified lines. It
// only looks at how each line starts, and everything it returns is
// rendered as text: a patch can say anything without changing the page.
func parseDiff(patch []byte) []diffFile {
	if len(patch) == 0 {
		return nil
	}
	text := strings.ToValidUTF8(strings.TrimSuffix(string(patch), "\n"), "�")
	var files []diffFile
	inHunk := false
	for line := range strings.SplitSeq(text, "\n") {
		if name, ok := strings.CutPrefix(line, "diff --git "); ok {
			files = append(files, diffFile{Name: name})
			inHunk = false
			continue
		}
		if len(files) == 0 {
			files = append(files, diffFile{Name: "(patch)"})
		}
		file := &files[len(files)-1]
		class := "meta"
		switch {
		case strings.HasPrefix(line, "@@"):
			class, inHunk = "hunk", true
		case !inHunk:
		case strings.HasPrefix(line, "+"):
			class = "add"
		case strings.HasPrefix(line, "-"):
			class = "del"
		case strings.HasPrefix(line, `\`):
		default:
			class = "ctx"
		}
		file.Lines = append(file.Lines, diffLine{Class: class, Text: line})
	}
	return files
}
