#!/usr/bin/env bash
# Makes 16 kHz mono test questions with the speech endpoint itself (synthetic voice).
# Usage: scripts/make-test-wavs.sh OUTDIR   (the API key is read from ~/.config/agentgateway/jayantic-android.key)
set -euo pipefail
out=${1:?output directory}
base=${CALL_BACKEND_URL:-https://ollama.home.subpath.de}
key=$(cat "${CALL_KEY_FILE:-$HOME/.config/agentgateway/jayantic-android.key}")
mkdir -p "$out"
i=0
while IFS= read -r q; do
  i=$((i + 1))
  f=$(printf '%s/q%02d' "$out" "$i")
  curl -fsS -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
    "$base/v1/audio/speech" -d "$(printf '{"model":"auto","input":"%s","response_format":"wav"}' "$q")" -o "$f.raw.wav"
  ffmpeg -loglevel error -y -i "$f.raw.wav" -ar 16000 -ac 1 -sample_fmt s16 "$f.wav"
  rm -f "$f.raw.wav"
done <<'QUESTIONS'
Wie wird das Wetter morgen in Köln?
Erzähl mir bitte kurz etwas über die Geschichte von Köln.
Was ist die Hauptstadt von Australien?
Wie lange muss ich ein Ei kochen, damit es hart wird?
Kannst du mir drei Tipps geben, wie ich besser einschlafe?
Wie viele Einwohner hat Berlin ungefähr?
Was bedeutet das Wort Nachhaltigkeit?
Erkläre mir bitte in zwei Sätzen, wie ein Kühlschrank funktioniert.
Wie sagt man guten Morgen auf Französisch?
Welche Farbe entsteht, wenn man Blau und Gelb mischt?
Wie weit ist der Mond von der Erde entfernt?
Was ist ein guter Name für eine schwarze Katze?
QUESTIONS
echo "made $i questions in $out"
