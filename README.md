# Tiny Subtitles

A [Silo](https://siloserver.org) plugin that generates subtitles on the machine
that hosts Silo. A local speech model transcribes the audio, then
[Desert Ant Align](https://desertant.com/models/align/) corrects every word's
start and end against the waveform, so captions land on the word instead of a
beat behind it. Nothing is sent to a cloud service.

The plugin answers Silo's own AI subtitle pipeline as an OpenAI-compatible
transcription endpoint. Silo keeps doing the rest: it cuts the audio into
chunks, builds the cues, stores the track, and streams it to Apple, Android,
Roku, Jellyfin-compatible and web players — including session-attached jobs
that caption something while it plays.

## Why two models

A recognizer tells you *what* was said; it is much worse at *when*. Whisper and
Parakeet word timings are routinely 100 ms off, which is why karaoke-style
captions drift and why clips cut a syllable early.

| | Mean word-boundary error |
| --- | ---: |
| Raw Whisper word timings | 100.8 ms |
| WhisperX | 53.5 ms |
| **Raw timings refined by Align** | **45.0 ms** |

*(the one figure in Align's own benchmark taken from 258 boundaries corrected
by hand against the waveform, not from another aligner)*

So the pipeline is deliberately split:

- **Recognizer** — words, punctuation, and coarse timings.
  - `voz` (default): [Desert Ant Voz](https://desertant.com/models/voz/), an
    on-device recognizer that runs on this machine. The plugin installs it.
  - `endpoint`: a local Whisper server you already run (speaches, whisper.cpp's
    server, …). Point the plugin at it and it adds Align on top.
- **Align** — 1.2 MB that slides each word's boundaries onto the actual speech.
  Covering English, Spanish, French, Italian, Portuguese, German, Japanese,
  Korean and Chinese; other languages keep the recognizer's own timings.

## Install

1. Download the zip for your platform from
   [Releases](../../releases) and upload it under **Admin → Plugins** in Silo.
   (The host runs `plugin manifest`, checks the binary's checksum, and unpacks
   the archive — `plugin`, `manifest.json`, `worker/`.)
2. Open the plugin's settings and press **Check Connection**.
3. Open **Tiny Subtitles** on the plugins page (or
   `/api/v1/plugins/<installation>/status`). The first run installs the
   worker's Node packages with the host's own npm and downloads the model
   weights; that page shows the progress, and it is where the base URL to
   configure Silo is printed.
4. In **Admin Settings → AI Services**, add a provider:

   | Field | Value |
   | --- | --- |
   | Base URL | `http://127.0.0.1:8899/v1` |
   | Capability | speech-to-text |
   | API key | leave empty |
   | Model | `on-device-align` (the name shown on the plugin's page) |

   Then bind it for speech-to-text (`ai.speech_provider_id`), set
   `ai.asr_model`, and turn on **Create subtitles from audio**
   (`subtitle_ai.transcribe_enabled`).
5. Use **Create subtitles from audio** on any title, or start a live
   transcription from the player, and the track is generated here.

Silo's own image ships Node 24 for its Jellyfin Web installer, so the default
engine needs no extra software. On a host without node, set `node_path`, or
switch the engine to `endpoint` and point it at a Whisper server you run.

## Settings

| Setting | Default | What it does |
| --- | --- | --- |
| `engine` | `voz` | Recognizer: the on-device Voz, or a local OpenAI-compatible endpoint. |
| `asr_endpoint` / `asr_endpoint_model` | — / `whisper-1` | The endpoint engine's base URL and model name. |
| `refine` | on | Correct word timings with Align. |
| `model_name` | `on-device-align` | The model id the endpoint advertises; Silo sends it in `ai.asr_model`. |
| `listen_host` / `listen_port` | `127.0.0.1` / `8899` | Where the endpoint binds. |
| `api_token` | — | Optional shared bearer token for the endpoint. |
| `node_path` / `npm_path` | `node` / `npm` | The runtime that runs the worker and installs its packages. |
| `data_dir` | `<install dir>/data` | Worker, its packages, models and temp audio. Point it at persistent storage so a plugin update does not re-download the models. |
| `model_dir` | `<data_dir>/models` | Downloaded weights. |
| `auto_provision` | on | Install the worker's packages on first start. |
| `keep_warm` | on | Load the models at startup instead of on the first request. |
| `worker_concurrency` | 1 | Node workers allowed to transcribe at once (each holds its own copy of the models). |
| `max_audio_seconds` | 900 | Largest accepted chunk. |
| `request_timeout_seconds` | 1200 | How long one chunk may take. |

## What it costs to run

Measured on a 4 vCPU x86_64 box, transcribing the 11-second JFK sample from
[whisper.cpp's samples](https://github.com/ggerganov/whisper.cpp/tree/master/samples):

| Step | Time |
| --- | ---: |
| Voz, 11 s of audio | 0.9 s (**≈12× realtime**) |
| Align, 22 words | 44–60 ms |
| Whole HTTP request | ≈1.0 s |

Downloads, once each: Align's weights 1.2 MB, Voz's 337 MB (both from Hugging
Face, no account needed), and the worker's npm packages ≈600 MB on disk.
Silo's default chunk length is 600 s per request and its live jobs use 30 s
chunks, so a live caption appears a few seconds behind the speaker.

## How it works

```
Silo AI subtitle job
  └─ POST /v1/audio/transcriptions        (16 kHz mono WAV chunk, ≤600 s)
       └─ Go plugin (this repository)
            ├─ Voz, or your local Whisper endpoint   → words + coarse timings
            ├─ Align (Node worker)                   → corrected word timings
            └─ cue building                          → verbose_json segments
  └─ Silo stores the track and streams it to players
```

- `main.go` — plugin wiring: capabilities, the listener supervisor, tasks.
- `internal/server` — the OpenAI-compatible endpoint and the status page.
- `internal/pipeline` — recognizer → Align → cues, with graceful degradation.
- `internal/worker` — supervises the Node worker over a JSON-lines protocol.
- `internal/engine` — stages the worker and installs its packages.
- `internal/asr` — the `endpoint` engine's client, matching Silo's own request.
- `worker/worker.mjs` — Align and Voz themselves.

Silo builds its own cues from the word timings it receives; the segments this
endpoint returns are there for every other client of the endpoint, and follow
the usual subtitle rules (break at sentence ends, at long pauses, and at two
lines of ~42 characters).

Two things about this arrangement are worth knowing when something looks stuck:

- **Silo starts this plugin lazily and stops it again after half an hour of no
  plugin traffic.** The transcription call is plain HTTP to an absolute base
  URL, so it never reaches the host and cannot wake a stopped process: the first
  subtitle job after a quiet spell would fail with *"The server couldn't reach
  the AI provider"* until something else started the plugin again. To keep the
  endpoint answering, the plugin makes one cheap host call every ten minutes,
  well inside the idle window.
- **A cue with a bad span fails the whole job.** Silo validates every segment it
  receives and treats a negative start, or an end at or before its start, as an
  unusable chunk — and an unusable chunk is not retried. Align legitimately
  nudges the first word of a chunk a few milliseconds before zero, so timings
  are fitted to the audio before they are answered rather than returned as they
  came. Cues are also emitted strictly in order, each starting no earlier than
  the one before it ended, so a short cue stretched to a readable length can
  never run over its neighbour. The plugin log says when either repair happened
  (`repaired cue timings`).

## Limitations

- **Align covers nine languages.** Outside them, word timings stay as the
  recognizer produced them — still correct, just less tight.
- **Spoken numbers are Align's weakest case.** Desert Ant says so themselves;
  treat digit boundaries as unimproved.
- **A missing worker is not fatal, but it is noticeable.** If node or the
  packages are missing, an `endpoint` deployment still serves subtitles with
  the recognizer's own timings, and the status page says refinement is off.
- **Voz is CPU-only in Node.** It runs through ONNX Runtime, not a GPU. On a
  small box expect real-time factors well below the Apple-silicon figures
  Desert Ant publishes.
- **First run is slow, once.** Installing the packages and downloading Voz's
  337 MB can take minutes. `keep_warm` makes startup load the models rather
  than the first request; the status page shows both.
- **The plugin has no per-user settings.** It transcribes what Silo asks it to,
  with the language and chunking Silo chose.

## Licences

This plugin's own code is Apache-2.0.

The models are not: **Align and Voz are covered by the
[Desert Ant Labs Source-Available License](https://license.desertant.com/),
free for most applications, with a commercial licence required at scale.**
Installing them is what pulls those terms in; the plugin's npm install and the
Hugging Face downloads run Desert Ant's SDKs, which report a monthly licence
activation for the deployment. Align's weights carry their own
[third-party notices](https://huggingface.co/desert-ant-labs/align/blob/main/THIRD_PARTY_NOTICES.md);
Voz is a conversion of NVIDIA's [Parakeet TDT 0.6B
v3](https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3) (CC BY 4.0).

Silo itself is a separate project; this plugin is not affiliated with it, and
uses no Silo trademarks beyond naming what it plugs into.

## Development

```bash
make test          # go test ./...
make build         # build the plugin binary
make package-all   # build the installable zips for linux/{amd64,arm64}
./plugin manifest  # print the manifest the host reads
```

The Go tests never need node, the models, or network access: they run the
worker protocol through a shell stub (`internal/worker/testdata/stub-worker.sh`).
`worker/README.md` documents the protocol for the real one.
