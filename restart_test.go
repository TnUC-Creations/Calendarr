package main

import (
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRestartThatNeverHappensStopsBlockingSyncs(t *testing.T) {
	startWithPassword(t, "")
	_ = os.MkdirAll(dataPath(logsDir), 0755)
	old := restartGrace
	restartGrace = 30 * time.Millisecond
	t.Cleanup(func() { restartGrace = old })

	op, ok := tryBeginOperation("restart", "Service restart")
	if !ok {
		t.Fatal("could not begin")
	}
	releaseIfStillHere(op)
	if !getOperationState().Active {
		t.Fatal("released before the restart had time to happen")
	}
	for i := 0; i < 100 && getOperationState().Active; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if getOperationState().Active {
		finishOperation(op.ID)
		t.Fatal("syncing is still blocked")
	}
	time.Sleep(20 * time.Millisecond)
	if log, _ := os.ReadFile(currentLogFile()); !strings.Contains(string(log), "did not happen") {
		t.Fatalf("nothing in the log: %s", log)
	}
}

func TestSettingsRefuseAPortAnotherProgramUses(t *testing.T) {
	startWithPassword(t, "")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	taken := l.Addr().(*net.TCPAddr).Port
	body := postSettings(t, url.Values{"web_port": {strconv.Itoa(taken)}, "run_interval_hours": {"6"}})
	if msg, _ := body["message"].(string); body["ok"] != false || !strings.Contains(msg, strconv.Itoa(taken)) {
		t.Fatalf("accepted a port in use: %v", body)
	}
	// The port Calendarr itself listens on is in use too, and must stay allowed.
	activeWebPort = taken
	t.Cleanup(func() { activeWebPort = 0 })
	if body := postSettings(t, url.Values{"web_port": {strconv.Itoa(taken)}, "run_interval_hours": {"6"}}); body["ok"] != true {
		t.Fatalf("refused its own port: %v", body)
	}
}
