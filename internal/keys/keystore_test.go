package keys

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// writeStorage builds a db_storage tree with one encrypted session.db that the
// knownKeyHex key verifies against, and returns its path.
func writeStorage(t *testing.T, salt [16]byte) string {
	t.Helper()
	dir := t.TempDir()
	sessionDir := filepath.Join(dir, "session")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "session.db"), fixturePage(salt), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// matchingKeyFile is the flat keys that open a writeStorage tree.
func matchingKeyFile() KeyFile {
	salt := testSalt()
	return KeyFile{"session/session.db": {"enc_key": knownKeyHex, "salt": hex.EncodeToString(salt[:])}}
}

func TestLoadKeyStoreAbsentIsNil(t *testing.T) {
	ks, err := LoadKeyStore(filepath.Join(t.TempDir(), "none.json"))
	if err != nil || ks != nil {
		t.Fatalf("absent store = (%v, %v), want (nil, nil)", ks, err)
	}
}

func TestKeyStoreMigratesLegacyFlat(t *testing.T) {
	storage := writeStorage(t, testSalt())
	path := filepath.Join(t.TempDir(), "all_keys.json")
	if err := WriteKeyFile(path, matchingKeyFile()); err != nil {
		t.Fatal(err)
	}
	ks, err := LoadKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// A legacy flat file has no labeled account, but its keys still resolve by
	// matching against the storage they open.
	if accts := ks.Accounts(); len(accts) != 0 {
		t.Fatalf("legacy store should list no labeled accounts: %v", accts)
	}
	kf, ok := ks.Resolve(storage)
	if !ok || kf["session/session.db"]["enc_key"] != knownKeyHex {
		t.Fatalf("legacy resolve failed: ok=%v kf=%v", ok, kf)
	}
}

func TestKeyStoreMultiAccountRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "all_keys.json")
	ks := NewKeyStore()
	a := KeyFile{"contact/contact.db": {"enc_key": knownKeyHex, "salt": "aa"}}
	b := KeyFile{"contact/contact.db": {"enc_key": knownKeyHex, "salt": "bb"}}
	ks.Set("/accounts/A/db_storage", a)
	ks.Set("/accounts/B/db_storage", b)
	if err := ks.WriteTo(path); err != nil {
		t.Fatal(err)
	}

	got, err := LoadKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	accts := got.Accounts()
	if len(accts) != 2 || accts[0] != "/accounts/A/db_storage" || accts[1] != "/accounts/B/db_storage" {
		t.Fatalf("accounts after round trip = %v", accts)
	}
	if kf, ok := got.Resolve("/accounts/A/db_storage"); !ok || kf["contact/contact.db"]["salt"] != "aa" {
		t.Fatalf("A resolve = %v, %v", ok, kf)
	}
	if kf, ok := got.Resolve("/accounts/B/db_storage"); !ok || kf["contact/contact.db"]["salt"] != "bb" {
		t.Fatalf("B resolve = %v, %v", ok, kf)
	}
	if _, ok := got.Resolve("/accounts/C/db_storage"); ok {
		t.Fatal("unknown account must not resolve")
	}
}

func TestKeyStoreSingleAccountWritesFlat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "all_keys.json")
	ks := NewKeyStore()
	ks.Set("/accounts/A/db_storage", KeyFile{"contact/contact.db": {"enc_key": knownKeyHex, "salt": "aa"}})
	if err := ks.WriteTo(path); err != nil {
		t.Fatal(err)
	}
	// A single account keeps the flat layout, so an older tg reading the file
	// with LoadKeyFile still finds the keys.
	flat, err := LoadKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if flat["contact/contact.db"]["enc_key"] != knownKeyHex {
		t.Fatalf("single-account file is not flat: %v", flat)
	}
}

func TestKeyStoreSetMergesAndPreservesOtherAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "all_keys.json")
	ks := NewKeyStore()
	ks.Set("/accounts/A/db_storage", KeyFile{"contact/contact.db": {"enc_key": knownKeyHex, "salt": "aa"}})
	ks.Set("/accounts/B/db_storage", KeyFile{"contact/contact.db": {"enc_key": knownKeyHex, "salt": "bb"}})
	if err := ks.WriteTo(path); err != nil {
		t.Fatal(err)
	}

	// Re-capturing account B must not drop account A's keys.
	reload, err := LoadKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	reload.Set("/accounts/B/db_storage", KeyFile{"contact/contact.db": {"enc_key": knownKeyHex, "salt": "cc"}})
	if err := reload.WriteTo(path); err != nil {
		t.Fatal(err)
	}
	final, err := LoadKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if kf, ok := final.Resolve("/accounts/A/db_storage"); !ok || kf["contact/contact.db"]["salt"] != "aa" {
		t.Fatalf("account A lost after re-capturing B: %v, %v", ok, kf)
	}
	if kf, ok := final.Resolve("/accounts/B/db_storage"); !ok || kf["contact/contact.db"]["salt"] != "cc" {
		t.Fatalf("account B not updated: %v, %v", ok, kf)
	}
}

func TestKeyStoreSetRelabelsLegacyToLabeled(t *testing.T) {
	storage := writeStorage(t, testSalt())
	path := filepath.Join(t.TempDir(), "all_keys.json")
	if err := WriteKeyFile(path, matchingKeyFile()); err != nil {
		t.Fatal(err)
	}
	ks, err := LoadKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ks.Set(storage, matchingKeyFile())
	accts := ks.Accounts()
	if len(accts) != 1 || accts[0] != storage {
		t.Fatalf("legacy bucket was not relabeled: %v", accts)
	}
}
