#!/bin/sh
# Stub worker for the Go tests: it speaks the worker protocol without node,
# the Desert Ant packages, or any audio. Behaviours it deliberately has:
#   * ping / warm / transcribe / refine / shutdown, as worker.mjs does
#   * a request whose audio path contains "fail" answers with an error
#   * a request whose audio path contains "slow" answers after a delay
model_dir=""
engines=""
while [ $# -gt 0 ]; do
  case "$1" in
    --model-dir) model_dir="$2"; shift 2 ;;
    --engines) engines="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'stub worker ready: model dir %s, engines %s\n' "$model_dir" "$engines" >&2

words='"words":[{"text":"And","start":0.24,"end":0.52},{"text":"so","start":0.56,"end":1.04},{"text":"my","start":1.04,"end":1.25}]'
# What a real recognizer (and Align) does at a chunk edge: the first word's
# start lands a few milliseconds before the first sample of the audio.
words_edge='"words":[{"text":"And","start":-0.06,"end":0.52},{"text":"so","start":0.56,"end":1.04}]'

while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  [ -z "$id" ] && id=0
  case "$line" in
    *'"cmd":"ping"'*)
      printf '{"id":%s,"ok":true,"result":{"node":"v99.0.0-stub","platform":"linux-amd64","modelDir":"%s","alignDir":"%s/align","enabledEngines":["align"],"engines":{"align":{"enabled":true,"loaded":false,"error":null}}}}\n' "$id" "$model_dir" "$model_dir"
      ;;
    *'"cmd":"warm"'*)
      printf '{"id":%s,"ok":true,"result":{"engines":{"align":{"ok":true,"sdkVersion":"stub-1.0","loadedInSeconds":0.01,"downloaded":true}}}}\n' "$id"
      ;;
    *'"cmd":"refine"'*)
      # Report every word corrected, shifted 0.1s later, as Align would.
      printf '{"id":%s,"ok":true,"result":{"engine":"align","refined":true,"language":"en","corrected":3,"alignSeconds":0.02,"words":[{"text":"And","start":0.34,"end":0.62,"refined":true},{"text":"so","start":0.66,"end":1.14,"refined":true},{"text":"my","start":1.14,"end":1.35,"refined":true}]}}\n' "$id"
      ;;
    *'"cmd":"transcribe"'*)
      case "$line" in
        *slow*)
          sleep 30
          ;;
      esac
      case "$line" in
        *fail*)
          printf '{"id":%s,"ok":false,"error":"stub could not decode the audio","kind":"bad_audio"}\n' "$id"
          ;;
        *edge*)
          printf '{"id":%s,"ok":true,"result":{"engine":"voz","text":"And so","language":"en","durationSeconds":11.0,"engineSeconds":0.9,"realtimeFactor":12.2,%s}}\n' "$id" "$words_edge"
          ;;
        *)
          printf '{"id":%s,"ok":true,"result":{"engine":"voz","text":"And so my","language":"en","durationSeconds":11.0,"engineSeconds":0.9,"realtimeFactor":12.2,%s}}\n' "$id" "$words"
          ;;
      esac
      ;;
    *'"cmd":"shutdown"'*)
      exit 0
      ;;
    *)
      printf '{"id":%s,"ok":false,"error":"unknown command","kind":"bad_command"}\n' "$id"
      ;;
  esac
done
