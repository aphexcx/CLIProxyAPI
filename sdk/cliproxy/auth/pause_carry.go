package auth

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	log "github.com/sirupsen/logrus"
)

// CredentialDisabledFlag reads the disabled flag of credential JSON the way the
// loaders do. stated is false when the JSON has no usable flag, which says
// nothing about the seat: it does not mean "enabled".
func CredentialDisabledFlag(data []byte) (disabled, stated bool) {
	var fields map[string]any
	if errDecode := json.Unmarshal(data, &fields); errDecode != nil {
		return false, false
	}
	return ParseCredentialBool(fields["disabled"])
}

// CarryDisabledFlag returns credential JSON with "disabled": true added and every
// other byte kept. JSON that states the flag itself, and data that is not a JSON
// object, comes back unchanged.
func CarryDisabledFlag(data []byte) ([]byte, error) {
	if _, stated := CredentialDisabledFlag(data); stated || !json.Valid(data) || !ojson.ParseBytes(data).IsObject() {
		return data, nil
	}
	return ojson.SetBytes(data, "disabled", true)
}

// FilePaused reports whether a credential file is paused, given every seat that was
// loaded from it. A plugin can expand one file into several seats, and the flag of the
// file switches off all of them, so one seat that is off by itself does not count.
func FilePaused(seats []*Auth) bool {
	for _, seat := range seats {
		if seat == nil || !seat.Disabled {
			return false
		}
		if flag, _ := ParseCredentialBool(seat.Metadata["disabled"]); !flag {
			return false
		}
	}
	return len(seats) > 0
}

// carryPauseLocked keeps a seat paused when its paused file was replaced by one that does
// not state the flag. existing is nil for a seat that the file did not have before. It
// reports whether the file still needs the flag. The caller holds m.mu.
func (m *Manager) carryPauseLocked(existing, snapshot *Auth) bool {
	if !snapshot.fileSnapshotOmitsDisabled {
		return false
	}
	var seats []*Auth
	if existing != nil {
		seats = append(seats, existing)
		if !FilePaused(seats) {
			return false
		}
	}
	if path := credentialFileKey(snapshot); path != "" {
		for id, auth := range m.auths {
			if id != snapshot.ID && credentialFileKey(auth) == path {
				seats = append(seats, auth)
			}
		}
	}
	if !FilePaused(seats) {
		return false
	}
	snapshot.Disabled = true
	snapshot.Status = StatusDisabled
	if snapshot.Metadata == nil {
		snapshot.Metadata = make(map[string]any)
	}
	snapshot.Metadata["disabled"] = true
	return true
}

// credentialFileKey names the file of a seat in one form. An upload records the absolute
// path and the loader the path as configured, which may be relative.
func credentialFileKey(auth *Auth) string {
	if auth == nil || auth.Attributes[AttributePath] == "" {
		return ""
	}
	path := auth.Attributes[AttributePath]
	if abs, errAbs := filepath.Abs(path); errAbs == nil {
		path = abs
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

// saveCarriedPause adds the flag to the file of a seat that carryPauseLocked kept paused,
// so that the pause also outlives the next start. The caller holds the seat's mutation
// gate, so no resume of this seat can come in between.
func saveCarriedPause(path string, auth *Auth) {
	if errWrite := writeCarriedPause(path, IsCodexAuthRecord(auth)); errWrite != nil {
		log.WithFields(log.Fields{"auth_id": auth.ID, "provider": auth.Provider}).Errorf("credential stays paused in memory only, its file does not carry the flag: %v", errWrite)
	}
}

// writeCarriedPause adds the flag to the credential file as it stands now. A file that is
// gone or states the flag by now is left alone.
func writeCarriedPause(path string, lockCodex bool) error {
	write := func() error {
		target, errResolve := filepath.EvalSymlinks(path)
		if os.IsNotExist(errResolve) {
			return nil
		}
		if errResolve != nil {
			return fmt.Errorf("resolve credential file: %w", errResolve)
		}
		data, errRead := os.ReadFile(target)
		if os.IsNotExist(errRead) {
			return nil
		}
		if errRead != nil {
			return fmt.Errorf("read credential file: %w", errRead)
		}
		flagged, errCarry := CarryDisabledFlag(data)
		if errCarry != nil {
			return fmt.Errorf("add disabled flag: %w", errCarry)
		}
		if bytes.Equal(flagged, data) {
			return nil
		}
		return misc.WriteFileAtomic(target, flagged, 0o600)
	}
	if lockCodex {
		return codex.WithFileLock(path, write)
	}
	return write()
}
