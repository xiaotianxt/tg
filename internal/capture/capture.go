// Package capture implements the `tg keys` flow: derive database keys from
// cached account key material (auto), or capture that material from the
// running desktop client with a debugger (login) and then derive. The flow
// is an explicit state machine; its platform-specific debugger steps live in
// the OS-tagged files, and all key math lives in internal/keys.
package capture

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xiaotianxt/tg/internal/env"
	"github.com/xiaotianxt/tg/internal/keys"
	"github.com/xiaotianxt/tg/internal/logx"
	"github.com/xiaotianxt/tg/internal/paths"
)

// Method selects how account key material is obtained.
type Method int

const (
	// MethodAuto derives from already-cached account key material.
	MethodAuto Method = iota
	// MethodLogin captures fresh material from the running client during a
	// log-out/log-in, then derives. It uses the platform's non-stopping probe
	// (dtrace on macOS, a kernel uprobe on Linux), which does not freeze the
	// client the way a debugger breakpoint does.
	MethodLogin
	// MethodLoginLLDB is the macOS fallback that captures with LLDB instead of
	// dtrace. It stops the client on every PBKDF2 call, so it is slower for the
	// user; it exists for environments where dtrace cannot instrument the app.
	MethodLoginLLDB
)

func (m Method) String() string {
	switch m {
	case MethodLogin:
		return "login"
	case MethodLoginLLDB:
		return "lldb-login"
	default:
		return "auto"
	}
}

// ParseMethod maps a CLI method name to a Method. "login" uses the platform's
// non-stopping probe; the lldb/gdb aliases select the LLDB fallback the old CLI
// named.
func ParseMethod(s string) (Method, error) {
	switch s {
	case "", "auto":
		return MethodAuto, nil
	case "login":
		return MethodLogin, nil
	case "lldb-login", "lldb-cold", "gdb-login":
		return MethodLoginLLDB, nil
	default:
		return MethodAuto, fmt.Errorf("Unknown key extraction method: %s", s)
	}
}

// DefaultTimeout is the per-method default used when Options.Timeout is 0.
// Auto never waits on a user, so it only bounds derivation; login must give
// the user time to log out and back in.
func DefaultTimeout(m Method) int {
	if m == MethodLogin || m == MethodLoginLLDB {
		return 180
	}
	return 30
}

// loginBackend selects how macOS captures fresh material during a login.
type loginBackend int

const (
	// loginBackendDefault is the platform default: dtrace on macOS, uprobe on
	// Linux.
	loginBackendDefault loginBackend = iota
	// loginBackendLLDB forces the macOS LLDB capture path.
	loginBackendLLDB
)

// Outcome is the terminal state of a run, modeled explicitly instead of as an
// optional path plus flags.
type Outcome int

const (
	// OutcomeComplete means every encrypted database now has a verified key.
	OutcomeComplete Outcome = iota
	// OutcomePartial means keys were written but some databases are still
	// uncovered.
	OutcomePartial
	// OutcomeNoCoverage means the material did not verify against any new
	// database, so nothing was written.
	OutcomeNoCoverage
	// OutcomeNoMaterial means auto found no cached material to derive from.
	OutcomeNoMaterial
	// OutcomeBadMaterial means cached material was present but malformed or
	// captured material did not validate.
	OutcomeBadMaterial
)

func (o Outcome) String() string {
	switch o {
	case OutcomeComplete:
		return "complete"
	case OutcomePartial:
		return "partial"
	case OutcomeNoCoverage:
		return "no-coverage"
	case OutcomeNoMaterial:
		return "no-material"
	case OutcomeBadMaterial:
		return "bad-material"
	default:
		return "unknown"
	}
}

// Options configures a run. Timeout 0 means "the default for the method".
type Options struct {
	Method  Method
	Timeout int
	Jobs    int
	DBDir   string // "" auto-detects under the invoking user's home
	Output  string // all_keys.json path; "" uses env.KeysPath()
}

// Result reports what a run produced. KeysPath is empty when nothing was
// written.
type Result struct {
	Outcome      Outcome
	KeysPath     string
	Databases    []keys.DatabaseOutcome
	DerivedSalts int
}

// Run executes the keys flow. On success it returns a Result whose Outcome is
// Complete or Partial and whose KeysPath names the written file; otherwise it
// returns an error and a Result whose Outcome classifies the failure.
func Run(ctx context.Context, e env.Env, opts Options) (Result, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout(opts.Method)
	}
	keysPath := opts.Output
	if keysPath == "" {
		keysPath = e.KeysPath()
	}
	switch opts.Method {
	case MethodAuto:
		return runAuto(e, opts, keysPath)
	case MethodLogin:
		return runLogin(ctx, e, opts, keysPath, timeout, loginBackendDefault)
	case MethodLoginLLDB:
		return runLogin(ctx, e, opts, keysPath, timeout, loginBackendLLDB)
	default:
		return Result{}, fmt.Errorf("Unknown key extraction method: %d", opts.Method)
	}
}

func runAuto(e env.Env, opts Options, keysPath string) (Result, error) {
	material, present, err := keys.LoadMaterial(materialPath(e))
	if err != nil {
		// Present but malformed: report it and stop. A fresh capture via
		// --method login overwrites it.
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	if !present {
		return Result{Outcome: OutcomeNoMaterial}, fmt.Errorf(
			"没有可用的本地缓存账号材料。请先捕获一次:\n\n  sudo %s login",
			captureCommandHint(e, opts, keysPath))
	}
	defer material.Wipe()

	candidates, err := candidateStorages(e, opts.DBDir)
	if err != nil {
		return Result{Outcome: OutcomeNoCoverage}, err
	}
	dbStorage, ok, err := firstMatchingStorage(candidates, material.Bytes())
	if err != nil {
		return Result{Outcome: OutcomeNoCoverage}, err
	}
	if !ok {
		// Cached material opens none of the local accounts, so a fresh capture
		// is required (the signed-in account changed, or the cache is stale).
		return Result{Outcome: OutcomeNoCoverage}, fmt.Errorf(
			"本地缓存账号材料未匹配任何账号,需要重新捕获一次:\n\n  sudo %s login",
			captureCommandHint(e, opts, keysPath))
	}
	if opts.DBDir == "" && dbStorage != candidates[0] {
		// Cached material belongs to an account that is not the most recently
		// active one, so auto derives for that account, not the signed-in one.
		logx.Warnf("缓存的账号材料对应的不是最近活跃的账号;若要为当前登录账号派生,请运行 sudo tg keys login。")
	}
	store, err := loadKeyStore(keysPath)
	if err != nil {
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	existing, _ := store.Resolve(dbStorage)
	derivation, err := keys.DeriveFromStorage(material.Bytes(), dbStorage, existing, opts.Jobs)
	if err != nil {
		return Result{Outcome: OutcomeNoCoverage}, err
	}
	if derivation.IsComplete() || derivation.Derived() > 0 {
		return writeAndReport("本地缓存账号材料", keysPath, dbStorage, store, derivation)
	}
	if derivation.Total() > 0 {
		logx.Warnf("本地缓存账号材料未覆盖 %d 个数据库,需要重新捕获一次。", len(derivation.Missing()))
	}
	return Result{Outcome: OutcomeNoCoverage, Databases: derivation.Outcomes}, fmt.Errorf(
		"No usable cached account key material. Capture it once with:\n\n  sudo %s login",
		captureCommandHint(e, opts, keysPath))
}

// runLogin captures material with the platform debugger, selects the account it
// opens among the local candidates, then caches the material, derives, and
// merges the account's keys into all_keys.json.
func runLogin(ctx context.Context, e env.Env, opts Options, keysPath string, timeout int, backend loginBackend) (Result, error) {
	// Resolve the candidate accounts before the capture so a bad --db-dir or a
	// machine with no accounts fails fast, before the user spends the login
	// window. One capture serves every account; the matching db_storage is
	// chosen afterwards by validating the material, so a multi-account machine
	// no longer needs --db-dir to target the account just logged into.
	candidates, err := candidateStorages(e, opts.DBDir)
	if err != nil {
		return Result{Outcome: OutcomeNoCoverage}, err
	}
	// Load the keys file before the capture so a corrupt or unreadable one fails
	// now, not after the user has spent the whole login window.
	store, err := loadKeyStore(keysPath)
	if err != nil {
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	logx.Infof("正在等待客户端的账号密钥派生……")
	material, err := loginCapture(ctx, e, "", timeout, backend)
	if err != nil {
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	defer material.Wipe()

	dbStorage, ok, err := firstMatchingStorage(candidates, material.Bytes())
	if err != nil {
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	if !ok {
		return Result{Outcome: OutcomeBadMaterial}, fmt.Errorf(
			"捕获到的账号材料无法匹配任何本地数据库。已尝试的账号目录:\n  %s",
			strings.Join(candidates, "\n  "))
	}

	existing, _ := store.Resolve(dbStorage)
	derivation, err := keys.DeriveFromStorage(material.Bytes(), dbStorage, existing, opts.Jobs)
	if err != nil {
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	if err := keys.StoreMaterial(materialPath(e), material); err != nil {
		return Result{Outcome: OutcomeBadMaterial}, err
	}
	return writeAndReport("本次捕获的账号材料", keysPath, dbStorage, store, derivation)
}

// candidateStorages lists the db_storage directories a capture or derivation
// may target: the single --db-dir when set, otherwise every discovered account
// ordered most-recently-active first. The order only decides which account is
// tried first; key validation decides which one actually matches.
func candidateStorages(e env.Env, dbDir string) ([]string, error) {
	if dbDir != "" {
		if st, err := os.Stat(dbDir); err == nil && st.IsDir() {
			return []string{dbDir}, nil
		}
		return nil, fmt.Errorf("Source database directory does not exist: %s", dbDir)
	}
	if e.UserHome == "" {
		return nil, fmt.Errorf("Cannot find home directory for source discovery")
	}
	dirs := paths.FindDBStorageDirs(e.UserHome)
	if len(dirs) == 0 {
		return nil, fmt.Errorf("Cannot auto-detect the source database directory; use --db-dir")
	}
	return dirs, nil
}

// firstMatchingStorage returns the first candidate whose page 1 the material
// derives a verifying key for, and whether any matched.
func firstMatchingStorage(candidates []string, material *[32]byte) (string, bool, error) {
	for _, root := range candidates {
		valid, err := keys.ValidatesAgainstStorage(material, root)
		if err != nil {
			return "", false, err
		}
		if valid {
			return root, true, nil
		}
	}
	return "", false, nil
}

func writeAndReport(label, keysPath, dbStorage string, store *keys.KeyStore, d keys.Derivation) (Result, error) {
	logDerivation(label, d)
	// Replace only this account's bucket so other signed-in accounts' keys in
	// the same file survive a single-account capture.
	store.Set(dbStorage, d.Keys)
	if err := store.WriteTo(keysPath); err != nil {
		return Result{Outcome: OutcomeNoCoverage, Databases: d.Outcomes}, err
	}
	outcome := OutcomeComplete
	if !d.IsComplete() {
		outcome = OutcomePartial
	}
	return Result{
		Outcome:      outcome,
		KeysPath:     keysPath,
		Databases:    d.Outcomes,
		DerivedSalts: d.DerivedSalts,
	}, nil
}

func logDerivation(label string, d keys.Derivation) {
	logx.Infof("数据库密钥(来自%s):复用 %d,新派生 %d(跨 %d 个新 salt),共 %d。",
		label, d.Reused(), d.Derived(), d.DerivedSalts, d.Total())
	if missing := d.Missing(); len(missing) > 0 {
		logx.Warnf("有 %d 个数据库没有验证通过的密钥。用 debug 日志可查看来源细节。", len(missing))
		logx.Debugf("Databases without a verified key: %v", missing)
	}
}

// loadKeyStore reads all_keys.json for key reuse and merging. Unlike the Rust
// flow, which silently discarded a malformed keys file, a corrupt existing file
// is reported so the user can inspect it before it is replaced. An absent file
// yields an empty store ready to receive this account's keys.
func loadKeyStore(path string) (*keys.KeyStore, error) {
	ks, err := keys.LoadKeyStore(path)
	if err != nil {
		return nil, fmt.Errorf("%w; remove %s and retry", err, path)
	}
	if ks == nil {
		ks = keys.NewKeyStore()
	}
	return ks, nil
}

// materialPath follows the configured state directory rather than a fixed
// ~/.tg, so a custom TG_HOME caches material in the same place as its keys.
func materialPath(e env.Env) string {
	return filepath.Join(e.StateDir, filepath.Base(paths.KeyMaterialPath()))
}

// captureCommandHint is the command that rebuilds keys. It keeps an explicit
// --db-dir but never pins an auto-detected one, so the suggested rerun scans
// every local account instead of locking onto the one that just failed.
func captureCommandHint(_ env.Env, opts Options, keysPath string) string {
	return paths.KeyRecoveryCommand(opts.DBDir, keysPath)
}
