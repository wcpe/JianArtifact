import { createContext, useCallback, useContext, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { getRepositoryTree, searchAssets, type TreeEntry } from "../api/endpoints";
import { ApiError } from "../api/client";
import type { Repository } from "../api/types";
import { groupHits, splitCoordinate, type Artifact, type Tool, type Item } from "./model";

export type FileRef = { repo: string; path: string; file?: TreeEntry["files"][number] };
interface PublicState {
  pending: boolean;
  positions: Map<string, { top: number; focus?: string }>;
  refresh: () => void;
  deny: (error: ApiError) => void;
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
  const deny = useContext(PublicContext)?.deny;
  const [attempt, retry] = useState(0);
  const [stopped, stop] = useState<{ key: typeof load; attempt: number }>();
  const cancelled = stopped?.key === load && stopped.attempt === attempt;
  const cancel = useCallback(() => stop({ key: load, attempt }), [load, attempt]);
  const [result, set] = useState<{
    key: typeof load;
    attempt: number;
    data?: T;
    error?: unknown;
  }>();
  useEffect(() => {
    if (!load || cancelled) return;
    const c = new AbortController();
    const timer = window.setTimeout(() => {
      void load(c.signal).then(
        (data) => {
          if (!c.signal.aborted) set({ key: load, attempt, data });
        },
        (error) => {
          if (c.signal.aborted) return;
          // 公共读取一旦拒绝就退出整棵视图，不在旧清单旁短暂显示拒绝提示。
          if (deny && error instanceof ApiError && [401, 403].includes(error.status)) {
            deny(error);
            return;
          }
          set({ key: load, attempt, error });
        },
      );
    }, delay);
    return () => {
      window.clearTimeout(timer);
      c.abort();
    };
  }, [load, delay, attempt, cancelled, deny]);
  const active = result?.key === load && result.attempt === attempt ? result : undefined;
  const reload = useCallback(() => retry((n) => n + 1), []);
  return {
    data: cancelled ? undefined : active?.data,
    error: cancelled ? undefined : active?.error,
    loading: !!load && !active && !cancelled,
    retry: reload,
    cancel,
    cancelled,
  };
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
  const { repos, pending, refresh } = usePortal();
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
    if (!enabled || pending) return null;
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
      const empty = {
        rows: [] as Artifact[],
        total: 0,
        members: 0,
        memberSize: 100,
        facets: [] as { repository: string; count: number }[],
        truncated: false,
        literal: false,
      };
      if (!source.length || (repo && !formats.has(repo))) return empty;
      const exact = coordinate ? null : splitCoordinate(q);
      // 结构化等值检索不依赖路径前缀，也不会把用户手输的高级表达式拆散重组。
      const expression =
        exact || coordinate || !q.trim()
          ? [...new Set(formats.values())].map((f) => "format:" + f).join(" ")
          : q.trim();
      const search = (literal: boolean) =>
        searchAssets({
          q: literal ? q.trim() : expression,
          repository: repo,
          group_by: "package",
          package_scope: "repository",
          package_kind: literal ? kind : kind || exact?.kind,
          coordinate: literal ? undefined : coordinate || exact?.name,
          package_version: literal ? undefined : version || exact?.version,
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
      let result = await search(false);
      // 带冒号的普通文件名也能形似坐标。先完成精确匹配，零命中时再走原始检索。
      const literal = !!exact && !result.packageTotal && !result.packages?.length;
      if (literal && !signal.aborted) result = await search(true);
      const packages = result.packages ?? [];
      // 每个服务端包独立投影。不能再按当前页隐藏或合并相邻条目，否则页长和总数不一致。
      const rows = packages.flatMap((p) => groupHits([p], formats, coordinate || literal ? "" : q));
      return {
        rows,
        facets: (result.facets ?? []).filter((f) => formats.has(f.repository)),
        truncated: !!result.aggregation?.truncated,
        literal,
        total: result.packageTotal ?? rows.length,
        members: packages[0]?.fileCount ?? 0,
        memberSize: result.memberPageSize ?? 100,
      };
    };
  }, [
    q,
    pending,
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
  const result = useLoad(load, q ? 200 : 0);
  useEffect(() => {
    if (result.error || (result.data && !result.data.total)) refresh();
  }, [refresh, result.data, result.error]);
  return result;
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
