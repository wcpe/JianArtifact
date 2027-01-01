#!/usr/bin/env bash
# 在一次性本地仓库中验证实际发布脚本，不调用 GitHub 或镜像仓库。
set -euo pipefail
resolver="$(cd "$(dirname "$0")" && pwd)/release-meta.sh"
fixture="$(mktemp -d)"
trap 'rm -rf -- "$fixture"' EXIT
cd "$fixture"
git init -q -b main
git config core.autocrlf false
git config user.name tester
git config user.email tester@example.com
echo 1.2.3 > VERSION
git add VERSION
git commit -qm '版本提交'
release_sha="$(git rev-parse HEAD)"
git tag -a v1.2.3 -m '正式标签'
git tag v1.2.4
git clone -q --local . snapshot-src
echo 1.2.4 > VERSION
git commit -qam '后续提交'
export GITHUB_REPOSITORY=Example/Project GITHUB_OUTPUT="$fixture/outputs"
export GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main
GITHUB_SHA="$(git rev-parse HEAD)"
export GITHUB_SHA
git update-ref refs/remotes/origin/main "$GITHUB_SHA"

resolve() {
  : > "$GITHUB_OUTPUT"
  RELEASE_CHANNEL="$1" RELEASE_VERSION="$2" RELEASE_PR_NUMBER="${3:-}" bash "$resolver"
}
expect() {
  grep -Fxq "$1" "$GITHUB_OUTPUT" || { echo "缺少预期输出 $1" >&2; exit 1; }
}
reject() {
  if resolve "$@" 2>error.log; then
    echo "错误接受了发布参数 $*" >&2
    exit 1
  fi
  [[ ! -s "$GITHUB_OUTPUT" ]]
}

reject release ""
reject release 1.2.4
reject release 1.2.5
reject release 1.2.3-rc.1
resolve release 1.2.3
expect "target_sha=$release_sha"
expect release_tag=v1.2.3
expect image_tag=1.2.3
expect prerelease=false

reject snapshot ""
reject snapshot "  "
reject snapshot "bad/1"
reject snapshot "1.2.3" "abc"
resolve snapshot 1.2.3-dev.1
expect release_tag=snapshot-1.2.3-dev.1
expect image_tag=snapshot-1.2.3-dev.1
expect prerelease=true
resolve snapshot 0.13.0-dev.pr145 145
expect "target_sha=$release_sha"
expect version=0.13.0-dev.pr145
expect release_tag=pr-145-0.13.0-dev.pr145
expect image_tag=pr-145-0.13.0-dev.pr145
git tag pr-145-0.13.0-dev.pr145 "$GITHUB_SHA"
reject snapshot 0.13.0-dev.pr145 145

reject latest ""
export GITHUB_EVENT_NAME=push
reject release 1.2.3
reject snapshot 1.2.3
resolve latest ""
expect "target_sha=$GITHUB_SHA"
expect "version=1.2.4-latest.${GITHUB_SHA:0:7}"
expect release_tag=latest
expect image_tag=latest
expect prerelease=true
GITHUB_REF=refs/heads/other reject latest ""
git update-ref refs/remotes/origin/main "$release_sha"
reject latest ""
echo "发布版本和标签回归检查通过"
