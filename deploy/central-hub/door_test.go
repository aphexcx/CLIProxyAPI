package centralhub

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
