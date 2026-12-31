package auth

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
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

// IsPaused reports whether the credential is off by its own disabled flag, and not
// for a reason that ends with the state that gave it.
func IsPaused(auth *Auth) bool {
	if auth == nil || !auth.Disabled {
		return false
	}
	flag, _ := ParseCredentialBool(auth.Metadata["disabled"])
	return flag
}

// carryPause keeps a paused credential paused when its file was replaced by one that
// does not state the flag. It reports whether the file still needs the flag.
func carryPause(existing, snapshot *Auth) bool {
	if !snapshot.fileSnapshotOmitsDisabled || !IsPaused(existing) {
		return false
	}
	snapshot.Disabled = true
	snapshot.Status = StatusDisabled
	if snapshot.StatusMessage == "" {
		snapshot.StatusMessage = existing.StatusMessage
	}
	if snapshot.Metadata == nil {
		snapshot.Metadata = make(map[string]any)
	}
	snapshot.Metadata["disabled"] = true
	return true
}

// writeCarriedPause adds the flag to the credential file as it stands now, so that the
// pause also outlives the next start. A file that is gone or states the flag by now is
// left alone.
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
