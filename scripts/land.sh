#!/usr/bin/env bash
# Run shell commands in the main Tandem checkout while holding its landing lock,
# so two agents never merge, test, push, tag, or redeploy master at once.
#
#   scripts/land.sh 'git merge --no-edit tandem/master/foo && go test ./internal/x/ && git push origin master && ./redeploy.sh'
#
# Works from any worktree: the lock and the checkout are found through the
# shared Git directory. A second caller waits (up to TANDEM_LAND_WAIT seconds,
# default 1800), then runs against whatever the first one left, so its commands
# should re-check state (git fetch, git log master..origin/master) rather than
# assume it. scripts/sync-upstream.sh (redeploy.sh, the daemon's update action)
# takes the same lock unless it runs inside this one.

set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "usage: scripts/land.sh '<shell commands>'" >&2
  exit 2
fi

common="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --path-format=absolute --git-common-dir)"
checkout="$(dirname "$common")"
lock="$common/tandem-land.lock"

exec 9>>"$lock"
if ! flock -n 9; then
  echo "land: waiting for the landing lock, held by: $(cat "$lock" 2>/dev/null || echo unknown)" >&2
  if ! flock -w "${TANDEM_LAND_WAIT:-1800}" 9; then
    echo "land: gave up waiting for $lock" >&2
    exit 1
  fi
  echo "land: acquired the landing lock" >&2
fi
printf 'pid %s, cwd %s, since %s\n' "$$" "$PWD" "$(date -Is)" >"$lock"

cd "$checkout"
TANDEM_LAND_LOCKED=1 bash -c "$1"
