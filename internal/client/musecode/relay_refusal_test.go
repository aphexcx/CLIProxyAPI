package musecode

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A refused key exchange happens before the request is sent. Only the provider's
// answer to the request itself states a refusal of the account.
func TestRelayRefusalComesFromTheRequestNotTheKeyExchange(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"private provider text"}`)
	}))
	defer refusing.Close()
	t.Setenv("META_MINT_URL", refusing.URL)

	for _, tc := range []struct {
		name       string
		metadata   map[string]any
		attributes map[string]string
		refused    bool
	}{
		{"key exchange", map[string]any{"type": "meta", "access_token": "dca:device-token", "dca_token": "dca:device-token"}, nil, false},
		{"request", nil, map[string]string{"auth_kind": "oauth", "api_key": "k1", "base_url": refusing.URL + "/v1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(executor.NewMetaExecutor(cfg))
			cred := &auth.Auth{ID: "meta-refusal-" + tc.name, Provider: "meta", Status: auth.StatusActive, Metadata: tc.metadata, Attributes: tc.attributes}
			registerMetaTestCred(t, manager, cred, "muse-wonder-1.0")
			rec := httptest.NewRecorder()
			newTestRouter(NewHandler(manager, cfg)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/muse-code/config", nil))
			current, _ := manager.GetByID(cred.ID)
			if rec.Code < http.StatusBadRequest || current.Failed != 1 {
				t.Fatalf("fixture must record one failure: status %d, %d failures", rec.Code, current.Failed)
			}
			if got := current.Refusal(); (got != nil) != tc.refused {
				t.Fatalf("refusal = %+v, want set %t", got, tc.refused)
			}
		})
	}
}
