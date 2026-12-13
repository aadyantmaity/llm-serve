#!/usr/bin/env bash
# A small closed-loop load generator with curl (no k6: bench/ owns k6).
# CONC workers each send one request, wait for the answer, and send the next,
# for DURATION seconds. Each answer is one line in OUT: "result seconds".
#
# Usage: CONC=16 DURATION=120 scripts/kind-load.sh [OUT]
set -euo pipefail

CONC=${CONC:-16}
DURATION=${DURATION:-120}
URL=${ROUTER_URL:-http://127.0.0.1:28080}
OUT=${1:-$(mktemp)}
: > "$OUT"

worker() {
  local end=$((SECONDS + DURATION)) body out
  body=$(mktemp)
  while ((SECONDS < end)); do
    # Result codes: the HTTP status; "cut" if the stream ended without
    # [DONE]; "err<N>" if curl failed with exit code N.
    if out=$(curl -sN -o "$body" -m 200 -w '%{http_code} %{time_total}' \
        "$URL/v1/chat/completions" -H 'Content-Type: application/json' \
        -d "{\"stream\":true,\"max_tokens\":64,\"messages\":[{\"role\":\"user\",\"content\":\"Write a short poem about the number $RANDOM.\"}]}"); then
      if [[ $out == 200* ]] && ! grep -q '\[DONE\]' "$body"; then out="cut ${out#* }"; fi
      echo "$out" >> "$OUT"
    else
      echo "err$? ${out#* }" >> "$OUT"
    fi
  done
  rm -f "$body"
}

for _ in $(seq 1 "$CONC"); do worker & done
wait

python3 - "$OUT" <<'EOF'
import sys, collections, statistics
rows = [l.split() for l in open(sys.argv[1]) if l.strip()]
codes = collections.Counter(r[0] for r in rows)
lat = sorted(float(r[1]) for r in rows if r[0] == "200")
q = lambda p: lat[min(len(lat) - 1, int(p * len(lat)))] if lat else float("nan")
print(f"requests={len(rows)} codes={dict(codes)} p50={q(0.5):.2f}s p99={q(0.99):.2f}s")
EOF
