#!/usr/bin/env bash
# Makes the 16 kHz mono utterances of a tool test with the speech endpoint itself (synthetic voice):
# a read question, a write request, the answers to a read-back and a few more.
# Usage: scripts/make-tool-wavs.sh OUTDIR   (the API key is read from ~/.config/agentgateway/jayantic-android.key)
set -euo pipefail
out=${1:?output directory}
base=${CALL_BACKEND_URL:-https://ollama.home.subpath.de}
key=$(cat "${CALL_KEY_FILE:-$HOME/.config/agentgateway/jayantic-android.key}")
mkdir -p "$out"
while IFS='|' read -r name text; do
  curl -fsS -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
    "$base/v1/audio/speech" -d "$(printf '{"model":"auto","input":"%s","response_format":"wav"}' "$text")" -o "$out/$name.raw.wav"
  ffmpeg -loglevel error -y -i "$out/$name.raw.wav" -ar 16000 -ac 1 -sample_fmt s16 "$out/$name.wav"
  rm -f "$out/$name.raw.wav"
done <<'UTTERANCES'
list|Was steht auf der Einkaufsliste?
add-milk|Setz Milch auf die Liste.
add-butter|Pack zwei Packungen Butter auf die Einkaufsliste.
check-milk|Hak die Milch ab.
yes|Ja, bitte.
no|Nein, lieber nicht.
maybe|Hm, vielleicht.
weather|Wie wird das Wetter morgen in Köln?
UTTERANCES
echo "made the utterances in $out"
