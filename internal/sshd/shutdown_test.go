package sshd

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// TestShutdownWaitsForSessions: a session that won't finish (a push stuck
// waiting for its client) is cut off when the grace period ends, and
// Shutdown returns only once its handler is done, so the caller can close
// the store without racing it.
func TestShutdownWaitsForSessions(t *testing.T) {
	e := setup(t)
	client, err := gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", e.port), &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(e.alice.signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, _ := sess.StdoutPipe()
	stdin, _ := sess.StdinPipe() // held open: the push never sends its commands
	defer stdin.Close()
	if err := sess.Start("git-receive-pack '/repo/stuck.git'"); err != nil {
		t.Fatal(err)
	}
	// The advertisement arriving means the handler is running.
	buf := make([]byte, 4)
	if _, err := io.ReadFull(out, buf); err != nil {
		t.Fatal(err)
	}
	if n := e.srv.Running(); n != 1 {
		t.Fatalf("%d sessions running, want 1", n)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = e.srv.Shutdown(ctx)
	if n := e.srv.Running(); n != 0 {
		t.Errorf("Shutdown returned with %d sessions still running", n)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("Shutdown took %v", took)
	}
}
