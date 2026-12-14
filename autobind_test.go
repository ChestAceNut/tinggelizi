package main

import (
	"path/filepath"
	"testing"
)

func TestAutoBindUnboundOnlyDefaultUnshared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.json")
	a := &app{sessions: map[string]*browserSession{}, bindingStore: newBindingStore(path)}
	// dev2 already bound to bob and shared with carol: never stolen.
	if err := a.bindings().set("dev2", &speakerBinding{Owner: "bob", Shared: []string{"carol"}}); err != nil {
		t.Fatal(err)
	}
	s := &browserSession{owner: "alice", auth: &authorization{},
		state: accountState{Stage: "connected", Devices: []speaker{{ID: "dev1"}, {ID: "dev2"}, {ID: "dev3"}}}}
	a.autoBindOwnSpeakers(s)
	if b, ok := a.bindings().get("dev1"); !ok || b.Owner != "alice" || len(b.Shared) != 0 {
		t.Fatalf("dev1 must auto-bind to alice unshared: %+v", b)
	}
	if b, _ := a.bindings().get("dev2"); b.Owner != "bob" || len(b.Shared) != 1 {
		t.Fatalf("existing binding must not be stolen: %+v", b)
	}
	if b, ok := a.bindings().get("dev3"); !ok || b.Owner != "alice" {
		t.Fatalf("dev3 must auto-bind to alice: %+v", b)
	}
	if a.canAccess(userIdentity{Name: "carol"}, "dev1") {
		t.Fatal("auto-bound speaker must default unshared")
	}
	// Persisted.
	reloaded := newBindingStore(path)
	if b, ok := reloaded.get("dev1"); !ok || b.Owner != "alice" {
		t.Fatalf("auto-bind not persisted: %+v", b)
	}
	// No owner/auth: no-op.
	anon := &browserSession{state: accountState{Devices: []speaker{{ID: "dev9"}}}}
	a.autoBindOwnSpeakers(anon)
	if _, ok := a.bindings().get("dev9"); ok {
		t.Fatal("anonymous session must not auto-bind")
	}
}

func TestSingleAccessibleSpeakerAutoSelected(t *testing.T) {
	a := &app{sessions: map[string]*browserSession{}, bindingStore: newBindingStore(filepath.Join(t.TempDir(), "b.json"))}
	voiceOff := false
	s := &browserSession{owner: "alice", auth: &authorization{}, voiceDesired: &voiceOff,
		state: accountState{Stage: "connected", Devices: []speaker{{ID: "dev1", Name: "客厅"}, {ID: "dev2", Name: "未绑定"}}}}
	a.sessions["alice"] = s
	if err := a.bindings().set("dev1", &speakerBinding{Owner: "alice"}); err != nil {
		t.Fatal(err)
	}
	// One accessible (dev2 unbound does not count): auto-selected in
	// the snapshot, the per-user server selection, and the session.
	state := s.snapshotFor(a, userIdentity{Name: "alice"})
	if state.Selected != "dev1" || a.selectedDevice(userIdentity{Name: "alice"}) != "dev1" || s.state.Selected != "dev1" {
		t.Fatalf("single accessible speaker must auto-select: snapshot=%q map=%q session=%q",
			state.Selected, a.selectedDevice(userIdentity{Name: "alice"}), s.state.Selected)
	}
}

func TestMultipleAccessibleKeepManualSelection(t *testing.T) {
	a := &app{sessions: map[string]*browserSession{}, bindingStore: newBindingStore(filepath.Join(t.TempDir(), "b.json"))}
	s := &browserSession{owner: "alice", auth: &authorization{},
		state: accountState{Stage: "connected", Devices: []speaker{{ID: "dev1"}, {ID: "dev2"}}}}
	a.sessions["alice"] = s
	for _, id := range []string{"dev1", "dev2"} {
		if err := a.bindings().set(id, &speakerBinding{Owner: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	// Multiple accessible, nothing selected: no auto-pick.
	if state := s.snapshotFor(a, userIdentity{Name: "alice"}); state.Selected != "" {
		t.Fatalf("multiple speakers must not auto-select, got %q", state.Selected)
	}
	// Manual/last selection is kept.
	a.setSelectedDevice(userIdentity{Name: "alice"}, "dev2")
	if state := s.snapshotFor(a, userIdentity{Name: "alice"}); state.Selected != "dev2" {
		t.Fatalf("last selection must be kept, got %q", state.Selected)
	}
}

func TestSharedSingleSpeakerAutoSelectedForSharedUser(t *testing.T) {
	a := &app{sessions: map[string]*browserSession{}, bindingStore: newBindingStore(filepath.Join(t.TempDir(), "b.json"))}
	owner := &browserSession{owner: "alice", auth: &authorization{},
		state: accountState{Stage: "connected", Devices: []speaker{{ID: "dev1", Name: "客厅"}}}}
	bob := &browserSession{owner: "bob", state: signedOut()}
	a.sessions["alice"], a.sessions["bob"] = owner, bob
	if err := a.bindings().set("dev1", &speakerBinding{Owner: "alice", Shared: []string{"bob"}}); err != nil {
		t.Fatal(err)
	}
	state := bob.snapshotFor(a, userIdentity{Name: "bob"})
	if state.Selected != "dev1" || a.selectedDevice(userIdentity{Name: "bob"}) != "dev1" {
		t.Fatalf("shared user's only speaker must auto-select: %q", state.Selected)
	}
	// Unshared user sees nothing and selects nothing.
	carol := &browserSession{owner: "carol", state: signedOut()}
	a.sessions["carol"] = carol
	if state := carol.snapshotFor(a, userIdentity{Name: "carol"}); state.Selected != "" || len(state.Devices) != 0 {
		t.Fatalf("unshared user must see/select nothing: %+v", state)
	}
}
