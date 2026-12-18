package config

import (
	"path/filepath"
	"testing"
)

func TestSaveFailureRestoresInMemoryConfig(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	before := store.Snapshot()
	beforePort := before.Server.Port

	want := store.Snapshot()
	want.Server.Port = beforePort + 100
	store.path = dir // rename a file onto an existing directory must fail
	if err := store.Save(want); err == nil {
		t.Fatal("Save should fail when destination is a directory")
	}
	if got := store.Snapshot().Server.Port; got != beforePort {
		t.Fatalf("failed save changed live config: got port %d want %d", got, beforePort)
	}
}
