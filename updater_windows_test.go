package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The update script calls net, sc and ping. Copies of this test program stand in
// for them, so the real script runs without touching a real service.
func init() {
	dir := os.Getenv("CALENDARR_TEST_FAKE")
	// cmd passes the name as typed, so it can come with or without .exe.
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	if dir == "" || strings.HasSuffix(name, ".test") {
		return
	}
	state := filepath.Join(dir, "state.txt")
	note := func(s string) {
		f, _ := os.OpenFile(filepath.Join(dir, "calls.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		fmt.Fprintln(f, s)
		f.Close()
	}
	exe, _ := os.ReadFile(os.Getenv("CALENDARR_EXE"))
	switch name {
	case "net":
		note(os.Args[1] + " " + string(exe))
		if os.Args[1] == "stop" {
			if os.Getenv("CALENDARR_TEST_STOP_FAILS") != "" {
				os.Exit(2)
			}
			_ = os.WriteFile(state, []byte("STOPPED"), 0644)
			os.Exit(0)
		}
		switch string(exe) {
		case "WONT-START":
			os.Exit(2)
		case "DIES":
			_ = os.WriteFile(state, []byte("STOPPED"), 0644)
		default:
			_ = os.WriteFile(state, []byte("RUNNING"), 0644)
		}
	case "sc":
		s, _ := os.ReadFile(state)
		fmt.Printf("        STATE              : 4  %s\n", s)
	case "ping":
		if os.Getenv("CALENDARR_TEST_PING_WAITS") != "" {
			time.Sleep(300 * time.Millisecond)
		}
	case "calendarr-update":
		fmt.Println(os.Getenv("CALENDARR_TEST_VERSION"))
		if os.Getenv("CALENDARR_TEST_VERSION") == "" {
			os.Exit(3)
		}
	}
	os.Exit(0)
}

func copyTestProgram(t *testing.T, to string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err == nil {
		err = os.WriteFile(to, data, 0755)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// fakeService puts the stand-ins first on PATH and returns their folder.
func fakeService(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"net.exe", "sc.exe", "ping.exe"} {
		copyTestProgram(t, filepath.Join(dir, name))
	}
	t.Setenv("CALENDARR_TEST_FAKE", dir)
	t.Setenv("PATH", dir+";"+os.Getenv("PATH"))
	old := detachedFlags
	detachedFlags &^= 0x01000000 // test runners don't allow leaving their job
	t.Cleanup(func() { detachedFlags = old })
	return dir
}

func waitGone(t *testing.T, path string) {
	t.Helper()
	for i := 0; i < 150; i++ {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s is still there, so the script never finished", filepath.Base(path))
}

func TestUpdateScriptOutcomes(t *testing.T) {
	fake := fakeService(t)
	for _, tc := range []struct{ dir, newExe, stopFails, wantExe, wantCalls, wantLog string }{
		{"plain", "NEW", "", "NEW", "stop NEW|start NEW", "Complete."},
		{"Program Files (x86)", "NEW", "", "NEW", "stop NEW|start NEW", "Complete."},
		{"Tools & Apps", "NEW", "", "NEW", "stop NEW|start NEW", "Complete."},
		{"Média", "NEW", "", "NEW", "stop NEW|start NEW", "Complete."},
		{"50%off% ^!", "NEW", "", "NEW", "stop NEW|start NEW", "Complete."},
		{"crashes at start", "DIES", "", "OLD", "stop DIES|start DIES|stop DIES|start OLD", "Putting the previous version back"},
		{"refuses & to start", "WONT-START", "", "OLD", "stop WONT-START|start WONT-START|stop WONT-START|start OLD", "Putting the previous version back"},
		{"will not stop", "NEW", "1", "NEW", "stop NEW", "did not stop"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			t.Setenv("CALENDARR_TEST_STOP_FAILS", tc.stopFails)
			_ = os.Remove(filepath.Join(fake, "calls.txt"))
			dir := filepath.Join(t.TempDir(), tc.dir)
			exe, update := filepath.Join(dir, "calendarr.exe"), filepath.Join(dir, "calendarr-update.exe")
			logPath := filepath.Join(dir, updateLogFile)
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(exe, []byte("OLD"), 0755)
			_ = os.WriteFile(update, []byte(tc.newExe), 0755)
			if _, err := swapExecutable(exe, update); err != nil {
				t.Fatal(err)
			}
			if err := runDetachedScript(dir, "_update.bat", updateScript,
				"CALENDARR_EXE="+exe, "CALENDARR_LOG="+logPath, "CALENDARR_SERVICE=CalendarrTestOnly"); err != nil {
				t.Fatal(err)
			}
			waitGone(t, filepath.Join(dir, "_update.bat"))
			got, _ := os.ReadFile(exe)
			calls, _ := os.ReadFile(filepath.Join(fake, "calls.txt"))
			log, _ := os.ReadFile(logPath)
			if string(got) != tc.wantExe {
				t.Errorf("calendarr.exe is %q, want %q", got, tc.wantExe)
			}
			if c := strings.ReplaceAll(strings.TrimSpace(string(calls)), "\n", "|"); c != tc.wantCalls {
				t.Errorf("service calls %q, want %q", c, tc.wantCalls)
			}
			if !strings.Contains(string(log), tc.wantLog) {
				t.Errorf("log is missing %q:\n%s", tc.wantLog, log)
			}
		})
	}
}

func TestRestartScriptStopsThenStarts(t *testing.T) {
	fake := fakeService(t)
	dir := filepath.Join(t.TempDir(), "A & B 100%")
	_ = os.MkdirAll(dir, 0755)
	if err := runDetachedScript(dir, "_restart.bat", restartScript, "CALENDARR_SERVICE=CalendarrTestOnly"); err != nil {
		t.Fatal(err)
	}
	waitGone(t, filepath.Join(dir, "_restart.bat"))
	calls, _ := os.ReadFile(filepath.Join(fake, "calls.txt"))
	if got := strings.Fields(string(calls)); strings.Join(got, " ") != "stop start" {
		t.Fatalf("calls = %q", got)
	}
}

// holdOpen keeps a file open the way a virus scanner might.
func holdOpen(t *testing.T, path string) (release func()) {
	t.Helper()
	p, _ := syscall.UTF16PtrFromString(path)
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { syscall.CloseHandle(h) }
}

func TestSwapFailureLeavesTheOldVersion(t *testing.T) {
	for _, locked := range []string{"calendarr.exe", "calendarr-update.exe"} {
		dir := t.TempDir()
		exe, update := filepath.Join(dir, "calendarr.exe"), filepath.Join(dir, "calendarr-update.exe")
		_ = os.WriteFile(exe, []byte("OLD"), 0755)
		_ = os.WriteFile(update, []byte("NEW"), 0755)
		release := holdOpen(t, filepath.Join(dir, locked))
		_, err := swapExecutable(exe, update)
		release()
		if err == nil {
			t.Fatalf("%s was locked but the swap reported success", locked)
		}
		if got, _ := os.ReadFile(exe); string(got) != "OLD" {
			t.Fatalf("%s locked: calendarr.exe is now %q", locked, got)
		}
	}
}

func TestSwapWorksWhileTheOldVersionRunsAndCanBeUndone(t *testing.T) {
	dir := t.TempDir()
	exe, update := filepath.Join(dir, "calendarr.exe"), filepath.Join(dir, "calendarr-update.exe")
	system, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), "System32", "ping.exe"))
	if err != nil {
		t.Skip(err)
	}
	_ = os.WriteFile(exe, system, 0755)
	_ = os.WriteFile(update, []byte("NEW"), 0755)
	proc := exec.Command(exe, "127.0.0.1", "-n", "30")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Process.Kill(); _ = proc.Wait() }()
	undo, err := swapExecutable(exe, update)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "NEW" {
		t.Fatal("the new version is not in place")
	}
	undo()
	if got, _ := os.ReadFile(exe); len(got) != len(system) {
		t.Fatal("undo did not bring the old version back")
	}
}

func TestDownloadMustRunAndBeTheOfferedVersion(t *testing.T) {
	t.Setenv("CALENDARR_TEST_FAKE", t.TempDir())
	update := filepath.Join(t.TempDir(), "calendarr-update.exe")
	copyTestProgram(t, update)
	for printed, ok := range map[string]bool{"Calendarr v9.9.9": true, "Calendarr v1.0.0": false, "": false} {
		t.Setenv("CALENDARR_TEST_VERSION", printed)
		if err := checkUpdateRuns(update, "9.9.9"); (err == nil) != ok {
			t.Errorf("prints %q: err = %v", printed, err)
		}
	}
	junk := filepath.Join(t.TempDir(), "calendarr-update.exe")
	_ = os.WriteFile(junk, []byte("MZ not a program"), 0755)
	if err := checkUpdateRuns(junk, "9.9.9"); err == nil {
		t.Error("a file that is not a program was accepted")
	}
}

func TestFailedLaunchLeavesNoScript(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("ComSpec", "")
	dir := t.TempDir()
	err := runDetachedScript(dir, "_restart.bat", restartScript)
	if err == nil {
		t.Skip("cmd was still found")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "_restart.bat")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the script was left behind")
	}
}

// Windows inspects a program for a moment after it stops. That used to be enough
// to leave the broken version in place.
func TestRollBackWaitsForAFileThatIsBrieflyInUse(t *testing.T) {
	fake := fakeService(t)
	t.Setenv("CALENDARR_TEST_PING_WAITS", "1")
	dir := t.TempDir()
	exe, update := filepath.Join(dir, "calendarr.exe"), filepath.Join(dir, "calendarr-update.exe")
	_ = os.WriteFile(exe, []byte("OLD"), 0755)
	_ = os.WriteFile(update, []byte("WONT-START"), 0755)
	if _, err := swapExecutable(exe, update); err != nil {
		t.Fatal(err)
	}
	release := holdOpen(t, exe)
	if err := runDetachedScript(dir, "_update.bat", updateScript,
		"CALENDARR_EXE="+exe, "CALENDARR_LOG="+filepath.Join(dir, updateLogFile), "CALENDARR_SERVICE=CalendarrTestOnly"); err != nil {
		release()
		t.Fatal(err)
	}
	// Let go only after the first attempt: the second stop comes right before it.
	for i := 0; i < 300; i++ {
		calls, _ := os.ReadFile(filepath.Join(fake, "calls.txt"))
		if strings.Count(string(calls), "stop") == 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(time.Second)
	release()
	waitGone(t, filepath.Join(dir, "_update.bat"))
	calls, _ := os.ReadFile(filepath.Join(fake, "calls.txt"))
	if got, _ := os.ReadFile(exe); string(got) != "OLD" || !strings.HasSuffix(strings.TrimSpace(string(calls)), "start OLD") {
		t.Fatalf("calendarr.exe is %q after:\n%s", got, calls)
	}
}

func TestSwapWaitsForAFileThatIsBrieflyInUse(t *testing.T) {
	for _, locked := range []string{"calendarr.exe", "calendarr-update.exe"} {
		dir := t.TempDir()
		exe, update := filepath.Join(dir, "calendarr.exe"), filepath.Join(dir, "calendarr-update.exe")
		_ = os.WriteFile(exe, []byte("OLD"), 0755)
		_ = os.WriteFile(update, []byte("NEW"), 0755)
		release := holdOpen(t, filepath.Join(dir, locked))
		time.AfterFunc(700*time.Millisecond, release)
		if _, err := swapExecutable(exe, update); err != nil {
			t.Fatalf("%s: %v", locked, err)
		}
		if got, _ := os.ReadFile(exe); string(got) != "NEW" {
			t.Fatalf("%s: calendarr.exe is %q", locked, got)
		}
	}
}
