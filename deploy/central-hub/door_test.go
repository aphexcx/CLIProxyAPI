package centralhub

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDoorSuite runs the door's own tests (testtools/test_door.py) over HTTP
// on loopback against a fake hub: the stream rules, the refusals, the access
// line and the one-time enrollment. It skips when the interpreter lacks the
// image's packages (PyYAML, aiohttp, cryptography).
func TestDoorSuite(t *testing.T) {
	python := pythonForTests(t)
	if errProbe := exec.Command(python, "-I", "-c", "import aiohttp, cryptography").Run(); errProbe != nil {
		t.Skipf("the door's tests need %s with aiohttp and cryptography, as in the image: %v", python, errProbe)
	}
	cmd := exec.Command(python, "-I", filepath.Join("testtools", "test_door.py"))
	cmd.Env = []string{"PATH=/usr/bin:/bin", "DOOR_UNDER_TEST=door"}
	out, errRun := cmd.CombinedOutput()
	if errRun != nil {
		t.Fatalf("the door's tests failed: %v\n%s", errRun, out)
	}
}

// TestSupervisorExitsNonZeroWhenAChildEnds: when the hub or the door ends on
// its own, the supervisor stops the other and exits non-zero, so the machine
// restarts and boot checks everything again.
func TestSupervisorExitsNonZeroWhenAChildEnds(t *testing.T) {
	python := pythonForTests(t)
	dir := t.TempDir()
	// A "hub" that ends at once, and a "door" (door.py in the template dir) that would run for a minute.
	hub := filepath.Join(dir, "hub")
	if errWrite := os.WriteFile(hub, []byte("#!/bin/sh\nexit 3\n"), 0o700); errWrite != nil {
		t.Fatalf("write hub: %v", errWrite)
	}
	if errWrite := os.WriteFile(filepath.Join(dir, "door.py"), []byte("import time\ntime.sleep(60)\n"), 0o600); errWrite != nil {
		t.Fatalf("write door: %v", errWrite)
	}
	supervise, errAbs := filepath.Abs("supervise.py")
	if errAbs != nil {
		t.Fatalf("abs: %v", errAbs)
	}
	cmd := exec.Command(python, "-I", supervise)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "CENTRAL_HUB_DATA_DIR=" + dir, "CENTRAL_HUB_TEMPLATE_DIR=" + dir,
		"CENTRAL_HUB_BIN=" + hub, "CENTRAL_HUB_PYTHON=" + python}
	out, errRun := cmd.CombinedOutput()
	if errRun == nil {
		t.Fatalf("the supervisor exited 0 after the hub ended on its own:\n%s", out)
	}
	if !strings.Contains(string(out), "the hub ended") {
		t.Fatalf("the supervisor does not say which process ended:\n%s", out)
	}
}

// TestSupervisorStopsAChildThatIgnoresTerm: when one process ends on its own
// and the other ignores SIGTERM, the supervisor kills it after a grace period
// and still exits non-zero, in either order, so the machine restarts.
func TestSupervisorStopsAChildThatIgnoresTerm(t *testing.T) {
	python := pythonForTests(t)
	supervise, errAbs := filepath.Abs("supervise.py")
	if errAbs != nil {
		t.Fatalf("abs: %v", errAbs)
	}
	const ends = "#!/bin/sh\nexit 3\n"
	// An ignored signal stays ignored across exec: the sleep is the hub and ignores SIGTERM itself.
	const ignoresTerm = "#!/bin/sh\ntrap '' TERM\nexec sleep 60\n"
	for name, tc := range map[string]struct{ hub, door, ended string }{
		"the hub ends, the door ignores SIGTERM": {hub: ends, door: "import signal, time\nsignal.signal(signal.SIGTERM, signal.SIG_IGN)\ntime.sleep(60)\n", ended: "the hub ended"},
		"the door ends, the hub ignores SIGTERM": {hub: ignoresTerm, door: "import sys\nsys.exit(3)\n", ended: "the door ended"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			hub := filepath.Join(dir, "hub")
			if errWrite := os.WriteFile(hub, []byte(tc.hub), 0o700); errWrite != nil {
				t.Fatalf("write hub: %v", errWrite)
			}
			if errWrite := os.WriteFile(filepath.Join(dir, "door.py"), []byte(tc.door), 0o600); errWrite != nil {
				t.Fatalf("write door: %v", errWrite)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-I", supervise)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "CENTRAL_HUB_DATA_DIR=" + dir, "CENTRAL_HUB_TEMPLATE_DIR=" + dir,
				"CENTRAL_HUB_BIN=" + hub, "CENTRAL_HUB_PYTHON=" + python, "CENTRAL_HUB_STOP_GRACE_SECONDS=1"}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
			cmd.WaitDelay = 5 * time.Second
			defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
			started := time.Now()
			out, errRun := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("the supervisor waited %v on a child that ignores SIGTERM:\n%s", time.Since(started), out)
			}
			if errRun == nil {
				t.Fatalf("the supervisor exited 0 after a child ended on its own:\n%s", out)
			}
			if !strings.Contains(string(out), tc.ended) {
				t.Fatalf("the supervisor does not say which process ended:\n%s", out)
			}
		})
	}
}

// TestSupervisorStoppedByFlyKillsAChildThatIgnoresTerm: Fly stops the machine
// with SIGTERM; a child that ignores it is killed after the grace period and
// the supervisor exits 0 (a stop, not a fault).
func TestSupervisorStoppedByFlyKillsAChildThatIgnoresTerm(t *testing.T) {
	python := pythonForTests(t)
	supervise, errAbs := filepath.Abs("supervise.py")
	if errAbs != nil {
		t.Fatalf("abs: %v", errAbs)
	}
	dir := t.TempDir()
	hub := filepath.Join(dir, "hub")
	hubScript := "#!/bin/sh\ntrap '' TERM\ntouch " + filepath.Join(dir, "hub-up") + "\nexec sleep 60\n"
	if errWrite := os.WriteFile(hub, []byte(hubScript), 0o700); errWrite != nil {
		t.Fatalf("write hub: %v", errWrite)
	}
	door := "import pathlib, time\npathlib.Path(" + strconv.Quote(filepath.Join(dir, "door-up")) + ").touch()\ntime.sleep(60)\n"
	if errWrite := os.WriteFile(filepath.Join(dir, "door.py"), []byte(door), 0o600); errWrite != nil {
		t.Fatalf("write door: %v", errWrite)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", supervise)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "CENTRAL_HUB_DATA_DIR=" + dir, "CENTRAL_HUB_TEMPLATE_DIR=" + dir,
		"CENTRAL_HUB_BIN=" + hub, "CENTRAL_HUB_PYTHON=" + python, "CENTRAL_HUB_STOP_GRACE_SECONDS=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if errStart := cmd.Start(); errStart != nil {
		t.Fatalf("start: %v", errStart)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
	for _, marker := range []string{"hub-up", "door-up"} {
		for i := 0; ; i++ {
			if _, errStat := os.Stat(filepath.Join(dir, marker)); errStat == nil {
				break
			}
			if i > 200 {
				t.Fatalf("the %s never started:\n%s", marker, out.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if errSignal := cmd.Process.Signal(syscall.SIGTERM); errSignal != nil {
		t.Fatalf("signal: %v", errSignal)
	}
	errWait := cmd.Wait()
	if ctx.Err() != nil {
		t.Fatalf("the supervisor waited on a child that ignores SIGTERM after Fly stopped it:\n%s", out.String())
	}
	if errWait != nil {
		t.Fatalf("the supervisor exited non-zero on a stop: %v\n%s", errWait, out.String())
	}
}
