#!/usr/bin/env bash
# purge-cache-test.sh checks packaging/purge-cache.sh against a curl that answers from a script: the
# batches of 30, the body jq builds, the token on standard input and in no argument, a retry on 5xx
# and 429 and none on 4xx, a failure on "success": false, and an empty list.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tool=$here/purge-cache.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"

fail() { echo "purge-cache-test: $*" >&2; exit 1; }

# The stub takes the next line of $STUB/answers, "<status> <body>", writes the body where -o says,
# prints the status, and records the arguments, the standard input and the request body.
cat >"$work/bin/curl" <<'STUB'
#!/usr/bin/env bash
n=$(($(cat "$STUB/n" 2>/dev/null || echo 0) + 1))
echo "$n" >"$STUB/n"
out=
body=
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    --data-binary) body=${2#@}; shift ;;
  esac
  [ "$#" -gt 0 ] && echo "$1" >>"$STUB/args"
  shift
done
cat >"$STUB/stdin.$n"
cp "$body" "$STUB/body.$n"
line=$(sed -n "${n}p" "$STUB/answers")
printf '%s' "${line#* }" >"$out"
printf '%s' "${line%% *}"
STUB
chmod +x "$work/bin/curl"

export PATH=$work/bin:$PATH
export CLOUDFLARE_PURGE_TOKEN=tok-secret CLOUDFLARE_ZONE_ID=zone1 PURGE_RETRY_DELAY=0
export CLOUDFLARE_API=https://api.test
ok='{"success":true,"errors":[]}'

# run <urls file> <answer>...: the tool with a fresh stub that gives the answers in turn.
run() {
  export STUB=$work/stub
  rm -rf "$STUB"
  mkdir "$STUB"
  local urls=$1
  shift
  printf '%s\n' "$@" >"$STUB/answers"
  "$tool" <"$urls" >"$STUB/stdout" 2>"$STUB/stderr"
}

seq -f 'https://dl.test/mvmd/v1/f%g' 1 65 >"$work/many"
printf 'https://dl.test/mvmd/v1/f1\n\n' >>"$work/many"
run "$work/many" "200 $ok" "200 $ok" "200 $ok" || { cat "$STUB/stderr" >&2; fail "65 URLs did not purge"; }
[ "$(cat "$STUB/n")" -eq 3 ] || fail "65 URLs (one repeated, one blank line) were not 3 calls of at most 30"
for i in 1 2 3; do
  jq -e '.files | length <= 30 and length > 0' "$STUB/body.$i" >/dev/null || fail "call $i has no 1 to 30 files"
done
cat "$STUB"/body.? | jq -s -e '[.[].files[]] | length == 65 and (unique | length) == 65' >/dev/null || fail "the calls do not carry the 65 URLs once each"
grep -qx 'https://api.test/zones/zone1/purge_cache' "$STUB/args" || fail "the call is not to the zone's purge_cache"
grep -q 'tok-secret' "$STUB/args" && fail "the token is in an argument"
grep -q 'Bearer tok-secret' "$STUB/stdin.1" || fail "the token does not reach curl on its standard input"
grep -rq 'tok-secret' "$STUB/stdout" "$STUB/stderr" && fail "the token was printed"

# a 503 and a 429 are retried, then it purges
echo https://dl.test/a >"$work/one"
run "$work/one" "503 x" "429 x" "200 $ok" || fail "a 503 then a 429 were not retried"
[ "$(cat "$STUB/n")" -eq 3 ] || fail "a 503, a 429 and a 200 were not 3 calls"

# 5xx for ever: the first call and three retries, then a failure
run "$work/one" "500 x" "500 x" "500 x" "500 x" "200 $ok" && fail "a 500 four times passed"
[ "$(cat "$STUB/n")" -eq 4 ] || fail "a 500 was not tried 4 times"

# a 4xx is not retried
run "$work/one" "403 {}" "200 $ok" && fail "a 403 passed"
[ "$(cat "$STUB/n")" -eq 1 ] || fail "a 403 was retried"

# "success": false with a 200
run "$work/one" '200 {"success":false,"errors":[{"code":1}]}' && fail "success false passed"
grep -q '"code":1' "$STUB/stderr" || fail "the errors of a failed call are not reported"

# no URL
: >"$work/none"
run "$work/none" && fail "an empty list passed"

echo "purge-cache-test: ok"
