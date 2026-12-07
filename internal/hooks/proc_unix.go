//go:build unix

package hooks

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// basePath is the hook's whole PATH on Unix (§9.2).
func baseEnv(_ string, extraPath string) []string {
	path := "/usr/local/bin:/usr/bin:/bin"
	if extraPath != "" {
		path = extraPath + ":" + path
	}
	return []string{"PATH=" + path}
}

// procGroup puts the hook in its own process group so a timeout can kill
// everything it started (§9.2 step 4).
type procGroup struct{ cmd *exec.Cmd }

func newProcGroup(cmd *exec.Cmd, cred *Credential) (*procGroup, error) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if cred != nil {
		// An empty Groups list drops the server's supplementary groups.
		attr.Credential = &syscall.Credential{Uid: cred.UID, Gid: cred.GID, Groups: []uint32{}}
	}
	cmd.SysProcAttr = attr
	return &procGroup{cmd: cmd}, nil
}

// started runs right after cmd.Start.
func (p *procGroup) started() error { return nil }

// kill kills the whole group. The group id is the leader's pid (Setpgid).
func (p *procGroup) kill() {
	if p.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
}

// close releases what the group holds. Leftover members of the group (a
// hook that backgrounded something and exited) are killed too: the hook's
// lifetime ends with its leader.
func (p *procGroup) close() { p.kill() }

// handOver gives the checkout to the hooks user, so the hook can write in
// its own working directory.
func handOver(dir string, cred *Credential) error {
	if cred == nil {
		return nil
	}
	return filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, int(cred.UID), int(cred.GID))
	})
}
