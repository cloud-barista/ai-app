package openbao

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// testKeyBits keeps key generation fast in tests.
const testKeyBits = 2048

func TestKeyStoreKeepsTheKeysEncryptedAcrossOpens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vault-keys")
	store, err := openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore: %v", err)
	}
	if _, _, err := store.Load(); !errors.Is(err, ErrNoKeys) {
		t.Fatalf("Load of a new store = %v, want ErrNoKeys", err)
	}
	if err := store.Check(); err != nil {
		t.Fatalf("Check: %v", err)
	}
	const unsealKey, rootToken = "dW5zZWFsLWtleS1mb3ItdGVzdA==", "s.root-token-for-test"
	if err := store.Save(unsealKey, rootToken); err != nil {
		t.Fatalf("Save: %v", err)
	}
	store.Close()

	// Neither value is in the SQLite file as it was given.
	raw, err := os.ReadFile(filepath.Join(dir, keyStoreDBFile))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(unsealKey)) || bytes.Contains(raw, []byte(rootToken)) {
		t.Error("the SQLite file holds the unseal key or the root token unencrypted")
	}
	for name, want := range map[string]os.FileMode{keyStoreDBFile: 0o600, keyStorePrivateFile: 0o600} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %o, want %o", name, info.Mode().Perm(), want)
		}
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the folder has mode %v (%v), want 700", info.Mode().Perm(), err)
	}

	// Opened again, with the key pair read from its files.
	store, err = openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore again: %v", err)
	}
	defer store.Close()
	gotKey, gotToken, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if gotKey != unsealKey || gotToken != rootToken {
		t.Error("Load did not give back what Save was given")
	}

	// A second Save replaces the first.
	if err := store.Save("other", "other-token"); err != nil {
		t.Fatalf("Save again: %v", err)
	}
	if gotKey, _, _ = store.Load(); gotKey != "other" {
		t.Error("a second Save did not replace the first")
	}
}

func TestKeyStoreWithALostPrivateKeyCannotReadWhatItHeld(t *testing.T) {
	dir := t.TempDir()
	store, err := openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore: %v", err)
	}
	if err := store.Save("unseal", "root"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	store.Close()
	if err := os.Remove(filepath.Join(dir, keyStorePrivateFile)); err != nil {
		t.Fatal(err)
	}

	// A new pair is made, and what the old one encrypted stays unreadable.
	store, err = openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore without the private key: %v", err)
	}
	defer store.Close()
	if _, _, err := store.Load(); err == nil || errors.Is(err, ErrNoKeys) {
		t.Errorf("Load = %v, want a decryption error", err)
	}
}

func TestKeyStoreWritesAMissingPublicKeyAgainAndRefusesAnotherOne(t *testing.T) {
	dir := t.TempDir()
	store, err := openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore: %v", err)
	}
	if err := store.Save("unseal", "root"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	store.Close()
	public := filepath.Join(dir, keyStorePublicFile)
	original, err := os.ReadFile(public)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(public); err != nil {
		t.Fatal(err)
	}
	store, err = openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore without the public key: %v", err)
	}
	if key, _, err := store.Load(); err != nil || key != "unseal" {
		t.Errorf("Load = %q, %v; want what was saved", key, err)
	}
	store.Close()
	if rewritten, _ := os.ReadFile(public); !bytes.Equal(rewritten, original) {
		t.Error("the public key was not written again from the private key")
	}

	// The public key of another pair.
	other := t.TempDir()
	otherStore, err := openKeyStore(other, testKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	otherStore.Close()
	foreign, _ := os.ReadFile(filepath.Join(other, keyStorePublicFile))
	if err := os.WriteFile(public, foreign, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openKeyStore(dir, testKeyBits); err == nil {
		t.Error("openKeyStore accepted a public key that is not the private key's")
	}
}

func TestKeyStoreCheckFailsWhenTheFileCannotBeWritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only file")
	}
	dir := t.TempDir()
	store, err := openKeyStore(dir, testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore: %v", err)
	}
	store.Close()
	if err := os.Chmod(filepath.Join(dir, keyStoreDBFile), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	store, err = openKeyStore(dir, testKeyBits)
	if err != nil {
		// Opening may fail already; that is as good as Check failing.
		return
	}
	defer store.Close()
	if err := store.Check(); err == nil {
		t.Error("Check passed on a SQLite file that cannot be written")
	}
}

func TestKeyStoreClearRemovesTheKeys(t *testing.T) {
	store, err := openKeyStore(t.TempDir(), testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore: %v", err)
	}
	defer store.Close()

	if err := store.Clear(); err != nil {
		t.Fatalf("Clear of nothing: %v", err)
	}
	if err := store.Save("unseal", "root"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, _, err := store.Load(); !errors.Is(err, ErrNoKeys) {
		t.Errorf("Load after Clear = %v, want ErrNoKeys", err)
	}
}
