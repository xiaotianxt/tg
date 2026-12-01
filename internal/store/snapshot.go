package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiaotianxt/tg/internal/keys"
	"golang.org/x/sys/unix"
)

// A snapshot is a copy-on-write clone of a live database and its WAL, taken
// without opening the live file in SQLite.
//
// Opening the live file, even read-only, attaches to the client's -shm
// wal-index. When the client does not hold the -shm DMS lock (observed on
// its busiest databases), SQLite treats tg as the first connection, truncates
// the live -shm and rebuilds it under the client's open mapping, and the
// client lost committed messages. So the clone is validated from the file
// bytes alone:
//
//   - A checkpoint copies only committed frames of the current WAL
//     generation into the main file, and frames are overwritten only after a
//     restart, which first rewrites the WAL header with a new salt. So main
//     cloned at T1 and the WAL cloned at T2 replay to one committed state
//     when the WAL header is byte-identical at T1 and T2: every page a
//     checkpoint wrote into main in between, torn or not, is still in the
//     cloned WAL and overrides it.
//   - An invalid WAL header makes SQLite silently read the main file alone,
//     so the cloned header is validated here before any open.
//   - An empty or missing WAL carries no generation, so a write, checkpoint
//     and truncate within the window would look unchanged; the main file's
//     size and mtime must then be unchanged instead.
//
// A mismatch means the client restarted its WAL during the clone; the clone
// is retried, and never replaced by reading the live file.

// snapshotAttempts bounds clone retries; each attempt takes a few ms, and a
// WAL restart within that window is rare.
const snapshotAttempts = 3

// walHeaderSize is the SQLite WAL file header length.
const walHeaderSize = 32

const (
	walMagic   = 0x377f0682 // low bit set: checksums use big-endian words
	walVersion = 3007000
)

// walState is the WAL as seen at one instant.
type walState struct {
	exists bool
	header []byte // the first walHeaderSize bytes; nil for an empty file
	short  bool   // 1..walHeaderSize-1 bytes: a header write in progress
}

func readWALState(path string) (walState, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return walState{}, nil
	}
	if err != nil {
		return walState{}, err
	}
	defer f.Close()
	buf := make([]byte, walHeaderSize)
	n, err := io.ReadFull(f, buf)
	switch {
	case err == nil:
		return walState{exists: true, header: buf}, nil
	case n == 0 && errors.Is(err, io.EOF):
		return walState{exists: true}, nil
	case errors.Is(err, io.ErrUnexpectedEOF):
		return walState{exists: true, short: true}, nil
	}
	return walState{}, err
}

func (w walState) equal(o walState) bool {
	return w.exists == o.exists && w.short == o.short && bytes.Equal(w.header, o.header)
}

// validWALHeader reports whether h is a header SQLite will replay frames
// under, rather than ignoring the WAL.
func validWALHeader(h []byte) bool {
	magic := binary.BigEndian.Uint32(h[0:])
	if magic&^1 != walMagic ||
		binary.BigEndian.Uint32(h[4:]) != walVersion ||
		binary.BigEndian.Uint32(h[8:]) != keys.PageSize {
		return false
	}
	word := binary.LittleEndian.Uint32
	if magic&1 == 1 {
		word = binary.BigEndian.Uint32
	}
	var s0, s1 uint32
	for i := 0; i < 24; i += 8 {
		s0 += word(h[i:]) + s1
		s1 += word(h[i+4:]) + s0
	}
	return s0 == binary.BigEndian.Uint32(h[24:]) && s1 == binary.BigEndian.Uint32(h[28:])
}

// mainState is the part of the main file's metadata a write changes.
type mainState struct {
	size  int64
	mtime time.Time
}

func statMain(path string) (mainState, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return mainState{}, err
	}
	return mainState{size: st.Size(), mtime: st.ModTime()}, nil
}

// cloneDatabase clones live and its WAL to target. It returns "" when the
// filesystem cannot clone; a full copy is not a substitute, as it is slow
// enough for the client to restart its WAL mid-copy and writes the whole
// database on every command.
func cloneDatabase(live, target, rel string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", fmt.Errorf("Cannot create a snapshot directory for %s: %w", rel, err)
	}
	for range snapshotAttempts {
		ok, err := cloneOnce(live, target)
		if errors.Is(err, errCloneUnsupported) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("Cannot snapshot %s: %w", rel, err)
		}
		if ok {
			return target, nil
		}
		if err := removeClone(target); err != nil {
			return "", fmt.Errorf("Cannot snapshot %s: %w", rel, err)
		}
	}
	return "", fmt.Errorf("Cannot take a consistent snapshot of %s: the client rewrote it during %d attempts; retry the command", rel, snapshotAttempts)
}

// cloneOnce clones main then WAL and reports whether the pair is consistent.
func cloneOnce(live, target string) (bool, error) {
	before, err := statMain(live)
	if err != nil {
		return false, err
	}
	// A rollback journal means a non-WAL write is in progress, and an
	// unlocked clone of main can be torn.
	if st, err := os.Lstat(live + "-journal"); err == nil && st.Size() > 0 {
		return false, nil
	}
	w0, err := readWALState(live + "-wal")
	if err != nil {
		return false, err
	}
	if w0.short {
		return false, nil
	}
	if err := cloneFile(live, target); err != nil {
		return false, err
	}
	if testHookBetweenClones != nil {
		testHookBetweenClones()
	}
	if err := cloneFile(live+"-wal", target+"-wal"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	w1, err := readWALState(target + "-wal")
	if err != nil {
		return false, err
	}
	if !w0.equal(w1) {
		return false, nil
	}
	if w1.header != nil {
		return validWALHeader(w1.header), nil
	}
	after, err := statMain(live)
	if err != nil {
		return false, err
	}
	return before == after, nil
}

// testHookBetweenClones, when set by a test, runs between the main and WAL
// clones to widen the window a concurrent WAL restart can fall into.
var testHookBetweenClones func()

func removeClone(target string) error {
	for _, p := range []string{target, target + "-wal", target + "-shm"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

const (
	snapshotPrefix = "tg-snapshot-"
	snapshotLock   = ".lock"
	// staleSnapshotAge is how old an unlocked snapshot directory must be
	// before another command removes it; younger ones may still be taking
	// their lock.
	staleSnapshotAge = 10 * time.Minute
)

// createSnapshotDir makes this command's snapshot directory and holds an
// exclusive flock on its lock file until releaseSnapshotDir, so other
// commands can tell a live directory from one a killed command left behind.
// It first removes such leftovers.
func createSnapshotDir() (string, *os.File, error) {
	sweepSnapshotDirs(os.TempDir(), time.Now())
	dir, err := os.MkdirTemp("", snapshotPrefix)
	if err != nil {
		return "", nil, fmt.Errorf("Cannot create a snapshot directory: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, snapshotLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err != nil {
			lock.Close()
		}
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, fmt.Errorf("Cannot lock the snapshot directory: %w", err)
	}
	return dir, lock, nil
}

// sweepSnapshotDirs removes snapshot directories under tmp older than
// staleSnapshotAge whose lock no process holds, including those of versions
// without a lock file. Clones hold old copies of the client's blocks, so a
// leftover grows on disk as the live files change. Sweeping is best effort:
// a directory it cannot inspect or remove is left for a later command.
func sweepSnapshotDirs(tmp string, now time.Time) {
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), snapshotPrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < staleSnapshotAge {
			continue
		}
		dir := filepath.Join(tmp, e.Name())
		lock, err := os.Open(filepath.Join(dir, snapshotLock))
		if err == nil {
			held := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil
			if held {
				lock.Close()
				continue
			}
			os.RemoveAll(dir)
			lock.Close()
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			os.RemoveAll(dir)
		}
	}
}
