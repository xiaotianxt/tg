//go:build darwin

package capture

import (
	"bytes"
	"strings"
	"testing"
)

// The key material arrives on dtrace stdout as a tracemem dump. If a capture
// fires but parsing later fails, the error branch echoes stdout, so the dump
// must be redacted first or the key leaks into an error string.
func TestRedactCaptureBlockStripsKeyHex(t *testing.T) {
	keyHex := "4d41544348deadbeefcafebabe00112233445566778899aabbccddeeff001122"
	block := "dtrace: description matched\n" +
		"TGCAP_BEGIN\n" +
		"             0  1  2  3  4  5  6  7  8  9  a  b  c  d  e  f  0123456789abcdef\n" +
		"         0: 4d 41 54 43 48 de ad be ef ca fe ba be 00 11 22 33  MATCH...........\n" +
		"        10: 44 55 66 77 88 99 aa bb cc dd ee ff 00 11 22  ...............\n" +
		"TGCAP_END\n" +
		"trailing diagnostic\n"

	got := redactCaptureBlock(block)
	// None of the individual hex bytes may survive.
	for _, b := range []string{"4d 41 54 43 48", "de ad be ef", "cc dd ee ff"} {
		if strings.Contains(got, b) {
			t.Fatalf("redacted output still contains key hex %q:\n%s", b, got)
		}
	}
	if strings.Contains(strings.ToLower(got), keyHex) {
		t.Fatalf("redacted output still contains the key hex string")
	}
	if !strings.Contains(got, "[redacted captured material]") {
		t.Fatalf("expected a redaction marker, got:\n%s", got)
	}
	// Surrounding diagnostics (outside the block) are preserved.
	if !strings.Contains(got, "dtrace: description matched") || !strings.Contains(got, "trailing diagnostic") {
		t.Fatalf("redaction dropped non-secret diagnostics:\n%s", got)
	}
}

func TestRedactCaptureBlockTruncatedBlock(t *testing.T) {
	// A begin marker with no end (truncated output) must redact to end of string.
	got := redactCaptureBlock("TGCAP_BEGIN\n         0: 4d 41 54 43 48 de ad be ef\n")
	if strings.Contains(got, "4d 41 54") {
		t.Fatalf("truncated block leaked key hex: %s", got)
	}
}

func TestRedactCaptureBlockNoBlockUnchanged(t *testing.T) {
	in := "dtrace: failed to compile\nsome other error\n"
	if got := redactCaptureBlock(in); got != in {
		t.Fatalf("non-capture output must pass through unchanged, got: %s", got)
	}
}

func TestParseTracememBlock(t *testing.T) {
	// A valid 32-byte dump split across two 16-byte data lines, with a column
	// header and an ascii gutter whose characters can look like hex pairs.
	valid32 := "noise before\n" +
		"TGCAP_BEGIN\n" +
		"             0  1  2  3  4  5  6  7  8  9  a  b  c  d  e  f  0123456789abcdef\n" +
		"         0: 00 01 02 03 04 05 06 07 08 09 0a 0b 0c 0d 0e 0f  ................\n" +
		"        10: 10 11 12 13 14 15 16 17 18 19 1a 1b 1c 1d 1e 1f  ab cd ef gutter\n" +
		"TGCAP_END\n" +
		"noise after\n"

	want32 := make([]byte, 32)
	for i := range want32 {
		want32[i] = byte(i)
	}

	tests := []struct {
		name    string
		stdout  string
		want    int
		wantErr bool
		expect  []byte
	}{
		{
			name:   "valid 32-byte block",
			stdout: valid32,
			want:   32,
			expect: want32,
		},
		{
			name: "fewer than N bytes errors",
			stdout: "TGCAP_BEGIN\n" +
				"         0: 00 01 02 03 04 05 06 07\n" +
				"TGCAP_END\n",
			want:    32,
			wantErr: true,
		},
		{
			name: "more than N bytes takes first N",
			stdout: "TGCAP_BEGIN\n" +
				"         0: 00 01 02 03 04 05 06 07 08 09 0a 0b 0c 0d 0e 0f  ................\n" +
				"        10: 10 11 12 13 14 15 16 17 18 19 1a 1b 1c 1d 1e 1f  ................\n" +
				"        20: 20 21 22 23 24 25 26 27 28 29 2a 2b 2c 2d 2e 2f  ................\n" +
				"TGCAP_END\n",
			want:   32,
			expect: want32,
		},
		{
			name: "missing begin sentinel errors",
			stdout: "         0: 00 01 02 03\n" +
				"TGCAP_END\n",
			want:    4,
			wantErr: true,
		},
		{
			name: "missing end sentinel errors",
			stdout: "TGCAP_BEGIN\n" +
				"         0: 00 01 02 03\n",
			want:    4,
			wantErr: true,
		},
		{
			name: "garbage lines interleaved are skipped",
			stdout: "TGCAP_BEGIN\n" +
				"dtrace: description matched\n" +
				"             0  1  2  3  header line no colon\n" +
				"         0: 00 01 02 03  ....\n" +
				"some chatter without a colon marker\n" +
				"         4: 04 05 06 07  ....\n" +
				"TGCAP_END\n",
			want:   8,
			expect: []byte{0, 1, 2, 3, 4, 5, 6, 7},
		},
		{
			name:    "empty input errors",
			stdout:  "",
			want:    32,
			wantErr: true,
		},
		{
			name: "ascii gutter not counted as bytes",
			stdout: "TGCAP_BEGIN\n" +
				// 16 real hex pairs, then a gutter token "deadbeef" that must stop collection.
				"         0: 00 01 02 03 04 05 06 07 08 09 0a 0b 0c 0d 0e 0f deadbeef\n" +
				"        10: 10 11 12 13 14 15 16 17 18 19 1a 1b 1c 1d 1e 1f ac\n" +
				"TGCAP_END\n",
			want:   32,
			expect: want32,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTracememBlock(tt.stdout, tt.want)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got bytes %x", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != tt.want {
				t.Fatalf("got %d bytes, want %d", len(got), tt.want)
			}
			if !bytes.Equal(got, tt.expect) {
				t.Fatalf("bytes mismatch:\n got %x\nwant %x", got, tt.expect)
			}
		})
	}
}
