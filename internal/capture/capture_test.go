package capture

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseMethodAcceptsLoginAliases(t *testing.T) {
	for _, s := range []string{"", "auto"} {
		if m, err := ParseMethod(s); err != nil || m != MethodAuto {
			t.Fatalf("ParseMethod(%q) = (%v, %v)", s, m, err)
		}
	}
	if m, err := ParseMethod("login"); err != nil || m != MethodLogin {
		t.Fatalf("ParseMethod(\"login\") = (%v, %v)", m, err)
	}
	for _, s := range []string{"lldb-login", "lldb-cold", "gdb-login"} {
		if m, err := ParseMethod(s); err != nil || m != MethodLoginLLDB {
			t.Fatalf("ParseMethod(%q) = (%v, %v)", s, m, err)
		}
	}
	if _, err := ParseMethod("nope"); err == nil {
		t.Fatal("unknown method must error")
	}
}

func TestDefaultTimeoutPerMethod(t *testing.T) {
	if DefaultTimeout(MethodAuto) != 30 {
		t.Fatalf("auto default = %d, want 30", DefaultTimeout(MethodAuto))
	}
	if DefaultTimeout(MethodLogin) != 180 {
		t.Fatalf("login default = %d, want 180", DefaultTimeout(MethodLogin))
	}
}

func TestLoadKeyStoreReportsMalformedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "all_keys.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Deliberate change from the Rust flow, which silently replaced a corrupt
	// keys file: a malformed existing file is reported instead.
	if _, err := loadKeyStore(path); err == nil {
		t.Fatal("malformed existing keys file must be reported")
	}
}

func TestLoadKeyStoreAbsentIsEmpty(t *testing.T) {
	ks, err := loadKeyStore(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || ks == nil {
		t.Fatalf("absent keys = (%v, %v)", ks, err)
	}
	if got := ks.Accounts(); len(got) != 0 {
		t.Fatalf("absent store has accounts: %v", got)
	}
}
