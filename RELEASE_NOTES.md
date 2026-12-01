## Faster time-bounded queries

`--since` used to read every message of every chat to find the recent ones,
so even `tg query --since 1d --limit 100` took about two seconds on a large
account. It now jumps straight to the time range through the database's own
ordering index:

- `tg query --since 1d` and similar short ranges return in well under half a
  second instead of about two seconds.
- `--since` with `--contains`, `--not` or other filters is faster the same way.
- `tg messages --since` benefits too.

Results are unchanged: the exact time filter still decides which messages are
returned.

## `query --all-time` prints every match

- `tg query --all-time` without `--limit` now prints every match instead of
  the default 100 rows. An explicit `--limit` or `--offset` still applies.
- The 10,000-row cap on `--limit` plus `--offset` is gone.
- Results are streamed: tg keeps only a small key per match while sorting and
  reads each message back as it prints it, so memory no longer grows with
  message size. A 10,000-row query over the full history now peaks at about
  170 MB instead of about 1 GB, and exporting over a million messages works,
  for example `tg query --since 2020-01-01 --all-time --format json > all.jsonl`.

The default stays at 100 rows, so a query typed without a limit cannot flood a
terminal or an agent's context.
