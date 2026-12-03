## macOS key capture is now one command

Setting up key capture on macOS used to be a manual sequence: quit the client,
ad-hoc re-sign the app, reopen it, then run a long `keys` command. `tg keys
login` now does all of that itself.

- `tg keys login` locates the app bundle, ad-hoc re-signs it only when it is not
  already signed that way, and — when that re-sign applies to a running client —
  stops it and relaunches it as the invoking user so dtrace can attach. A client
  that is already prepared is left in place and attached to directly.
- The only manual step left is the log-out/log-in that triggers the key
  derivation; the command waits for it with the probe attached.
- The method can be given as an argument: `tg keys login`, `tg keys auto`,
  `tg keys lldb-login`. `--method` still works. `--timeout` is no longer needed
  for login — it already defaults to 180 seconds.
- The LLDB fallback (`tg keys lldb-login`) is unchanged: it does not
  auto-restart the app, so re-sign and reopen it yourself first.

Linux is unchanged: `tg keys login` captures through a kernel uprobe against the
already-running client.
