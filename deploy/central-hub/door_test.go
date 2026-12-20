package centralhub

import (
	"os/exec"
	"path/filepath"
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
