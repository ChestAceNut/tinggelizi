//go:build windows

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsCredentialStoreEncryptsAndRestores(t *testing.T) {
	store := newPlatformCredentialStore(filepath.Join(t.TempDir(), "mihome-session"))
	plaintext := []byte(`{"deviceId":"private-device","serviceToken":"private-token"}`)
	if err := store.Save(plaintext); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(store.(windowsCredentialStore).path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(onDisk, []byte("private-token")) || bytes.Equal(onDisk, plaintext) {
		t.Fatal("credentials were stored as plaintext")
	}
	decoded, err := store.Load()
	if err != nil || !bytes.Equal(decoded, plaintext) {
		t.Fatalf("DPAPI round trip failed: %v", err)
	}
}
