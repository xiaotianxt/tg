//go:build darwin

package capture

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBundlePathFromExecutable(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"/Applications/X.app/Contents/MacOS/X", "/Applications/X.app", false},
		{"/Users/a/Apps/My App.app/Contents/MacOS/My App", "/Users/a/Apps/My App.app", false},
		{"/Applications/X.app", "/Applications/X.app", false},
		{"/usr/bin/true", "", true},
		{"", "", true},
	}
	for _, c := range cases {
		got, err := bundlePathFromExecutable(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("bundlePathFromExecutable(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("bundlePathFromExecutable(%q) unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("bundlePathFromExecutable(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSignatureIsAdHoc(t *testing.T) {
	adhoc := "Executable=/Applications/X.app/Contents/MacOS/X\nIdentifier=X\nSignature=adhoc\nInfo.plist=not bound\n"
	if !signatureIsAdHoc(adhoc) {
		t.Error("expected ad-hoc signature to be detected")
	}
	developer := "Executable=/Applications/X.app/Contents/MacOS/X\nAuthority=Developer ID Application: Example\nflags=0x10000(runtime)\n"
	if signatureIsAdHoc(developer) {
		t.Error("Developer-ID signature must not be reported as ad-hoc")
	}
	if signatureIsAdHoc("code object is not signed at all\n") {
		t.Error("unsigned bundle must not be reported as ad-hoc")
	}
}

func TestFirstExistingAppBundle(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "Real.app")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "Gone.app")

	// A non-existent bundle listed first is skipped in favor of the real one.
	out := missing + "\n" + existing + "\n"
	if got := firstExistingAppBundle(out); got != existing {
		t.Errorf("firstExistingAppBundle = %q, want %q", got, existing)
	}

	// A non-.app line and blank lines are ignored.
	out = "\n/not/an/app\n" + existing + "\n"
	if got := firstExistingAppBundle(out); got != existing {
		t.Errorf("firstExistingAppBundle ignoring noise = %q, want %q", got, existing)
	}

	// Nothing existing yields the empty string.
	if got := firstExistingAppBundle(missing + "\n"); got != "" {
		t.Errorf("firstExistingAppBundle with no match = %q, want empty", got)
	}
}
