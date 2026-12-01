## macOS key capture no longer freezes the client

`tg keys --method login` on macOS used to attach LLDB and break on every
key-derivation call, stopping the whole client for about 4 ms each time, so the
app felt laggy for the whole capture.

- The `login` method now reads the account key material with dtrace, in-kernel,
  without stopping the client. There is no added pause while capture runs.
- dtrace ships with macOS, so nothing extra is installed. The ad-hoc re-sign of
  the client (which strips the hardened signature) is still required so the
  capture can read the login.
- `DevToolsSecurity -enable` is no longer needed for the default path.
- The old debugger path stays as a fallback for environments where dtrace cannot
  trace the client: `sudo tg keys --method lldb-login` (slower; it stops the
  client on every PBKDF2 call, and needs the Apple Command Line Tools). The
  `lldb-cold` and `gdb-login` aliases now map to `lldb-login`.

Linux is unchanged: it captures through a kernel uprobe.

## Fixes

- `tg keys --output` now accepts a path inside a symlinked directory instead of
  failing the private-directory check.
