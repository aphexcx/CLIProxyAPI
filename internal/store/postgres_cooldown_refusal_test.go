package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The saved row can be newer than the credential a restarted hub loads, because
// usage polls advance the credential's time in memory only. An ended refusal must
// still delete that row, or the next restart would bring the refusal back.
func TestPostgresCooldownStateStore_EndedRefusalStaysEnded(t *testing.T) {
	state := &cooldownTestState{rows: make(map[string]cooldownTestRow)}
	driverName := fmt.Sprintf("cliproxy_postgres_cooldown_test_%d", cooldownTestDriverID.Add(1))
	sql.Register(driverName, &cooldownTestDriver{state: state})
	db, errOpen := sql.Open(driverName, "")
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() {
		if errClose := db.Close(); errClose != nil {
			t.Errorf("db.Close() error = %v", errClose)
		}
	})
	newStore := func() *postgresCooldownStateStore {
		return &postgresCooldownStateStore{store: &PostgresStore{db: db, cfg: PostgresStoreConfig{CooldownTable: defaultCooldownTable}}}
	}
	restart := func() *cliproxyauth.Manager {
		manager := cliproxyauth.NewManager(nil, nil, nil)
		manager.SetCooldownStateStore(newStore())
		if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{ID: "seat", Provider: "claude", Status: cliproxyauth.StatusActive}); errRegister != nil {
			t.Fatal(errRegister)
		}
		if errRestore := manager.RestoreCooldownStates(context.Background()); errRestore != nil {
			t.Fatal(errRestore)
		}
		return manager
	}
	refusal := func(manager *cliproxyauth.Manager) *cliproxyauth.CredentialRefusal {
		auth, _ := manager.GetByID("seat")
		return auth.Refusal()
	}

	if errSave := newStore().Save(context.Background(), []cliproxyauth.CooldownStateRecord{{
		Provider: "claude", AuthID: "seat", UpdatedAt: time.Now().Add(time.Hour),
		Refusal: &cliproxyauth.CredentialRefusal{Reason: "forbidden", HTTPStatus: 403, Since: time.Now().Add(-time.Hour), Models: []string{"claude-opus-5-6"}},
	}}); errSave != nil {
		t.Fatal(errSave)
	}
	manager := restart()
	if refusal(manager) == nil {
		t.Fatal("the saved refusal was not restored")
	}
	manager.MarkResult(context.Background(), cliproxyauth.Result{AuthID: "seat", Provider: "claude", Model: "claude-opus-5-6", Success: true, CompletedResponse: true})
	if got := refusal(manager); got != nil {
		t.Fatalf("refusal after an answer = %+v", *got)
	}
	if got := refusal(restart()); got != nil {
		t.Fatalf("the ended refusal came back at the next restart: %+v", *got)
	}
}
