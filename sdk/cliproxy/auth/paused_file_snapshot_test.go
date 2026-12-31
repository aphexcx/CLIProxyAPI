package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
)

// sourceDisabled reads the flag of a credential file: its value, or nil when the file has none.
func sourceDisabled(t *testing.T, path string) any {
	t.Helper()
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	var content map[string]any
	if errDecode := json.Unmarshal(data, &content); errDecode != nil {
		t.Fatal(errDecode)
	}
	return content["disabled"]
}

// updateFromFile takes in content for one auth of the file at path, the way the watcher does:
// written first, then handed over as an unversioned snapshot, without a save.
func updateFromFile(t *testing.T, m *Manager, auth *Auth, path, content string) *Auth {
	t.Helper()
	if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	snapshot := auth.Clone()
	snapshot.BindFileSnapshot(path, []byte(content))
	updated, errUpdate := m.Update(WithSkipPersist(context.Background()), snapshot)
	if errUpdate != nil || updated == nil {
		t.Fatalf("update: %v %v", updated, errUpdate)
	}
	return updated
}

// A plugin can expand one file into several seats and gives each its own metadata, so
// only the file itself can say whether the write states the flag.
func TestFileSnapshotKeepsPauseOfPluginSeats(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		wantDisabled  bool
		wantInFile    any
	}{
		{"no flag", `{"type":"plugin","n":12345678901234567890}`, true, true},
		{"null flag", `{"type":"plugin","disabled":null}`, true, true},
		{"says enabled", `{"type":"plugin","disabled":false}`, false, false},
		{"says enabled in words", `{"type":"plugin","disabled":"false"}`, false, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "accounts.json")
			m := NewManager(nil, nil, nil)
			seat := &Auth{ID: "plugin-seat", Provider: "plugin", Status: StatusActive, Metadata: map[string]any{"project": "a"}}
			MarkPluginVirtualAuth(seat, path, 0)
			paused := seat.Clone()
			paused.Disabled, paused.Status, paused.Metadata["disabled"] = true, StatusDisabled, true
			if _, errRegister := m.Register(context.Background(), paused); errRegister != nil {
				t.Fatal(errRegister)
			}

			updated := updateFromFile(t, m, seat, path, tc.content)
			if updated.Disabled != tc.wantDisabled || (updated.Status == StatusDisabled) != tc.wantDisabled {
				t.Fatalf("disabled = %t, status = %s, want disabled = %t", updated.Disabled, updated.Status, tc.wantDisabled)
			}
			if got := sourceDisabled(t, path); got != tc.wantInFile {
				t.Fatalf("the file's disabled = %v, want %v", got, tc.wantInFile)
			}
		})
	}
}

// The flag is added to the file as it stands. Nothing else in it is rewritten, and a
// link to a file elsewhere stays a link.
func TestFileSnapshotPauseAddsOnlyTheFlag(t *testing.T) {
	dir := t.TempDir()
	target, path := filepath.Join(dir, "target.json"), filepath.Join(dir, "seat.json")
	content := `{"type": "claude", "n": 12345678901234567890, "access_token": "a<b"}`
	if errWrite := os.WriteFile(target, []byte(content), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errLink := os.Symlink(target, path); errLink != nil {
		t.Skipf("no symlinks here: %v", errLink)
	}
	m := NewManager(nil, nil, nil)
	seat := &Auth{ID: "seat.json", Provider: "claude", Status: StatusActive, Metadata: map[string]any{"type": "claude"}}
	paused := seat.Clone()
	paused.Disabled, paused.Status, paused.Metadata["disabled"] = true, StatusDisabled, true
	if _, errRegister := m.Register(context.Background(), paused); errRegister != nil {
		t.Fatal(errRegister)
	}
	updateFromFile(t, m, seat, path, content)

	data, errRead := os.ReadFile(target)
	if errRead != nil {
		t.Fatal(errRead)
	}
	want := content[:len(content)-1] + `,"disabled":true}`
	if string(data) != want {
		t.Fatalf("file = %s, want %s", data, want)
	}
	if info, errStat := os.Lstat(path); errStat != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v %v", info, errStat)
	}
}

// A seat that is off without the flag was not paused by anyone: a write turns it on as before.
func TestFileSnapshotDoesNotInventAPause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	m := NewManager(nil, nil, nil)
	seat := &Auth{ID: "plugin-seat", Provider: "plugin", Status: StatusActive, Metadata: map[string]any{"project": "a"}}
	MarkPluginVirtualAuth(seat, path, 0)
	off := seat.Clone()
	off.Disabled, off.Status = true, StatusDisabled
	if _, errRegister := m.Register(context.Background(), off); errRegister != nil {
		t.Fatal(errRegister)
	}
	if updated := updateFromFile(t, m, seat, path, `{"type":"plugin"}`); updated.Disabled {
		t.Fatal("the seat stayed off although nobody paused it")
	}
	if got := sourceDisabled(t, path); got != nil {
		t.Fatalf("the file's disabled = %v, want none", got)
	}
}

// pluginSeats registers the seats of one plugin file, paused or not, and returns what the
// plugin now makes of the file: the same seats, all on.
func pluginSeats(t *testing.T, m *Manager, path string, paused map[string]bool) map[string]*Auth {
	t.Helper()
	parsed := make(map[string]*Auth, len(paused))
	for id, off := range paused {
		seat := &Auth{ID: id, Provider: "plugin", Status: StatusActive, Metadata: map[string]any{"project": id}, Attributes: map[string]string{AttributePath: path}}
		MarkPluginVirtualAuth(seat, path, len(parsed))
		parsed[id] = seat.Clone()
		if off {
			seat.Disabled, seat.Status, seat.Metadata["disabled"] = true, StatusDisabled, true
		}
		if _, errRegister := m.Register(context.Background(), seat); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	return parsed
}

// The flag of a file switches off every seat in it, so one seat that is off by itself
// must not put it there.
func TestFileSnapshotOneSeatOffDoesNotPauseItsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	m := NewManager(nil, nil, nil)
	parsed := pluginSeats(t, m, path, map[string]bool{"seat-a": true, "seat-b": false})
	updated := updateFromFile(t, m, parsed["seat-a"], path, `{"type":"plugin"}`)
	if updated.Disabled {
		t.Fatal("the seat stayed off although the plugin says it is on and nobody paused the file")
	}
	if got := sourceDisabled(t, path); got != nil {
		t.Fatalf("the file's disabled = %v, want none", got)
	}
}

// A seat that a paused file gains is paused like the others, whichever is taken in first.
func TestFileSnapshotNewSeatOfAPausedFileIsPaused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	m := NewManager(nil, nil, nil)
	pluginSeats(t, m, path, map[string]bool{"seat-a": true, "seat-b": true})
	content := []byte(`{"type":"plugin"}`)
	if errWrite := os.WriteFile(path, content, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	added := &Auth{ID: "seat-c", Provider: "plugin", Status: StatusActive, Attributes: map[string]string{AttributePath: path}}
	MarkPluginVirtualAuth(added, path, 2)
	added.BindFileSnapshot(path, content)
	registered, exists, errRegister := m.RegisterFileSnapshotIfAbsent(WithSkipPersist(context.Background()), added)
	if errRegister != nil || exists || registered == nil {
		t.Fatalf("register: %v %t %v", registered, exists, errRegister)
	}
	if !registered.Disabled || registered.Status != StatusDisabled {
		t.Fatalf("disabled = %t, status = %s, want the new seat paused", registered.Disabled, registered.Status)
	}
	if got := sourceDisabled(t, path); got != true {
		t.Fatalf("the file's disabled = %v, want true", got)
	}
}
