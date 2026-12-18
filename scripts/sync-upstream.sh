#!/usr/bin/env bash
# Fast-forward this source checkout's current branch to its upstream, so a
# release pushed from another machine reaches the running source build.
#
# Never merges or rebases. Exit status:
#   0  up to date, or fast-forwarded
#   3  diverged: the branch has local commits its upstream lacks (needs a merge)
#   4  blocked: detached HEAD, no upstream, or uncommitted changes to tracked files
#   1  anything else (fetch failed, timed out waiting for the landing lock, ...)
# Used by redeploy.sh and by the daemon's update action (internal/updater).
#
# Holds scripts/land.sh's landing lock (unless already inside it), so an update
# waits for an agent mid-merge instead of seeing its half-landed master.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

if [[ -z "${TANDEM_LAND_LOCKED:-}" ]]; then
  lock="$(git rev-parse --path-format=absolute --git-common-dir)/tandem-land.lock"
  exec 9>>"$lock"
  if ! flock -n 9; then
    echo "sync-upstream: waiting for the landing lock, held by: $(cat "$lock" 2>/dev/null || echo unknown)"
    if ! flock -w "${TANDEM_LAND_WAIT:-1800}" 9; then
      echo "sync-upstream: gave up waiting for $lock" >&2
      exit 1
    fi
  fi
fi

branch="$(git symbolic-ref --quiet --short HEAD)" || {
  echo "sync-upstream: HEAD is detached; not updating" >&2
  exit 4
}
upstream="$(git rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null)" || {
  echo "sync-upstream: $branch has no upstream branch; not updating" >&2
  exit 4
}
remote="$(git config "branch.$branch.remote")"

if ! GIT_TERMINAL_PROMPT=0 timeout 60 git fetch --quiet --tags "$remote"; then
  echo "sync-upstream: git fetch $remote failed" >&2
  exit 1
fi

if git merge-base --is-ancestor '@{upstream}' HEAD; then
  echo "sync-upstream: $branch already contains $upstream"
  exit 0
fi
if ! git merge-base --is-ancestor HEAD '@{upstream}'; then
  ahead="$(git rev-list --count '@{upstream}..HEAD')"
  behind="$(git rev-list --count 'HEAD..@{upstream}')"
  echo "sync-upstream: $branch has diverged from $upstream ($ahead local, $behind upstream commits); it needs a merge" >&2
  exit 3
fi
if [[ -n "$(git status --porcelain --untracked-files=no)" ]]; then
  echo "sync-upstream: $branch has uncommitted changes to tracked files; not fast-forwarding to $upstream" >&2
  exit 4
fi

before="$(git rev-parse --short HEAD)"
git merge --ff-only --quiet '@{upstream}'
echo "sync-upstream: fast-forwarded $branch from $before to $(git rev-parse --short HEAD) ($upstream)"
