## Search finds voice messages

`tg search`, `tg query --contains`, `tg messages --search` and the matching MCP
tools now find voice messages by what they say. This covers the text the client
stored itself and, if you set up a speech-to-text server, machine-made text.

- Voice messages without text yet cannot be found. With a server set up, results
  say how many were missed.
- After a keyword search, the MCP server transcribes the missing ones in the
  background, newest first, for every chat it may show. A long history can take
  hours; reading a chat goes first. The command line only reports the number.
- Without `~/.tg/asr.json` nothing is sent anywhere, and text the client already
  stored is still searchable.
- `tg search` is slower than before, because the client's search index leaves
  voice messages out and tg now scans the message databases for them.
