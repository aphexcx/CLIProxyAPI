package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// The Codex sign-in by code records fixed words only, never OpenAI's text, and
// the start's own answer is the one place the one-time code appears: no log
// line, error or status carries it.
const (
	codexDeviceProvider    = "codex"
	codexDeviceCallTimeout = 30 * time.Second
	codexDeviceStartFailed = "failed to start device authorization flow"
	codexDeviceAuthFailed  = "Authentication failed"
	codexDeviceCodeExpired = "Code expired"
	codexDeviceReplaced    = "Replaced by a newer sign-in"
	codexDeviceSaveFailed  = "Failed to save authentication tokens"
)

// codexDeviceLogin is the hub's one open Codex sign-in by code; a new start ends the older one.
var codexDeviceLogin struct {
	mu     sync.Mutex
	state  string
	cancel context.CancelFunc
}

// RequestCodexDeviceToken starts a Codex sign-in by code. It answers the code
// and the page to enter it on, then polls OpenAI in the background and saves
// the seat as RequestCodexToken does. Each call to OpenAI is limited to 30 seconds.
func (h *Handler) RequestCodexDeviceToken(c *gin.Context) {
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate OAuth state"})
		return
	}
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	client := newManagementHTTPClient(nil)
	client.Timeout = codexDeviceCallTimeout
	if cfg != nil {
		util.SetProxy(&cfg.SDKConfig, client)
	}
	device, errStart := sdkAuth.RequestCodexDeviceCode(c.Request.Context(), client)
	if errStart != nil {
		log.Error("Codex sign-in by code: OpenAI issued no code")
		c.JSON(http.StatusBadGateway, gin.H{"error": codexDeviceStartFailed})
		return
	}

	RegisterOAuthSessionWithProxy(state, codexDeviceProvider, sessionProxyURL)
	response := gin.H{
		"status": "ok", "state": state, "flow": "device",
		"url": device.VerificationURL, "user_code": device.UserCode, "expires_in": int(device.ExpiresIn / time.Second),
	}
	bindOAuthSessionTarget(c, state, response)
	ctx := PopulateAuthContext(context.Background(), c)
	pollCtx, cancelPoll := context.WithCancel(ctx)
	replaceCodexDeviceLogin(state, cancelPoll)
	go func() {
		defer releaseCodexDeviceLogin(state)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, codexDeviceProvider)

		grant, errPoll := sdkAuth.PollCodexDeviceGrant(pollCtx, client, device)
		if errPoll != nil {
			if errors.Is(errPoll, sdkAuth.ErrCodexDeviceCodeExpired) {
				endCodexDeviceLogin(state, codexDeviceCodeExpired)
			} else {
				endCodexDeviceLogin(state, codexDeviceAuthFailed)
			}
			return
		}

		// The exchange runs on the Codex auth client, so its 30 seconds come from the context.
		authSvc := codex.NewCodexAuth(cfg)
		exchangeCtx, cancelExchange := context.WithTimeout(pollCtx, codexDeviceCallTimeout)
		bundle, errExchange := sdkAuth.ExchangeCodexDeviceGrant(exchangeCtx, authSvc, grant)
		cancelExchange()
		if errExchange != nil {
			endCodexDeviceLogin(state, codexDeviceAuthFailed)
			return
		}
		record := codexDeviceAuthRecord(authSvc, bundle)
		if _, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, codexDeviceProvider, sessionProxyURL, record, codexDeviceSaveFailed, true); okSaved {
			log.Info("Codex sign-in by code: seat saved")
		}
	}()

	c.JSON(http.StatusOK, response)
}

// endCodexDeviceLogin records a fixed failure word unless the sign-in already
// ended (replaced by a newer start, cancelled, or gone from the session store).
func endCodexDeviceLogin(state, word string) {
	if !IsOAuthSessionPending(state, codexDeviceProvider) {
		return
	}
	log.Warnf("Codex sign-in by code failed: %s", word)
	SetOAuthSessionError(state, word)
}

// replaceCodexDeviceLogin makes state the open sign-in by code and ends the older one.
func replaceCodexDeviceLogin(state string, cancel context.CancelFunc) {
	codexDeviceLogin.mu.Lock()
	defer codexDeviceLogin.mu.Unlock()
	if older := codexDeviceLogin.state; older != "" && IsOAuthSessionPending(older, codexDeviceProvider) {
		log.Info("Codex sign-in by code: a newer start ended the open one")
		SetOAuthSessionError(older, codexDeviceReplaced)
	}
	if codexDeviceLogin.cancel != nil {
		codexDeviceLogin.cancel()
	}
	codexDeviceLogin.state, codexDeviceLogin.cancel = state, cancel
}

// releaseCodexDeviceLogin forgets state once its sign-in has ended.
func releaseCodexDeviceLogin(state string) {
	codexDeviceLogin.mu.Lock()
	defer codexDeviceLogin.mu.Unlock()
	if codexDeviceLogin.state == state {
		codexDeviceLogin.state, codexDeviceLogin.cancel = "", nil
	}
}

// codexDeviceAuthRecord builds the seat exactly as RequestCodexToken's tail does.
func codexDeviceAuthRecord(authSvc *codex.CodexAuth, bundle *codex.CodexAuthBundle) *coreauth.Auth {
	claims, _ := codex.ParseJWTToken(bundle.TokenData.IDToken)
	planType := strings.TrimSpace(bundle.TokenData.PlanType)
	hashAccountID := ""
	if claims != nil {
		if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
			planType = pt
		}
		if accountID := claims.GetAccountID(); accountID != "" {
			digest := sha256.Sum256([]byte(accountID))
			hashAccountID = hex.EncodeToString(digest[:])[:8]
		}
	}
	if planType == "" {
		planType = codex.DefaultPlanType
	}

	tokenStorage := authSvc.CreateTokenStorage(bundle)
	tokenStorage.PlanType = planType
	fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
	return &coreauth.Auth{
		ID:       fileName,
		Provider: codexDeviceProvider,
		FileName: fileName,
		Storage:  tokenStorage,
		Metadata: map[string]any{
			"email":      tokenStorage.Email,
			"account_id": tokenStorage.AccountID,
			"plan_type":  planType,
		},
		Attributes: map[string]string{
			"plan_type": planType,
		},
	}
}
