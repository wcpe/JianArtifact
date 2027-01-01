import { createContext, useCallback, useContext, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { getRepositoryTree, searchAssets, type TreeEntry } from "../api/endpoints";
import type { Repository } from "../api/types";
import { groupHits, queryFor, type Artifact, type Tool, type Item } from "./model";

export type FileRef = { repo: string; path: string; file?: TreeEntry["files"][number] };
interface PublicState {
  repos: Repository[];
  pinned: string[];
  kit: Item[];
  setKit: React.Dispatch<React.SetStateAction<Item[]>>;
  showFile: (f: FileRef) => void;
  details: (a: Artifact, v: string) => void;
  tool: (a: Artifact) => Tool;
  chooseTool: (t: Tool) => void;
  small: boolean;
}
export const PublicContext = createContext<PublicState | null>(null);
export function usePortal() {
  const ctx = useContext(PublicContext);
  if (!ctx) throw new Error("Missing portal provider");
  return ctx;
}
export function useLabels() {
  return useTranslation(undefined, { keyPrefix: "portal" }).t;
}

// 查询变化时立即隐藏前一份结果，忽略过期响应，同时真正中止网络请求。
export function useLoad<T>(load: ((signal: AbortSignal) => Promise<T>) | null, delay = 0) {
  const [attempt, retry] = useState(0);
  const [result, set] = useState<{
    key: typeof load;
    attempt: number;
    data?: T;
    error?: unknown;
  }>();
  useEffect(() => {
    if (!load) return;
    const c = new AbortController();
    const timer = window.setTimeout(() => {
      void load(c.signal).then(
        (data) => {
          if (!c.signal.aborted) set({ key: load, attempt, data });
        },
        (error) => {
          if (!c.signal.aborted) set({ key: load, attempt, error });
        },
      );
    }, delay);
    return () => {
      window.clearTimeout(timer);
      c.abort();
    };
  }, [load, delay, attempt]);
  const active = result?.key === load && result.attempt === attempt ? result : undefined;
  const reload = useCallback(() => retry((n) => n + 1), []);
  return { data: active?.data, error: active?.error, loading: !!load && !active, retry: reload };
}
export function useResults(q: string, repo?: string, enabled = true) {
  const { repos } = usePortal();
  const load = useMemo(
    () =>
      enabled
        ? async (signal: AbortSignal) => {
            const formats = new Map(repos.map((r) => [r.name, r.format]));
            if (!formats.size || (repo && !formats.has(repo)))
              return { rows: [], truncated: false };
            // 搜索接口要求非空表达式。首页按实际启用的格式取有界的聚合，禁止全仓逐文件预载。
            const expression =
              queryFor(q) || [...new Set(formats.values())].map((f) => "format:" + f).join(" ");
            const result = await searchAssets({
              q: expression,
              repository: repo,
              group_by: "package",
              order: "relevance",
              page_size: 1,
              signal,
              anonymous: true,
            });
            const rows = groupHits(result.packages ?? [], formats, q);
            if (!q) rows.sort((a, b) => b.date.localeCompare(a.date));
            return { rows, truncated: !!result.aggregation?.truncated };
          }
        : null,
    [q, repo, enabled, repos],
  );
  return useLoad(load, q ? 210 : 0);
}
export function useDirectory(repo: string, prefix: string, enabled = true) {
  const load = useMemo(
    () =>
      enabled && repo
        ? (signal: AbortSignal) => getRepositoryTree(repo, prefix, { signal, anonymous: true })
        : null,
    [repo, prefix, enabled],
  );
  return useLoad(load);
}
