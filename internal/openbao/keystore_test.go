package openbao

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	if _, err := store.Load(); !errors.Is(err, ErrNoKeys) {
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
	pairs, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(pairs) != 1 || pairs[0].UnsealKey != unsealKey || pairs[0].RootToken != rootToken {
		t.Error("Load did not give back what Save was given")
	}
}

// loaded lists the pairs of store in the order Load gives them.
func loaded(t *testing.T, store *KeyStore) string {
	t.Helper()
	pairs, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var out []string
	for _, p := range pairs {
		out = append(out, p.UnsealKey+"/"+p.RootToken)
	}
	return strings.Join(out, " ")
}

func TestKeyStoreKeepsEarlierPairsAndPromotesOne(t *testing.T) {
	store, err := openKeyStore(t.TempDir(), testKeyBits)
	if err != nil {
		t.Fatalf("openKeyStore: %v", err)
	}
	defer store.Close()
	for _, name := range []string{"a", "b", "c"} {
		if err := store.Save("key-"+name, "root-"+name); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	if got, want := loaded(t, store), "key-c/root-c key-b/root-b key-a/root-a"; got != want {
		t.Fatalf("Load = %s, want %s", got, want)
	}

	pairs, _ := store.Load()
	if err := store.Promote(pairs[2].ID); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if got, want := loaded(t, store), "key-a/root-a key-c/root-c key-b/root-b"; got != want {
		t.Errorf("Load after Promote = %s, want %s", got, want)
	}
	pairs, _ = store.Load()
	if err := store.Promote(pairs[0].ID); err != nil {
		t.Errorf("Promote of the current pair: %v", err)
	}
	if err := store.Promote(999); err == nil {
		t.Error("Promote of a pair that is not there = nil")
	}
	if got, want := loaded(t, store), "key-a/root-a key-c/root-c key-b/root-b"; got != want {
		t.Errorf("Load after promoting the current and an unknown pair = %s, want %s", got, want)
	}

	// What a version that knows one row reads is the current pair.
	var row openBaoInit
	if err := store.db.First(&row, 1).Error; err != nil {
		t.Fatal(err)
	}
	if key, err := store.decrypt(row.UnsealKeyEnc); err != nil || key != "key-a" {
		t.Errorf("row 1 = %q, %v; want the current pair", key, err)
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
	if _, err := store.Load(); err == nil || errors.Is(err, ErrNoKeys) {
		t.Errorf("Load = %v, want a decryption error", err)
	}

	// A pair saved now is read although the one before it is not.
	if err := store.Save("new", "new-root"); err != nil {
		t.Fatalf("Save over an unreadable pair: %v", err)
	}
	if got := loaded(t, store); got != "new/new-root" {
		t.Errorf("Load = %s, want the new pair alone", got)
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
	if got := loaded(t, store); got != "unseal/root" {
		t.Errorf("Load = %s, want what was saved", got)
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
