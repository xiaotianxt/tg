// Package store opens the client's encrypted source databases read-only. It
// owns key loading, database discovery, and per-command snapshots; it never
// writes under db_storage.
package store

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/xiaotianxt/tg/internal/keys"
	"github.com/xiaotianxt/tg/internal/paths"
	"github.com/xiaotianxt/tg/internal/sqlcipher"
)

var sqliteHeader = []byte("SQLite format 3\x00")

// Store is one command's view of the source databases.
type Store struct {
	Root           string
	databases      map[string]entry
	keyRecovery    string
	accountUser    string
	snapshotMu     sync.Mutex
	snapshotDir    string
	snapshotLock   *os.File          // flock held while snapshotDir is in use
	snapshotSource map[string]string // rel path -> file to read; "" means the live file
}

type entry struct {
	path string
	key  *[32]byte // nil when all_keys.json has no key for this database
}

// Discover resolves the database directory (auto-detected under $HOME when
// dbDir is empty), loads keys from keysPath, and catalogs every *.db file.
func Discover(dbDir, keysPath string) (*Store, error) {
	ks, loadErr := keys.LoadKeyStore(keysPath)
	root, raw, err := resolveRoot(dbDir, ks)
	if err != nil {
		return nil, err
	}
	// Keep an explicit --db-dir in the recovery hint but never pin an
	// auto-detected one, so the suggested rebuild scans every local account.
	recovery := paths.KeyRecoveryCommand(dbDir, keysPath)
	if loadErr != nil {
		return nil, fmt.Errorf("%w; repair with: %s", loadErr, recovery)
	}
	if ks == nil {
		return nil, fmt.Errorf("Database keys are missing at %s; run: %s", keysPath, recovery)
	}
	if raw == nil {
		return nil, fmt.Errorf("Database keys for %s are missing at %s; run: %s", root, keysPath, recovery)
	}
	keysMap, err := decodeKeys(raw)
	if err != nil {
		return nil, fmt.Errorf("%w; repair with: %s", err, recovery)
	}
	sources, err := CollectSourceDatabases(root)
	if err != nil {
		return nil, err
	}
	s := &Store{
		Root:           root,
		databases:      make(map[string]entry, len(sources)),
		keyRecovery:    recovery,
		snapshotSource: map[string]string{},
	}
	for _, src := range sources {
		s.databases[src.RelPath] = entry{path: src.FullPath, key: keysMap[src.RelPath]}
	}
	// The account directory holds db_storage directly or one level up.
	for dir, i := filepath.Dir(root), 0; i < 2; dir, i = filepath.Dir(dir), i+1 {
		if id := paths.AccountID(dir); id != "" {
			s.accountUser = id
			break
		}
	}
	return s, nil
}

// resolveRoot picks the db_storage to read and returns its keys. An explicit
// dbDir wins (its keys may be nil when the store has none for it). Otherwise it
// picks the account whose page 1 the loaded keys verify, so reads follow the
// account the keys were derived for regardless of which one is signed in; with
// no keys or no match it falls back to the most recently active account, and the
// nil keys let Discover report the keys-missing error against that default.
func resolveRoot(dbDir string, ks *keys.KeyStore) (string, keys.KeyFile, error) {
	if dbDir != "" {
		if st, err := os.Stat(dbDir); err == nil && st.IsDir() {
			kf, _ := ks.Resolve(dbDir)
			return dbDir, kf, nil
		}
		return "", nil, fmt.Errorf("Source database directory does not exist: %s", dbDir)
	}
	home := os.Getenv("HOME")
	if home == "" {
		return "", nil, errors.New("Cannot find home directory for source discovery")
	}
	candidates := paths.FindDBStorageDirs(home)
	if len(candidates) == 0 {
		return "", nil, errors.New("Cannot auto-detect the source database directory; use --db-dir")
	}
	for _, root := range candidates {
		if kf, ok := ks.Resolve(root); ok {
			return root, kf, nil
		}
	}
	return candidates[0], nil, nil
}

// AccountUsername is the signed-in account's username from the account
// directory name, or "" when the name does not carry one.
func (s *Store) AccountUsername() string { return s.accountUser }

// KeyRecovery is the command that rebuilds keys for this store.
func (s *Store) KeyRecovery() string { return s.keyRecovery }

// Has reports whether rel is a cataloged database.
func (s *Store) Has(rel string) bool {
	_, ok := s.databases[rel]
	return ok
}

// Databases lists cataloged relative paths in sorted order.
func (s *Store) Databases() []string {
	out := make([]string, 0, len(s.databases))
	for rel := range s.databases {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

// ShardKind is a family of numbered message databases. Every kind uses the
// same Msg_<md5(username)> tables, and a session's table lives in one kind
// only: chats in ChatShard, official accounts in OfficialShard.
type ShardKind string

const (
	ChatShard     ShardKind = "message/message_"
	OfficialShard ShardKind = "message/biz_message_"
)

// Number parses N from <kind>N.db.
func (k ShardKind) Number(rel string) (int, bool) {
	name, ok := strings.CutPrefix(filepath.ToSlash(rel), string(k))
	if !ok {
		return 0, false
	}
	digits, ok := strings.CutSuffix(name, ".db")
	if !ok || digits == "" {
		return 0, false
	}
	n := 0
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// Shards lists the cataloged databases of the given kinds, kind by kind in
// argument order, each in numeric order.
func (s *Store) Shards(kinds ...ShardKind) []string {
	var out []string
	for _, k := range kinds {
		start := len(out)
		for rel := range s.databases {
			if _, ok := k.Number(rel); ok {
				out = append(out, rel)
			}
		}
		part := out[start:]
		sort.Slice(part, func(i, j int) bool {
			a, _ := k.Number(part[i])
			b, _ := k.Number(part[j])
			return a < b
		})
	}
	return out
}

// MessageShards lists the chat shards, message/message_N.db.
func (s *Store) MessageShards() []string { return s.Shards(ChatShard) }

// SessionShards lists every database that can hold a session's message
// table: chat shards, then official-account shards.
func (s *Store) SessionShards() []string { return s.Shards(ChatShard, OfficialShard) }

// Open returns a read-only connection to rel inside a read transaction, so
// every query on it sees one snapshot.
func (s *Store) Open(rel string) (*sqlcipher.Conn, error) {
	e, ok := s.databases[rel]
	if !ok {
		return nil, fmt.Errorf("Source database is not present in this command snapshot: %s", rel)
	}
	if e.key == nil {
		return nil, fmt.Errorf("No key for source database %s; run: %s", rel, s.keyRecovery)
	}
	page1, err := ReadPage1(e.path, rel)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(page1, sqliteHeader) {
		return nil, fmt.Errorf("Source database is not encrypted: %s", rel)
	}
	var salt [16]byte
	copy(salt[:], page1[:16])
	src, live, err := s.readSource(rel, e.path)
	if err != nil {
		return nil, err
	}
	if live {
		src = liveURI(src)
	}
	return s.openEncrypted(src, e.key, &salt, rel)
}

// OpenOptional opens rel when it is cataloged, returning nil otherwise.
func (s *Store) OpenOptional(rel string) (*sqlcipher.Conn, error) {
	if !s.Has(rel) {
		return nil, nil
	}
	return s.Open(rel)
}

func (s *Store) openEncrypted(path string, key *[32]byte, salt *[16]byte, rel string) (*sqlcipher.Conn, error) {
	spec := keySpec(key, salt)
	conn, err := sqlcipher.Open(path, sqlcipher.OpenOptions{ReadOnly: true, Key: spec})
	clear(spec)
	if err != nil {
		return nil, fmt.Errorf("Cannot open %s read-only: %w", rel, err)
	}
	if err := conn.Exec("BEGIN"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("Cannot begin read snapshot for %s: %w", rel, err)
	}
	if _, err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema LIMIT 1)", nil, func(*sqlcipher.Stmt) error { return nil }); err != nil {
		conn.Close()
		// A wrong key reads as SQLite's own message ("file is not a
		// database"), as the 2.x output showed it.
		detail := err.Error()
		var se *sqlcipher.Error
		if errors.As(err, &se) {
			detail = se.Msg
		}
		return nil, fmt.Errorf("Cannot decrypt or read schema for %s: %s; run: %s", rel, detail, s.keyRecovery)
	}
	return conn, nil
}

// readSource returns the file this command reads rel from: one validated
// copy-on-write snapshot per database per command (see snapshot.go), so
// connections share a snapshot and never attach to the live -shm, or the live
// file where cloning is unsupported. live reports the latter.
func (s *Store) readSource(rel, livePath string) (src string, live bool, err error) {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	if src, ok := s.snapshotSource[rel]; ok {
		return cmp.Or(src, livePath), src == "", nil
	}
	if !canClone {
		s.snapshotSource[rel] = ""
		return livePath, true, nil
	}
	if s.snapshotDir == "" {
		if s.snapshotDir, s.snapshotLock, err = createSnapshotDir(); err != nil {
			return "", false, err
		}
	}
	clone, err := cloneDatabase(livePath, filepath.Join(s.snapshotDir, rel), rel)
	if err != nil {
		return "", false, err
	}
	s.snapshotSource[rel] = clone
	return cmp.Or(clone, livePath), clone == "", nil
}

// Close removes this command's snapshot clones.
func (s *Store) Close() error {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	if s.snapshotDir == "" {
		return nil
	}
	err := os.RemoveAll(s.snapshotDir)
	// Closing drops the flock; the directory is already gone.
	s.snapshotLock.Close()
	s.snapshotDir, s.snapshotLock = "", nil
	return err
}

// liveURI opens path with readonly_shm=1, so SQLite never truncates,
// rebuilds or writes the client's -shm; without a usable one it reads the WAL
// into private memory instead.
func liveURI(path string) string {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "readonly_shm=1"}
	return u.String()
}

var errCloneUnsupported = errors.New("copy-on-write clone unsupported")

func keySpec(key *[32]byte, salt *[16]byte) []byte {
	spec := make([]byte, 0, 99)
	spec = append(spec, "x'"...)
	spec = hex.AppendEncode(spec, key[:])
	spec = hex.AppendEncode(spec, salt[:])
	return append(spec, '\'')
}

// SourceDatabase is one cataloged *.db file. The catalog and key file live in
// internal/keys, which has no cgo dependency; these aliases keep store's API.
type SourceDatabase = keys.SourceDatabase

// CollectSourceDatabases lists every *.db file under root, sorted by
// relative path.
func CollectSourceDatabases(root string) ([]SourceDatabase, error) {
	return keys.CollectSourceDatabases(root)
}

// PageSize is the SQLCipher page size of every source database.
const PageSize = keys.PageSize

// ReadPage1 reads the first page of a database file.
func ReadPage1(path, label string) ([]byte, error) {
	return keys.ReadPage1(path, label)
}

// KeyFile is one account's keys: relative path -> {"enc_key": hex, ...}.
type KeyFile = keys.KeyFile

func decodeKeys(raw KeyFile) (map[string]*[32]byte, error) {
	out := make(map[string]*[32]byte, len(raw))
	for rel, fields := range raw {
		v, ok := fields["enc_key"]
		if !ok {
			continue
		}
		var key [32]byte
		if hex.DecodedLen(len(v)) != 32 {
			return nil, fmt.Errorf("Invalid 32-byte database key for %s", rel)
		}
		if _, err := hex.Decode(key[:], []byte(v)); err != nil {
			return nil, fmt.Errorf("Invalid 32-byte database key for %s", rel)
		}
		out[rel] = &key
	}
	return out, nil
}
