package render

import (
	"fmt"
	"strings"

	fdiff "github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Diff limits (§14.2): past these, files are listed without their lines.
const (
	MaxDiffFiles     = 300
	MaxDiffFileLines = 2000
	MaxDiffLines     = 20000
	diffContext      = 3
)

// DiffLine is one row of a unified diff.
type DiffLine struct {
	Kind     byte // ' ' context, '+' added, '-' removed, '@' hunk separator
	Old, New int  // line numbers (0 when not applicable)
	Text     string
}

// FileDiff is one file in a commit's diff.
type FileDiff struct {
	From, To   string // paths; empty for an added (From) or deleted (To) file
	Status     string // added, deleted, modified, renamed
	Binary     bool
	Adds, Dels int
	Lines      []DiffLine
	Omitted    bool // lines left out because of the limits
}

// Name is the path to show for the file.
func (f FileDiff) Name() string {
	switch {
	case f.Status == "renamed":
		return f.From + " → " + f.To
	case f.To != "":
		return f.To
	}
	return f.From
}

// DiffStats sums a diff.
type DiffStats struct {
	Files, Adds, Dels int
	Truncated         bool // some files were listed without lines
}

// BuildDiff turns a go-git patch into display rows, applying the limits.
func BuildDiff(p *object.Patch) ([]FileDiff, DiffStats) {
	var (
		out   []FileDiff
		stats DiffStats
		total int
	)
	for i, fp := range p.FilePatches() {
		from, to := fp.Files()
		fd := FileDiff{Binary: fp.IsBinary()}
		if from != nil {
			fd.From = from.Path()
		}
		if to != nil {
			fd.To = to.Path()
		}
		switch {
		case from == nil:
			fd.Status = "added"
		case to == nil:
			fd.Status = "deleted"
		case fd.From != fd.To:
			fd.Status = "renamed"
		default:
			fd.Status = "modified"
		}

		chunks := fp.Chunks()
		for _, c := range chunks {
			n := countLines(c.Content())
			switch c.Type() {
			case fdiff.Add:
				fd.Adds += n
			case fdiff.Delete:
				fd.Dels += n
			}
		}
		stats.Adds += fd.Adds
		stats.Dels += fd.Dels

		switch {
		case fd.Binary:
		case i >= MaxDiffFiles, fd.Adds+fd.Dels > MaxDiffFileLines, total >= MaxDiffLines:
			fd.Omitted = true
			stats.Truncated = true
		default:
			fd.Lines = hunks(chunks)
			total += len(fd.Lines)
		}
		out = append(out, fd)
	}
	stats.Files = len(out)
	return out, stats
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return []string{""}
	}
	return strings.Split(s, "\n")
}

// hunks turns diff chunks into rows, keeping diffContext lines of context
// around changes and collapsing the rest into "@" separator rows.
func hunks(chunks []fdiff.Chunk) []DiffLine {
	var (
		rows     []DiffLine
		old, new = 1, 1
	)
	sep := func() {
		rows = append(rows, DiffLine{Kind: '@', Text: fmt.Sprintf("@@ -%d +%d @@", old, new)})
	}
	for i, c := range chunks {
		if c.Content() == "" {
			continue
		}
		lines := splitLines(c.Content())
		switch c.Type() {
		case fdiff.Add:
			for _, l := range lines {
				rows = append(rows, DiffLine{Kind: '+', New: new, Text: l})
				new++
			}
		case fdiff.Delete:
			for _, l := range lines {
				rows = append(rows, DiffLine{Kind: '-', Old: old, Text: l})
				old++
			}
		case fdiff.Equal:
			first, last := i == 0, i == len(chunks)-1
			keepHead, keepTail := diffContext, diffContext
			if first {
				keepHead = 0
			}
			if last {
				keepTail = 0
			}
			if len(lines) <= keepHead+keepTail {
				for _, l := range lines {
					rows = append(rows, DiffLine{Kind: ' ', Old: old, New: new, Text: l})
					old++
					new++
				}
				continue
			}
			for _, l := range lines[:keepHead] {
				rows = append(rows, DiffLine{Kind: ' ', Old: old, New: new, Text: l})
				old++
				new++
			}
			skipped := len(lines) - keepHead - keepTail
			old += skipped
			new += skipped
			if !last {
				sep()
			}
			for _, l := range lines[len(lines)-keepTail:] {
				rows = append(rows, DiffLine{Kind: ' ', Old: old, New: new, Text: l})
				old++
				new++
			}
		}
	}
	return rows
}
