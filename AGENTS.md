# Notes for agents working in this repository

## What this is

A Silo plugin (`github.com/Silo-Server/silo-plugin-sdk`, pinned in `go.mod`)
that answers Silo's AI subtitle pipeline with an OpenAI-compatible
`POST /v1/audio/transcriptions` endpoint, backed by two Desert Ant models: Voz
for recognition and Align for word timestamps. The Go process supervises a Node
worker (`worker/worker.mjs`) that owns both models.

## Load-bearing facts

- **Silo sends 16 kHz mono WAV chunks**, at most `subtitle_ai.asr_chunk_seconds`
  (600 s by default) per request, and 30 s chunks for live session-attached
  jobs. The plugin never touches the media file.
- **Silo requires timed segments.** A response with `segments` present and
  valid `start`/`end` is usable; an empty array is only accepted for a
  speech-free chunk, and only when no transcript text came back. Word timings
  must be under the key `word` (OpenAI's shape, which faster-whisper servers
  also use), either nested per segment or at the top level.
- **Align needs the audio and the words**; it is a refiner, not a recognizer,
  and it covers only `de en es fr it ja ko pt zh`.
- **The worker protocol is JSON lines on stdin/stdout.** Native runtimes log to
  stderr — never to stdout, or the protocol breaks.
- **Plugin packages are zips** with `plugin` and `manifest.json` at the root,
  where the manifest's `checksum` is the sha256 of the `plugin` binary. Extra
  files (the worker) are extracted beside them. `scripts/package.sh` builds one.
- **The plugin's own listener is the integration path**: Silo's AI provider
  client calls an absolute base URL, so the plugin binds one
  (`listen_host`/`listen_port`) instead of relying on the host's HTTP route
  proxy. `http_routes.v1` exists only for the status page.
- **The host stops a lazily started plugin after 30 minutes idle** (only
  `network_access_provider` installations are resident), and an out-of-band HTTP
  call cannot wake it again: that is why `keepProcessAlive` makes one cheap host
  call every ten minutes. Never remove it to "clean up" — without it the first
  subtitle job after a quiet spell fails as unreachable.
- **Silo rejects a whole chunk when one segment it carries has `start < 0` or
  `end <= start`**, and a rejected chunk fails the entire job without a retry.
  Timings are fitted to the audio in `internal/pipeline` and again in
  `internal/server` before they are answered; Align really does put the first
  word of a chunk slightly before zero.
- Node ≥ 20 is required for the worker, and the packages are installed with the
  host's npm into the plugin's data directory rather than vendored (they are
  ~600 MB unpacked).

## Testing

`go test ./...` must pass without node, the models, or network: the worker
protocol is exercised through `internal/worker/testdata/stub-worker.sh`. When
changing the worker's protocol, update the stub in the same commit, or the Go
tests stop proving anything.

Real end-to-end checks need node plus a warm model cache; the README's
"Development" section lists the commands. Measure before claiming a change is
faster: `internal/worker` logs the engine's own seconds per chunk.

## Style

Comments explain why, not what; the code is the what. Operator-facing text
(Check Connection messages, the status page) is a sentence about what to do
next, never a stack trace. Keep the README's numbers honest — if you cannot
measure it here, say where the figure came from.
