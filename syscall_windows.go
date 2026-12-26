package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// detachedFlags create a process completely outside the Windows service's Job
// Object.
// CREATE_BREAKAWAY_FROM_JOB (0x01000000) — escapes the job so the batch file
//   is not killed when the service stops itself (SCM sets BREAKAWAY_OK).
// CREATE_NEW_PROCESS_GROUP (0x00000200) — isolates signal handling.
// CREATE_NO_WINDOW      (0x08000000) — no console window (cmd runs headless).
var detachedFlags uint32 = 0x01000000 | 0x00000200 | 0x08000000

// runDetachedScript writes a batch file to dir and runs it so that it outlives
// this process, including under NSSM. It is started by name from its own folder,
// so no character in the folder's path can break the command line.
func runDetachedScript(dir, name, script string, env ...string) error {
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(script, "\n", "\r\n")), 0644); err != nil {
		return err
	}
	cmd := exec.Command("cmd", "/d", "/c", `.\`+name)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedFlags}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}
