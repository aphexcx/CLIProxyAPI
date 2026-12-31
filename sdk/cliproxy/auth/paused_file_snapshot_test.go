package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// requireOnWithFile checks that a seat is on and that its file still has the bytes that were written.
func requireOnWithFile(t *testing.T, m *Manager, id, path, content string) {
	t.Helper()
	auth, ok := m.GetByID(id)
	if !ok {
		t.Fatalf("%s is not registered", id)
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		t.Errorf("%s: disabled = %t, status = %s, want the seat on", id, auth.Disabled, auth.Status)
	}
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if string(data) != content {
		t.Errorf("file = %s, want it as written: %s", data, content)
	}
}

// A seat's ID is the name of its file inside the auth directory, so after a switch to
// another directory a different credential can have the ID of a paused one. The pause was
// never set on it.
func TestPauseDoesNotPassToAnotherAuthDirectory(t *testing.T) {
	const id, content = "seat.json", `{"type":"claude","email":"second@example.com","access_token":"token-2"}`
	first, second := filepath.Join(t.TempDir(), id), filepath.Join(t.TempDir(), id)
	if errWrite := os.WriteFile(second, []byte(content), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	m := NewManager(nil, nil, nil)
	paused := &Auth{
		ID: id, Provider: "claude", Status: StatusDisabled, Disabled: true,
		Attributes: map[string]string{AttributePath: first},
		Metadata:   map[string]any{"type": "claude", "email": "first@example.com", "access_token": "token-1", "disabled": true},
	}
	if _, errRegister := m.Register(context.Background(), paused); errRegister != nil {
		t.Fatal(errRegister)
	}

	other := &Auth{
		ID: id, Provider: "claude", Status: StatusActive,
		Attributes: map[string]string{AttributePath: second},
		Metadata:   map[string]any{"type": "claude", "email": "second@example.com", "access_token": "token-2"},
	}
	other.BindFileSnapshot(second, []byte(content))
	if updated, errUpdate := m.Update(WithSkipPersist(context.Background()), other); errUpdate != nil || updated == nil {
		t.Fatalf("update: %v %v", updated, errUpdate)
	}
	requireOnWithFile(t, m, id, second, content)
}

// A plugin can expand one file into several seats and switch one of them off itself. That
// says nothing about the others, whichever of them is registered first.
func TestFirstImportOfAPluginFileKeepsEachSeatsState(t *testing.T) {
	const content = `{"type":"plugin"}`
	for name, order := range map[string][]string{
		"the seat that is off first": {"seat-off", "seat-on"},
		"the seat that is on first":  {"seat-on", "seat-off"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "accounts.json")
			if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			m := NewManager(nil, nil, nil)
			for i, id := range order {
				seat := &Auth{
					ID: id, Provider: "plugin", Status: StatusActive,
					Attributes: map[string]string{AttributePath: path},
					Metadata:   map[string]any{"project": id},
				}
				if id == "seat-off" {
					seat.Disabled, seat.Status, seat.Metadata["disabled"] = true, StatusDisabled, true
				}
				MarkPluginVirtualAuth(seat, path, i)
				seat.BindFileSnapshot(path, []byte(content))
				registered, exists, errRegister := m.RegisterFileSnapshotIfAbsent(WithSkipPersist(context.Background()), seat)
				if errRegister != nil || exists || registered == nil {
					t.Fatalf("register %s: %v %t %v", id, registered, exists, errRegister)
				}
			}
			requireOnWithFile(t, m, "seat-on", path, content)
			if off, ok := m.GetByID("seat-off"); !ok || !off.Disabled {
				t.Error("the seat that the plugin switched off is on")
			}
		})
	}
}
