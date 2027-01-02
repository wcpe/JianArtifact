import { useEffect } from "react";
import { invalidateAsyncCache } from "./useAsync";

// 仓库写入也可能改变聚合仓与多个筛选列表。只刷新仓库视图，避免重置其他页面的编辑中数据。
const REPOSITORY_CHANGE = "jianartifact:repositories-changed";
export function repositoryChanged() {
  for (const prefix of [
    "repositories:all:",
    "repo:detail:",
    "repositories:options",
    "dashboard:repos",
  ]) {
    invalidateAsyncCache(prefix);
  }
  window.dispatchEvent(new Event(REPOSITORY_CHANGE));
}

export function useRepositoryRefresh(reload: () => void) {
  useEffect(() => {
    window.addEventListener(REPOSITORY_CHANGE, reload);
    return () => window.removeEventListener(REPOSITORY_CHANGE, reload);
  }, [reload]);
}
