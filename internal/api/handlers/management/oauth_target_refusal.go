package management

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Why another account's sign-in for a target credential was refused.
const (
	oauthMismatchAccount      = "account"
	oauthMismatchOrganization = "organization"
	oauthMismatchUnverified   = "unverified"
)

const (
	// A box's door compares this text; it must not change.
	oauthTargetMismatchMessage = "Authenticated account does not match target credential"
	oauthTargetGoneMessage     = "Target credential no longer exists"

	maxMaskedAddressLength = 254
)

// maskedAddressForm is the only form in which a refused account's address is kept or
// answered. The readers of the status check the same form.
var maskedAddressForm = regexp.MustCompile(`^[^@*\p{Cc}\p{Cf}\p{Z}]{2}\*{3}@[A-Za-z0-9.-]{1,253}$`)

var errOAuthTargetGone = errors.New("target credential no longer exists")

// refuseOAuthTargetMismatch records that another account finished a targeted sign-in:
// the cause and, when an account is known, its masked address. The whole address is
// masked here and goes no further.
func refuseOAuthTargetMismatch(state string, target oauthRecoveryTarget, record *coreauth.Auth) {
	email, accountID := authIdentityEmailAndAccountID(record)
	mismatch := oauthRecoveryMismatch(target, email, accountID, authIdentityOrganizationID(record))
	signedInAs := ""
	if mismatch != oauthMismatchUnverified {
		signedInAs = maskSignedInAddress(email)
	}
	oauthSessions.SetRefusal(state, oauthTargetMismatchMessage, mismatch, signedInAs)
}

// oauthRecoveryMismatch names the part of the identity that failed a sign-in which
// matchesOAuthRecoveryTargetWithOrg refused. An open conflict of accounts comes first; an
// organization is named only when the account is shown to be the same.
func oauthRecoveryMismatch(target oauthRecoveryTarget, email, accountID, organizationID string) string {
	sameAccountID := strings.EqualFold
	if strings.EqualFold(strings.TrimSpace(target.Provider), "xai") {
		sameAccountID = func(want, got string) bool { return want == got }
	}
	emailEqual, emailDiffers := compareOAuthIdentity(target.Email, email, strings.EqualFold)
	accountEqual, accountDiffers := compareOAuthIdentity(target.AccountID, accountID, sameAccountID)
	_, organizationDiffers := compareOAuthIdentity(target.OrganizationID, organizationID, strings.EqualFold)
	switch {
	case emailDiffers || accountDiffers:
		return oauthMismatchAccount
	case (emailEqual || accountEqual) && organizationDiffers:
		return oauthMismatchOrganization
	default:
		return oauthMismatchUnverified
	}
}

// compareOAuthIdentity compares one part of an identity; neither result is true when a
// side lacks it.
func compareOAuthIdentity(want, got string, same func(string, string) bool) (equal, differs bool) {
	want, got = strings.TrimSpace(want), strings.TrimSpace(got)
	if want == "" || got == "" {
		return false, false
	}
	equal = same(want, got)
	return equal, !equal
}

// maskSignedInAddress returns the first two code points of the mailbox, three stars and
// the domain, or nothing when the mailbox is too short to hide or the form does not fit.
func maskSignedInAddress(email string) string {
	email = strings.TrimSpace(email)
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return ""
	}
	mailbox := []rune(email[:at])
	if len(mailbox) < 3 {
		return ""
	}
	masked := string(mailbox[:2]) + "***" + email[at:]
	if utf8.RuneCountInString(masked) > maxMaskedAddressLength || !maskedAddressForm.MatchString(masked) {
		return ""
	}
	return masked
}

// saveTokenRecordForTarget saves a sign-in's tokens. For a targeted sign-in it looks for
// the target and writes under the lock that DeleteAuthFile takes too, so that a removal
// comes either before the look, which then refuses, or after the write, which it undoes.
func (h *Handler) saveTokenRecordForTarget(ctx context.Context, target oauthRecoveryTarget, record *coreauth.Auth) (string, error) {
	if strings.TrimSpace(target.AuthID) == "" {
		return h.saveTokenRecord(ctx, record)
	}
	h.targetFileMu.Lock()
	defer h.targetFileMu.Unlock()
	if !h.oauthTargetExists(target) {
		return "", errOAuthTargetGone
	}
	return h.saveTokenRecord(ctx, record)
}

// oauthTargetExists reports whether the list still shows the target and, unless it lives
// in memory alone, its file is on disk. The manager can hold a credential whose file is
// gone, so its word alone is not enough.
func (h *Handler) oauthTargetExists(target oauthRecoveryTarget) bool {
	if h.authManager == nil {
		return false
	}
	auth, ok := h.authManager.GetByID(target.AuthID)
	if !ok || !isAuthFileListable(auth) {
		return false
	}
	if isRuntimeOnlyAuth(auth) {
		return true
	}
	path := strings.TrimSpace(target.Path)
	if path == "" {
		path = filepath.Join(h.currentHandlerAuthDir(), target.FileName)
	}
	info, errStat := os.Stat(path)
	return errStat == nil && !info.IsDir()
}
