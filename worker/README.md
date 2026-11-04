# Worker

The Node half of the plugin. The Go side runs this script as a child process
and talks to it in newline-delimited JSON; it never runs on its own.

Responsibilities:

- **Align** (`@desert-ant-labs/align`) corrects the word timings of a
  transcript against the audio. This is the part that makes captions land on
  the word.
- **Voz** (`@desert-ant-labs/voz`) is the on-device recognizer used when the
  plugin's engine is `voz`. It runs on ONNX Runtime through
  `onnxruntime-node`, on the CPU.

Both packages download their weights from Hugging Face on first use and cache
them under `XDG_CACHE_HOME`, which the plugin points at its configured model
directory, so nothing lands in a home directory the plugin does not own.

## Protocol

One JSON object per line in, one per line out, matched by `id`:

```json
{"id":1,"cmd":"ping"}
{"id":2,"cmd":"warm","engines":["align","voz"]}
{"id":3,"cmd":"transcribe","audio":"/tmp/chunk.wav","language":"en"}
{"id":4,"cmd":"refine","audio":"/tmp/chunk.wav","language":"en","words":[{"text":"hello","start":0.4,"end":0.7}]}
{"id":5,"cmd":"shutdown"}
```

```json
{"id":1,"ok":true,"result":{"node":"v24.1.0","modelDir":"/data/models","engines":{}}}
{"id":3,"ok":false,"error":"voz is not usable: ...","kind":"voz_unavailable"}
```

Nothing is written to stdout except protocol lines. The native runtimes log to
stderr, which the plugin forwards to its own log and quotes when the worker
fails to start.

## Working on it directly

```bash
npm install
node worker.mjs --model-dir ./models --engines align,voz <<< '{"id":1,"cmd":"ping"}'
```

The protocol is small enough to drive by hand; the plugin's Go tests use a
shell stub of it, so most changes here can be checked without node.
