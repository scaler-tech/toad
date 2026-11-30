//go:build !windows

package mcphealth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProbe_StdioKillsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	s := helperStdioServer(t)
	s.Env["HELPER_GRANDCHILD_PID_FILE"] = pidFile

	r := Probe(context.Background(), "uvx-wrapped", s, nil, 10*time.Second)
	if !r.OK {
		t.Fatalf("expected OK, got %+v", r)
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("helper did not report grandchild pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("bad pid %q: %v", raw, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return // grandchild gone
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still alive after Probe returned (kill(0) err=%v)", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
