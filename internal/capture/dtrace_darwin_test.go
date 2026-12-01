//go:build darwin

package capture

import (
	"bytes"
	"testing"
)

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
