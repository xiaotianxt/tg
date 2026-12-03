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
	"time"

	"github.com/xiaotianxt/tg/internal/dict"
	"github.com/xiaotianxt/tg/internal/env"
	"github.com/xiaotianxt/tg/internal/keys"
	"github.com/xiaotianxt/tg/internal/logx"
)

// loginCapture (macOS) authenticates sudo, then reads the account key material
// out of the client's PBKDF2 call during a re-login. The default dtrace backend
// orchestrates its own setup (ad-hoc re-sign plus, when needed, relaunching the
// client as the user) via prepareClientForCapture and reads the argument
// in-kernel without stopping the client. loginBackendLLDB selects the slower
// fallback that keeps the manual setup contract and stops the process on every
// PBKDF2 call.
func loginCapture(ctx context.Context, e env.Env, _ string, timeout int, backend loginBackend) (*keys.Material, error) {
	if err := validateSudoCredentials(ctx, timeout); err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp(e.TempDir, "tg-capture-")
	if err != nil {
		return nil, fmt.Errorf("Cannot create capture directory: %w", err)
	}
	defer os.RemoveAll(workDir)

	// The LLDB fallback keeps the manual contract: it attaches to a client the
	// user has already re-signed and relaunched. Its own error hints cover the
	// setup, and it exists precisely for environments where the dtrace path (and
	// its automation) does not work.
	if backend == loginBackendLLDB {
		pid, err := clientPID()
		if err != nil {
			return nil, fmt.Errorf("Cannot find desktop process: %w", err)
		}
		lldbPath, err := findLLDB()
		if err != nil {
			return nil, err
		}
		return lldbCapture(ctx, captureRequest{
			pid:      pid,
			lldbPath: lldbPath,
			workDir:  workDir,
			timeout:  timeout,
		})
	}

	dtracePath, err := findDTrace()
	if err != nil {
		return nil, err
	}
	// Re-sign the bundle and bring up a traceable instance for the user, so the
	// only thing left for them is the log-out/log-in that triggers the key
	// derivation.
	prep, err := prepareClientForCapture(ctx, e)
	if err != nil {
		return nil, err
	}
	if prep.relaunched {
		logx.Infof("已重新签名并重启%s,以便追踪其登录。", dict.AppLocalizedName)
	}
	logx.Infof("现在请在%s里退出登录,再重新登录一次(右下角「设置」->「退出登录」,然后重新登录)。请在 %d 秒内完成。", dict.AppLocalizedName, timeout)
	return dtraceCapture(ctx, prep.pid, dtracePath, workDir, timeout)
}

func clientPID() (int, error) {
	out, err := exec.Command("pgrep", "-x", dict.DesktopAppProcess()).Output()
	if err != nil {
		return 0, fmt.Errorf("%s is not running.", dict.AppDisplayName)
	}
	line := strings.TrimSpace(firstLine(string(out)))
	pid, err := strconv.Atoi(line)
	if err != nil {
		return 0, fmt.Errorf("Invalid PID: %w", err)
	}
	return pid, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// validateSudoCredentials runs `sudo -v`, reading the password prompt from
// /dev/tty so it works even when stdin is not a terminal.
func validateSudoCredentials(ctx context.Context, timeout int) error {
	cmd := exec.Command("sudo", "-v")
	cmd.Stdout = nil
	if tty, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0); err == nil {
		cmd.Stdin = tty
		defer tty.Close()
	} else {
		cmd.Stdin = os.Stdin
	}
	if tty, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0); err == nil {
		cmd.Stderr = tty
		defer tty.Close()
	} else {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Failed to request sudo authentication: %w", err)
	}
	status, err := waitWithTimeout(ctx, cmd, timeout)
	if err != nil {
		return fmt.Errorf("sudo authentication %s", err)
	}
	if !status.Success() {
		return fmt.Errorf("sudo authentication failed with exit code %d.", status.ExitCode())
	}
	return nil
}

func findLLDB() (string, error) {
	out, err := exec.Command("xcrun", "--find", "lldb").Output()
	if err == nil {
		if p := strings.TrimSpace(string(out)); p != "" {
			return p, nil
		}
	}
	detail := ""
	if ee, ok := err.(*exec.ExitError); ok {
		if s := strings.TrimSpace(string(ee.Stderr)); s != "" {
			detail = " xcrun said: " + s
		}
	}
	return "", fmt.Errorf(
		"lldb is required for `keys lldb-login`; install Apple Command Line Tools with `xcode-select --install`.%s", detail)
}

type captureRequest struct {
	pid      int
	lldbPath string
	workDir  string
	timeout  int
}

func lldbCapture(ctx context.Context, req captureRequest) (*keys.Material, error) {
	scriptPath := filepath.Join(req.workDir, "capture_account_material.py")
	candidatePath := filepath.Join(req.workDir, "captured_material.bin")
	logPath := filepath.Join(req.workDir, "capture.log")
	if err := writePrivateNewFile(scriptPath, []byte(lldbCaptureScript)); err != nil {
		return nil, err
	}
	if err := writePrivateNewFile(candidatePath, nil); err != nil {
		return nil, err
	}

	cmd := exec.Command("sudo", "-n", "env", "TERM=dumb",
		"TG_LLDB_CAPTURE_OUTPUT="+candidatePath,
		"TG_LLDB_CAPTURE_LOG="+logPath,
		req.lldbPath,
		"-b",
		"-o", "command script import "+scriptPath,
		"-o", fmt.Sprintf("process attach --pid %d", req.pid),
		"-o", "capture_tg_account_material",
		"-o", "process continue",
	)
	cmd.Dir = req.workDir
	// Own process group so a timeout/cancel can kill lldb's debugserver
	// grandchild too (see killProcess).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("Failed to run lldb account material capture: %w", err)
	}
	status, waitErr := waitWithTimeout(ctx, cmd, req.timeout+10)

	if material, err := readCapturedMaterial(candidatePath); err == nil {
		return material, nil
	}

	if waitErr != nil {
		return nil, fmt.Errorf("lldb account material capture %s.%s", waitErr, captureLogSummary(logPath))
	}
	message := fmt.Sprintf("lldb account material capture exited with %d.%s%s%s",
		status.ExitCode(),
		labeledOutput("lldb output", stdout.String()),
		labeledOutput("lldb error output", stderr.String()),
		captureLogSummary(logPath))
	return nil, fmt.Errorf("%s", withAttachRecoveryHint(message, stderr.String()))
}

func labeledOutput(label, output string) string {
	if strings.TrimSpace(output) == "" {
		return ""
	}
	return "\n" + label + ":\n" + strings.TrimRight(output, "\n")
}

func withAttachRecoveryHint(message, errorOutput string) string {
	lower := strings.ToLower(errorOutput)
	if !strings.Contains(lower, "not allowed to attach") &&
		!strings.Contains(lower, "attach failed") &&
		!strings.Contains(lower, "task_for_pid") {
		return message
	}
	return message + "\n\nmacOS denied the lldb/debugserver attach. Enable Developer Tools access for " +
		"this terminal, restart the terminal, and retry. You can initialize the system setting " +
		"with:\n\n  sudo DevToolsSecurity -enable\n\nThen rerun:\n\n  " +
		"sudo tg keys lldb-login"
}

// waitWithTimeout waits for cmd, killing it and returning an error when the
// timeout elapses or ctx is canceled first.
func waitWithTimeout(ctx context.Context, cmd *exec.Cmd, timeoutSecs int) (processStatus, error) {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var timer <-chan time.Time
	if timeoutSecs > 0 {
		t := time.NewTimer(time.Duration(timeoutSecs) * time.Second)
		defer t.Stop()
		timer = t.C
	}
	select {
	case err := <-done:
		return statusFromWait(cmd, err), nil
	case <-timer:
		killProcess(cmd)
		<-done
		return processStatus{}, fmt.Errorf("timed out after %d seconds.", timeoutSecs)
	case <-ctx.Done():
		killProcess(cmd)
		<-done
		return processStatus{}, fmt.Errorf("was canceled.")
	}
}

func killProcess(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// The debugger/tracer runs under sudo and spawns a grandchild (lldb's
	// debugserver, or dtrace) that inherits the stdout pipe. Killing only the
	// direct child leaves the grandchild holding the pipe open, so cmd.Wait
	// never returns. When the child was started with Setpgid, signal the whole
	// process group so the grandchild is torn down too.
	if pgid, err := syscall.Getpgid(cmd.Process.Pid); err == nil && pgid == cmd.Process.Pid {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	_ = cmd.Process.Kill()
}

type processStatus struct {
	code int
	ok   bool
}

func (p processStatus) Success() bool { return p.ok }
func (p processStatus) ExitCode() int { return p.code }

func statusFromWait(cmd *exec.Cmd, err error) processStatus {
	if err == nil {
		return processStatus{code: 0, ok: true}
	}
	if cmd.ProcessState != nil {
		return processStatus{code: cmd.ProcessState.ExitCode(), ok: cmd.ProcessState.Success()}
	}
	return processStatus{code: -1, ok: false}
}

func captureLogSummary(path string) string {
	installed, ignored, captured := summarizeCaptureLog(path)
	return fmt.Sprintf("\nlldb summary: locations=%d, ignored_hits=%d, captured=%t", installed, ignored, captured)
}
