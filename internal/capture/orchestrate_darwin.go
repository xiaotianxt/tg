//go:build darwin

package capture

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/xiaotianxt/tg/internal/dict"
	"github.com/xiaotianxt/tg/internal/env"
)

// The dtrace pid provider can only instrument a process that is already running
// and that macOS allows to be traced, which a hardened (Developer-ID) signature
// forbids. So before attaching, the client bundle must carry an ad-hoc
// signature, and a client that was already running under the old signature must
// be relaunched to pick it up. These helpers perform that preparation so the
// user runs one command instead of re-signing and restarting the app by hand.

// resignRelaunchMode names how prepareClientForCapture left the client. It only
// drives log messages; the caller attaches to pid regardless.
type prepareResult struct {
	pid        int
	relaunched bool
}

// prepareClientForCapture ensures the client bundle is ad-hoc signed and that a
// running, traceable instance exists, relaunching it as the invoking user when a
// fresh signature requires it. It returns the pid to attach to.
func prepareClientForCapture(ctx context.Context, e env.Env) (prepareResult, error) {
	pid, running := currentClientPID()

	appPath, err := appBundlePath(pid)
	if err != nil {
		return prepareResult{}, err
	}

	resigned, err := ensureAdHocSigned(ctx, appPath)
	if err != nil {
		return prepareResult{}, err
	}

	// A running instance started before the re-sign still holds its hardened
	// task, which macOS will not let dtrace attach to. Bounce it so the next
	// launch runs from the re-signed bundle.
	relaunched := false
	if resigned && running {
		if err := quitClientProcess(pid); err != nil {
			return prepareResult{}, err
		}
		running = false
		relaunched = true
	}

	if !running {
		if err := launchClientAsUser(e, dict.BundleID()); err != nil {
			return prepareResult{}, err
		}
		newPID, err := waitForClientPID(ctx, clientLaunchTimeout)
		if err != nil {
			return prepareResult{}, err
		}
		pid = newPID
	}

	return prepareResult{pid: pid, relaunched: relaunched}, nil
}

// clientLaunchTimeout bounds how long we wait for a relaunched client's process
// to appear. The app forks within a moment of `open`; this only guards against
// a launch that never happens.
const clientLaunchTimeout = 30 * time.Second

func currentClientPID() (int, bool) {
	pid, err := clientPID()
	if err != nil {
		return 0, false
	}
	return pid, true
}

// appBundlePath resolves the client's .app bundle. When the client is running
// its executable path is read from the process; otherwise Spotlight locates the
// bundle by its identifier.
func appBundlePath(pid int) (string, error) {
	if pid > 0 {
		out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
		if err == nil {
			if path, perr := bundlePathFromExecutable(strings.TrimSpace(string(out))); perr == nil {
				return path, nil
			}
		}
	}
	out, err := exec.Command("mdfind",
		fmt.Sprintf("kMDItemCFBundleIdentifier == '%s'", dict.BundleID())).Output()
	if err != nil {
		return "", fmt.Errorf("Cannot locate the %s application bundle: %w", dict.AppDisplayName, err)
	}
	if path := firstExistingAppBundle(string(out)); path != "" {
		return path, nil
	}
	return "", fmt.Errorf("Cannot locate the %s application bundle; open it once and retry.", dict.AppDisplayName)
}

// bundlePathFromExecutable turns an in-bundle executable path such as
// ".../X.app/Contents/MacOS/X" into the ".../X.app" bundle root.
func bundlePathFromExecutable(exe string) (string, error) {
	const marker = ".app/"
	if i := strings.LastIndex(exe, marker); i >= 0 {
		return exe[:i+len(".app")], nil
	}
	if strings.HasSuffix(exe, ".app") {
		return exe, nil
	}
	return "", fmt.Errorf("Not an application bundle path: %s", exe)
}

// firstExistingAppBundle returns the first ".app" line from mdfind output that
// exists on disk, preferring one under /Applications.
func firstExistingAppBundle(mdfindOut string) string {
	var fallback string
	for _, line := range strings.Split(mdfindOut, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, ".app") || !dirExists(line) {
			continue
		}
		if strings.HasPrefix(line, "/Applications/") {
			return line
		}
		if fallback == "" {
			fallback = line
		}
	}
	return fallback
}

// ensureAdHocSigned re-signs the bundle ad-hoc when it is not already, returning
// whether a re-sign was performed. Re-signing is idempotent: a bundle already
// carrying an ad-hoc signature is left untouched.
func ensureAdHocSigned(ctx context.Context, appPath string) (bool, error) {
	out, _ := exec.Command("codesign", "-dvvv", appPath).CombinedOutput()
	if signatureIsAdHoc(string(out)) {
		return false, nil
	}
	cmd := exec.CommandContext(ctx, "sudo", "-n", "codesign", "--force", "--deep", "--sign", "-", appPath)
	if combined, err := cmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("Failed to ad-hoc re-sign %s: %w%s", appPath, err,
			labeledOutput("codesign output", string(combined)))
	}
	return true, nil
}

// signatureIsAdHoc reports whether `codesign -dvvv` output describes an ad-hoc
// signature. codesign prints "Signature=adhoc" for a bundle signed with "-".
func signatureIsAdHoc(codesignOutput string) bool {
	for _, line := range strings.Split(codesignOutput, "\n") {
		if strings.TrimSpace(line) == "Signature=adhoc" {
			return true
		}
	}
	return false
}

// quitClientProcess stops the running client so it can be relaunched from the
// re-signed bundle. It sends SIGTERM, waits briefly for a clean exit, then
// escalates to SIGKILL.
func quitClientProcess(pid int) error {
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return nil // process gone
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return fmt.Errorf("Failed to stop %s (pid %d): %w", dict.AppDisplayName, pid, err)
	}
	// Give the kernel a moment to reap it before the caller relaunches.
	for time.Now().Before(deadline.Add(2 * time.Second)) {
		if syscall.Kill(pid, 0) != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// launchClientAsUser starts the client in the invoking user's GUI session.
// Running as root is required for the capture but would launch the GUI app in
// the wrong session, so the launch is handed back to the user via launchctl.
func launchClientAsUser(e env.Env, bundleID string) error {
	uid := strings.TrimSpace(e.Getenv("SUDO_UID"))
	if uid == "" {
		return fmt.Errorf(
			"Cannot relaunch %s automatically (run with sudo so SUDO_UID is set, or open the app yourself and retry).",
			dict.AppDisplayName)
	}
	if _, err := strconv.Atoi(uid); err != nil {
		return fmt.Errorf("Invalid SUDO_UID %q: %w", uid, err)
	}
	cmd := exec.Command("launchctl", "asuser", uid, "open", "-b", bundleID)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("Failed to launch %s: %w%s", dict.AppDisplayName, err,
			labeledOutput("launchctl output", string(out)))
	}
	return nil
}

// waitForClientPID polls until the client's process appears or the timeout
// elapses.
func waitForClientPID(ctx context.Context, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for {
		if pid, ok := currentClientPID(); ok {
			return pid, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("canceled while waiting for %s to start", dict.AppDisplayName)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("%s did not start within %s", dict.AppDisplayName, timeout)
		}
	}
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}
