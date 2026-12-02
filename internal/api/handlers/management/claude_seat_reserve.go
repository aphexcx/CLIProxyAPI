package management

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	seatReserveByMaxLength     = 200
	seatReserveReasonMaxLength = 500
)

var (
	errSeatReserveGenerationChanged = errors.New("the seat changed since it was read; read it again")
	errSeatReserveNoOverride        = errors.New("the seat has no override")
)

// seatReserveWindows are the window names a seat's ceiling may use: the two
// account-wide windows and every configured model window.
func (h *Handler) seatReserveWindows() map[string]bool {
	windows := map[string]bool{"five_hour": true, "seven_day": true}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg != nil {
		for window := range h.cfg.Claude.Quota.WithDefaults().ModelWindows {
			windows[window] = true
		}
	}
	return windows
}

// checkSeatReservePatch validates the ceilings a credential fields PATCH sets,
// and refuses the override record, which only the guarded route writes.
func (h *Handler) checkSeatReservePatch(req map[string]json.RawMessage) error {
	for key, raw := range req {
		fieldPath := strings.TrimSpace(key)
		switch rootAuthFileField(fieldPath) {
		case coreauth.SeatReserveOverrideKey:
			return fmt.Errorf("%s is written only by POST /v8/management/claude/reserve-override", coreauth.SeatReserveOverrideKey)
		case coreauth.SeatReserveCapsKey:
			if fieldPath != coreauth.SeatReserveCapsKey {
				return fmt.Errorf("%s does not support nested fields; send the whole object", coreauth.SeatReserveCapsKey)
			}
			value, errDecode := decodeAuthFileFieldValue(raw)
			if errDecode != nil {
				return fmt.Errorf("invalid field %s", fieldPath)
			}
			if value == nil {
				continue
			}
			caps, errCaps := coreauth.ParseSeatReserveCaps(value)
			if errCaps != nil {
				return errCaps
			}
			known := h.seatReserveWindows()
			for window := range caps {
				if !known[window] {
					return fmt.Errorf("%s.%s is not a known usage window", coreauth.SeatReserveCapsKey, window)
				}
			}
		}
	}
	return nil
}

type seatReserveOverrideRequest struct {
	AuthIndex            string   `json:"auth_index"`
	CredentialGeneration string   `json:"credential_generation"`
	By                   string   `json:"by"`
	Reason               string   `json:"reason"`
	Until                string   `json:"until"`
	Windows              []string `json:"windows"`
}

func decodeSeatReserveOverrideRequest(c *gin.Context) (seatReserveOverrideRequest, error) {
	var request seatReserveOverrideRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if errDecode := decoder.Decode(&request); errDecode != nil {
		return request, fmt.Errorf("invalid body: send one JSON object with auth_index, credential_generation and by")
	}
	request.AuthIndex = strings.TrimSpace(request.AuthIndex)
	request.CredentialGeneration = strings.TrimSpace(request.CredentialGeneration)
	request.By = strings.TrimSpace(request.By)
	request.Reason = strings.TrimSpace(request.Reason)
	switch {
	case request.AuthIndex == "":
		return request, fmt.Errorf("auth_index is required")
	case request.CredentialGeneration == "":
		return request, fmt.Errorf("credential_generation is required: the seat as it was read")
	case request.By == "":
		return request, fmt.Errorf("by is required: who lifts or ends the ceiling, and on whose word")
	case len(request.By) > seatReserveByMaxLength:
		return request, fmt.Errorf("by is longer than %d characters", seatReserveByMaxLength)
	case len(request.Reason) > seatReserveReasonMaxLength:
		return request, fmt.Errorf("reason is longer than %d characters", seatReserveReasonMaxLength)
	}
	return request, nil
}

// seatReserveTarget finds the named Claude seat that carries ceilings.
func (h *Handler) seatReserveTarget(c *gin.Context, request seatReserveOverrideRequest) (*coreauth.Auth, bool) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return nil, false
	}
	auth := h.authByIndex(request.AuthIndex)
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		c.JSON(http.StatusNotFound, gin.H{"error": "no Claude seat has that auth_index"})
		return nil, false
	}
	if auth.CredentialGeneration() != request.CredentialGeneration {
		c.JSON(http.StatusConflict, gin.H{"error": errSeatReserveGenerationChanged.Error()})
		return nil, false
	}
	view, ok := coreauth.SeatReserveStatus(auth, time.Now())
	if !ok {
		c.JSON(http.StatusConflict, gin.H{"error": "the seat has no ceilings to lift"})
		return nil, false
	}
	if view.Error != "" {
		c.JSON(http.StatusConflict, gin.H{"error": "the seat's ceilings cannot be read: " + view.Error})
		return nil, false
	}
	return auth, true
}

// modifySeatReserve applies edit to the seat as it is now, refusing a seat whose
// credential changed since the caller read it.
func (h *Handler) modifySeatReserve(c *gin.Context, auth *coreauth.Auth, generation string, edit func(*coreauth.Auth) error) (*coreauth.Auth, bool) {
	updated, committed, errModify := h.authManager.Modify(c.Request.Context(), auth.ID, auth.RegistrationEpoch, func(current *coreauth.Auth) error {
		if current.CredentialGeneration() != generation {
			return errSeatReserveGenerationChanged
		}
		if current.Metadata == nil {
			current.Metadata = make(map[string]any)
		}
		if errEdit := edit(current); errEdit != nil {
			return errEdit
		}
		current.UpdatedAt = time.Now()
		return nil
	})
	switch {
	case errors.Is(errModify, errSeatReserveGenerationChanged), errors.Is(errModify, errSeatReserveNoOverride):
		c.JSON(http.StatusConflict, gin.H{"error": errModify.Error()})
		return nil, false
	case errModify != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to update the seat: %v", errModify)})
		return nil, false
	case !committed || updated == nil:
		c.JSON(http.StatusNotFound, gin.H{"error": "no Claude seat has that auth_index"})
		return nil, false
	}
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(c.Request.Context(), updated); errHook != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("post-auth persist hook failed: %v", errHook)})
			return nil, false
		}
	}
	return updated, true
}

// LiftClaudeSeatReserve lifts a seat's ceilings until a time no later than the
// first reset among them (that reset when until is omitted). It is the only
// writer of the override record; who lifted it, when and why are stored with
// it in the seat file and logged.
func (h *Handler) LiftClaudeSeatReserve(c *gin.Context) {
	request, errRequest := decodeSeatReserveOverrideRequest(c)
	if errRequest != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errRequest.Error()})
		return
	}
	auth, ok := h.seatReserveTarget(c, request)
	if !ok {
		return
	}
	now := time.Now()
	view, _ := coreauth.SeatReserveStatus(auth, now)
	capped := make(map[string]bool, len(view.Windows))
	for _, window := range view.Windows {
		capped[window.Window] = true
	}
	windows := make([]string, 0, len(request.Windows))
	for _, window := range request.Windows {
		window = strings.TrimSpace(window)
		if !capped[window] {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("windows names %q, which is not a ceiling of this seat", window)})
			return
		}
		windows = append(windows, window)
	}
	sort.Strings(windows)
	bound := coreauth.SeatReserveOverrideBound(auth, windows, now)
	until := bound
	if strings.TrimSpace(request.Until) != "" {
		parsed, errParse := time.Parse(time.RFC3339, strings.TrimSpace(request.Until))
		if errParse != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "until must be an RFC 3339 time"})
			return
		}
		until = parsed
	}
	// The stored record has whole seconds; never let rounding pass the bound.
	until = until.UTC().Truncate(time.Second)
	if !until.After(now) || until.After(bound) {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("until must be after now and no later than %s, the first reset among the lifted ceilings", bound.UTC().Format(time.RFC3339))})
		return
	}
	override := coreauth.SeatReserveOverride{Until: until, At: now.UTC().Truncate(time.Second), By: request.By, Reason: request.Reason, Windows: windows}
	updated, ok := h.modifySeatReserve(c, auth, request.CredentialGeneration, func(current *coreauth.Auth) error {
		current.Metadata[coreauth.SeatReserveOverrideKey] = override.Metadata()
		return nil
	})
	if !ok {
		return
	}
	log.WithFields(log.Fields{"auth_file": updated.FileName, "auth_index": request.AuthIndex, "until": override.Until.Format(time.RFC3339),
		"by": override.By, "reason": override.Reason, "windows": strings.Join(windows, ","), "remote": c.ClientIP()}).
		Info("claude quota: reserve override on")
	reserve, _ := coreauth.SeatReserveStatus(updated, time.Now())
	c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": request.AuthIndex, "credential_generation": updated.CredentialGeneration(), "quota_reserve": reserve})
}

// EndClaudeSeatReserve ends a seat's override now, so its ceilings hold again.
func (h *Handler) EndClaudeSeatReserve(c *gin.Context) {
	request, errRequest := decodeSeatReserveOverrideRequest(c)
	if errRequest != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errRequest.Error()})
		return
	}
	if request.Until != "" || len(request.Windows) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ending an override takes no until or windows"})
		return
	}
	auth, ok := h.seatReserveTarget(c, request)
	if !ok {
		return
	}
	var ended coreauth.SeatReserveOverride
	updated, ok := h.modifySeatReserve(c, auth, request.CredentialGeneration, func(current *coreauth.Auth) error {
		previous, exists := coreauth.SeatReserveOverrideOf(current)
		if !exists {
			return errSeatReserveNoOverride
		}
		ended = previous
		delete(current.Metadata, coreauth.SeatReserveOverrideKey)
		return nil
	})
	if !ok {
		return
	}
	log.WithFields(log.Fields{"auth_file": updated.FileName, "auth_index": request.AuthIndex, "by": request.By, "reason": request.Reason,
		"lifted_by": ended.By, "lifted_at": ended.At.UTC().Format(time.RFC3339), "lifted_until": ended.Until.UTC().Format(time.RFC3339),
		"remote": c.ClientIP()}).Info("claude quota: reserve override off")
	reserve, _ := coreauth.SeatReserveStatus(updated, time.Now())
	c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": request.AuthIndex, "credential_generation": updated.CredentialGeneration(), "quota_reserve": reserve})
}
