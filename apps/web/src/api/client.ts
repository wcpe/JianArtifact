// 轻量 typed API 客户端：统一 baseURL、Bearer 注入、JSON 解析与错误归一化。
// 开发态由 MSW worker 拦截（见 src/mocks），生产态直连同源后端 /api/v1。
import type { components } from "@jianartifact/devmock/schema";

type ErrorResponse = components["schemas"]["Error"];

/** 归一化的接口错误：承载后端 error.code / message 与 HTTP 状态。 */
export class ApiError extends Error {
  readonly code: string;
  readonly status: number;
  readonly operationId?: string;

  constructor(code: string, message: string, status: number, operationId?: string) {
    super(message);
    this.name = "ApiError";
    this.code = code;
    this.status = status;
    this.operationId = operationId;
  }
}

/**
 * 全局 401 事件名：当任何请求收到 HTTP 401 时触发，
 * AuthContext 监听此事件并自动清除本地会话（退出登录）。
 */
export const AUTH_EXPIRED_EVENT = "jianartifact:auth-expired";

const USER_KEY_FOR_CHECK = "jianartifact.user";

/**
 * 触发全局 401 事件。当存在 token 或 user 快照时触发（表明本地仍认为已登录），
 * 避免纯匿名端点的 401 重复触发。
 */
// 401 不等于会话过期：挑战类端点（登记确认 / step-up 核验 / 恢复重绑）对错码、
// 死挑战一律回 401 + invalid_auth_challenge，那是**业务拒绝**而非会话失效——
// 若也按会话过期处理，用户输错一次动态口令就被清登录态踢回登录框，
// 与「在挑战界面内就地报错重试」的设计相悖（真机验收回归）。因此发射前先解析
// 错误码，只有非挑战语义的 401 才视为会话过期。
function emitAuthExpired() {
  const hasToken = Boolean(getToken());
  const hasUser = Boolean(localStorage.getItem(USER_KEY_FOR_CHECK));
  if (hasToken || hasUser) {
    window.dispatchEvent(new CustomEvent(AUTH_EXPIRED_EVENT));
  }
}

const TOKEN_KEY = "jianartifact.token";
const DEV_MOCK_SCENARIO_HEADER = "X-Jian-DevMock-Scenario";
const DEV_MOCK_ROUTE_HEADER = "X-Jian-DevMock-Route";
const DEV_MOCK_SCENARIOS = new Set(["normal", "empty", "loading", "error", "standby_read_only"]);

// —— 全局网络活动计数——
// 页眉刷新按钮据此判断"数据是否已返回"：请求开始 +1、落定 -1，归零即空闲。
let activeRequestCount = 0;
const activityListeners = new Set<(count: number) => void>();

function trackRequestStart() {
  activeRequestCount += 1;
  for (const listener of activityListeners) listener(activeRequestCount);
}

function trackRequestEnd() {
  activeRequestCount -= 1;
  for (const listener of activityListeners) listener(activeRequestCount);
}

/** 当前进行中的请求数（含协议层上传）。 */
export function getNetworkActivityCount(): number {
  return activeRequestCount;
}

/** 订阅网络活动计数变化；返回取消订阅函数。 */
export function subscribeNetworkActivity(listener: (count: number) => void): () => void {
  activityListeners.add(listener);
  return () => {
    activityListeners.delete(listener);
  };
}

/** 读取持久化的会话令牌（localStorage）。 */
export function getToken(): string | null {
  try {
    return localStorage.getItem(TOKEN_KEY);
  } catch {
    return null;
  }
}

/** 写入或清除会话令牌。 */
export function setToken(token: string | null): void {
  try {
    if (token) {
      localStorage.setItem(TOKEN_KEY, token);
    } else {
      localStorage.removeItem(TOKEN_KEY);
    }
  } catch {
    /* 隐私模式等场景下忽略存储失败 */
  }
}

interface RequestOptions {
  /** 公开门户始终以匿名身份请求，不带管理令牌，也不因匿名关闭注销管理会话。 */
  anonymous?: boolean;
  method?: string;
  body?: unknown;
  /** 查询参数（值为 undefined 时跳过）。 */
  query?: Record<string, string | number | string[] | undefined>;
  /** 可选中止信号（超时 / 用户取消）。 */
  signal?: AbortSignal;
  /** 超时毫秒数；默认 15s，防止请求挂起导致页面“无感卡死”。 */
  timeoutMs?: number;
}

/** 默认请求超时：15 秒。 */
const DEFAULT_TIMEOUT_MS = 15_000;

declare global {
  interface Window {
    portalStartup?: Map<string, { controller: AbortController; request: Promise<Response | null> }>;
  }
}

// 不经过持久缓存；预取只为同源匿名 GET 服务，解析、超时、取消和权限检查共用请求层。
async function takeStartup(url: string, signal: AbortSignal) {
  const queue = window.portalStartup;
  const item = queue?.get(url);
  if (!item) return null;
  queue?.delete(url);
  const cancel = () => item.controller.abort();
  if (signal.aborted) cancel();
  else signal.addEventListener("abort", cancel, { once: true });
  const response = await item.request;
  if (signal.aborted) throw new DOMException("Aborted", "AbortError");
  return response;
}

function buildUrl(path: string, query?: RequestOptions["query"]): string {
  const url = `/api/v1${path}`;
  if (!query) {
    return url;
  }
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (Array.isArray(value)) {
      for (const item of value) params.append(key, item);
    } else if (value !== undefined) {
      params.set(key, String(value));
    }
  }
  const qs = params.toString();
  return qs ? `${url}?${qs}` : url;
}

async function parseError(response: Response): Promise<ApiError> {
  try {
    const data = (await response.json()) as ErrorResponse;
    const code = data.error?.code ?? "unknown";
    const message = data.error?.message ?? response.statusText;
    return new ApiError(code, message, response.status, data.operationId);
  } catch {
    return new ApiError("unknown", response.statusText || "请求失败", response.status);
  }
}

function isJsonResponse(response: Response) {
  const contentType = response.headers.get("content-type") ?? "";
  return contentType.includes("application/json") || contentType.includes("+json");
}

/**
 * 判定 fetch 抛出的「已被中止」错误。
 *
 * 浏览器抛 `DOMException(name=AbortError)`，而 Node/undici（测试与部分运行环境）抛的是
 * 普通 `Error` 且 `name` 同为 `AbortError`。只判 `instanceof DOMException` 会漏掉后者，
 * 中止被误归为 `network`——超时也就拿不到 `timeout` 语义，页面无法给出「超时」提示。
 */
function isAbortError(error: unknown): boolean {
  return (
    typeof error === "object" &&
    error !== null &&
    (error as { name?: unknown }).name === "AbortError"
  );
}

/** 归一化「中止类」失败：超时与用户取消共用一条路径，只有 code 与文案不同。 */
function abortedError(timedOut: boolean): ApiError {
  return new ApiError(
    timedOut ? "timeout" : "aborted",
    timedOut ? "请求超时" : "请求已取消或超时",
    0,
  );
}

/**
 * 解析成功响应体；读取期间被中止时仍归一为「取消 / 超时」。
 *
 * 两点都很关键：
 * 1. `response.json()` 才是真正从网络读字节的一步——响应头先返回、包整体积很大时，读取要持续
 *    一段时间。这段窗口里 abort 会让响应体流以 AbortError 失败；不单独判它，就会被兜底 catch
 *    误报成「接口返回了无效 JSON（unexpected_response）」，页面既拿不到取消语义也拿不到超时语义。
 * 2. 调用方必须 `await` 本函数（见 request / requestBinary 的注释），否则外层 finally 会在读取
 *    结束前就执行，把计时器、外部取消监听和网络活动计数提前清掉。
 */
async function parseSuccessJson<T>(
  response: Response,
  abort?: { signal: AbortSignal; isTimedOut: () => boolean },
): Promise<T> {
  try {
    return (await response.json()) as T;
  } catch (error) {
    if (abort !== undefined && (abort.signal.aborted || isAbortError(error))) {
      throw abortedError(abort.isTimedOut());
    }
    throw new ApiError("unexpected_response", "接口返回了无效 JSON 响应", response.status);
  }
}

function isMockManagedTarget(target: string): boolean {
  if (typeof window === "undefined") {
    return false;
  }
  const url = new URL(target, window.location.origin);
  return (
    url.origin === window.location.origin &&
    (url.pathname.startsWith("/api/") || url.pathname.startsWith("/repository/"))
  );
}

function devMockHeaders(target: string): Record<string, string> {
  if (!import.meta.env.DEV || typeof window === "undefined") {
    return {};
  }
  if (!isMockManagedTarget(target)) {
    return {};
  }
  const scenario = new URLSearchParams(window.location.search).get("__mock");
  if (!scenario || !DEV_MOCK_SCENARIOS.has(scenario)) {
    return {};
  }
  return {
    [DEV_MOCK_SCENARIO_HEADER]: scenario,
    [DEV_MOCK_ROUTE_HEADER]: window.location.pathname,
  };
}

/** 发起请求；2xx 返回解析后的 JSON（204 返回 undefined），否则抛出 ApiError。 */
export async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { method = "GET", body, query, signal, timeoutMs = DEFAULT_TIMEOUT_MS } = options;
  const requestUrl = buildUrl(path, query);
  const headers: Record<string, string> = devMockHeaders(requestUrl);
  const token = options.anonymous ? null : getToken();
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  let payload: string | undefined;
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    payload = JSON.stringify(body);
  }

  // 超时兜底：单一 AbortController，外部信号经事件转发（不用 AbortSignal.any，
  // 避免组合信号在部分 fetch 实现/MSW 拦截器下被误判为已中止）。
  const controller = new AbortController();
  let timedOut = false;
  const timer = window.setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs);
  const onExternalAbort = () => controller.abort();
  if (signal) {
    if (signal.aborted) {
      controller.abort();
    } else {
      signal.addEventListener("abort", onExternalAbort, { once: true });
    }
  }

  trackRequestStart();
  try {
    let response: Response;
    try {
      const startup =
        options.anonymous && method === "GET" && typeof window !== "undefined"
          ? await takeStartup(requestUrl, controller.signal)
          : null;
      response =
        startup ??
        (await fetch(requestUrl, {
          method,
          headers,
          body: payload,
          ...(options.anonymous
            ? { credentials: "omit" as const, cache: "no-store" as const }
            : {}),
          // 把内部控制器交给 fetch，abort 才会真正中断网络请求；
          // 只 abort 而不传 signal 时，超时/取消都只是「前端不再等待」，请求仍在后端跑。
          signal: controller.signal,
        }));
    } catch (e) {
      if (signal?.aborted || isAbortError(e)) {
        throw abortedError(timedOut);
      }
      throw new ApiError("network", e instanceof Error ? e.message : "网络错误", 0);
    }
    if (!response.ok) {
      const apiErr = await parseError(response);
      if (
        !options.anonymous &&
        response.status === 401 &&
        apiErr.code !== "invalid_auth_challenge"
      ) {
        emitAuthExpired();
      }
      throw apiErr;
    }
    if (response.status === 204) {
      return undefined as T;
    }
    if (!isJsonResponse(response)) {
      throw new ApiError("unexpected_response", "接口返回了非 JSON 响应", response.status);
    }
    // 必须 await 到响应体读完：响应头已返回、响应体仍在传输时，取消按钮与超时兜底都要继续有效。
    // 直接 `return parseSuccessJson(...)` 会让 finally 先跑——清计时器、摘掉外部取消监听、
    // 递减网络活动计数全都提前发生，这段窗口就再也中止不了读取，15s 兜底也随之失效。
    return await parseSuccessJson<T>(response, {
      signal: controller.signal,
      isTimedOut: () => timedOut,
    });
  } finally {
    window.clearTimeout(timer);
    signal?.removeEventListener("abort", onExternalAbort);
    trackRequestEnd();
  }
}

/**
 * 原始字节请求（仅 PUT/POST）：分片上传等二进制体通道用。
 * 基础 request() 总是把 body 序列化为 JSON 并固定 Content-Type: application/json，
 * 无法满足分片上传「请求体为原始字节（application/octet-stream）」的契约，
 * 因此这里单独走一条最小路径：直接传 Blob/File/ArrayBuffer，设 octet-stream，
 * 复用同一套 Bearer 注入、超时兜底与错误归一化（parseError 为本模块内部函数）。
 */
export async function requestBinary<T>(
  path: string,
  options: {
    method?: "PUT" | "POST";
    body: Blob | File | ArrayBuffer;
    contentType?: string;
    redirect?: RequestRedirect;
    signal?: AbortSignal;
    timeoutMs?: number;
  },
): Promise<T> {
  const { method = "PUT", body, contentType, signal, timeoutMs = DEFAULT_TIMEOUT_MS } = options;
  const requestUrl = buildUrl(path);
  const headers: Record<string, string> = devMockHeaders(requestUrl);
  const token = getToken();
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  headers["Content-Type"] = contentType ?? "application/octet-stream";

  // 超时兜底：与 request() 一致的单一 AbortController + 外部信号转发。
  const controller = new AbortController();
  let timedOut = false;
  const timer = window.setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs);
  const onExternalAbort = () => controller.abort();
  if (signal) {
    if (signal.aborted) {
      controller.abort();
    } else {
      signal.addEventListener("abort", onExternalAbort, { once: true });
    }
  }

  trackRequestStart();
  try {
    let response: Response;
    try {
      response = await fetch(requestUrl, {
        method,
        headers,
        body,
        redirect: options.redirect,
        // 与 request() 一致：不把 signal 交给 fetch 的话，超时/取消不会真正中断传输。
        signal: controller.signal,
      });
    } catch (e) {
      if (signal?.aborted || isAbortError(e)) {
        throw abortedError(timedOut);
      }
      throw new ApiError("network", e instanceof Error ? e.message : "网络错误", 0);
    }
    if (!response.ok) {
      const apiErr = await parseError(response);
      if (response.status === 401 && apiErr.code !== "invalid_auth_challenge") {
        emitAuthExpired();
      }
      throw apiErr;
    }
    if (response.status === 204) {
      return undefined as T;
    }
    if (!isJsonResponse(response)) {
      throw new ApiError("unexpected_response", "接口返回了非 JSON 响应", response.status);
    }
    // 与 request() 一致：await 到响应体读完，finally 才清理计时器 / 取消监听 / 活动计数。
    return await parseSuccessJson<T>(response, {
      signal: controller.signal,
      isTimedOut: () => timedOut,
    });
  } finally {
    window.clearTimeout(timer);
    signal?.removeEventListener("abort", onExternalAbort);
    trackRequestEnd();
  }
}

/** 只接受管理面相对路由。登录身份留在请求头，响应必须为二进制，不能把网关或登录 HTML 当文件保存。 */
export async function requestDownload(
  path: string,
  signal: AbortSignal,
  write: (response: Response) => Promise<void>,
): Promise<void> {
  const requestUrl = buildUrl(path);
  const token = getToken();
  if (!token) throw new ApiError("unauthenticated", "", 401);
  trackRequestStart();
  try {
    const response = await fetch(requestUrl, {
      method: "GET",
      headers: { ...devMockHeaders(requestUrl), Authorization: "Bearer " + token },
      cache: "no-store",
      credentials: "omit",
      redirect: "error",
      signal,
    });
    if (!response.ok) {
      const error = await parseError(response);
      if (response.status === 401 && getToken() === token) emitAuthExpired();
      throw error;
    }
    if (
      response.status !== 200 ||
      response.headers.get("Content-Type")?.split(";")[0]?.trim() !== "application/octet-stream" ||
      !response.body
    ) {
      await response.body?.cancel();
      throw new ApiError("unexpected_response", "", response.status);
    }
    await write(response);
  } finally {
    trackRequestEnd();
  }
}

/** 协议层 PUT 上传（Raw hosted）：Bearer + 原始 body，非 /api/v1 JSON。 */
export async function putProtocolAsset(
  url: string,
  body: Blob | ArrayBuffer | File,
  contentType?: string,
): Promise<{ repository: string; path: string; hash: string; size: number; contentType: string }> {
  const headers: Record<string, string> = devMockHeaders(url);
  const token = getToken();
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  if (contentType) {
    headers["Content-Type"] = contentType;
  }
  trackRequestStart();
  try {
    let response: Response;
    try {
      response = await fetch(url, { method: "PUT", headers, body });
    } catch (e) {
      throw new ApiError("network", e instanceof Error ? e.message : "网络错误", 0);
    }
    if (!response.ok) {
      throw await parseError(response);
    }
    if (!isJsonResponse(response)) {
      throw new ApiError("unexpected_response", "接口返回了非 JSON 响应", response.status);
    }
    return parseSuccessJson<{
      repository: string;
      path: string;
      hash: string;
      size: number;
      contentType: string;
    }>(response);
  } finally {
    trackRequestEnd();
  }
}

/** 协议层 multipart POST（Maven 网页上传）：Bearer + FormData，非契约 JSON 请求。 */
export async function postProtocolForm<T>(url: string, form: FormData): Promise<T> {
  const headers: Record<string, string> = devMockHeaders(url);
  const token = getToken();
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  trackRequestStart();
  try {
    let response: Response;
    try {
      response = await fetch(url, { method: "POST", headers, body: form });
    } catch (e) {
      throw new ApiError("network", e instanceof Error ? e.message : "网络错误", 0);
    }
    if (!response.ok) {
      throw await parseError(response);
    }
    if (!isJsonResponse(response)) {
      throw new ApiError("unexpected_response", "接口返回了非 JSON 响应", response.status);
    }
    return parseSuccessJson<T>(response);
  } finally {
    trackRequestEnd();
  }
}

/** 协议层 DELETE（制品删除）：Bearer + 无 body，非 /api/v1 JSON 请求；204 视为成功。 */
export async function deleteProtocolAsset(url: string): Promise<void> {
  const headers: Record<string, string> = devMockHeaders(url);
  const token = getToken();
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  trackRequestStart();
  try {
    let response: Response;
    try {
      response = await fetch(url, { method: "DELETE", headers });
    } catch (e) {
      throw new ApiError("network", e instanceof Error ? e.message : "网络错误", 0);
    }
    if (!response.ok) {
      throw await parseError(response);
    }
  } finally {
    trackRequestEnd();
  }
}
