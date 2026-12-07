package gitutil

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/object"
)

// TestBigRepoPathLog is an opt-in check of PathLog against `git log -- path`
// on a large real repository, the Go repository, reporting how long each walk
// takes. The synthetic histories in dag_test.go cover the same logic on every
// run; this one shows it holds, and stays fast, at ~70k commits. It is
// skipped unless SUPERFUND_BIGREPO names a clone of the Go repository (bare
// is fine):
//
//	git clone --bare https://github.com/golang/go.git golang.git
//	SUPERFUND_BIGREPO=$PWD/golang.git go test -run BigRepo -v ./internal/gitutil
func TestBigRepoPathLog(t *testing.T) {
	dir := os.Getenv("SUPERFUND_BIGREPO")
	if dir == "" {
		t.Skip("set SUPERFUND_BIGREPO to a large clone (e.g. the Go repository) to run")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	r, closeRepo, err := OpenSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRepo()
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"LICENSE",               // touched a handful of times in ~70k commits
		"src/cmd/go/main.go",    // deep, moderately busy
		"src/runtime",           // a busy directory
		"misc/does/not/exist",   // never existed: the old code walked all history
		"src/cmd/go/alldocs.go", // busy file
	}
	for _, p := range paths {
		t.Run(strings.ReplaceAll(p, "/", "_"), func(t *testing.T) {
			start := time.Now()
			var ours []string
			scanned, complete, err := PathLog(context.Background(), r.Storer, head.Hash(), p, 1<<30, func(c *object.Commit) error {
				ours = append(ours, c.Hash.String())
				return nil
			})
			took := time.Since(start)
			if err != nil || !complete {
				t.Fatalf("PathLog: complete=%v err=%v", complete, err)
			}

			gstart := time.Now()
			out, err := exec.Command("git", "-C", dir, "log", "--format=%H", head.Hash().String(), "--", p).Output()
			if err != nil {
				t.Fatal(err)
			}
			gitTook := time.Since(gstart)
			want := strings.Fields(string(out))
			t.Logf("%s: %d commits touch it; scanned %d in %v (git log: %v)", p, len(ours), scanned, took.Round(time.Millisecond), gitTook.Round(time.Millisecond))

			if len(ours) != len(want) {
				t.Fatalf("PathLog found %d commits, git log %d", len(ours), len(want))
			}
			wantSet := map[string]bool{}
			for _, h := range want {
				wantSet[h] = true
			}
			for _, h := range ours {
				if !wantSet[h] {
					t.Fatalf("PathLog listed %s, which git log doesn't", h)
				}
			}
		})
	}
}
