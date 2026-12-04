package keys

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
)

// keyStoreVersion marks the multi-account all_keys.json layout.
const keyStoreVersion = 2

// legacyAccount is the bucket key for keys read from the flat v1 layout, whose
// owning db_storage is not recorded in the file and is recovered by matching.
const legacyAccount = ""

// KeyStore is all_keys.json: database keys grouped by the owning account's
// db_storage path, so one file serves every signed-in account. Read commands
// take the bucket whose keys open the account they target; a capture replaces
// one bucket and leaves the others intact. A file written by an older tg (a
// bare relpath->fields map for a single account) is read as one unlabeled
// bucket and migrated to the labeled form on the next capture.
type KeyStore struct {
	accounts map[string]KeyFile
}

// keyStoreJSON is the on-disk multi-account layout. The legacy flat layout has
// no "accounts" member, which distinguishes the two on read.
type keyStoreJSON struct {
	Version  int                `json:"version"`
	Accounts map[string]KeyFile `json:"accounts"`
}

// NewKeyStore returns an empty store.
func NewKeyStore() *KeyStore {
	return &KeyStore{accounts: map[string]KeyFile{}}
}

// LoadKeyStore reads path. It returns (nil, nil) when the file is absent, reads
// the multi-account layout when present, and otherwise migrates the legacy flat
// layout into a single unlabeled bucket.
func LoadKeyStore(path string) (*KeyStore, error) {
	data, present, err := readPrivate(path)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	defer clear(data)

	var v keyStoreJSON
	if err := json.Unmarshal(data, &v); err == nil && (v.Accounts != nil || v.Version >= keyStoreVersion) {
		if v.Version > keyStoreVersion {
			return nil, fmt.Errorf("Keys file %s uses a newer format (version %d); upgrade tg", path, v.Version)
		}
		ks := NewKeyStore()
		for k, kf := range v.Accounts {
			ks.accounts[normalizeAccount(k)] = kf
		}
		ks.normalize()
		return ks, nil
	}
	var flat KeyFile
	if err := json.Unmarshal(data, &flat); err != nil {
		return nil, fmt.Errorf("Invalid keys file %s: %w", path, err)
	}
	ks := NewKeyStore()
	if len(flat) > 0 {
		ks.accounts[legacyAccount] = flat
	}
	return ks, nil
}

// normalizeAccount canonicalizes a bucket label so the same account is not
// stored under two spellings (relative vs absolute, trailing slash). The legacy
// unlabeled bucket keeps its empty key.
func normalizeAccount(dbStorage string) string {
	if dbStorage == legacyAccount {
		return legacyAccount
	}
	if abs, err := filepath.Abs(dbStorage); err == nil {
		return abs
	}
	return filepath.Clean(dbStorage)
}

// normalize drops empty buckets so an emptied account is never written back.
func (ks *KeyStore) normalize() {
	if ks.accounts == nil {
		ks.accounts = map[string]KeyFile{}
		return
	}
	for k, kf := range ks.accounts {
		if len(kf) == 0 {
			delete(ks.accounts, k)
		}
	}
}

// Resolve returns the keys that open dbStorage: the exact bucket for that path,
// else any bucket (a legacy unlabeled one, or a label that went stale because
// the account directory moved or --db-dir was spelled differently) whose keys
// still verify against it. Matching by content keeps labels advisory, so a
// wrong or outdated label never hides valid keys.
func (ks *KeyStore) Resolve(dbStorage string) (KeyFile, bool) {
	if ks == nil {
		return nil, false
	}
	if kf, ok := ks.accounts[normalizeAccount(dbStorage)]; ok && len(kf) > 0 {
		return kf, true
	}
	for _, kf := range ks.accounts {
		if len(kf) == 0 {
			continue
		}
		if m, err := matchStorage(kf, dbStorage); err == nil && m {
			return kf, true
		}
	}
	return nil, false
}

// Set stores kf as the keys for dbStorage, replacing that account's bucket. Any
// other bucket whose keys open the same account (a legacy unlabeled one, or a
// stale/differently spelled label) is dropped, so one account keeps one bucket.
func (ks *KeyStore) Set(dbStorage string, kf KeyFile) {
	if ks.accounts == nil {
		ks.accounts = map[string]KeyFile{}
	}
	key := normalizeAccount(dbStorage)
	ks.accounts[key] = kf
	if key == legacyAccount {
		return
	}
	for other, okf := range ks.accounts {
		if other == key || len(okf) == 0 {
			continue
		}
		if m, err := matchStorage(okf, dbStorage); err == nil && m {
			delete(ks.accounts, other)
		}
	}
}

// Accounts lists the labeled db_storage paths that hold keys, sorted. A legacy
// unlabeled bucket, if any, is not listed.
func (ks *KeyStore) Accounts() []string {
	var out []string
	for k, kf := range ks.accounts {
		if k != legacyAccount && len(kf) > 0 {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// KeyFiles returns every non-empty bucket, labeled accounts and any legacy
// unlabeled one, for whole-file reporting that does not depend on which account
// a command targets.
func (ks *KeyStore) KeyFiles() []KeyFile {
	var out []KeyFile
	for _, kf := range ks.accounts {
		if len(kf) > 0 {
			out = append(out, kf)
		}
	}
	return out
}

// WriteTo serializes the store to path atomically with mode 0600. A store with
// a single labeled account and no legacy remnant is written in the flat layout,
// so an older tg keeps reading it; only a genuinely multi-account store needs
// the newer layout.
func (ks *KeyStore) WriteTo(path string) error {
	ks.normalize()
	if err := rejectIrregular(path); err != nil {
		return err
	}
	labeled := ks.Accounts()
	_, hasLegacy := ks.accounts[legacyAccount]
	if len(labeled) == 1 && !hasLegacy {
		return WriteKeyFile(path, ks.accounts[labeled[0]])
	}
	if len(ks.accounts) == 0 {
		return WriteKeyFile(path, KeyFile{})
	}
	content, err := json.MarshalIndent(keyStoreJSON{Version: keyStoreVersion, Accounts: ks.accounts}, "", "  ")
	if err != nil {
		return fmt.Errorf("Cannot encode database keys: %w", err)
	}
	content = append(content, '\n')
	defer clear(content)
	return writeAtomicPrivate(path, content)
}
