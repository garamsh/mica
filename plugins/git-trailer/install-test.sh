#!/usr/bin/env bash
# install-test.sh runs the git-trailer Feature's install.sh as a build runs it, with the prefix and
# the root in a temporary directory, and then makes commits with the real git against the system
# configuration it wrote. It checks that COMMIT_TRAILERS's lines are in a commit once, also
# after an amend, that a commit made with the variable unset or empty has the message it was given,
# that a line that is not a trailer is left out, that a repository's own prepare-commit-msg and
# pre-commit hooks still run and get the arguments and standard input git gave a commit-msg and a
# pre-push, that a message of only comments given to the editor still aborts the commit while a -m
# message that starts with # gets the trailer, that a core.hooksPath of the repository or the user
# replaces the hooks with no trailer and nothing broken, that a failing pre-commit hook of the
# repository still stops the commit,
# that git is asked of apt only where the base lacks it, and the Feature's members.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"

git_path=$(dirname "$(command -v git)")
ln -s "$(command -v git)" "$work/tools/git"
ln -s "$(command -v install)" "$work/tools/install"

p=$(run)
[ ! -s "$work/log.apt" ] || fail "apt-get ran on a base with git: $(cat "$work/log.apt")"
[ "$(git config --file "$p/etc/gitconfig" core.hooksPath)" = "$p/lib/git-trailer/hooks" ] \
  || fail "the system configuration names $(cat "$p/etc/gitconfig")"
for hook in prepare-commit-msg pre-commit commit-msg pre-push post-checkout; do
  [ -x "$p/lib/git-trailer/hooks/$hook" ] || fail "the hooks directory has no executable $hook"
done

# git runs every command below with only the system configuration the install wrote.
export GIT_CONFIG_SYSTEM=$p/etc/gitconfig GIT_CONFIG_GLOBAL=/dev/null HOME=$work
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.test GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.test
export PATH=$git_path:$PATH
unset COMMIT_TRAILERS
repo=$work/repo
git init -q "$repo"
cd "$repo"
git config commit.gpgsign false

count() { git log -1 --format=%B | grep -cxF "$1" || true; }

trailer='Acting-As: bot-1'
echo a >a; git add a
COMMIT_TRAILERS=$trailer git commit -q -m first
[ "$(count "$trailer")" = 1 ] || fail "the commit has the trailer $(count "$trailer") times: $(git log -1 --format=%B)"
echo b >>a
COMMIT_TRAILERS=$trailer git commit -q -a --amend --no-edit
[ "$(count "$trailer")" = 1 ] || fail "the amended commit has the trailer $(count "$trailer") times: $(git log -1 --format=%B)"
echo c >>a
COMMIT_TRAILERS=$trailer git commit -q -a --amend -m 'a new message'
[ "$(count "$trailer")" = 1 ] || fail "the reworded commit has the trailer $(count "$trailer") times: $(git log -1 --format=%B)"

# Two lines, one of them already in the message, and a line that is not a trailer.
echo d >>a
COMMIT_TRAILERS=$'Acting-As: bot-1\nSigned-Off-By: x <x@example.test>\nnot a trailer' \
  git commit -q -a -m $'second\n\nAnother-Key: v\nAnother-Key: w'
[ "$(count "$trailer")" = 1 ] && [ "$(count 'Signed-Off-By: x <x@example.test>')" = 1 ] || fail "two lines: $(git log -1 --format=%B)"
if git log -1 --format=%B | grep -q 'not a trailer'; then fail "a line that is not a trailer was written"; fi

# The variable unset or empty leaves the message as it was given.
echo unset >>a
git commit -q -a -m "message unset"
[ "$(git log -1 --format=%B)" = "message unset" ] || fail "the unset variable changed the message to $(git log -1 --format=%B)"
echo empty >>a
COMMIT_TRAILERS= git commit -q -a -m "message empty"
[ "$(git log -1 --format=%B)" = "message empty" ] || fail "the empty variable changed the message to $(git log -1 --format=%B)"

# The repository's own hooks run, with the arguments git gave, and its failure stops the commit.
mkdir -p .git/hooks
printf '#!/bin/sh\necho "repo prepare $*" >>"%s/hook.log"\n' "$work" >.git/hooks/prepare-commit-msg
printf '#!/bin/sh\necho "repo pre-commit" >>"%s/hook.log"\n' "$work" >.git/hooks/pre-commit
chmod +x .git/hooks/*
: >"$work/hook.log"
echo e >>a
COMMIT_TRAILERS=$trailer git commit -q -a -m third
[ "$(count "$trailer")" = 1 ] || fail "the trailer is not in a commit that runs the repository's hooks: $(git log -1 --format=%B)"
grep -q '^repo prepare ' "$work/hook.log" || fail "the repository's prepare-commit-msg did not run: $(cat "$work/hook.log")"
grep -qx 'repo pre-commit' "$work/hook.log" || fail "the repository's pre-commit did not run: $(cat "$work/hook.log")"
printf '#!/bin/sh\nexit 1\n' >.git/hooks/pre-commit
echo f >>a
if git commit -q -a -m fourth 2>/dev/null; then fail "a failing pre-commit hook of the repository did not stop the commit"; fi

rm .git/hooks/pre-commit
# A -m message that starts with # is text, not a comment.
echo i >>a
COMMIT_TRAILERS=$trailer git commit -q -a -m '#1337 add the plugin'
[ "$(count "$trailer")" = 1 ] || fail "a message starting with # has the trailer $(count "$trailer") times: $(git log -1 --format=%B)"

# -e opens the editor on a -m message, and one that is empty is still empty there.
echo j >>a
if COMMIT_TRAILERS=$trailer GIT_EDITOR=true git commit -q -a -e -m '' 2>/dev/null; then fail "a commit with -e and an empty -m message was made: $(git log -1 --format=%B)"; fi
git reset -q
echo k >>a
COMMIT_TRAILERS=$trailer GIT_EDITOR=true git commit -q -a -e -m 'with an editor'
[ "$(count "$trailer")" = 1 ] || fail "a -e commit has the trailer $(count "$trailer") times: $(git log -1 --format=%B)"

# A message that is empty but for comments and whitespace is still empty: the commit aborts.
echo g >>a
if COMMIT_TRAILERS=$trailer GIT_EDITOR=true git commit -q -a 2>/dev/null; then fail "a commit with an empty message was made: $(git log -1 --format=%B)"; fi
git reset -q

# Every other hook gets its arguments and standard input through the pass-through. A repository's
# commit-msg gets its message file, and its pre-push the remote's name and URL and, on standard
# input, the refs to push.
printf '#!/bin/sh\ncat "$1" >"%s/commit-msg.seen"\n' "$work" >.git/hooks/commit-msg
printf '#!/bin/sh\nprintf "%%s\\n" "$*" >"%s/pre-push.args"\ncat >"%s/pre-push.stdin"\n' "$work" "$work" >.git/hooks/pre-push
printf '#!/bin/sh\nexit 0\n' >.git/hooks/pre-commit
chmod +x .git/hooks/*
git init -q --bare "$work/remote.git"
echo h >>a
git commit -q -a -m 'to push'
grep -q '^to push$' "$work/commit-msg.seen" || fail "the repository's commit-msg did not get its message file: $(cat "$work/commit-msg.seen")"
git push -q "$work/remote.git" HEAD:refs/heads/main
[ "$(cat "$work/pre-push.args")" = "$work/remote.git $work/remote.git" ] || fail "the repository's pre-push got the arguments $(cat "$work/pre-push.args")"
[ "$(cut -d' ' -f1,3 "$work/pre-push.stdin")" = "HEAD refs/heads/main" ] || fail "the repository's pre-push got the standard input $(cat "$work/pre-push.stdin")"

# A repository with a core.hooksPath of its own replaces the system one, as a global one does: its
# hooks run, the commit is made, and no trailer is added.
mkdir "$work/own-hooks"
printf '#!/bin/sh\necho ran >>"%s/own.log"\n' "$work" >"$work/own-hooks/pre-commit"
chmod +x "$work/own-hooks/pre-commit"
for scope in --local --global; do
  [ "$scope" = --global ] && export GIT_CONFIG_GLOBAL=$work/global.gitconfig
  git config "$scope" core.hooksPath "$work/own-hooks"
  : >"$work/own.log"
  echo "$scope" >>a
  COMMIT_TRAILERS=$trailer git commit -q -a -m "own $scope" || fail "a commit under a $scope core.hooksPath failed"
  [ "$(cat "$work/own.log")" = ran ] || fail "the pre-commit of a $scope core.hooksPath did not run"
  [ "$(git log -1 --format=%B)" = "own $scope" ] || fail "a $scope core.hooksPath left $(git log -1 --format=%B)"
  [ "$scope" = --local ] && git config --unset core.hooksPath
done

# A base without git has apt-get install it.
cd "$feature"
rm "$work/tools/git"
# The stand-in apt-get puts git on the PATH, as installing the package does.
printf '#!/bin/sh\necho "$*" >>"$LOG.apt"\n[ "$1" != install ] || ln -s "%s" "%s/tools/git"\n' "$git_path/git" "$work" >"$work/bin/apt-get"
run >/dev/null
[ "$(cat "$work/log.apt")" = $'update\ninstall -y --no-install-recommends git' ] || fail "a base without git ran apt-get as $(cat "$work/log.apt")"
check_feature

echo "install-test: the git-trailer Feature added the trailer to a commit once, also after an amend, changed no message with the variable unset or empty, and kept the repository's own hooks"
