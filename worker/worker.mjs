/**
 * On-device transcription + word-timestamp refinement worker.
 *
 * The Silo plugin (a Go process) spawns this script with `node` and talks to it
 * over newline-delimited JSON on stdin/stdout. Every request carries an `id`
 * and gets exactly one reply with the same `id`:
 *
 *   {"id":1,"cmd":"ping"}
 *   {"id":2,"cmd":"warm","engines":["align","voz"]}
 *   {"id":3,"cmd":"transcribe","audio":"/tmp/chunk.wav","language":"en"}
 *   {"id":4,"cmd":"refine","audio":"/tmp/chunk.wav","language":"en","words":[{"text":"hi","start":0.1,"end":0.4}]}
 *   {"id":5,"cmd":"shutdown"}
 *
 * Replies are {"id":N,"ok":true,"result":{...}} or {"id":N,"ok":false,"error":"...","kind":"..."}.
 *
 * Nothing is written to stdout except protocol lines: the native runtimes log
 * to stderr, which the plugin forwards to its own log.
 *
 * Engines
 *   align  Desert Ant Align (word-timestamp refinement against the waveform).
 *   voz    Desert Ant Voz (on-device speech recognition with word timestamps).
 *
 * Both load their weights from Hugging Face on first use and cache them under
 * XDG_CACHE_HOME, which the plugin points at its configured model directory.
 */

import { existsSync, readFileSync, mkdirSync } from "node:fs";
import { createInterface } from "node:readline";
import { dirname, join } from "node:path";

const args = parseArgs(process.argv.slice(2));
const modelDir = args["model-dir"] ? args["model-dir"] : join(process.cwd(), "models");
const alignDir = join(modelDir, "align");
const enabled = new Set((args.engines ?? "align,voz").split(",").map((s) => s.trim()).filter(Boolean));

/** Engine handles, loaded lazily and reused for the life of the process. */
const engines = {
  align: { loaded: false, loading: null, handle: null, error: null },
  voz: { loaded: false, loading: null, handle: null, error: null },
};

function parseArgs(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i++) {
    const token = argv[i];
    if (!token.startsWith("--")) continue;
    const key = token.slice(2);
    const next = argv[i + 1];
    if (next === undefined || next.startsWith("--")) {
      out[key] = "true";
    } else {
      out[key] = next;
      i++;
    }
  }
  return out;
}

class WorkerError extends Error {
  constructor(kind, message) {
    super(message);
    this.kind = kind;
  }
}

function loadEngine(name) {
  const entry = engines[name];
  if (!entry) throw new WorkerError("unknown_engine", `unknown engine ${name}`);
  if (entry.handle) return Promise.resolve(entry.handle);
  if (entry.error) return Promise.reject(entry.error);
  if (entry.loading) return entry.loading;
  entry.loading = (async () => {
    try {
      const handle = await loadEngineUncached(name);
      entry.handle = handle;
      entry.loaded = true;
      return handle;
    } catch (err) {
      entry.error = new WorkerError(`${name}_unavailable`, `${name} is not usable: ${err?.message ?? err}`);
      throw entry.error;
    }
  })();
  return entry.loading;
}

async function loadEngineUncached(name) {
  if (name === "align") {
    const { Align } = await import("@desert-ant-labs/align/native");
    mkdirSync(alignDir, { recursive: true });
    const align = await Align.load({ directory: alignDir });
    return {
      kind: "align",
      sdkVersion: Align.sdkVersion,
      languages: [...Align.languages],
      isDownloaded: () => align.isDownloaded(),
      dispose: () => align.dispose(),
      flush: () => align.flushTelemetry(),
      refine: (samples, sampleRate, words, options) => align.refine(samples, sampleRate, words, options),
      isSupported: (language) => Align.isSupported(language),
    };
  }
  if (name === "voz") {
    const [{ Voz }, ort] = await Promise.all([
      import("@desert-ant-labs/voz"),
      import("onnxruntime-node"),
    ]);
    const voz = await Voz.load({ ort: ort.default ?? ort, cache: true });
    return {
      kind: "voz",
      sdkVersion: Voz.sdkVersion ?? null,
      supportedLanguages: Array.isArray(Voz.supportedLanguages) ? [...Voz.supportedLanguages] : null,
      cacheRoot: join(process.env.XDG_CACHE_HOME ?? "", "desert-ant-models"),
      dispose: () => voz.dispose?.(),
      flush: async () => {},
      transcribe: (audio) => voz.transcribe(audio),
    };
  }
  throw new WorkerError("unknown_engine", `unknown engine ${name}`);
}

/** Reads a RIFF/WAVE file into mono float32 PCM, plus its sample rate. */
function readWav(path) {
  const buf = readFileSync(path);
  if (buf.length < 44 || buf.toString("ascii", 0, 4) !== "RIFF" || buf.toString("ascii", 8, 12) !== "WAVE") {
    throw new WorkerError("bad_audio", "audio is not a RIFF/WAVE file");
  }
  let offset = 12;
  let fmt = null;
  let data = null;
  while (offset + 8 <= buf.length) {
    const id = buf.toString("ascii", offset, offset + 4);
    const size = buf.readUInt32LE(offset + 4);
    const body = buf.subarray(offset + 8, Math.min(offset + 8 + size, buf.length));
    if (id === "fmt ") {
      fmt = {
        format: body.readUInt16LE(0),
        channels: body.readUInt16LE(2),
        sampleRate: body.readUInt32LE(4),
        bits: body.readUInt16LE(14),
      };
    } else if (id === "data") {
      data = body;
    }
    offset += 8 + size + (size % 2);
  }
  if (!fmt || !data) throw new WorkerError("bad_audio", "audio has no fmt or data chunk");
  const { channels, sampleRate, bits, format } = fmt;
  if (channels < 1) throw new WorkerError("bad_audio", "audio has no channels");
  const bytesPerSample = bits / 8;
  const frames = Math.floor(data.length / (bytesPerSample * channels));
  const samples = new Float32Array(frames);
  for (let i = 0; i < frames; i++) {
    let sum = 0;
    for (let c = 0; c < channels; c++) {
      const at = (i * channels + c) * bytesPerSample;
      if (format === 3 || bits === 32) {
        sum += data.readFloatLE(at);
      } else if (bits === 16) {
        sum += data.readInt16LE(at) / 32768;
      } else if (bits === 24) {
        sum += ((data.readUInt8(at) | (data.readUInt8(at + 1) << 8) | (data.readInt8(at + 2) << 16)) / 8388608);
      } else if (bits === 8) {
        sum += (data.readUInt8(at) - 128) / 128;
      } else {
        sum += data.readInt32LE(at) / 2147483648;
      }
    }
    samples[i] = sum / channels;
  }
  return { samples, sampleRate, channels, durationSeconds: frames / sampleRate };
}

function normaliseWord(word) {
  const text = typeof word?.text === "string" ? word.text : String(word?.word ?? "");
  const start = Number(word?.start);
  const end = Number(word?.end);
  if (!Number.isFinite(start) || !Number.isFinite(end)) {
    throw new WorkerError("bad_words", `word ${JSON.stringify(text)} has a non-finite start or end`);
  }
  return { text, start, end };
}

async function transcribe(request) {
  const engine = await loadEngine("voz");
  const language = request.language ?? "";
  if (language && Array.isArray(engine.supportedLanguages) && !engine.supportedLanguages.includes(primary(language))) {
    throw new WorkerError("unsupported_language", `voz does not transcribe ${language}`);
  }
  if (!existsSync(request.audio)) throw new WorkerError("missing_audio", `no audio at ${request.audio}`);
  const started = performance.now();
  const result = await engine.transcribe(request.audio, language ? { language } : undefined);
  return {
    engine: "voz",
    text: result.text,
    language: request.language ?? "",
    durationSeconds: result.duration,
    engineSeconds: (performance.now() - started) / 1000,
    realtimeFactor: result.realtimeFactor,
    words: result.words.map((w) => ({ text: w.text, start: w.start, end: w.end })),
  };
}

async function refine(request) {
  const engine = await loadEngine("align");
  const language = request.language ?? "";
  if (!engine.isSupported(language)) {
    return { engine: "align", refined: false, skipped: "unsupported_language", words: request.words.map(normaliseWord) };
  }
  const audio = existsSync(request.audio) ? readWav(request.audio) : null;
  if (!audio) {
    throw new WorkerError("missing_audio", `no audio at ${request.audio}`);
  }
  const words = request.words.map(normaliseWord);
  if (words.length === 0) return { engine: "align", refined: false, skipped: "no_words", words: [] };
  const started = performance.now();
  const refined = await engine.refine(audio.samples, audio.sampleRate, words, { language });
  let corrected = 0;
  for (const word of refined) if (word.refined) corrected++;
  return {
    engine: "align",
    refined: true,
    language,
    corrected,
    alignSeconds: (performance.now() - started) / 1000,
    words: refined.map((w) => ({ text: w.text, start: w.start, end: w.end, confidence: w.confidence, refined: Boolean(w.refined) })),
  };
}

async function warm(request) {
  const wanted = Array.isArray(request.engines) && request.engines.length ? request.engines : [...enabled];
  const results = {};
  for (const name of wanted) {
    const started = performance.now();
    try {
      const engine = await loadEngine(name);
      results[name] = {
        ok: true,
        sdkVersion: engine.sdkVersion ?? null,
        loadedInSeconds: (performance.now() - started) / 1000,
        downloaded: typeof engine.isDownloaded === "function" ? engine.isDownloaded() : true,
      };
    } catch (err) {
      results[name] = { ok: false, kind: err?.kind ?? "load_failed", error: `${err?.message ?? err}` };
    }
  }
  return { engines: results };
}

async function describe(request) {
  const wanted = Array.isArray(request.engines) && request.engines.length ? request.engines : [...enabled];
  const available = {};
  for (const name of wanted) {
    const entry = engines[name];
    available[name] = {
      enabled: enabled.has(name),
      loaded: Boolean(entry?.loaded),
      error: entry?.error ? entry.error.message : null,
    };
  }
  return {
    node: process.version,
    platform: `${process.platform}-${process.arch}`,
    modelDir,
    alignDir,
    enabledEngines: [...enabled],
    engines: available,
  };
}

const handlers = { ping: describe, warm, transcribe, refine };

async function handle(line) {
  let request;
  try {
    request = JSON.parse(line);
  } catch {
    write({ ok: false, error: "request is not JSON", kind: "bad_request" });
    return null;
  }
  const handler = handlers[request?.cmd];
  if (!handler) {
    write({ id: request?.id ?? null, ok: false, error: `unknown command ${request?.cmd}`, kind: "bad_command" });
    return null;
  }
  try {
    const result = await handler(request);
    write({ id: request.id ?? null, ok: true, result });
  } catch (err) {
    write({ id: request.id ?? null, ok: false, error: `${err?.message ?? err}`, kind: err?.kind ?? "error" });
  }
  return request.cmd;
}

function write(message) {
  process.stdout.write(`${JSON.stringify(message)}\n`);
}

function primary(language) {
  return String(language).trim().toLowerCase().split(/[-_]/)[0];
}

process.on("SIGTERM", () => shutdown());
process.on("SIGINT", () => shutdown());
process.on("uncaughtException", (err) => {
  process.stderr.write(`worker uncaught exception: ${err?.stack ?? err}\n`);
  process.exit(1);
});

let shuttingDown = false;
async function shutdown() {
  if (shuttingDown) return;
  shuttingDown = true;
  for (const entry of Object.values(engines)) {
    try {
      await entry.handle?.flush?.();
      entry.handle?.dispose?.();
    } catch {
      /* dispose is best effort */
    }
  }
  process.exit(0);
}

const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
lines.on("line", async (line) => {
  const trimmed = line.trim();
  if (!trimmed) return;
  const cmd = await handle(trimmed);
  if (cmd === "shutdown") await shutdown();
});
lines.on("close", () => shutdown());

mkdirSync(modelDir, { recursive: true });
process.stderr.write(`worker ready: node ${process.version}, model dir ${modelDir}, engines ${[...enabled].join("+")}\n`);
