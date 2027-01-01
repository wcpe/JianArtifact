import { createContext, useCallback, useContext, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { getRepositoryTree, searchAssets, type TreeEntry } from "../api/endpoints";
import type { Repository } from "../api/types";
import { groupHits, splitCoordinate, type Artifact, type Tool, type Item } from "./model";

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
interface ResultOptions {
  page?: number;
  pageSize?: number;
  memberPage?: number;
  repo?: string;
  sources?: string[];
  format?: string;
  sort?: string;
  hideSnapshots?: boolean;
  kind?: string;
  coordinate?: string;
  version?: string;
  enabled?: boolean;
}

export function useResults(q: string, options: ResultOptions = {}) {
  const { repos } = usePortal();
  const {
    page = 1,
    pageSize = 8,
    memberPage = 1,
    sort = "match",
    repo,
    format,
    hideSnapshots,
    kind,
    coordinate,
    version,
    enabled = true,
  } = options;
  const selected = JSON.stringify(options.sources ?? []);
  const load = useMemo(() => {
    if (!enabled) return null;
    return async (signal: AbortSignal) => {
      const formats = new Map(repos.map((r) => [r.name, r.format]));
      const sourceNames = JSON.parse(selected) as string[];
      const source = repos
        .filter(
          (r) =>
            (!format || r.format === format) &&
            (!sourceNames.length || sourceNames.includes(r.name)),
        )
        .map((r) => r.name);
      const empty = { rows: [] as Artifact[], total: 0, members: 0, memberSize: 100 };
      if (!source.length || (repo && !formats.has(repo))) return empty;
      const exact = coordinate ? null : splitCoordinate(q);
      // 结构化等值检索不依赖路径前缀，也不会把用户手输的高级表达式拆散重组。
      const expression =
        exact || coordinate || !q.trim()
          ? [...new Set(formats.values())].map((f) => "format:" + f).join(" ")
          : q.trim();
      const result = await searchAssets({
        q: expression,
        repository: repo,
        group_by: "package",
        package_scope: "repository",
        package_kind: kind || exact?.kind,
        coordinate: coordinate || exact?.name,
        package_version: version || exact?.version,
        source: sourceNames.length || format ? source : undefined,
        hide_snapshots: hideSnapshots,
        member_page: memberPage,
        sort: sort === "date" ? "updated" : sort === "name" ? "name" : undefined,
        order: sort === "date" ? "desc" : sort === "name" ? "asc" : "relevance",
        page,
        page_size: pageSize,
        signal,
        anonymous: true,
      });
      const packages = result.packages ?? [];
      // 每个服务端包独立投影。不能再按当前页隐藏或合并相邻条目，否则页长和总数不一致。
      const rows = packages.flatMap((p) => groupHits([p], formats, coordinate ? "" : q));
      return {
        rows,
        total: result.packageTotal ?? rows.length,
        members: packages[0]?.fileCount ?? 0,
        memberSize: result.memberPageSize ?? 100,
      };
    };
  }, [
    q,
    repo,
    selected,
    enabled,
    repos,
    page,
    pageSize,
    memberPage,
    sort,
    hideSnapshots,
    format,
    coordinate,
    kind,
    version,
  ]);
  return useLoad(load, q ? 200 : 0);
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
