## Faster voice transcription

tg now prepares and sends two voice messages at a time, so the speech-to-text
server no longer waits while the next one is decoded and uploaded. In a test
with 64 messages this took 33 seconds instead of 43. Nothing to configure.
