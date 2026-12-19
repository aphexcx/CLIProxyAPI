package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"
)

// Claude cache affinity is automatic for built-in routing. It shares the manager's
// existing eligibility and model-availability checks; it never makes a seat ready.
// State survives selector/config reloads on this manager; the holds also
// survive a restart through the hold file (claude_seat_hold_file.go).
type claudeSeatRouting struct {
	mu          sync.Mutex
	bindings    map[string]*claudeSeatBinding
	placements  map[string]*claudeSeatPlacement
	counts      map[claudeSeatCountKey]uint64
	nextCleanup time.Time
	// now is the routing clock; nil means time.Now. Tests move it instead of sleeping.
	now func() time.Time
	// changes counts hold placements, so the hold file is written only when changed.
	changes  uint64
	holdFile claudeSeatHoldStore
}

func (r *claudeSeatRouting) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Keep only the last seat per hashed identity for process-lifetime move accounting.
// This history never participates in selection or extends an affinity binding.
// Aliases share a record, so a return through any known alias sees the latest seat.
type claudeSeatPlacement struct {
	authID    string
	authIndex string
}

type claudeSeatBinding struct {
	authID     string
	authIndex  string
	clientKey  string
	identities map[string]bool
	expiresAt  time.Time
	// move is the conversation's last move until a reply files it; nil otherwise.
	move *cliproxyexecutor.ClaudeSeatMove
	// lateSubagent marks a subagent that came back after its hold expired, for
	// the late subagent hour. It lives as long as the binding, and the hold file
	// keeps it across a restart.
	lateSubagent bool
}

type claudeSeatCountKey struct {
	authID string
	model  string
}

// Each selection gets a wrapper; the affinity state belongs to the manager.
type claudeSeatSelector struct {
	manager  *Manager
	fallback Selector
	affinity *SessionAffinitySelector
	tried    map[string]struct{}
}

func onlyClaudeProviders(providers []string) bool {
	if len(providers) == 0 {
		return false
	}
	for _, provider := range providers {
		if canonicalSchedulingProvider(provider) != "claude" {
			return false
		}
	}
	return true
}

// claudeRouterYieldsToPlugin reports whether a plugin owns session placement:
// an active plugin scheduler, a session-binding advisor or a session-binding
// restorer. The Claude seat router then leaves placement and the session
// lookup to the plugin, as it already does for an active scheduler.
func claudeRouterYieldsToPlugin(scheduler PluginScheduler) bool {
	return isPluginSchedulerActive(scheduler) || snapshotSessionBindingAdvisor(scheduler) != nil || snapshotSessionBindingRestorer(scheduler) != nil
}

func (m *Manager) claudeSelector(selector Selector, providers []string, tried map[string]struct{}) Selector {
	if !onlyClaudeProviders(providers) {
		return selector
	}
	fallback := selector
	affinity, hasAffinity := fallback.(*SessionAffinitySelector)
	if hasAffinity {
		fallback = affinity.fallback
	}
	if !isBuiltInSelector(fallback) {
		return selector
	}
	return &claudeSeatSelector{manager: m, fallback: fallback, affinity: affinity, tried: tried}
}

func claudeClientKey(identity string, opts cliproxyexecutor.Options) string {
	if identity == "" {
		return ""
	}
	scope := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	digest := sha256.Sum256([]byte("claude-seat-v1\x00" + scope + "\x00" + identity))
	return hex.EncodeToString(digest[:])
}

// Only protocol cache controls affect affinity, never arbitrary tool input or text.
// The longest declared cache lifetime protects all the request's cacheable blocks.
// bareIsHour holds a marker that names no lifetime for one hour: on a subscription
// seat with claude-header-defaults.one-hour-cache on, the executor sends such a
// marker upstream at one hour, so the seat must hold the client that long too.
func claudePromptCacheTTL(payload []byte, bareIsHour bool) time.Duration {
	ttl := 5 * time.Minute
	root := ojson.ParseBytes(payload)
	check := func(block ojson.Result) {
		control := block.Get("cache_control")
		if control.Get("type").String() != "ephemeral" {
			return
		}
		if lifetime := control.Get("ttl"); lifetime.String() == "1h" || (bareIsHour && !lifetime.Exists()) {
			ttl = time.Hour
		}
	}
	check(root)
	for _, field := range []string{"system", "tools", "messages"} {
		root.Get(field).ForEach(func(_, item ojson.Result) bool {
			check(item)
			if field == "messages" {
				item.Get("content").ForEach(func(_, block ojson.Result) bool {
					check(block)
					return true
				})
			}
			return true
		})
	}
	return ttl
}

func (s *claudeSeatSelector) Pick(ctx context.Context, _ string, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return nil, errContext
	}
	if _, weighted := s.fallback.(*WeightedRoundRobinSelector); weighted {
		auths = positiveWeightAuths(auths)
	}
	routing := &s.manager.claudeSeats
	now := routing.clock()
	routing.mu.Lock()
	defer routing.mu.Unlock()
	opts.EnsureMetadata()
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = "claude"
	rootIdentity := CanonicalSessionID(opts.Headers, opts.OriginalRequest, opts.Metadata)
	rootKey := claudeClientKey(rootIdentity, opts)
	identity, parentID, lcp := s.conversationIdentity(model, opts)
	key := claudeClientKey(identity, opts)
	if routing.bindings == nil {
		routing.bindings = make(map[string]*claudeSeatBinding)
		routing.placements = make(map[string]*claudeSeatPlacement)
		routing.counts = make(map[claudeSeatCountKey]uint64)
	}
	binding := routing.bindings[key]
	if binding == nil {
		binding = routing.bindings[rootKey]
	}
	var previous claudeSeatBinding
	hadBinding := binding != nil
	if hadBinding {
		previous = *binding
		key = binding.clientKey
	}
	if !now.Before(routing.nextCleanup) {
		for client, cached := range routing.bindings {
			if cached != binding && !now.Before(cached.expiresAt) {
				if client == cached.clientKey {
					log.WithFields(log.Fields{"provider": "claude", "client_hash": client,
						"auth_index": cached.authIndex, "reason": "cache_expired"}).Info("claude routing: binding expired")
				}
				delete(routing.bindings, client)
			}
		}
		routing.nextCleanup = now.Add(time.Minute)
	}
	var selected *Auth
	reason := "new_client"
	auths, reserveFallback, previousReserved := s.preferSeatsOutsideFableReserve(ctx, auths, model, previous.authID, opts, now)
	// An overflow credential serves only when no other credential can. This
	// follows the Fable reserve, so the reserve still decides which seats may
	// serve; it then rules the warm binding, the scarce-model preference, a
	// child's parent and the cold pick alike.
	preferred := withoutOverflowCredentials(auths)
	if hadBinding {
		if now.Before(previous.expiresAt) {
			for _, auth := range auths {
				if auth.ID == previous.authID {
					selected = auth
					break
				}
			}
			reason = "cache_warm"
			if selected != nil && !slices.Contains(preferred, selected) {
				// A conversation held on an overflow credential returns to a ready
				// credential at its next request: one cache write.
				selected = nil
				reason = "overflow_yield"
			} else if selected == nil {
				if previousReserved {
					reason = "fable_reserve"
				} else {
					reason = s.moveReason(ctx, previous.authID, model, opts, now)
				}
			}
		} else {
			reason = "cache_expired"
		}
	}
	var candidates []*Auth
	if selected == nil {
		candidates = s.preferScarceModelUnavailable(ctx, preferred, model, opts, now)
	}
	if !hadBinding && parentID != "" {
		if parent, ok := routing.bindings[claudeClientKey(parentID, opts)]; ok && now.Before(parent.expiresAt) {
			for _, auth := range auths {
				if auth.ID != parent.authID {
					continue
				}
				// A child follows its parent only among the seats preferred for a new client of its model.
				// The preference never empties the pool, so a lone ready parent seat keeps the child.
				if slices.Contains(candidates, auth) {
					selected = auth
					reason = "parent_affinity"
				} else if !slices.Contains(preferred, auth) {
					reason = "overflow_yield"
				} else {
					reason = "parent_scarce_model"
				}
				break
			}
		}
	}
	if selected == nil {
		var errPick error
		// The manager already validated each credential against its resolved upstream
		// model. Preserve that decision when the fallback narrows by priority/weight.
		fallbackCtx := context.WithValue(ctx, prevalidatedAuthCandidatesKey{}, true)
		selected, errPick = s.fallback.Pick(fallbackCtx, "claude", model, opts, candidates)
		if errPick != nil || selected == nil {
			return selected, errPick
		}
	} else if weighted, ok := s.fallback.(*WeightedRoundRobinSelector); ok {
		// A warm selection is forced, but still owes traffic to eligible peers.
		var reservation *weightedReservation
		var errPick error
		selected, reservation, errPick = weighted.reserveForRequest(ctx, "claude", model, opts, auths, selected)
		reservation.finish(errPick == nil && selected != nil)
		if errPick != nil || selected == nil {
			return selected, errPick
		}
	}
	if lcp {
		// Reuse the configured matcher's identity/tree bookkeeping after the seat
		// decision. A single forced candidate prevents it from changing placement.
		identitySelector := &SessionAffinitySelector{
			fallback:         &FillFirstSelector{},
			cache:            s.affinity.cache,
			matcher:          s.affinity.matcher,
			subagentAffinity: s.affinity.subagentAffinity,
		}
		identitySelector.rebindOnNeverModels.Store(s.affinity.rebindOnNeverModels.Load())
		identitySelector.inheritHostStartedAt(s.affinity.hostStartedAt())
		var reservation *weightedReservation
		forced := []*Auth{selected}
		_, _, _ = identitySelector.pickLCP(ctx, "claude", model, opts, forced, selectorLogEntry(ctx), &reservation, isAntigravityPromptCacheKeepalive("claude", forced, opts), opts.Metadata != nil)
		reservation.finish(false)
		if matched := sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey); matched != "" {
			identity = cliproxysession.BoundSessionIdentity(matched)
		}
	}
	opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = identity
	if key != "" {
		opts.Metadata[cliproxyexecutor.ClaudeSeatClientHashMetadataKey] = key
	}
	index := selected.EnsureIndex()
	placement := "fresh"
	if reason == "cache_warm" {
		placement = "warm"
	}
	// Only the conversation's own pending move rides along, never a tag the
	// caller's metadata already holds.
	delete(opts.Metadata, cliproxyexecutor.ClaudeSeatMoveMetadataKey)
	delete(opts.Metadata, cliproxyexecutor.ClaudeLateSubagentHourMetadataKey)
	if key != "" {
		last := routing.placements[key]
		if last == nil {
			last = routing.placements[rootKey]
		}
		if last != nil && !hadBinding {
			reason = "cache_expired"
		}
		if binding == nil {
			binding = &claudeSeatBinding{clientKey: key, identities: make(map[string]bool)}
		}
		bareIsHour := s.manager.claudeOneHourCacheEnabled() && IsClaudeSubscriptionSeat(selected)
		if s.manager.claudeLateSubagentHourEnabled() && claudeLateSubagentRequest(opts) {
			// The late subagent hour: a subagent is held for the five minutes the
			// executor sends its bare markers at, so its return after them is seen
			// as an expiry; from that expiry on it is held, and sent, at the hour.
			binding.lateSubagent = binding.lateSubagent || reason == "cache_expired"
			bareIsHour = bareIsHour && binding.lateSubagent
			if bareIsHour {
				opts.Metadata[cliproxyexecutor.ClaudeLateSubagentHourMetadataKey] = true
			}
		}
		expiresAt := now.Add(claudePromptCacheTTL(opts.OriginalRequest, bareIsHour))
		if previous.authID == selected.ID && previous.expiresAt.After(expiresAt) {
			expiresAt = previous.expiresAt
		}
		binding.authID, binding.authIndex, binding.expiresAt = selected.ID, index, expiresAt
		routing.changes++
		binding.identities[identity] = true
		binding.identities[rootIdentity] = true
		routing.bindings[key] = binding
		if rootKey != "" {
			routing.bindings[rootKey] = binding
		}
		if identityKey := claudeClientKey(identity, opts); identityKey != "" {
			routing.bindings[identityKey] = binding
		}
		// A known conversation placed on another seat, or placed again after its
		// hold expired, is a move. The move stays pending on the binding, and each
		// request of the conversation carries it, numbered in placement order,
		// until a reply files it, so a request whose reply is never filed (a token
		// count, a failed attempt) does not consume it.
		warm := hadBinding && now.Before(previous.expiresAt)
		moved := last != nil && last.authID != selected.ID
		if moved || (last != nil && !warm) {
			lastOrganization := s.seatOrganization(last.authID)
			organization := claudeSeatOrganization(selected)
			move := cliproxyexecutor.NewClaudeSeatMove(claudeSeatMoveRelation(!moved, lastOrganization, organization), warm, reason)
			binding.move = &move
			if moved {
				placement = "move"
				log.WithFields(log.Fields{"provider": "claude", "model": model, "client_hash": key,
					"previous_auth_index": last.authIndex, "auth_index": index, "reason": reason,
					"previous_organization": claudeOrganizationLogName(lastOrganization),
					"organization":          claudeOrganizationLogName(organization),
					"same_org_available":    claudeSameOrganizationCount(auths, lastOrganization)}).Info("claude routing: client moved")
			}
		}
		if binding.move != nil && binding.move.Filed() {
			binding.move = nil
		}
		if binding.move != nil {
			binding.move.Attempt++
			opts.Metadata[cliproxyexecutor.ClaudeSeatMoveMetadataKey] = *binding.move
		}
		if last == nil {
			last = &claudeSeatPlacement{}
		}
		last.authID, last.authIndex = selected.ID, index
		routing.placements[key] = last
		if rootKey != "" {
			routing.placements[rootKey] = last
		}
		if identityKey := claudeClientKey(identity, opts); identityKey != "" {
			routing.placements[identityKey] = last
		}
	}
	countKey := claudeSeatCountKey{authID: selected.ID, model: canonicalModelKey(model)}
	if reserveFallback {
		reason = "fable_reserve_fallback"
	}
	routing.counts[countKey]++
	_, limited := s.scarceModelAvailability(ctx, selected, model, opts, now)
	log.WithFields(log.Fields{"provider": "claude", "model": countKey.model, "client_hash": key,
		"auth_index": index, "request_count": routing.counts[countKey], "reason": reason, "placement": placement,
		"scarce_model_limited": limited}).Info("claude routing: request")
	return selected, nil
}

// withoutOverflowCredentials drops overflow credentials from a ready pool that
// holds another credential. A pool of overflow credentials only is kept whole.
func withoutOverflowCredentials(auths []*Auth) []*Auth {
	overflow := 0
	for _, auth := range auths {
		if IsOverflowCredential(auth) {
			overflow++
		}
	}
	if overflow == 0 || overflow == len(auths) {
		return auths
	}
	kept := make([]*Auth, 0, len(auths)-overflow)
	for _, auth := range auths {
		if !IsOverflowCredential(auth) {
			kept = append(kept, auth)
		}
	}
	return kept
}

// Apply the reserve to the ready pool before warm/parent affinity and quota
// rank. If every ready seat is reserved, the original pool remains available.
func (s *claudeSeatSelector) preferSeatsOutsideFableReserve(ctx context.Context, auths []*Auth, model, previous string, opts cliproxyexecutor.Options, now time.Time) ([]*Auth, bool, bool) {
	cfg, _ := s.manager.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil || !cfg.Claude.Quota.Enabled {
		return auths, false, false
	}
	quota := cfg.Claude.Quota.WithDefaults()
	var available []*Auth
	previousReserved := false
	for i, auth := range auths {
		reserved := false
		if !claudeFableModel(quota, s.manager.selectionModelForAuth(auth, model)) {
			view, _ := s.manager.fableReserve(ctx, auth, quota, now, opts.Headers)
			reserved = view.Reserved
		}
		if reserved {
			if available == nil {
				available = make([]*Auth, 0, len(auths)-1)
				available = append(available, auths[:i]...)
			}
			previousReserved = previousReserved || auth.ID == previous
		} else if available != nil {
			available = append(available, auth)
		}
	}
	if available == nil {
		return auths, false, false
	}
	if len(available) == 0 {
		return auths, true, false
	}
	return available, false, previousReserved
}

// Keep configured parent and prefix identities while letting cache lifetime and
// current availability, rather than legacy rebind modes, govern seat placement.
func (s *claudeSeatSelector) conversationIdentity(model string, opts cliproxyexecutor.Options) (identity, parent string, lcp bool) {
	identity = CanonicalSessionID(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if s.affinity == nil {
		return identity, "", false
	}
	if explicit, fallback := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata); explicit != "" {
		isFork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
		if s.affinity.subagentAffinity && !isFork {
			parent = cliproxysession.BoundSessionIdentity(fallback)
		}
		return identity, parent, false
	}
	if s.affinity.matcher == nil {
		return identity, "", false
	}
	turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
	if len(turns) == 0 {
		return identity, "", false
	}
	if match, ok := s.affinity.matcher.Match(lcpAffinityNamespace("claude", model, opts.Metadata), turns); ok {
		identity = cliproxysession.BoundSessionIdentity(match.SessionID)
		parent = cliproxysession.BoundSessionIdentity(match.ParentSessionID)
	}
	return identity, parent, true
}

// claudeLateSubagentRequest reports whether the late subagent hour covers a
// request: a Claude Code subagent (IsClaudeSubagentRequest) that the session
// code gives a session of its own. One filed under its main conversation's
// session shares that conversation's hold, which the rule must not shorten.
func claudeLateSubagentRequest(opts cliproxyexecutor.Options) bool {
	if !IsClaudeSubagentRequest(opts.Headers, opts.OriginalRequest) {
		return false
	}
	info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, nil)
	return ok && info.ClientType == "claude" && info.AgentName != "main"
}

func (r *claudeSeatRouting) lookup(sessionID string) (string, string) {
	identity := cliproxysession.BoundSessionIdentity(strings.TrimSpace(sessionID))
	if identity == "" {
		return "", "unbound"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var found string
	now := r.clock()
	candidates := []string{identity}
	hasPrefix := false
	for _, prefix := range cliproxysession.CandidateSessionPrefixes {
		hasPrefix = hasPrefix || strings.HasPrefix(identity, prefix)
	}
	if !hasPrefix {
		for _, prefix := range cliproxysession.CandidateSessionPrefixes {
			candidates = append(candidates, cliproxysession.BoundSessionIdentity(prefix+identity))
		}
	}
	for _, binding := range r.bindings {
		matches := false
		for _, candidate := range candidates {
			matches = matches || binding.identities[candidate]
		}
		if !matches || !now.Before(binding.expiresAt) {
			continue
		}
		if found != "" && found != binding.authID {
			return "", "ambiguous"
		}
		found = binding.authID
	}
	if found != "" {
		return found, "bound"
	}
	return "", "unbound"
}

// A scarce model is defined by the existing configured model-window mapping.
// Prefer a seat blocked on such a model only when that window excludes this
// request's model. The ready pool is never emptied by this preference.
func (s *claudeSeatSelector) preferScarceModelUnavailable(ctx context.Context, auths []*Auth, model string, opts cliproxyexecutor.Options, now time.Time) []*Auth {
	var preferred []*Auth
	for _, auth := range auths {
		if unavailable, _ := s.scarceModelAvailability(ctx, auth, model, opts, now); unavailable {
			preferred = append(preferred, auth)
		}
	}
	if len(preferred) > 0 {
		return preferred
	}
	return auths
}

// Selection prefers any unavailable scarce model; accounting distinguishes quota
// limits from unrelated failures such as an upstream 503 or a disabled model.
func (s *claudeSeatSelector) scarceModelAvailability(ctx context.Context, auth *Auth, model string, opts cliproxyexecutor.Options, now time.Time) (unavailable, limited bool) {
	cfg, _ := s.manager.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		return false, false
	}
	quota := cfg.Claude.Quota.WithDefaults()
	requested := canonicalModelKey(s.manager.selectionModelForAuth(auth, model))
	supported := make(map[string]bool)
	for _, advertised := range registry.GetGlobalRegistry().GetModelsForClient(auth.ID) {
		if advertised != nil {
			supported[canonicalModelKey(s.manager.selectionModelForAuth(auth, advertised.ID))] = true
		}
	}
	for _, models := range quota.ModelWindows {
		includesRequested := false
		for _, scarce := range models {
			if canonicalModelKey(s.manager.selectionModelForAuth(auth, scarce)) == requested {
				includesRequested = true
			}
		}
		if includesRequested {
			continue
		}
		for _, scarce := range models {
			if !supported[canonicalModelKey(s.manager.selectionModelForAuth(auth, scarce))] {
				continue
			}
			blocked, reason, _ := isAuthBlockedForModelForRequest(ctx, auth, s.manager.selectionModelForAuth(auth, scarce), now, opts.Headers)
			if blocked {
				unavailable = true
				if reason == blockReasonCooldown {
					return true, true
				}
			}
		}
	}
	return unavailable, false
}

func (s *claudeSeatSelector) moveReason(ctx context.Context, id, model string, opts cliproxyexecutor.Options, now time.Time) string {
	if _, tried := s.tried[id]; tried {
		return "upstream_error"
	}
	if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" && pinned != id {
		return "pinned_auth"
	}
	auth, ok := s.manager.GetByID(id)
	if !ok {
		return "removed"
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return "disabled"
	}
	if blocked, reason, _ := isAuthBlockedForModelForRequest(ctx, auth, s.manager.selectionModelForAuth(auth, model), now, opts.Headers); blocked {
		if reason == blockReasonCooldown {
			if auth.Quota.Reason == "credential_quota" {
				return "credential_cooldown"
			}
			return "model_cooldown"
		}
		return "credential_unavailable"
	}
	return "model_or_policy_unavailable"
}

// claudeSeatOrganization is the seat's organization as stored at login. An empty
// value matches no seat, so a seat without one is never grouped with another.
func claudeSeatOrganization(auth *Auth) string {
	return authMetadataString(auth, "organization_uuid")
}

// seatOrganization reads the organization of a seat by ID; a removed seat has none.
func (s *claudeSeatSelector) seatOrganization(id string) string {
	auth, ok := s.manager.GetByID(id)
	if !ok {
		return ""
	}
	return claudeSeatOrganization(auth)
}

func claudeSeatMoveRelation(sameSeat bool, lastOrganization, organization string) string {
	switch {
	case sameSeat:
		return cliproxyexecutor.ClaudeSeatMoveSameSeat
	case lastOrganization == "" || organization == "":
		return cliproxyexecutor.ClaudeSeatMoveUnknownOrg
	case strings.EqualFold(lastOrganization, organization):
		return cliproxyexecutor.ClaudeSeatMoveSameOrg
	default:
		return cliproxyexecutor.ClaudeSeatMoveOtherOrg
	}
}

// claudeSameOrganizationCount counts the seats available at this choice that
// belong to organization. An empty organization matches none.
func claudeSameOrganizationCount(auths []*Auth, organization string) int {
	if organization == "" {
		return 0
	}
	count := 0
	for _, auth := range auths {
		if strings.EqualFold(claudeSeatOrganization(auth), organization) {
			count++
		}
	}
	return count
}

// claudeOrganizationLogName names an organization in the routing log by the
// eight hex characters a Claude credential file name carries for it (the first
// eight of its SHA-256), so a line can be matched to the files without printing
// the organization itself. "none" names a seat without an organization.
func claudeOrganizationLogName(organization string) string {
	if organization == "" {
		return "none"
	}
	digest := sha256.Sum256([]byte(organization))
	return hex.EncodeToString(digest[:])[:8]
}
