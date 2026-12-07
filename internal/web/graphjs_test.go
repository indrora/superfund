package web

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/gitutil/gittest"
)

// TestGraphGolden pins the encoded rows of a small generated history in
// testdata/graph_rows.golden, the input the JavaScript test draws from, so
// the server's encoding and the browser's parser are checked against the
// same rows. Set UPDATE_GOLDEN=1 to rewrite it after a deliberate change.
func TestGraphGolden(t *testing.T) {
	dag := gittest.Build(t, memory.NewStorage(), gittest.Options{Seed: 42, MainLen: 8, MaxDepth: 3, BranchPct: 50})
	l, err := layoutGraph(context.Background(), dag.Repo.Storer, dag.Tips, 1000)
	if err != nil || !l.Complete {
		t.Fatal(err, l.Complete)
	}
	var b strings.Builder
	for _, c := range l.Cells {
		b.WriteString(c.encode() + "\n")
	}
	path := filepath.Join("testdata", "graph_rows.golden")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(want), "\r\n", "\n") != b.String() {
		t.Errorf("rows differ from %s (UPDATE_GOLDEN=1 to accept)", path)
	}
}

// TestGraphJS runs the <sf-graph> tests (testdata/graph.test.mjs) under
// node, when it is installed.
func TestGraphJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	out, err := exec.Command(node, "--test", filepath.Join("testdata", "graph.test.mjs")).CombinedOutput()
	if err != nil {
		t.Fatalf("node --test: %v\n%s", err, out)
	}
}
