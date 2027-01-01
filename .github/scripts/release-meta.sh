#!/usr/bin/env bash
# 在执行工作流的提交中解析发布目标，后续任务只检出解析好的 SHA。
set -euo pipefail

fail() {
  echo "发布参数错误：$*" >&2
  exit 1
}

version="${RELEASE_VERSION:-}"
pr="${RELEASE_PR_NUMBER:-}"
stable_pattern='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
preview=true
case "$RELEASE_CHANNEL" in
  release)
    [[ "$GITHUB_EVENT_NAME" == workflow_dispatch && "$GITHUB_REF" == refs/heads/main ]] || fail "请从 main 手动发布正式版"
    [[ "$version" =~ $stable_pattern ]] || fail "正式版本必须填写 X.Y.Z"
    tag="v$version"
    sha="$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}")" || fail "找不到正式版本标签 $tag"
    [[ "$(git show "$sha:VERSION")" == "$version" ]] || fail "输入版本与 $tag 的 VERSION 不一致"
    name="$tag"
    image_tag="$version"
    preview=false
    ;;
  snapshot)
    [[ "$GITHUB_EVENT_NAME" == workflow_dispatch ]] || fail "快照只能手动发布"
    [[ "$version" =~ ^[0-9A-Za-z][0-9A-Za-z._-]*$ ]] || fail "必须填写快照版本，只允许字母、数字、点、下划线和连字符"
    [[ -z "$pr" || "$pr" =~ ^[1-9][0-9]*$ ]] || fail "PR 编号必须为正整数"
    [[ "$(git -C snapshot-src rev-parse --show-prefix)" == "" ]] || fail "快照源码未单独检出"
    sha="$(git -C snapshot-src rev-parse HEAD)"
    tag="snapshot-$version"
    name="开发快照 $version"
    if [[ -n "$pr" ]]; then
      tag="pr-$pr-$version"
      name="PR #$pr 开发快照 ($version)"
    fi
    git check-ref-format "refs/tags/$tag" || fail "快照标签格式无效"
    if existing="$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}")" && [[ "$existing" != "$sha" ]]; then
      fail "该快照版本已用于其他提交，请更换版本号"
    fi
    image_tag="$tag"
    ;;
  latest)
    [[ "$GITHUB_EVENT_NAME" == push && "$GITHUB_REF" == refs/heads/main ]] || fail "仅 main 推送可更新 latest"
    sha="$(git rev-parse HEAD)"
    [[ "$sha" == "$GITHUB_SHA" && "$sha" == "$(git rev-parse refs/remotes/origin/main)" ]] || fail "该提交已不是 main 分支头"
    base="$(cat VERSION)"
    [[ "$base" =~ $stable_pattern ]] || fail "VERSION 应为 X.Y.Z"
    version="$base-latest.${sha:0:7}"
    tag=latest
    name="主线预览 ($version)"
    image_tag=latest
    ;;
  *) fail "未知发布频道" ;;
esac

[[ ${#image_tag} -le 128 ]] || fail "生成的镜像标签超过 128 个字符"
{
  echo "version=$version"
  echo "target_sha=$sha"
  echo "release_tag=$tag"
  echo "release_name=$name"
  echo "prerelease=$preview"
  echo "image_name=${GITHUB_REPOSITORY,,}"
  echo "image_tag=$image_tag"
} >> "$GITHUB_OUTPUT"
printf '频道=%s 版本=%s 提交=%s 标签=%s 镜像标签=%s\n' "$RELEASE_CHANNEL" "$version" "$sha" "$tag" "$image_tag"
