//go:build windows

package hooks

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// baseEnv is the hook's environment floor on Windows. Nothing comes from the
// server's own environment (which may hold mirror tokens), but Windows
// programs need SystemRoot to start at all, and cmd/PowerShell need their
// system directories on PATH. TEMP/TMP point into the throwaway checkout.
func baseEnv(dir string, extraPath string) []string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	sys32 := filepath.Join(root, "System32")
	path := sys32 + ";" + root + ";" + filepath.Join(sys32, "Wbem") + ";" +
		filepath.Join(sys32, `WindowsPowerShell\v1.0`)
	if extraPath != "" {
		path = extraPath + ";" + path
	}
	return []string{
		"SystemRoot=" + root,
		"ComSpec=" + filepath.Join(sys32, "cmd.exe"),
		"PATH=" + path,
		"PATHEXT=.COM;.EXE;.BAT;.CMD",
		"TEMP=" + dir,
		"TMP=" + dir,
		"USERPROFILE=" + dir,
	}
}

// procGroup runs the hook in a Job Object, so a timeout kills every process
// it started and none outlives the job (§9.2 step 4). The process is created
// suspended and only resumed once it's in the job, so it can't spawn a child
// that escapes.
type procGroup struct {
	cmd *exec.Cmd
	job windows.Handle
}

func newProcGroup(cmd *exec.Cmd, cred *Credential) (*procGroup, error) {
	if cred != nil {
		return nil, errors.New("hooks: privilege drop is not supported on Windows")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("hooks: create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("hooks: configure job object: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
	return &procGroup{cmd: cmd, job: job}, nil
}

// started puts the suspended process in the job and resumes it. On failure
// the process is killed: it never ran a single instruction of the hook.
func (p *procGroup) started() error {
	pid := uint32(p.cmd.Process.Pid)
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = p.cmd.Process.Kill()
		return fmt.Errorf("hooks: open process: %w", err)
	}
	defer windows.CloseHandle(h)
	if err := windows.AssignProcessToJobObject(p.job, h); err != nil {
		_ = p.cmd.Process.Kill()
		return fmt.Errorf("hooks: assign to job: %w", err)
	}
	if err := resumeProcess(pid); err != nil {
		_ = p.cmd.Process.Kill()
		return err
	}
	return nil
}

// resumeProcess resumes the threads of a process created suspended. os/exec
// doesn't expose the main thread handle, so find it with a snapshot.
func resumeProcess(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("hooks: thread snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	te := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := 0
	for err = windows.Thread32First(snap, &te); err == nil; err = windows.Thread32Next(snap, &te) {
		if te.OwnerProcessID != pid {
			continue
		}
		th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
		if err != nil {
			return fmt.Errorf("hooks: open thread: %w", err)
		}
		_, rerr := windows.ResumeThread(th)
		_ = windows.CloseHandle(th)
		if rerr != nil {
			return fmt.Errorf("hooks: resume thread: %w", rerr)
		}
		resumed++
	}
	if resumed == 0 {
		return errors.New("hooks: no thread found to resume")
	}
	return nil
}

// kill terminates every process in the job.
func (p *procGroup) kill() {
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
	}
}

// close kills anything left in the job (KILL_ON_JOB_CLOSE) and frees it.
func (p *procGroup) close() {
	if p.job != 0 {
		_ = windows.CloseHandle(p.job)
		p.job = 0
	}
}

// handOver: no privilege drop on Windows, so nothing to hand over.
func handOver(string, *Credential) error { return nil }
