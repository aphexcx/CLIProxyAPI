package auth

import (
	"net/http"
	"slices"
	"strings"
	"time"
)

// CredentialRefusal states that the provider refuses requests on the account
// and has answered none since. It only reports: nothing selects by it, and no
// timer ends it. It carries no provider text.
//
// A recorded value is never changed, only replaced, so copies of an Auth share it.
type CredentialRefusal struct {
	// Reason is the word for HTTPStatus: unauthorized, payment_required or forbidden.
	Reason string `json:"reason"`
	// HTTPStatus is the status of the newest refused request.
	HTTPStatus int `json:"http_status"`
	// Since is the time of the first refused request, in whole seconds.
	Since time.Time `json:"since"`
	// Models are the models refused since then, sorted, named as in the cooldowns.
	Models []string `json:"models"`

	// recordedSeq is the execution sequence at the newest refused request. An
	// answer to a request dispatched at or before it does not end the refusal.
	// Runtime only: zero after a restart, so any answer ends a restored one.
	recordedSeq uint64
}

// Refusal returns the provider's standing refusal of the account, or nil.
func (a *Auth) Refusal() *CredentialRefusal {
	if a == nil || a.refusal == nil {
		return nil
	}
	out := *a.refusal
	out.Models = slices.Clone(out.Models)
	return &out
}

func refusalReason(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusPaymentRequired:
		return "payment_required"
	case http.StatusForbidden:
		return "forbidden"
	default:
		return ""
	}
}

// isAccountRefusal reports whether the provider refused the account itself,
// rather than one request, one model, the network path or a call the hub never sent.
func isAccountRefusal(result Result) bool {
	err := result.Error
	return !result.Success && refusalReason(statusCodeFromResult(err)) != "" && !result.unsent &&
		err.Code != ErrorCodeAntigravityAICodeScopeMissing &&
		!shouldSkipCredentialCooldown(err) &&
		!isModelSupportResultError(err) &&
		!isCloudflareChallengeResultError(err)
}

// observeRefusal starts, extends or ends the refusal with one request's outcome.
// modelKey is the model whose state the result was applied to.
func (a *Auth) observeRefusal(result Result, modelKey string, now time.Time, currentSeq func() uint64) {
	if result.Success {
		// The part of the InferenceVerified condition that speaks of the answer.
		answered := result.CompletedResponse && !result.SkipQuotaObservation
		if a.refusal != nil && answered && (result.ExecutionSeq == 0 || result.ExecutionSeq > a.refusal.recordedSeq) {
			a.refusal = nil
		}
		return
	}
	if !isAccountRefusal(result) {
		return
	}
	status := statusCodeFromResult(result.Error)
	next := &CredentialRefusal{
		Reason:      refusalReason(status),
		HTTPStatus:  status,
		Since:       now.UTC().Truncate(time.Second),
		Models:      []string{},
		recordedSeq: currentSeq(),
	}
	if a.refusal != nil {
		next.Since = a.refusal.Since
		next.Models = append(next.Models, a.refusal.Models...)
	}
	model := canonicalModelKey(StoredCredentialModelKey(a.ModelStates, modelKey))
	if model != "" && !slices.ContainsFunc(next.Models, func(known string) bool { return sameCanonicalModelKey(known, model) }) {
		next.Models = append(next.Models, model)
		slices.Sort(next.Models)
	}
	a.refusal = next
}

// withRefusalRecord adds the refusal to the credential's saved cooldowns. It
// joins the Model=="" record, of which a store keeps one per credential. Without
// one it gets a record that has no deadline, which older versions skip.
func withRefusalRecord(auth *Auth, records []CooldownStateRecord) []CooldownStateRecord {
	if auth == nil || auth.ID == "" || auth.refusal == nil {
		return records
	}
	for i := range records {
		if records[i].Model == "" {
			records[i].Refusal = auth.refusal
			return records
		}
	}
	return append(records, CooldownStateRecord{
		Provider:  strings.TrimSpace(auth.Provider),
		AuthID:    auth.ID,
		AuthFile:  cooldownAuthFile(auth),
		UpdatedAt: auth.UpdatedAt,
		Refusal:   auth.refusal,
	})
}

// isRefusalOnly reports a record without a cooldown. Its time only orders saves:
// it moves with every change of the credential and says nothing about the refusal.
func (r CooldownStateRecord) isRefusalOnly() bool {
	return r.Refusal != nil && r.NextRetryAfter.IsZero()
}

// restoreRefusal takes over a saved refusal. Once this process has recorded a
// request on the credential, its own knowledge is newer than any saved state.
func (a *Auth) restoreRefusal(record CooldownStateRecord) {
	saved := record.Refusal
	if a == nil || saved == nil || a.refusal != nil || a.Success > 0 || a.Failed > 0 {
		return
	}
	reason := refusalReason(saved.HTTPStatus)
	if reason == "" || saved.Since.IsZero() {
		return
	}
	models := append([]string{}, saved.Models...)
	slices.Sort(models)
	a.refusal = &CredentialRefusal{Reason: reason, HTTPStatus: saved.HTTPStatus, Since: saved.Since.UTC(), Models: models}
	// A store may refuse to replace or delete a record with an older one, and the
	// saved time can be ahead of the credential's own after a restart.
	a.UpdatedAt = laterTime(a.UpdatedAt, record.UpdatedAt)
}

func equalRefusal(a, b *CredentialRefusal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.HTTPStatus == b.HTTPStatus && a.Since.Equal(b.Since) && slices.Equal(a.Models, b.Models)
}
