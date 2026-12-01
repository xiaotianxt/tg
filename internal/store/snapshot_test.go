package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaotianxt/tg/internal/sqlcipher"
	"golang.org/x/sys/unix"
)

func openRW(t *testing.T, path string) *sqlcipher.Conn {
	t.Helper()
	c, err := sqlcipher.Open(path, sqlcipher.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func exec(t *testing.T, c *sqlcipher.Conn, sql string) {
	t.Helper()
	if err := c.Exec(sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// newWALDB creates a plaintext WAL database with a committed WAL frame.
func newWALDB(t *testing.T) (string, *sqlcipher.Conn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "live.db")
	c := openRW(t, path)
	exec(t, c, "PRAGMA page_size=4096")
	exec(t, c, "PRAGMA journal_mode=WAL")
	exec(t, c, "PRAGMA wal_autocheckpoint=0")
	exec(t, c, "CREATE TABLE msg(id INTEGER PRIMARY KEY, body BLOB)")
	exec(t, c, "CREATE TABLE meta(n INTEGER)")
	exec(t, c, "INSERT INTO meta VALUES (0)")
	return path, c
}

func TestValidWALHeader(t *testing.T) {
	path, _ := newWALDB(t)
	w, err := readWALState(path + "-wal")
	if err != nil || w.header == nil {
		t.Fatalf("WAL state = %+v, %v; want a header", w, err)
	}
	if !validWALHeader(w.header) {
		t.Fatal("SQLite's own WAL header rejected")
	}
	for _, off := range []int{0, 4, 8, 12, 16, 20, 24, 28} {
		h := append([]byte(nil), w.header...)
		h[off+3] ^= 1
		if validWALHeader(h) {
			t.Errorf("header with byte %d flipped accepted", off+3)
		}
	}
}

func TestReadWALState(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, n int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		path string
		want walState
	}{
		{filepath.Join(dir, "missing"), walState{}},
		{write("empty", 0), walState{exists: true}},
		{write("short", 7), walState{exists: true, short: true}},
		{write("full", 4096), walState{exists: true, header: make([]byte, walHeaderSize)}},
	} {
		got, err := readWALState(tc.path)
		if err != nil || !got.equal(tc.want) {
			t.Errorf("%s: got %+v, %v; want %+v", filepath.Base(tc.path), got, err, tc.want)
		}
	}
}

// keepRows is how many recent rows the writer keeps, so the database stays
// small and snapshots stay fast while the WAL still churns.
const keepRows = 50

// checkClone opens a clone and requires it to be one committed state: commit
// n inserts row n, deletes row n-keepRows and sets meta to n, so the rows are
// exactly the last min(n, keepRows) ids.
func checkClone(t *testing.T, clone string) error {
	c, err := sqlcipher.Open(clone, sqlcipher.OpenOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer c.Close()
	var check string
	var rows, top, n int64
	if _, err := c.QueryRow("PRAGMA quick_check", nil, func(s *sqlcipher.Stmt) error {
		check = s.ColumnText(0)
		return nil
	}); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("quick_check: %s", check)
	}
	if _, err := c.QueryRow("SELECT (SELECT count(*) FROM msg), (SELECT coalesce(max(id), 0) FROM msg), (SELECT n FROM meta)", nil, func(s *sqlcipher.Stmt) error {
		rows, top, n = s.ColumnInt64(0), s.ColumnInt64(1), s.ColumnInt64(2)
		return nil
	}); err != nil {
		return err
	}
	if top != n || rows != min(n, keepRows) {
		return fmt.Errorf("clone has %d rows up to id %d but committed counter %d", rows, top, n)
	}
	return nil
}

// TestCloneUnderConcurrentWriter snapshots a database while a writer commits
// and checkpoints as aggressively as it can, restarting and truncating the
// WAL many times per second. Every snapshot that validates must be a single
// committed state.
func TestCloneUnderConcurrentWriter(t *testing.T) {
	if !canClone {
		t.Skip("copy-on-write clones unsupported on this platform")
	}
	live, w := newWALDB(t)
	// Real clones take microseconds; a millisecond gap makes WAL restarts
	// land between the two clones often enough to exercise validation.
	var attempts atomic.Int64
	testHookBetweenClones = func() { attempts.Add(1); time.Sleep(time.Millisecond) }
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var commits atomic.Int64
	// Registered after newWALDB, so it runs first: the writer stops before
	// its connection closes, also when the test fails.
	var once sync.Once
	halt := func() { once.Do(func() { close(stop); wg.Wait() }) }
	t.Cleanup(func() { halt(); testHookBetweenClones = nil })
	wg.Add(1)
	go func() {
		defer wg.Done()
		pad := strings.Repeat("x", 3000) // about one page per row
		for i := int64(1); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := w.Exec(fmt.Sprintf("BEGIN; INSERT INTO msg(id, body) VALUES (%d, '%s'); DELETE FROM msg WHERE id=%d; UPDATE meta SET n=%d; COMMIT", i, pad, i-keepRows, i)); err != nil {
				t.Error(err)
				return
			}
			commits.Add(1)
			mode := "RESTART"
			if i%80 == 0 {
				mode = "TRUNCATE"
			}
			if i%40 == 0 {
				if err := w.Exec("PRAGMA wal_checkpoint(" + mode + ")"); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()

	dir := t.TempDir()
	var ok, gaveUp int
	deadline := time.Now().Add(3 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		target := filepath.Join(dir, fmt.Sprint(i), "live.db")
		clone, err := cloneDatabase(live, target, "live.db")
		if err != nil {
			if !strings.Contains(err.Error(), "Cannot take a consistent snapshot") {
				t.Fatal(err)
			}
			gaveUp++
			continue
		}
		if err := checkClone(t, clone); err != nil {
			t.Fatalf("snapshot %d: %v", i, err)
		}
		ok++
		os.RemoveAll(filepath.Dir(target))
	}
	halt()
	// Every attempt beyond one per outcome was a rejected, retried clone.
	retries := attempts.Load() - int64(ok) - int64(gaveUp)
	t.Logf("%d consistent snapshots, %d retried clones, %d gave up, %d writer commits", ok, retries, gaveUp, commits.Load())
	if ok == 0 || retries == 0 {
		t.Fatalf("no coverage: %d snapshots, %d retried clones", ok, retries)
	}
}

func TestSweepSnapshotDirs(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now()
	old := now.Add(-2 * staleSnapshotAge)
	mk := func(name string, lock bool, mtime time.Time) string {
		dir := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Join(dir, "message"), 0o700); err != nil {
			t.Fatal(err)
		}
		if lock {
			if err := os.WriteFile(filepath.Join(dir, snapshotLock), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(dir, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	abandoned := mk(snapshotPrefix+"abandoned", true, old)
	legacy := mk(snapshotPrefix+"legacy", false, old)
	young := mk(snapshotPrefix+"young", false, now)
	running := mk(snapshotPrefix+"running", true, old)
	other := mk("unrelated-old", false, old)

	held, err := os.Open(filepath.Join(running, snapshotLock))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	sweepSnapshotDirs(tmp, now)
	for dir, want := range map[string]bool{abandoned: false, legacy: false, young: true, running: true, other: true} {
		_, err := os.Stat(dir)
		if got := err == nil; got != want {
			t.Errorf("%s exists = %v, want %v", filepath.Base(dir), got, want)
		}
	}
}

// TestLiveURI opens a live database the way platforms without clones do: the
// URI must survive characters SQLite's URI parser treats specially, and a
// readonly_shm connection must still see rows committed only to the WAL.
func TestLiveURI(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a b?#%中")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "live.db")
	w := openRW(t, path)
	exec(t, w, "PRAGMA journal_mode=WAL")
	exec(t, w, "PRAGMA wal_autocheckpoint=0")
	exec(t, w, "CREATE TABLE meta(n INTEGER)")
	exec(t, w, "INSERT INTO meta VALUES (42)")

	r, err := sqlcipher.Open(liveURI(path), sqlcipher.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var n int64
	if _, err := r.QueryRow("SELECT n FROM meta", nil, func(s *sqlcipher.Stmt) error {
		n = s.ColumnInt64(0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != 42 {
		t.Fatalf("read %d from the WAL-only row, want 42", n)
	}
}
