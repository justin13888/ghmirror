// Package readme reads README.md the way the tests that hold it to the
// code need: by section, as fenced code blocks, command lines, table rows
// and inline code. It understands only the Markdown the README uses.
package readme

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Section is the text under one heading, subsections included.
type Section struct {
	// Title is the heading without its `#` marks.
	Title string
	// Body is everything up to the next heading of the same or a higher
	// level.
	Body string
}

// Command is one command line of a `bash` block.
type Command struct {
	// Line is the command with continuation lines joined and the trailing
	// comment removed.
	Line string
	// Comment is the text after ` # `, if any.
	Comment string
}

var (
	heading = regexp.MustCompile(`^(#{1,6}) +(.+?)\s*$`)
	fence   = regexp.MustCompile("^```([a-z]*)\\s*$")
	inline  = regexp.MustCompile("`([^`\n]+)`")
	bold    = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
)

// Load reads the file and returns the section with each heading that
// contains want (compared without case), in order. A heading that is
// missing or matched twice is an error: a renamed section must not silently
// empty a check.
func Load(path string, want ...string) ([]Section, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a test names its own repository's README
	if err != nil {
		return nil, err
	}
	all := sections(string(data))
	out := make([]Section, 0, len(want))
	for _, w := range want {
		var found []Section
		for _, s := range all {
			if strings.Contains(strings.ToLower(s.Title), strings.ToLower(w)) {
				found = append(found, s)
			}
		}
		if len(found) != 1 {
			return nil, fmt.Errorf("%s: %d sections have a heading containing %q, want exactly one", path, len(found), w)
		}
		out = append(out, found[0])
	}
	return out, nil
}

// Whole returns the file as one section.
func Whole(path string) (Section, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: as in Load
	return Section{Title: path, Body: string(data)}, err
}

func sections(text string) []Section {
	type open struct {
		level int
		title string
		start int
	}
	lines := strings.Split(text, "\n")
	var out []Section
	var stack []open
	closeTo := func(level, end int) {
		for len(stack) > 0 && stack[len(stack)-1].level >= level {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			out = append(out, Section{Title: top.title, Body: strings.Join(lines[top.start:end], "\n")})
		}
	}
	fenced := false
	for i, line := range lines {
		if fence.MatchString(line) {
			fenced = !fenced
		}
		if m := heading.FindStringSubmatch(line); m != nil && !fenced {
			closeTo(len(m[1]), i)
			stack = append(stack, open{level: len(m[1]), title: m[2], start: i + 1})
		}
	}
	closeTo(0, len(lines))
	return out
}

// Blocks returns the contents of the fenced code blocks in that language.
func (s Section) Blocks(lang string) []string {
	var out []string
	var cur []string
	in, keep := false, false
	for line := range strings.SplitSeq(s.Body, "\n") {
		m := fence.FindStringSubmatch(line)
		switch {
		case m != nil && !in:
			in, keep, cur = true, m[1] == lang, nil
		case m != nil:
			if keep {
				out = append(out, strings.Join(cur, "\n")+"\n")
			}
			in = false
		case in:
			cur = append(cur, line)
		}
	}
	return out
}

// Commands returns the command lines of the `bash` blocks, in order.
func (s Section) Commands() []Command {
	var out []Command
	for _, block := range s.Blocks("bash") {
		block = strings.ReplaceAll(block, "\\\n", " ")
		for line := range strings.SplitSeq(block, "\n") {
			line, comment, _ := strings.Cut(line, " # ")
			if line = strings.Join(strings.Fields(line), " "); line != "" {
				out = append(out, Command{Line: line, Comment: strings.TrimSpace(comment)})
			}
		}
	}
	return out
}

// prose is the body without its fenced blocks.
func (s Section) prose() string {
	var out []string
	in := false
	for line := range strings.SplitSeq(s.Body, "\n") {
		if fence.MatchString(line) {
			in = !in
			continue
		}
		if !in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// Inline returns the inline code spans outside fenced blocks.
func (s Section) Inline() []string { return submatches(inline, s.prose()) }

// Bold returns the bold phrases: what the README says a page shows.
func (s Section) Bold() []string { return submatches(bold, s.prose()) }

func submatches(re *regexp.Regexp, text string) []string {
	var out []string
	for _, m := range re.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	return out
}

// Rows returns the cells of every table row in the section, without the
// header and its rule. Backticks are kept: a cell says what is code.
func (s Section) Rows() [][]string {
	var out [][]string
	seen := 0
	for line := range strings.SplitSeq(s.prose(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			seen = 0
			continue
		}
		if seen++; seen <= 2 {
			continue // header and rule
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		out = append(out, cells)
	}
	return out
}

// Code returns the first inline code span of a table cell, or "".
func Code(cell string) string {
	if m := inline.FindStringSubmatch(cell); m != nil {
		return m[1]
	}
	return ""
}
