#!/usr/bin/env bash
# repository-kept-test.sh checks packaging/repository-kept.sh against a gh that answers from files:
# the newest artifact of this repository that has not expired, none, a list and a download that fail.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tool=$here/repository-kept.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"

fail() { echo "repository-kept-test: $*" >&2; exit 1; }

# The stub lists $STUB/list, and downloads the folder $STUB/run/<id> where --dir says. It answers
# only for the artifact repository-packages of the repository.
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
if [ "$1" = api ]; then
  [ "$2" = "repos/o/r/actions/artifacts?name=repository-packages&per_page=100" ] || exit 1
  cat "$STUB/list"
  exit
fi
id=$3
name=
while [ "$#" -gt 0 ]; do
  [ "$1" = --dir ] && dir=$2
  [ "$1" = --name ] && name=$2
  shift
done
[ "$name" = repository-packages ] || exit 1
cp "$STUB/run/$id"/* "$dir/"
STUB
chmod +x "$work/bin/gh"
export PATH=$work/bin:$PATH STUB=$work/stub GITHUB_REPOSITORY=o/r

# artifact <run> <created> <expired> <head repository>
artifact() {
  printf '{"expired": %s, "created_at": "%s", "workflow_run": {"id": %s, "repository_id": 1, "head_repository_id": %s}}' "$3" "$2" "$1" "$4"
}
mkdir -p "$STUB/run/11" "$STUB/run/12"
printf 'old' >"$STUB/run/11/a.deb"
printf 'new' >"$STUB/run/12/a.deb"
printf '{"artifacts": [%s, %s, %s, %s]}' \
  "$(artifact 12 2026-02-02 false 1)" "$(artifact 11 2026-01-01 false 1)" \
  "$(artifact 13 2026-03-03 true 1)" "$(artifact 14 2026-04-04 false 2)" >"$STUB/list"
"$tool" "$work/out1" 2>/dev/null || fail "the newest artifact was not read"
[ "$(cat "$work/out1/a.deb")" = new ] || fail "not the newest unexpired artifact of this repository"

echo '{"artifacts": []}' >"$STUB/list"
"$tool" "$work/out2" 2>/dev/null || fail "no artifact failed the run"
[ -d "$work/out2" ] || fail "no artifact did not leave a folder"
[ -z "$(ls "$work/out2")" ] || fail "no artifact did not leave an empty folder"

printf '{"artifacts": [%s]}' "$(artifact 15 2026-05-05 false 1)" >"$STUB/list"
"$tool" "$work/out3" >/dev/null 2>&1 || fail "a download that fails failed the run"

echo 'not json' >"$STUB/list"
"$tool" "$work/out4" >/dev/null 2>&1 || fail "a list that cannot be read failed the run"
echo "repository-kept-test: ok"
