//go:build darwin

package capture

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/xiaotianxt/tg/internal/keys"
)

// captureDTraceScriptFmt installs a dtrace pid-provider probe on the system
// PBKDF2 routine and, on the first call whose shape matches the database key
// derivation (algorithm 2, 32-byte password, 16-byte salt, PRF 5, 256000
// rounds), copies the 32-byte password out of the target's memory, prints it as
// a tracemem hex dump between sentinel lines, and exits. dtrace reads the
// argument in-kernel and lets the process keep running, so unlike a debugger
// breakpoint it never stops the client on each call. The predicate uses
// dtrace's ABI-abstracted argN, so it covers both arm64 and x86_64.
//
// The tick clause makes dtrace exit on its own after the timeout, so a run that
// never sees a matching call ends by closing its own output instead of relying
// on the parent to kill a process whose pipe a grandchild still holds open. The
// %d is the self-timeout in seconds.
const captureDTraceScriptFmt = `#pragma D option quiet
pid$target:libcommonCrypto:CCKeyDerivationPBKDF:entry
/arg0 == 2 && arg2 == 32 && arg4 == 16 && arg5 == 5 && arg6 == 256000/
{
	printf("TGCAP_BEGIN\n");
	tracemem(copyin(arg1, 32), 32);
	printf("TGCAP_END\n");
	exit(0);
}
tick-%dsec
{
	exit(1);
}
`

// findDTrace locates the dtrace binary, preferring one on PATH and falling
// back to the stock macOS install path.
func findDTrace() (string, error) {
	if p, err := exec.LookPath("dtrace"); err == nil {
		return p, nil
	}
	const stockPath = "/usr/sbin/dtrace"
	if info, err := os.Stat(stockPath); err == nil && !info.IsDir() {
		return stockPath, nil
	}
	return "", fmt.Errorf(
		"dtrace is required for key capture; it ships with macOS at /usr/sbin/dtrace")
}

// dtraceCapture writes the capture script, runs dtrace under sudo against the
// target pid, and parses the account key material out of its tracemem dump.
//
// The parsed bytes are a secret: they only ever flow into the [32]byte handed
// to keys.MaterialFromBytes, and never into logs or error messages. Any
// intermediate copies are zeroed with clear.
func dtraceCapture(ctx context.Context, pid int, dtracePath, workDir string, timeout int) (*keys.Material, error) {
	tickSecs := timeout
	if tickSecs < 1 {
		tickSecs = 1
	}
	scriptPath := filepath.Join(workDir, "capture.d")
	if err := writePrivateNewFile(scriptPath, []byte(fmt.Sprintf(captureDTraceScriptFmt, tickSecs))); err != nil {
		return nil, err
	}

	cmd := exec.Command("sudo", "-n", dtracePath,
		"-q",
		"-s", scriptPath,
		"-p", strconv.Itoa(pid),
	)
	cmd.Dir = workDir
	// Run the child in its own process group so a timeout/cancel can tear down
	// the whole group; dtrace is a grandchild (under sudo) that would otherwise
	// survive and keep the stdout pipe open, hanging cmd.Wait.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("Failed to run dtrace key capture: %w", err)
	}
	status, waitErr := waitWithTimeout(ctx, cmd, timeout+10)

	raw, parseErr := parseTracememBlock(stdout.String(), capturedMaterialLen)
	if parseErr == nil && len(raw) == capturedMaterialLen {
		var b [capturedMaterialLen]byte
		copy(b[:], raw)
		clear(raw)
		return keys.MaterialFromBytes(b), nil
	}
	clear(raw)

	if waitErr != nil {
		message := fmt.Sprintf("dtrace key capture %s.%s%s",
			waitErr,
			labeledOutput("dtrace output", stdout.String()),
			labeledOutput("dtrace error output", stderr.String()))
		return nil, fmt.Errorf("%s", withDTraceRecoveryHint(message, stderr.String()))
	}
	message := fmt.Sprintf("dtrace key capture exited with %d but produced no usable key material.%s%s",
		status.ExitCode(),
		labeledOutput("dtrace output", stdout.String()),
		labeledOutput("dtrace error output", stderr.String()))
	return nil, fmt.Errorf("%s", withDTraceRecoveryHint(message, stderr.String()))
}

// withDTraceRecoveryHint appends an actionable recovery hint when dtrace's
// error output points at the usual privilege or restricted-process failures.
func withDTraceRecoveryHint(message, stderr string) string {
	lower := strings.ToLower(stderr)
	if !strings.Contains(lower, "permission") &&
		!strings.Contains(lower, "not permitted") &&
		!strings.Contains(lower, "dtrace: failed") &&
		!strings.Contains(lower, "dtrace requires additional privileges") &&
		!strings.Contains(lower, "invalid probe specifier") {
		return message
	}
	return message + "\n\ndtrace key capture needs root (run under sudo) and the target app must be " +
		"ad-hoc re-signed so it is not treated as a restricted or hardened process. On a machine with " +
		"SIP enabled, re-sign the app before retrying, for example:\n\n  " +
		"sudo codesign --force --deep --sign - /Applications/<App>.app"
}

// parseTracememBlock extracts want bytes from a dtrace tracemem hex dump that
// is delimited by lines containing exactly TGCAP_BEGIN and TGCAP_END.
//
// Each data line has the form "<offset>:  <hex pairs>  <ascii gutter>". Per
// line we take the text after the first ':', split it on whitespace, and
// greedily collect the leading run of two-hex-digit tokens, stopping at the
// first non-hex-pair token (the ascii gutter) and capping at 16 bytes per
// line. Bytes are concatenated across data lines until want are collected; any
// extra trailing bytes are ignored. Lines without a ':' (such as the column
// header) are skipped.
func parseTracememBlock(stdout string, want int) ([]byte, error) {
	lines := strings.Split(stdout, "\n")

	begin := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "TGCAP_BEGIN" {
			begin = i
			break
		}
	}
	if begin < 0 {
		return nil, fmt.Errorf("dtrace output missing TGCAP_BEGIN sentinel")
	}

	end := -1
	for i := begin + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "TGCAP_END" {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("dtrace output missing TGCAP_END sentinel")
	}

	out := make([]byte, 0, want)
	for i := begin + 1; i < end && len(out) < want; i++ {
		line := lines[i]
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			// Column header or decorative line: no offset marker.
			continue
		}
		fields := strings.Fields(line[colon+1:])
		taken := 0
		for _, tok := range fields {
			if taken >= 16 {
				break
			}
			if !isHexPair(tok) {
				// First non-hex-pair token marks the start of the ascii gutter.
				break
			}
			v, err := strconv.ParseUint(tok, 16, 8)
			if err != nil {
				return nil, fmt.Errorf("dtrace output has malformed hex on data line %d", i-begin)
			}
			out = append(out, byte(v))
			taken++
			if len(out) >= want {
				break
			}
		}
	}

	if len(out) < want {
		clear(out)
		return nil, fmt.Errorf("dtrace output yielded %d bytes, expected %d", len(out), want)
	}
	return out[:want], nil
}

// isHexPair reports whether tok is exactly two hexadecimal digits.
func isHexPair(tok string) bool {
	if len(tok) != 2 {
		return false
	}
	return isHexDigit(tok[0]) && isHexDigit(tok[1])
}

func isHexDigit(c byte) bool {
	switch {
	case c >= '0' && c <= '9':
		return true
	case c >= 'a' && c <= 'f':
		return true
	case c >= 'A' && c <= 'F':
		return true
	default:
		return false
	}
}
