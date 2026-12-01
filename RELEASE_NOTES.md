## Reading no longer risks losing incoming messages

While the desktop client was running, a burst of tg commands could make it
lose a message that arrived at the same moment: the chat list showed the
message, but it never appeared in the chat. Upgrade before reading again.

### What was wrong

Before reading a database, tg briefly opened the live file to take a
consistent snapshot. When the client did not hold a particular lock on the
database's `-shm` index file, which happens on its busiest databases, that
brief open made SQLite reset and rebuild the index while the client was still
using it, and the client could drop a write in progress.

### What changed

- On macOS, tg no longer opens the client's live databases in SQLite at all.
  It clones each database and its WAL, and checks the WAL header before and
  after to confirm the two copies match. If the client rewrote the WAL in
  between, tg clones again, up to three times, and then fails with a message
  naming the database instead of reading the live file.
- Where cloning is unavailable (Linux, or a temporary directory on another
  volume), tg still reads the live file, but opens it so that SQLite can never
  write or reset the client's `-shm`.
- Snapshot directories left behind by a killed tg command are removed by a
  later command once they are ten minutes old.

Command output and speed are unchanged.
