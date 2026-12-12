package messaging

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPiSessionStorePersistsAndReloadsWithoutRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi-session-bindings.json")
	store := newPiSessionStore()
	if err := store.SetFilePath(path); err != nil {
		t.Fatal(err)
	}
	meta := piRouteMeta{RouteUserID: "route-a", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_a"}
	workspace := t.TempDir()
	if err := store.ensureWorkspaceBinding(meta, workspace); err != nil {
		t.Fatal(err)
	}
	binding, ok := store.bindingSnapshot(piBindingKey("route-a", "pi"))
	if !ok || binding.State != piBindingPendingNew || binding.BindingRevision != 1 {
		t.Fatalf("binding=%+v ok=%v", binding, ok)
	}
	if err := store.commitBoundSession(binding.BindingKey, binding.BindingRevision, workspace, "/tmp/session.jsonl", "session-a"); err != nil {
		t.Fatal(err)
	}
	committed, _ := store.bindingSnapshot(binding.BindingKey)
	if committed.State != piBindingBound || committed.SessionPath == "" || committed.BindingRevision != 2 {
		t.Fatalf("committed=%+v", committed)
	}
	if err := store.commitBoundSession(binding.BindingKey, binding.BindingRevision, workspace, "/tmp/other.jsonl", "session-b"); err == nil {
		t.Fatal("stale revision must be rejected")
	}

	restored := newPiSessionStore()
	if err := restored.SetFilePath(path); err != nil {
		t.Fatal(err)
	}
	got, ok := restored.bindingSnapshot(binding.BindingKey)
	if !ok || got.State != piBindingBound || got.SessionPath != "/tmp/session.jsonl" {
		t.Fatalf("restored=%+v ok=%v", got, ok)
	}
	if len(got.AuthorizedIdentity) == 0 || got.BindingRevision != committed.BindingRevision {
		t.Fatalf("restored route metadata=%+v", got)
	}
}

func TestPiSessionStoreRejectsUnavailableAndClearsRevocation(t *testing.T) {
	store := newPiSessionStore()
	meta := piRouteMeta{RouteUserID: "route-a", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_a"}
	workspace := t.TempDir()
	binding, err := store.ensureWorkspaceBindingSnapshot(meta, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.markUnavailable(binding.BindingKey, binding.BindingRevision); err != nil {
		t.Fatal(err)
	}
	unavailable, _ := store.bindingSnapshot(binding.BindingKey)
	if unavailable.State != piBindingUnavailable {
		t.Fatalf("state=%q", unavailable.State)
	}
	removed, err := store.clearBindingsForRevocation(func(binding piSessionBinding) bool {
		return binding.AuthorizedIdentity == "ou_a"
	})
	if err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, ok := store.bindingSnapshot(binding.BindingKey); ok {
		t.Fatal("binding must be removed")
	}
}

func TestPiBindingJSONIsStableAndAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi-session-bindings.json")
	store := newPiSessionStore()
	if err := store.SetFilePath(path); err != nil {
		t.Fatal(err)
	}
	meta := piRouteMeta{RouteUserID: "route-a", AgentName: "pi", Platform: "feishu", AccountID: "acct", AuthorizedIdentity: "ou_a"}
	if _, err := store.ensureWorkspaceBindingSnapshot(meta, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state piSessionState
	if err := json.Unmarshal(data, &state); err != nil || state.Version != piSessionStateVersion {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	if mode := fileMode(path); mode != 0o600 {
		t.Fatalf("mode=%o, want 0600", mode)
	}
}

func fileMode(path string) os.FileMode {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Mode().Perm()
}
