// 全局搜索结果页：/search?q=keyword
// 支持高级表达式（-排除词 / repo: / format: / ext: / 引号短语），配筛选面板双向同步；
// 结果以的包级聚合（group_by=package&order=relevance）为主数据源，
// 渲染成「左栏包/版本/文件折叠树 + 右栏文件详情」的主从双栏。
// 窄屏（<820px）降维为单栏两级视图：列表 ⇄ 详情，浏览器返回键可回列表。
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Chip,
  Code,
  Collapse,
  Group,
  Paper,
  Pagination,
  Popover,
  Select,
  MultiSelect,
  SimpleGrid,
  Stack,
  Text,
  TextInput,
} from "@mantine/core";
import { useLocalStorage, useMediaQuery } from "@mantine/hooks";
import {
  IconAlertTriangle,
  IconArrowLeft,
  IconChevronDown,
  IconChevronUp,
  IconFilter,
  IconHelp,
  IconRefresh,
  IconSearch,
} from "@tabler/icons-react";
import { ErrorState, ForbiddenState } from "@jianartifact/ui";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useSearchParams } from "react-router-dom";

import { PageShell } from "../app/PageShell";
import { useAuth } from "../auth/AuthContext";
import { ContentSkeleton } from "../components/AsyncBoundary";
import { PackageSearchTree } from "../components/search/PackageSearchTree";
import { SearchDetailPanel } from "../components/search/SearchDetailPanel";
import { SearchProgress } from "../components/search/SearchProgress";
import { SearchSuggestInput } from "../components/search/SearchSuggestInput";
import {
  searchAssets,
  type SearchPackage,
  type SearchPackageFile,
  type SearchResult,
} from "../api/endpoints";
import { ApiError } from "../api/client";
import { useAsync } from "../hooks/useAsync";
import {
  defaultOrderFor,
  firstFileOfPackage,
  firstFileOfVersion,
  initialViewState,
  packageKey,
  resolveSelection,
  toggleInSet,
  versionKey,
  type SearchSortKey,
  type SearchSortOrder,
  type SearchViewState,
} from "../lib/searchPackage";
import {
  buildSearchExpression,
  expressionParts,
  CHECKSUM_EXTS,
  parseSearchExpression,
  splitCsv,
  type SearchExpression,
} from "../lib/searchQuery";
import { currentLocaleTag } from "../i18n/current";

const FORMAT_OPTIONS = ["maven", "raw", "npm", "docker", "cargo", "pypi", "gomod", "nuget"];

// 编辑中的尾逗号、空白和大小写由控件保存，失焦后才采用表达式的规范化展示。
function CsvFilter({
  label,
  placeholder,
  values,
  update,
}: {
  label: string;
  placeholder: string;
  values: string[];
  update: (items: string[]) => void;
}) {
  const [draft, setDraft] = useState<string>();
  return (
    <TextInput
      label={label}
      placeholder={placeholder}
      size="xs"
      value={draft ?? values.join(", ")}
      onChange={(e) => {
        setDraft(e.currentTarget.value);
        update(splitCsv(e.currentTarget.value));
      }}
      onBlur={() => setDraft(undefined)}
    />
  );
}

/** 本页唯一的窄屏断点：820px（规格 §3.10 要求同页不并存两套断点）。 */
const NARROW_QUERY = "(max-width: 51.25em)";

/**
 * 把后端 / 客户端两处超时统一判出来：
 * - 后端搜索预算耗尽返回 HTTP 504 + `search_timeout`；
 * - 客户端 15s 兜底（api/client）抛 `code=timeout`、status 0。
 * 两者都该给「超时」明确文案，而不是泛化的「加载失败」——后者会让人以为可以无脑重试。
 */
function isTimeoutError(error: ApiError): boolean {
  return error.status === 504 || error.code === "search_timeout" || error.code === "timeout";
}

interface SortPreference {
  by: SearchSortKey;
  order: SearchSortOrder;
}

/** 一次搜索的取数结果 + 它所属的关键词与取数主体（用于判定当前展示结果是否已切到新口径）。 */
interface SearchPayload {
  scope: string;
  query: string;
  /**
   * 这份结果所属的会话身份（`user:<id>` / `anon`）。
   *
   * 只带关键词是不够的：私有仓库的可见性随登录态变化，同一个关键词在不同身份下是**不同的
   * 结果集**。会话过期后重新发起的是匿名请求，若只比对关键词，上一身份的私有命中仍会被判为
   * “属于当前口径”而继续展示——这正是必须把身份写进 payload 的原因。
   */
  identity: string;
  result: SearchResult;
}

/** 排序偏好持久化键：沿用全站 `jianartifact.*` 前缀（见 i18n/language.ts、usePinnedRepos.ts）。 */
export const SEARCH_SORT_KEY = "jianartifact.search.sort";

/** 默认排序：相关度（服务端聚合序）。 */
const DEFAULT_SORT: SortPreference = { by: "relevance", order: "relevance" };

const SORT_KEYS: readonly SearchSortKey[] = [
  "relevance",
  "name",
  "repo",
  "path",
  "size",
  "updated",
];

function isSortKey(value: unknown): value is SearchSortKey {
  return typeof value === "string" && (SORT_KEYS as readonly string[]).includes(value);
}

/**
 * 校验持久化排序值：localStorage 可能残留脏值 / 旧版本值（结构不符或键越界），
 * 一律回退到默认排序，避免非法排序语义下推到服务端。
 *
 * `order:"relevance"` 只与 `by:"relevance"` 搭配时才合法（规格 §3.8）：
 * 旧值（如 `{by:"updated",order:"desc"}`）继续有效，不会被一次性清空。
 */
function sanitizeSort(value: unknown): SortPreference {
  if (value !== null && typeof value === "object") {
    const candidate = value as { by?: unknown; order?: unknown };
    if (isSortKey(candidate.by)) {
      if (candidate.by === "relevance") {
        // 相关度只有一个方向；order 是脏值也归一到默认，不给前端重排留歧义。
        return DEFAULT_SORT;
      }
      if (candidate.order === "asc" || candidate.order === "desc") {
        return { by: candidate.by, order: candidate.order };
      }
    }
  }
  return DEFAULT_SORT;
}

// 语法帮助条目：[表达式示例, 文案 key, 兜底文案]
const SYNTAX_ROWS: [string, string, string][] = [
  ["spring core", "search.helpTerms", "同时包含多个关键词"],
  ["-sources", "search.helpExclude", "排除包含该词的路径"],
  ['"my lib"', "search.helpPhrase", "引号内空格不切分"],
  ["repo:maven-releases", "search.helpRepo", "限定仓库（-repo: 排除）"],
  ["format:maven", "search.helpFormat", "限定仓库格式 raw/maven/npm"],
  ["version:1.0", "search.helpVersion", "指定版本（-version: 排除）"],
  ["ext:jar", "search.helpExt", "按扩展名筛选（-ext:sha1 排除）"],
];

export function SearchPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  // 会话身份：既是取数依赖也是缓存键的一部分（私有仓库可见性随登录态变化）。
  const { user } = useAuth();
  const [searchParams, setSearchParams] = useSearchParams();
  const pageSize = 20;
  const page = Math.max(1, parseInt(searchParams.get("page") ?? "1", 10) || 1);
  const memberPage = Math.max(1, parseInt(searchParams.get("member_page") ?? "1", 10) || 1);
  const changePage = (p: number, member = 1) => {
    const params = new URLSearchParams(searchParams);
    params.set("page", String(p));
    params.set("member_page", String(member));
    setSearchParams(params);
  };

  const q = searchParams.get("q") ?? "";
  const [input, setInput] = useState(q);
  const [filtersOpen, setFiltersOpen] = useState(false);
  const isNarrow = useMediaQuery(NARROW_QUERY) ?? false;
  // 排序偏好跨会话记忆：默认相关度，脏值回退默认。
  const [sortPref, setSortPref] = useLocalStorage<SortPreference>({
    key: SEARCH_SORT_KEY,
    defaultValue: DEFAULT_SORT,
    getInitialValueInEffect: false,
  });
  const { by: sortBy, order: sortOrder } = sanitizeSort(sortPref);
  // 排序口径的稳定标识：用于判定「排序是否真的变了」，避免把同一次渲染里的对象重建当成变化。
  const pageScope = `${sortBy}:${sortOrder}:${page}:${memberPage}`;
  // 切换排序时返回包首页，重新请求后再更新选择。
  const changeSort = (value: string | null) => {
    const next = isSortKey(value) ? value : "relevance";
    if (page !== 1 || memberPage !== 1) changePage(1);
    setSortPref({ by: next, order: defaultOrderFor(next) });
  };

  // URL 的 q 变化（如 Header 搜索栏跳转）时同步输入框
  useEffect(() => {
    setInput(q);
  }, [q]);

  // 会话身份标识：既是取数依赖、缓存键的一部分，也是结果归属与视图作废的判定依据。
  // 与 AuthContext 的身份口径保持一致（`user:<id>` / 匿名为 `anon`）。
  const identity = user ? `user:${user.id}` : "anon";

  // 排序在数据库分页前完成，页号、成员页和排序都属于请求与缓存身份。
  // 返回值把「这份数据属于哪个关键词、哪个身份」一并带上：主从视图的重置要靠它判断当前
  // 展示的是新口径的结果还是 keepPreviousData 暂留的旧结果（见下面重置 effect）。
  //
  // abortable：把 signal 透传到 searchAssets → api/client → fetch。新一次搜索发起前
  // （q 变化或点「取消搜索」）都会真的中止上一次请求，而不是只靠 active 标志丢弃响应。
  // 这里选择给 useAsync 加一个可选开关，而不是让本页自管请求状态：缓存回放、keepPreviousData、
  // 刷新失败非阻断、reload 重试这些语义本页都在用，自管等于复制一份并迟早与全局口径漂移。
  const state = useAsync<SearchPayload>(
    (signal: AbortSignal | undefined) =>
      q
        ? searchAssets({
            q,
            group_by: "package",
            sort: sortBy === "relevance" ? undefined : sortBy,
            order: sortOrder,
            page,
            page_size: pageSize,
            member_page: memberPage,
            signal,
          }).then((result) => ({
            query: q,
            scope: pageScope,
            identity,
            result,
          }))
        : Promise.resolve<SearchPayload>({
            query: q,
            scope: pageScope,
            identity,
            result: { items: [], total: 0, facets: [] },
          }),
    // 登录身份必须进依赖：私有仓库的可见性由会话决定，身份变了取数口径就变了。
    // 少了它，登录后本页不会重拉，刚登录的用户看不到自己的私有仓库命中。
    [q, user, pageScope],
    {
      // 缓存键同样要带身份：asyncCache 是模块级 Map，只在 AuthContext 观察到身份变化时整体清空；
      // 键里不带身份时，匿名与登录两种口径会共用同一条缓存，切账号后可能先回放上一个身份的结果。
      cacheKey: `search:package:${identity}:${pageScope}:${q}`,
      // keepPreviousData：换关键词 / 后台刷新时保留旧结果、仅后台刷新，避免整块内容被骨架替换。
      keepPreviousData: true,
      // 但旧数据的保留**不得跨身份**：缓存键只隔离得了 asyncCache，隔离不了本组件手里的
      // data state（clearAsyncCache() 清不到它）。身份一变就立刻作废，否则会话过期后上一主体
      // 的私有仓库名、路径与校验和会一直挂在界面上——新发的匿名请求失败或被取消时尤其如此。
      identityKey: identity,
      abortable: true,
    },
  );

  // 「搜索进行中」：首载（骨架屏）与换关键词 / 后台刷新都算，二者共用同一条进度条。
  const searching = state.loading || state.refreshing;

  // 当前展示的数据及其所属关键词 / 身份：keepPreviousData 期间 result 仍是上一口径的，
  // query 与 identity 也都是上一份 payload 的。
  //
  // 身份不匹配的 payload 一律当作“没有数据”：即使组件里还留着上一主体的一份 data，
  // 也不会在换身份的那一帧（effect 清空之前）被渲染出来。
  const payload = state.data !== null && state.data.identity === identity ? state.data : null;
  const dataQuery = payload?.query ?? null;
  const result = payload?.result ?? null;

  // 筛选面板与输入框双向同步：面板改动即重拼表达式写回输入框
  const expr = useMemo(() => parseSearchExpression(input), [input]);
  const updateExpr = (patch: Partial<SearchExpression>) => {
    setInput(buildSearchExpression({ ...expr, ...patch }));
  };
  const checksumsHidden = CHECKSUM_EXTS.every((x) => expr.notExts.includes(x));
  const toggleChecksums = (hide: boolean) => {
    const rest = expr.notExts.filter((x) => !CHECKSUM_EXTS.includes(x));
    updateExpr({ notExts: hide ? [...rest, ...CHECKSUM_EXTS] : rest });
  };

  // 确认一次搜索。override 供 suggest 的「包名候选」直接带着候选值发起搜索使用——
  // 那条路径上 setInput 与提交发生在同一帧，读 input 状态会读到旧值。
  const dismissRef = useRef<() => void>(null);
  const handleSubmit = (override?: string) => {
    dismissRef.current?.();
    const next = (override ?? input).trim();
    if (!next) {
      return;
    }
    if (next === q) {
      // 同口径再次提交（典型场景：取消搜索后立刻重搜、或失败后原地重试）：URL 不变就不会
      // 触发路由变化与依赖变化，必须显式重新拉取，否则点了按钮毫无反应。
      state.reload();
      return;
    }
    navigate(`/search?q=${encodeURIComponent(next)}`);
  };

  // 仓库名候选的确认语义（规格 §3.9）：复用既有的表达式拼装写回输入框，**不立即搜索**——
  // 用户可以继续追加关键词，与筛选面板 ↔ 输入框的双向同步是同一套机制，不新造状态。
  const pickRepository = (name: string) => {
    setInput(buildSearchExpression({ ...expr, repos: [name] }));
  };

  // 仓库聚合钻取：点击 chip 直接以新表达式发起搜索（单选，再点「全部」还原）
  const activeQ = useMemo(() => parseSearchExpression(q), [q]);
  const activeRepo = activeQ.repos.length === 1 ? activeQ.repos[0] : null;
  const drillRepo = (repo: string | null) => {
    const next = buildSearchExpression({ ...activeQ, repos: repo ? [repo] : [] });
    if (next.trim()) {
      navigate(`/search?q=${encodeURIComponent(next)}`);
    }
  };

  const facets = result?.facets ?? [];
  const facetTotal = facets.reduce((sum, f) => sum + f.count, 0);

  const openRepo = useCallback(
    (repository: string, highlightPath?: string) => {
      // 携带命中位置进入仓库详情，避免进仓库后再搜一遍。
      const query = highlightPath ? `?highlight=${encodeURIComponent(highlightPath)}` : "";
      navigate(`/repositories/${encodeURIComponent(repository)}${query}`);
    },
    [navigate],
  );

  // 高亮关键词：只用正向关键词（排除词不该高亮），且不区分大小写匹配。
  const keywords = useMemo(() => activeQ.terms, [activeQ]);

  // 包数组必须稳定引用：`result?.packages ?? []` 会在数据未就绪时每次渲染都造一个新空数组，
  // 让下游 useMemo（重排）与默认展开 effect 的依赖永远"在变"，进而 setState → 重渲染 → 再变，
  // 形成无限渲染循环。这里按结果对象本身缓存兜底空数组。
  const packages = useMemo(() => result?.packages ?? [], [result]);
  const sortedPackages = packages;
  const pageCount = Math.ceil((result?.packageTotal ?? 0) / pageSize);
  const memberPages = Math.ceil(
    Math.max(0, ...packages.map((p) => p.fileCount)) / (result?.memberPageSize ?? 100),
  );

  const [view, setView] = useState<SearchViewState>(() => initialViewState([]));
  const [detailOpen, setDetailOpen] = useState(false);

  // 默认展开与选中的重置口径：**只在关键词或排序换代时**重算（规格 §3.9）。
  // 同一口径下的重新取数（页眉刷新、失败后重试、缓存回放后的重拉）一律不动用户的展开态与
  // 选中项——数据对象换代不等于浏览意图失效，每来一份新 data 就套一次默认值，只会让人刚
  // 翻开的包被折叠、选中项跳回第一个包。
  //
  // 判定「换代」而不是「数据对象变了」：keepPreviousData 期间 state.data 会先换成旧口径的
  // 结果再换成新口径的，靠对象身份判断会在切换途中误重置。payload 自带所属关键词与身份，
  // 只有「关键词 + 身份」都对得上，才算「这份结果已经属于当前口径」。
  const resultReady = dataQuery === q && payload?.scope === pageScope;
  const viewScope = `${q}::${pageScope}`;
  const appliedScopeRef = useRef<string | null>(null);
  useEffect(() => {
    // 新口径的数据还没到（或当前口径本身无命中）：都不算「已套用默认视图」。
    // 尤其不能在这种情况下记录口径——否则紧接着的那次成功（重试、放宽关键词）会被判成
    // 同口径刷新而跳过默认展开与选中，界面停在一棵没有展开项的树。
    if (!resultReady || sortedPackages.length === 0) {
      return;
    }
    if (appliedScopeRef.current === viewScope) {
      return;
    }
    appliedScopeRef.current = viewScope;
    setView(initialViewState(sortedPackages));
  }, [resultReady, sortedPackages, viewScope]);

  // 身份换代：立即作废上一主体的浏览状态。
  //
  // 结果本身由 useAsync 的 identityKey 负责清空，但组件这里还独立持有展开态与选中项——
  // 它们记着上一主体的包键、仓库名与文件路径，不清就会在结果清空后继续挂在右栏 /
  // 历史标记里。`appliedScopeRef` 一并复位，让新身份的结果到达时重新套用默认视图。
  const identityRef = useRef(identity);
  useEffect(() => {
    if (identityRef.current === identity) {
      return;
    }
    identityRef.current = identity;
    appliedScopeRef.current = null;
    setView(initialViewState([]));
    setDetailOpen(false);
  }, [identity]);

  // 跨过断点回宽屏时收起单栏详情：双栏下右栏恒可见，详情态没有意义。
  useEffect(() => {
    if (!isNarrow) {
      setDetailOpen(false);
    }
  }, [isNarrow]);

  // 搜索口径换代（换关键词 / 换排序）时一并退出窄屏详情：详情态属于上一份结果，
  // 不退出的话窄屏左栏仍是 display:none，用户会以为新搜索没生效。
  // 详情态对应的那条 `searchDetail` 历史标记也要撤销——它标记的「上一屏」已随口径切换失效，
  // 留着会让返回键停在一个不存在的详情态上（只改当前历史项的状态，不动 URL）。
  useEffect(() => {
    setDetailOpen(false);
    const historyState = window.history.state as { searchDetail?: boolean } | null;
    if (historyState?.searchDetail === true) {
      window.history.replaceState({ ...historyState, searchDetail: false }, "");
    }
  }, [viewScope]);

  // 浏览器返回键回列表：进入详情时压入一条带标记的历史项，popstate 时按标记判定。
  useEffect(() => {
    if (!isNarrow) {
      return;
    }
    const onPop = () => {
      if ((window.history.state as { searchDetail?: boolean } | null)?.searchDetail !== true) {
        setDetailOpen(false);
      }
    };
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, [isNarrow]);

  const openDetail = () => {
    // 已进入详情时不重复压栈：详情内点「同版本文件」是就地切换，不该产生额外历史项。
    if (!isNarrow || detailOpen) {
      return;
    }
    setDetailOpen(true);
    // 与路由无关的一条同 URL 历史项：只为让浏览器返回键有"上一屏"可回。
    window.history.pushState({ ...(window.history.state ?? {}), searchDetail: true }, "");
  };
  const closeDetail = () => {
    setDetailOpen(false);
    if ((window.history.state as { searchDetail?: boolean } | null)?.searchDetail === true) {
      window.history.back();
    }
  };

  const selection = view.selection;
  const resolved = useMemo(
    () => resolveSelection(sortedPackages, selection),
    [sortedPackages, selection],
  );

  const selectFile = (pkg: SearchPackage, version: string | null, file: SearchPackageFile) => {
    setView((current) => ({
      ...current,
      selection: {
        packageKey: packageKey(pkg),
        version,
        repository: file.repository,
        path: file.path,
      },
    }));
    openDetail();
  };

  const selectVersion = (pkg: SearchPackage, version: string) => {
    const pkgKey = packageKey(pkg);
    const file = firstFileOfVersion(pkg, version);
    setView((current) => ({
      ...current,
      // 选中版本时顺带展开该版本（否则"选中了但看不到文件"），且不折叠其它节点。
      expandedVersions: new Set([...current.expandedVersions, versionKey(pkgKey, version)]),
      selection: file
        ? { packageKey: pkgKey, version, repository: file.repository, path: file.path }
        : current.selection,
    }));
    openDetail();
  };

  const selectFirstInPackage = (pkg: SearchPackage) => {
    const pkgKey = packageKey(pkg);
    const firstVersion = pkg.versions[0]?.version ?? null;
    const file = firstFileOfPackage(pkg);
    setView((current) => ({
      ...current,
      selection: file
        ? {
            packageKey: pkgKey,
            version: firstVersion,
            repository: file.repository,
            path: file.path,
          }
        : current.selection,
    }));
  };

  const togglePackage = (pkg: SearchPackage) => {
    const pkgKey = packageKey(pkg);
    const willExpand = !view.expandedPackages.has(pkgKey);
    setView((current) => ({
      ...current,
      expandedPackages: toggleInSet(current.expandedPackages, pkgKey),
    }));
    // 展开一个包时把选中项带进它：否则右栏还停在别的包上，主从不联动。
    if (willExpand && selection?.packageKey !== pkgKey) {
      selectFirstInPackage(pkg);
    }
  };

  const toggleVersion = (pkg: SearchPackage, version: string) => {
    const key = versionKey(packageKey(pkg), version);
    setView((current) => ({
      ...current,
      expandedVersions: toggleInSet(current.expandedVersions, key),
    }));
  };

  const toggleVersionChecksums = (pkg: SearchPackage, version: string) => {
    const key = versionKey(packageKey(pkg), version);
    setView((current) => ({
      ...current,
      expandedChecksums: toggleInSet(current.expandedChecksums, key),
    }));
  };

  const hasResult = packages.length > 0;
  const truncated = result?.aggregation?.truncated ?? false;
  const scanned = result?.aggregation?.scanned ?? 0;
  const packageTotal = result?.packageTotal ?? 0;
  const totalFiles = result?.total ?? 0;

  // 后台刷新失败的非阻断告警（与 AsyncBoundary 同一套写法）。
  //
  // 为什么必须单独渲染：本页开了 cacheKey + keepPreviousData，useAsync 的约定是「旧数据还在场
  // 时失败只置 refreshError，error 保持 null」。只看 error 会让失败彻底静默——搜 A 成功后搜 B
  // 失败，搜索框是 B、结果树却仍是 A 的内容，用户会把它当成 B 的结果；A 无命中时更会把失败
  // 显示成「B 没有结果」。这里保留旧数据、单独告知并给一键重试。
  const refreshAlert = state.refreshError ? (
    <Alert
      color="yellow"
      variant="light"
      icon={<IconAlertTriangle size={16} />}
      title={t("common.refreshFailedTitle")}
      data-testid="search-refresh-error"
    >
      <Stack gap="xs">
        <Text size="sm">
          {t("common.refreshFailedDescription")}
          {state.refreshError.message ? ` ${state.refreshError.message}` : ""}
        </Text>
        <Button
          size="xs"
          variant="light"
          color="yellow"
          w="fit-content"
          leftSection={<IconRefresh size={14} />}
          onClick={state.reload}
        >
          {t("common.retry")}
        </Button>
      </Stack>
    </Alert>
  ) : null;

  // 当前展示的仍是上一口径的结果（keepPreviousData 暂留 / 刷新失败后旧数据继续在场）：
  // 在结果区顶部点名，避免用户把上一份结果误读成新关键词的结果。
  // 刷新失败时由上一条告警统一说明「仍展示上次数据」，此处不再重复。
  const staleHint =
    result !== null && !resultReady && !state.refreshError ? (
      <Text size="xs" c="dimmed" data-testid="search-stale-results">
        {t("search.staleResultsHint")}
      </Text>
    ) : null;

  // 结果区（四态只替换这一块，搜索框与 facet 条始终在）：
  // 无权 / 失败 / 首载骨架 / 空结果 / 双栏。
  const resultArea = (() => {
    if (state.forbidden) {
      return <ForbiddenState message={t("common.forbidden")} />;
    }
    if (state.error) {
      // 超时与其它失败分开给文案：504 / search_timeout / 客户端 timeout 三类都落到
      // 「搜索超时」，其余仍走通用失败提示，避免把限流、权限、网络问题一律说成超时。
      const timedOut = isTimeoutError(state.error);
      return (
        <ErrorState
          message={timedOut ? t("search.timeoutTitle") : t("common.error")}
          description={timedOut ? t("search.timeoutDescription") : state.error.message}
          onRetry={state.reload}
          retryLabel={t("common.retry")}
        />
      );
    }
    if (payload === null) {
      // 用户取消（不是失败）：静默回到空闲态，既不显示骨架也不报错，提示可重新发起。
      if (state.cancelled) {
        return (
          <Stack align="center" gap={4} py="xl" data-testid="search-cancelled">
            <Text c="dimmed">{t("search.cancelledHint")}</Text>
          </Stack>
        );
      }
      // 双栏各自骨架：左栏 6 行、右栏 3 块（规格 §3.11）。
      return (
        <Box style={{ display: "flex", gap: 16, flex: 1, minHeight: 0 }}>
          <Box style={leftColumnStyle(isNarrow, false)}>
            <ContentSkeleton rows={6} />
          </Box>
          {!isNarrow && (
            <Box style={{ flex: 1, minWidth: 0, minHeight: 0, overflow: "auto" }}>
              <ContentSkeleton rows={3} />
            </Box>
          )}
        </Box>
      );
    }
    if (!hasResult) {
      // 上一口径本就无命中、新一次搜索又失败：此时没有任何结果可展示，
      // 再渲染「未找到匹配的制品」等于把失败说成「新关键词没有结果」，只留告警。
      if (state.refreshError) {
        return refreshAlert;
      }
      return (
        <Stack align="center" gap={4} py="xl" data-testid="search-empty">
          {page > 1 && (
            <Button size="xs" onClick={() => changePage(1)}>
              {t("portal.firstPage")}
            </Button>
          )}
          <Text c="dimmed">{t("search.noResults")}</Text>
          <Text c="dimmed" size="xs">
            {t("search.emptyHint")}
          </Text>
        </Stack>
      );
    }
    return (
      // 提示条与双栏上下叠放：提示不随左栏滚动，也不会在窄屏进详情时被 display:none 藏掉。
      <Box style={{ display: "flex", flexDirection: "column", gap: 8, flex: 1, minHeight: 0 }}>
        {refreshAlert || staleHint ? (
          <Stack gap={6}>
            {refreshAlert}
            {staleHint}
          </Stack>
        ) : null}
        <Box style={{ display: "flex", gap: 16, flex: 1, minHeight: 0 }}>
          {/* 左栏：包级折叠树。窄屏进详情时只隐藏不卸载——展开态与滚动位置得以保留。 */}
          <Box style={leftColumnStyle(isNarrow, isNarrow && detailOpen)}>
            {/* 工具条吸顶：计数 + 排序。滚动容器内的 sticky，树从它下面滚过。 */}
            <Box
              style={{
                position: "sticky",
                top: 0,
                zIndex: 2,
                background: "var(--mantine-color-body)",
                borderBottom: "1px solid var(--mantine-color-default-border)",
                paddingBottom: 6,
              }}
            >
              <Group justify="space-between" gap="xs" wrap="nowrap" align="flex-end">
                <Stack gap={2} style={{ minWidth: 0 }}>
                  <Text size="sm" c="dimmed">
                    {t("search.resultSummary", {
                      files: totalFiles.toLocaleString(currentLocaleTag()),
                      packages: `${truncated ? "≥" : ""}${packageTotal.toLocaleString(currentLocaleTag())}`,
                    })}
                  </Text>
                  {truncated && (
                    // 提示分两层意思：①计数只是下界；②按路径排序靠后的包整包缺席。
                    // 后者用文字点明，否则用户会把「左侧看不到」误读成「该仓库没有命中」。
                    <Group gap={4} wrap="nowrap" align="flex-start">
                      <IconAlertTriangle
                        size={12}
                        color="var(--mantine-color-yellow-7)"
                        style={{ flexShrink: 0, marginTop: 2 }}
                      />
                      <Text size="xs" c="yellow.8" data-testid="search-aggregation-truncated">
                        {t("search.aggregationTruncated", { scanned })}
                      </Text>
                    </Group>
                  )}
                </Stack>
                <Select
                  size="xs"
                  w={110}
                  aria-label={t("search.sortLabel")}
                  value={sortBy}
                  onChange={changeSort}
                  allowDeselect={false}
                  data={[
                    { value: "relevance", label: t("search.sortRelevance") },
                    { value: "name", label: t("search.sortName") },
                    { value: "repo", label: t("search.sortRepo") },
                    { value: "path", label: t("search.sortPath") },
                    { value: "size", label: t("search.sortSize") },
                    { value: "updated", label: t("search.sortUpdated") },
                  ]}
                />
              </Group>
            </Box>
            {pageCount > 1 && (
              <Pagination
                size="xs"
                mx="sm"
                my="xs"
                total={pageCount}
                value={page}
                onChange={(n) => changePage(n)}
                siblings={1}
              />
            )}
            {memberPages > 1 && (
              <Group gap="xs" mx="sm" my="xs">
                <Text size="xs">{t("portal.memberPage")}</Text>
                <Pagination
                  size="xs"
                  value={memberPage}
                  total={memberPages}
                  onChange={(n) => changePage(page, n)}
                />
              </Group>
            )}
            <PackageSearchTree
              packages={sortedPackages}
              keywords={keywords}
              expandedPackages={view.expandedPackages}
              expandedVersions={view.expandedVersions}
              expandedChecksums={view.expandedChecksums}
              selection={selection}
              onTogglePackage={togglePackage}
              onToggleVersion={toggleVersion}
              onToggleChecksums={toggleVersionChecksums}
              onSelectVersion={selectVersion}
              onSelectFile={selectFile}
            />
          </Box>

          {/* 右栏：选中文件详情。窄屏未进详情时隐藏但不卸载。
            窄屏进详情、以及"选中项已失效"这两种情况都要给出可读的落点。 */}
          <Box style={rightColumnStyle(isNarrow, detailOpen)}>
            {resolved ? (
              <SearchDetailPanel
                pkg={resolved.pkg}
                version={resolved.version}
                file={resolved.file}
                siblings={resolved.siblings}
                onBack={isNarrow ? closeDetail : undefined}
                onOpenRepository={openRepo}
                onSelectFile={(file) =>
                  selectFile(resolved.pkg, resolved.version?.version ?? null, file)
                }
              />
            ) : (
              <Stack gap={8} py="xl" align="center">
                {/* 选中项失效（结果刷新后原文件已不在集合里）时右栏照常渲染，因此这里必须自带
                  返回入口：否则窄屏下左栏被隐藏、详情面板又不渲染，返回按钮随面板一起消失，
                  用户只剩刷新页面这一条出路。 */}
                {isNarrow && (
                  <Button
                    variant="subtle"
                    size="compact-sm"
                    leftSection={<IconArrowLeft size={14} />}
                    onClick={closeDetail}
                    aria-label={t("search.backToResults")}
                  >
                    {t("search.backToResults")}
                  </Button>
                )}
                <Text c="dimmed" size="sm">
                  {t("search.selectFileHint")}
                </Text>
              </Stack>
            )}
          </Box>
        </Box>
      </Box>
    );
  })();

  return (
    // 列表页统一范式：整页固定在视口内，结果区在容器内滚动（纵向）+ 工具条吸顶。
    <PageShell>
      <Box style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column", gap: 12 }}>
        {/* wrap：窄屏把按钮换到第二行，否则输入框会被挤到只剩几十像素宽没法输入。
            输入框给 minWidth 保底，放不下时让按钮先换行而不是压缩输入框。
            输入框是带候选下拉的自管组件（防抖 + 中止上一次 + 键盘 ↑↓/Enter/Esc）。
            回车与「包名候选」确认都走 handleSubmit；仓库名候选只改写表达式、不触发搜索。 */}
        <Group gap="xs" wrap="wrap" align="flex-start">
          {/* key={identity}：候选下拉同样按主体隔离。suggest 会返回仓库名（含私有仓库），
              候选列表又只存在组件自己的 state 里——换身份时强制重挂即可清空，不必在组件内
              再造一套身份判定。重挂不丢输入：input 由本页持有并继续作为 value 传入。 */}
          <SearchSuggestInput
            dismissRef={dismissRef}
            key={identity}
            placeholder={t("search.placeholder")}
            value={input}
            onChange={setInput}
            onSearch={handleSubmit}
            onPickRepository={pickRepository}
            style={{ flex: 1, minWidth: isNarrow ? 160 : 200, maxWidth: 560 }}
          />
          {/* 语法帮助从输入框右侧的裸图标移出为「图标 + 文字」按钮：右槽里塞不下文字，
              而裸图标（问号）看不出点开是语法说明还是别的帮助。 */}
          <Popover width={340} position="bottom-end" shadow="md">
            <Popover.Target>
              <Button
                variant="light"
                leftSection={<IconHelp size={14} />}
                aria-label={t("search.syntaxHelp")}
              >
                {t("search.syntaxHelp")}
              </Button>
            </Popover.Target>
            <Popover.Dropdown>
              <Stack gap={6}>
                <Text size="sm" fw={600}>
                  {t("search.syntaxHelp")}
                </Text>
                {SYNTAX_ROWS.map(([example, key, fallback]) => (
                  <Group key={example} gap={8} wrap="nowrap" align="flex-start">
                    <Code style={{ flexShrink: 0 }}>{example}</Code>
                    <Text size="xs" c="dimmed">
                      {t(key, { defaultValue: fallback })}
                    </Text>
                  </Group>
                ))}
              </Stack>
            </Popover.Dropdown>
          </Popover>
          <Button
            aria-expanded={filtersOpen}
            aria-controls="search-filters"
            variant={filtersOpen ? "filled" : "light"}
            leftSection={<IconFilter size={14} />}
            rightSection={filtersOpen ? <IconChevronUp size={14} /> : <IconChevronDown size={14} />}
            onClick={() => {
              dismissRef.current?.();
              setFiltersOpen((o) => !o);
            }}
          >
            {t("search.filters")}
          </Button>
          <Button onClick={() => handleSubmit()} leftSection={<IconSearch size={16} />}>
            {t("common.search")}
          </Button>
        </Group>

        <Collapse id="search-filters" expanded={filtersOpen}>
          <Paper withBorder radius="md" p="sm" mah="40dvh" style={{ overflowY: "auto" }}>
            <SimpleGrid cols={{ base: 1, sm: 2, lg: 3 }} spacing="sm">
              {(["formats", "notFormats"] as const).map((key) => (
                <MultiSelect
                  key={key}
                  label={t(key === "formats" ? "search.filterFormat" : "search.filterNotFormat")}
                  placeholder={key === "formats" ? t("search.filterFormatAll") : undefined}
                  data={[...new Set([...FORMAT_OPTIONS, ...expr[key]])]}
                  value={[...new Set(expr[key])]}
                  onChange={(values) => updateExpr({ [key]: values })}
                  clearable
                  size="xs"
                />
              ))}
              {(
                [
                  ["repos", "filterRepo"],
                  ["notRepos", "filterNotRepo"],
                  ["excludeTerms", "filterExcludeTerms"],
                  ["exts", "filterIncludeExt"],
                  ["notExts", "filterExcludeExt"],
                  ["versions", "filterVersion"],
                  ["notVersions", "filterNotVersion"],
                ] as const
              ).map(([key, label]) => (
                <CsvFilter
                  key={key}
                  label={t(`search.${label}`)}
                  values={expr[key]}
                  update={(items) => updateExpr({ [key]: items })}
                  placeholder={t(
                    key === "exts" || key === "notExts"
                      ? "search.filterExtHint"
                      : "search.filterCsvHint",
                  )}
                />
              ))}
            </SimpleGrid>
            <Checkbox
              mt="sm"
              size="xs"
              label={t("search.hideChecksums")}
              checked={checksumsHidden}
              onChange={(e) => toggleChecksums(e.currentTarget.checked)}
            />
            <Group gap={6} mt="xs">
              {expressionParts(expr).map(({ key, index, label }) => (
                <Button
                  key={key + "-" + index}
                  variant="light"
                  size="compact-xs"
                  aria-label={t("portal.removeFilter") + " " + label}
                  style={{ maxWidth: "100%" }}
                  title={label}
                  onClick={() => updateExpr({ [key]: expr[key].filter((_, i) => i !== index) })}
                >
                  {label} ×
                </Button>
              ))}
            </Group>
          </Paper>
        </Collapse>

        {/* 仓库聚合钻取条：全部 + 各仓库命中数（点击限定 / 还原） */}
        {q && facets.length > 0 && (
          <Group gap={8}>
            <Chip checked={!activeRepo} onChange={() => drillRepo(null)} size="xs" variant="light">
              {t("search.facetAll")} {facetTotal.toLocaleString(currentLocaleTag())}
            </Chip>
            {facets.map((f) => (
              <Chip
                key={f.repository}
                checked={activeRepo === f.repository}
                onChange={() => drillRepo(activeRepo === f.repository ? null : f.repository)}
                size="xs"
                variant="light"
              >
                {f.repository} {f.count.toLocaleString(currentLocaleTag())}
              </Chip>
            ))}
          </Group>
        )}

        {/* 进度条固定在结果区**内部顶部**：搜索框与 facet 条不被整体卸载（规格要求），
            首载时骨架屏照常显示、换排序 / 翻页时旧结果留在原位，二者与进度条上下共存。
            取消按钮挂在进度条上，点击即 abort 在途请求并静默回到空闲态。 */}
        {q ? (
          <Box style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column", gap: 8 }}>
            {/* key={q}：换关键词时强制重挂，让进度与「已用时长」从零开始。
                没有它的话，新搜索在旧搜索仍在飞行时发起，searching 从 true 到 true
                不变化、组件不卸载，用户会看到「100% + 已用 8 秒」而这次搜索才刚开始。 */}
            {searching && <SearchProgress key={q} onCancel={state.cancel} />}
            {resultArea}
          </Box>
        ) : (
          <Box style={{ flex: 1 }} />
        )}
      </Box>
    </PageShell>
  );
}

/**
 * 左栏样式（规格 §3.9）：`flex: 0 0 40%`、`minWidth: 320`、`maxWidth: 460`、独立滚动。
 * 窄屏改为占满宽度；`hidden` 时只 `display:none`，DOM 与滚动位置都保留。
 */
function leftColumnStyle(isNarrow: boolean, hidden: boolean) {
  return {
    display: hidden ? "none" : "flex",
    flexDirection: "column" as const,
    gap: 8,
    minHeight: 0,
    overflow: "auto",
    ...(isNarrow
      ? { flex: "1 1 100%", minWidth: 0 }
      : { flex: "0 0 40%", minWidth: 320, maxWidth: 460 }),
  };
}

/** 右栏样式：`flex: 1`、`minWidth: 0`、独立滚动；窄屏未进详情时隐藏。 */
function rightColumnStyle(isNarrow: boolean, detailOpen: boolean) {
  return {
    display: isNarrow && !detailOpen ? "none" : "block",
    flex: 1,
    minWidth: 0,
    minHeight: 0,
    overflow: "auto",
  };
}
