package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

// Query limits (§10.2): enough to be useful, small enough that one query
// can't tie up the box.
const (
	maxWallTime      = 5 * time.Second
	maxFilesShown    = 50
	maxChunksPerFile = 5
	shardMaxMatches  = 10_000
	totalMaxMatches  = 50_000
	maxQueryLen      = 1000
)

// ErrBadQuery wraps query syntax errors, which are the user's to fix.
var ErrBadQuery = errors.New("bad query")

// Request is one search.
type Request struct {
	Query string
	// Repo restricts the search to one repo (per-repo search). Its
	// visibility doesn't matter: whoever asks already has the URL.
	Repo string
	// Hidden repos are left out of a global search (unlisted ones).
	Hidden []string
}

// Results is a page of results.
type Results struct {
	Files      []File
	FileCount  int  // files that matched (may exceed len(Files))
	MatchCount int  // matches in total
	Truncated  bool // limits were hit; there may be more
	Took       time.Duration
}

// File is one matching file.
type File struct {
	Repo     string
	Path     string
	Branches []string // refs this version of the file is in
	Language string
	Chunks   []Chunk
	NameHit  bool // the file name itself matched
}

// Chunk is a run of consecutive lines with matches in it.
type Chunk struct {
	Lines []Line
}

// Line is one line of a chunk, split into plain and matching parts.
type Line struct {
	Number int
	Parts  []Part
}

// Part is a piece of a line.
type Part struct {
	Text string
	Hit  bool
}

// Search runs a zoekt query.
func (s *Service) Search(ctx context.Context, req Request) (*Results, error) {
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return &Results{}, nil
	}
	if len(q) > maxQueryLen {
		return nil, fmt.Errorf("%w: query is too long", ErrBadQuery)
	}
	parsed, err := query.Parse(q)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadQuery, err)
	}
	switch {
	case req.Repo != "":
		parsed = query.NewAnd(query.NewRepoSet(req.Repo), parsed)
	case len(req.Hidden) > 0:
		parsed = query.NewAnd(&query.Not{Child: query.NewRepoSet(req.Hidden...)}, parsed)
	}
	parsed = query.Simplify(parsed)

	opts := &zoekt.SearchOptions{
		MaxWallTime:        maxWallTime,
		ShardMaxMatchCount: shardMaxMatches,
		TotalMaxMatchCount: totalMaxMatches,
		MaxDocDisplayCount: maxFilesShown,
		ChunkMatches:       true,
		NumContextLines:    1,
	}
	ctx, cancel := context.WithTimeout(ctx, maxWallTime+time.Second)
	defer cancel()
	start := time.Now()
	res, err := s.searcher.Search(ctx, parsed, opts)
	if err != nil {
		return nil, err
	}
	out := &Results{
		FileCount:  res.Stats.FileCount,
		MatchCount: res.Stats.MatchCount,
		Took:       time.Since(start),
		Truncated: res.Stats.FilesSkipped > 0 || res.Stats.ShardsSkipped > 0 ||
			len(res.Files) >= maxFilesShown || res.Stats.FlushReason == zoekt.FlushReasonTimerExpired,
	}
	for _, fm := range res.Files {
		out.Files = append(out.Files, convert(fm))
	}
	return out, nil
}

func convert(fm zoekt.FileMatch) File {
	f := File{Repo: fm.Repository, Path: fm.FileName, Branches: fm.Branches, Language: fm.Language}
	for i, cm := range fm.ChunkMatches {
		if cm.FileName {
			f.NameHit = true
			continue
		}
		if i >= maxChunksPerFile {
			break
		}
		f.Chunks = append(f.Chunks, chunkLines(cm))
	}
	return f
}

// chunkLines splits a chunk's content into lines and marks the matched
// byte ranges.
func chunkLines(cm zoekt.ChunkMatch) Chunk {
	base := int(cm.ContentStart.ByteOffset)
	type span struct{ start, end int }
	var spans []span
	for _, r := range cm.Ranges {
		s, e := int(r.Start.ByteOffset)-base, int(r.End.ByteOffset)-base
		if s < 0 || e > len(cm.Content) || s >= e {
			continue
		}
		spans = append(spans, span{s, e})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })

	var ch Chunk
	content := cm.Content
	lineNo := int(cm.ContentStart.LineNumber)
	off := 0
	for len(content) > 0 || off == 0 {
		end := bytes.IndexByte(content, '\n')
		var line []byte
		if end < 0 {
			line, content = content, nil
		} else {
			line, content = content[:end], content[end+1:]
		}
		ln := Line{Number: lineNo}
		pos := 0 // within line
		for _, sp := range spans {
			s, e := sp.start-off, sp.end-off
			if e <= 0 || s >= len(line) {
				continue
			}
			s, e = max(s, 0), min(e, len(line))
			if s < pos {
				s = pos
			}
			if s >= e {
				continue
			}
			if s > pos {
				ln.Parts = append(ln.Parts, Part{Text: string(line[pos:s])})
			}
			ln.Parts = append(ln.Parts, Part{Text: string(line[s:e]), Hit: true})
			pos = e
		}
		if pos < len(line) {
			ln.Parts = append(ln.Parts, Part{Text: string(line[pos:])})
		}
		ch.Lines = append(ch.Lines, ln)
		off += len(line) + 1
		lineNo++
		if end < 0 {
			break
		}
	}
	return ch
}
