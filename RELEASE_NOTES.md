## Voice messages now show their text

Voice messages that were never converted to text in the client used to appear
only as a placeholder. tg can now send their locally cached audio to a
speech-to-text server you run, and show the result in `tg messages`, `tg export`
and the MCP `read_messages` tool.

- Optional: put the address of a server that offers the OpenAI-compatible
  `/v1/audio/transcriptions` endpoint in `~/.tg/asr.json` (mode 600). The README
  section "语音转文字" has an example. `tg doctor` checks the server.
- Machine-made text is marked `[机器转写]`. Text the client already stored is
  shown as before, without a mark.
- Each message is transcribed once and kept in `~/.tg/asr/`.
- A read waits at most 8 seconds for new text, newest messages first. The rest
  shows `[转写中]`; the MCP server continues in the background, and the command
  line continues on the next run.
- When a message has no cached audio, or transcription fails, the reason is
  shown next to the placeholder.
- Audio goes only to the address you configure. Choose a server that does not
  keep or forward it.

`tg search` and `--contains` do not search machine-made text yet.
