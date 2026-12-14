package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptedCredentialStoreRoundTripAndLegacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mihome-session")
	store := encryptedFileStore{path: path}
	if err := store.Save([]byte(`{"alice":{"version":1}}`)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "alice") {
		t.Fatalf("credentials not encrypted at rest: %v", err)
	}
	if info, _ := os.Stat(filepath.Join(dir, ".tinggelizi-key")); info == nil || info.Mode().Perm() != 0o600 {
		t.Fatal("key file must be 0600")
	}
	data, err := store.Load()
	if err != nil || !strings.Contains(string(data), "alice") {
		t.Fatalf("decrypt failed: %v %s", err, data)
	}
	// Legacy plaintext still loads (migrated on next save).
	if err := os.WriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err = store.Load(); err != nil || string(data) != `{"version":1}` {
		t.Fatalf("legacy plaintext load failed: %v %s", err, data)
	}
}

func TestLegacySessionFirstClaimAndPerUserIsolation(t *testing.T) {
	a := &app{sessions: map[string]*browserSession{}, bindingStore: newBindingStore(filepath.Join(t.TempDir(), "b.json"))}
	a.legacyPersisted = &persistedCredentials{Version: 1, DeviceID: "d", UserID: "u", ServiceToken: "t"}
	// No bindings yet: first user claims legacy, second gets own empty account.
	alice := a.sessionForUser(context.Background(), userIdentity{Name: "alice"})
	if alice.owner != "alice" || a.legacyPersisted != nil {
		t.Fatal("first user must claim legacy session")
	}
	bob := a.sessionForUser(context.Background(), userIdentity{Name: "bob"})
	if bob == alice || bob.auth != nil || bob.state.Stage != "signed_out" {
		t.Fatal("second user must get own signed-out MiHome account")
	}
	// Shared control resolves to binding owner session.
	if err := a.bindings().set("dev1", &speakerBinding{Owner: "alice", Shared: []string{"bob"}}); err != nil {
		t.Fatal(err)
	}
	if got := a.targetSession(context.Background(), userIdentity{Name: "bob"}, "dev1"); got != alice {
		t.Fatal("shared user must control via owner session")
	}
	if a.canAccess(userIdentity{Name: "carol"}, "dev1") {
		t.Fatal("unshared user must not access")
	}
}
