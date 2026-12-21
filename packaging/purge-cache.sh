#!/usr/bin/env bash
# purge-cache.sh purges URLs from the release store's CDN cache, through Cloudflare's API.
#
#   purge-cache.sh < <file of URLs, one per line>
#
# The URLs are the ones a step has just put at the public address (ADR 0095), and no others: a file
# the store served before it was put over is cached under its URL until it is purged. They go in
# batches of 30, the most one call takes, and a duplicate is purged once.
# The call fails the script on a status that is not 200 or on "success": false. A 429, a 5xx and a
# connection that gave no status are retried, three times, with a pause that doubles.
#
# Each URL is logged before the first call.
# CLOUDFLARE_PURGE_TOKEN (secret) and CLOUDFLARE_ZONE_ID are the environment. The token reaches curl
# through its standard input and no argument, and nothing here traces or prints it.
# CLOUDFLARE_API (default https://api.cloudflare.com/client/v4) and PURGE_RETRY_DELAY (seconds,
# default 2) are settings a test replaces.
set -euo pipefail
set +x

if [ "$#" -ne 0 ]; then
  echo "usage: purge-cache.sh < <file of URLs>" >&2
  exit 2
fi
: "${CLOUDFLARE_PURGE_TOKEN:?purge-cache: CLOUDFLARE_PURGE_TOKEN is not set}"
: "${CLOUDFLARE_ZONE_ID:?purge-cache: CLOUDFLARE_ZONE_ID is not set}"
api=${CLOUDFLARE_API:-https://api.cloudflare.com/client/v4}
delay=${PURGE_RETRY_DELAY:-2}
command -v jq >/dev/null || { echo "purge-cache: jq is not installed" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

sed '/^[[:space:]]*$/d' | sort -u >"$work/urls"
total=$(wc -l <"$work/urls")
if [ "$total" -eq 0 ]; then
  echo "purge-cache: no URL to purge" >&2
  exit 1
fi
# The URLs are public, and a failed run is purged by hand from this list.
sed "s/^/purge-cache: purging /" "$work/urls"
split -l 30 -d -a 4 "$work/urls" "$work/batch."

# call <batch>: one purge call, tried up to four times.
call() {
  local code attempt=0
  jq -Rsc '{files: split("\n") | map(select(. != ""))}' "$1" >"$1.json"
  while :; do
    code=$(printf 'header = "Authorization: Bearer %s"\n' "$CLOUDFLARE_PURGE_TOKEN" |
      curl -sS -K - -X POST -H 'Content-Type: application/json' --data-binary "@$1.json" \
        -o "$1.out" -w '%{http_code}' "$api/zones/$CLOUDFLARE_ZONE_ID/purge_cache") || code=000
    case "$code" in
      429 | 5?? | 000)
        if [ "$attempt" -ge 3 ]; then
          echo "purge-cache: the API answered $code after $((attempt + 1)) tries" >&2
          return 1
        fi
        attempt=$((attempt + 1))
        echo "purge-cache: the API answered $code; try $((attempt + 1)) in $((delay * (1 << (attempt - 1)))) s" >&2
        sleep "$((delay * (1 << (attempt - 1))))"
        ;;
      200) break ;;
      *) echo "purge-cache: the API answered $code" >&2; return 1 ;;
    esac
  done
  if ! jq -e '.success == true' "$1.out" >/dev/null 2>&1; then
    echo "purge-cache: the API did not report success: $(jq -c '.errors // "no errors given"' "$1.out" 2>/dev/null || echo "an answer that is not JSON")" >&2
    return 1
  fi
}

calls=0
for b in "$work"/batch.????; do
  call "$b"
  calls=$((calls + 1))
  echo "purge-cache: purged $(wc -l <"$b") URL(s)"
done
echo "purge-cache: $total URL(s) purged in $calls call(s)"
