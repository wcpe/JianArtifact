// 升级向导本地存储层：版本基线、升级 pending 标记与逐项手动确认的
// 读写全部为纯函数，不依赖 React / window 事件，便于单元测试。
//
// 口径（见 docs/specs/upgrade-wizard-mfa-selfservice.md §3.5）：
// - 版本对比只发生在登录成功后（AuthContext persistSession），未登录不探测；
// - 首次运行只记录基线、绝不打扰——否则所有存量用户会被当成刚升级；
// - 全部本地状态，重装浏览器 / 换设备会重新走一遍向导——刻意接受，
//   比「在后端记账但记录漂移」简单且无误伤。

/** 上次见到的实例版本基线。 */
export const LAST_SEEN_VERSION_KEY = "jianartifact.lastSeenVersion";
/** 升级 pending 标记：JSON {fromVersion, toVersion, detectedAt}。 */
export const UPGRADE_PENDING_KEY = "jianartifact.upgrade.pending";
/** 逐项手动确认键前缀：完整键为 `${ACK_PREFIX}${itemId}`。 */
export const ACK_PREFIX = "jianartifact.upgrade.ack.";
/** 「已阅关闭」标记：本轮升级用户主动关闭向导后记录 `${toVersion}|${detectedAt}`，后续登录不再自动弹。 */
export const UPGRADE_DISMISSED_KEY = "jianartifact.upgrade.dismissed";
/** pending 变更广播事件：检测异步完成后通知已挂载的向导宿主重读存储。 */
export const UPGRADE_PENDING_EVENT = "jianartifact:upgrade-pending-changed";

/** 一次待处理升级的结构化记录。 */
export interface UpgradePending {
  fromVersion: string;
  toVersion: string;
  /** ISO 时间串，检测发生的时刻。 */
  detectedAt: string;
}

/** 版本对比结论。 */
export type VersionDetection =
  { kind: "first-run" } | { kind: "unchanged" } | { kind: "changed"; pending: UpgradePending };

/** 注入式存储接口：默认用 localStorage，测试可传内存实现。 */
export type VersionStorage = Pick<Storage, "getItem" | "setItem" | "removeItem">;

function defaultStorage(): VersionStorage {
  return localStorage;
}

function safeGet(storage: VersionStorage, key: string): string | null {
  try {
    return storage.getItem(key);
  } catch {
    return null;
  }
}

function safeSet(storage: VersionStorage, key: string, value: string): void {
  try {
    storage.setItem(key, value);
  } catch {
    /* 隐私模式等场景下忽略存储失败 */
  }
}

function safeRemove(storage: VersionStorage, key: string): void {
  try {
    storage.removeItem(key);
  } catch {
    /* 同上 */
  }
}

/** 校验 pending JSON 的形状；任何字段缺失都视为损坏。 */
function parsePending(raw: string | null): UpgradePending | null {
  if (!raw) return null;
  try {
    const data = JSON.parse(raw) as Partial<UpgradePending>;
    if (
      // fromVersion 允许空串：升级实例的上一版本不可考（服务端只能判「升级而来」，
      // 判不了从哪版来），空串是「上个版本」的合法语义而非损坏。
      typeof data.fromVersion === "string" &&
      typeof data.toVersion === "string" &&
      data.toVersion !== "" &&
      typeof data.detectedAt === "string" &&
      data.detectedAt !== ""
    ) {
      return {
        fromVersion: data.fromVersion,
        toVersion: data.toVersion,
        detectedAt: data.detectedAt,
      };
    }
  } catch {
    /* 损坏 JSON 按无 pending 处理 */
  }
  return null;
}

/**
 * 版本升级检测的唯一入口（纯函数）。
 *
 * - currentVersion 为空（getStatus 未返回 version）：跳过，什么也不写；
 * - 无基线：记录基线，结论 first-run（绝不打扰存量用户）；
 * - 与基线一致：结论 unchanged，无动作；
 * - 与基线不同：写入 pending、清空各清单项确认状态（新一轮升级重新确认）、
 *   基线就地更新为当前版本——基线在检测时推进而非全部确认后推进，
 *   否则用户中途放弃时每次登录都会重复判定「刚升级」。
 *
 * @param ackItemIds 新一轮升级需要清空的确认键对应的清单项 id 集合。
 */
export function detectVersionChange(
  storage: VersionStorage,
  currentVersion: string,
  ackItemIds: readonly string[],
  instanceUpgraded = false,
): VersionDetection {
  const version = currentVersion.trim();
  if (version === "") {
    return { kind: "unchanged" };
  }
  const baseline = safeGet(storage, LAST_SEEN_VERSION_KEY);
  if (!baseline) {
    // 无基线分两路：全新安装的实例（服务端判据：迁移批次同批）静默记基线；
    // **升级而来**的实例不能静默——升级向导的存在意义就是引导这批运维完成
    // 版本过渡，静默掉等于功能对真正需要它的人从不触发（升级验收回归）。
    // 实例是否升级只有服务端知道：localStorage 是浏览器本地记忆，
    // 换浏览器/换设备/清数据后前端无法区分「新装」与「升级」，须由
    // /api/v1/status 的迁移批次判据告知。fromVersion 不可考，记空串，
    // 界面按「上个版本」展示。
    safeSet(storage, LAST_SEEN_VERSION_KEY, version);
    if (!instanceUpgraded) {
      return { kind: "first-run" };
    }
    const pending: UpgradePending = {
      fromVersion: "",
      toVersion: version,
      detectedAt: new Date().toISOString(),
    };
    safeSet(storage, UPGRADE_PENDING_KEY, JSON.stringify(pending));
    clearAcks(ackItemIds, storage);
    clearUpgradeDismissed(storage);
    return { kind: "changed", pending };
  }
  if (baseline === version) {
    return { kind: "unchanged" };
  }
  const pending: UpgradePending = {
    fromVersion: baseline,
    toVersion: version,
    detectedAt: new Date().toISOString(),
  };
  safeSet(storage, UPGRADE_PENDING_KEY, JSON.stringify(pending));
  clearAcks(ackItemIds, storage);
  clearUpgradeDismissed(storage);
  safeSet(storage, LAST_SEEN_VERSION_KEY, version);
  return { kind: "changed", pending };
}

/** 读取当前升级 pending；无记录或 JSON 损坏时返回 null。 */
export function readUpgradePending(
  storage: VersionStorage = defaultStorage(),
): UpgradePending | null {
  return parsePending(safeGet(storage, UPGRADE_PENDING_KEY));
}

/** 清除升级 pending（全部行动项确认完成后调用）。 */
export function clearUpgradePending(storage: VersionStorage = defaultStorage()): void {
  safeRemove(storage, UPGRADE_PENDING_KEY);
}

/** 「已阅关闭」判据键内容：与 pending 身份绑定，新一轮升级（detectedAt 变化）自动失配。 */
function dismissalMarker(pending: UpgradePending): string {
  return `${pending.toVersion}|${pending.detectedAt}`;
}

/**
 * 本轮升级的向导是否已被用户主动关闭过。
 * 关闭动作只认 X / Esc / 点遮罩——经 Banner「查看清单」打开、或点清单「前往处理」
 * 深跳离开都不算关闭，用户仍在向导流程中。
 */
export function isUpgradeDismissed(
  pending: UpgradePending,
  storage: VersionStorage = defaultStorage(),
): boolean {
  return safeGet(storage, UPGRADE_DISMISSED_KEY) === dismissalMarker(pending);
}

/** 记录用户主动关闭了本轮升级向导：后续登录/刷新不再自动弹出，由 Banner 承担召回。 */
export function writeUpgradeDismissed(
  pending: UpgradePending,
  storage: VersionStorage = defaultStorage(),
): void {
  safeSet(storage, UPGRADE_DISMISSED_KEY, dismissalMarker(pending));
}

/** 清除「已阅关闭」标记（新一轮升级检测到时 / 全部完成后调用）。 */
export function clearUpgradeDismissed(storage: VersionStorage = defaultStorage()): void {
  safeRemove(storage, UPGRADE_DISMISSED_KEY);
}

/** 读取某个清单项是否已被手动确认。 */
export function readAck(itemId: string, storage: VersionStorage = defaultStorage()): boolean {
  return safeGet(storage, `${ACK_PREFIX}${itemId}`) === "1";
}

/** 写入某个清单项的手动确认（单向确认，不提供撤销——口径见 spec §3.5）。 */
export function writeAck(itemId: string, storage: VersionStorage = defaultStorage()): void {
  safeSet(storage, `${ACK_PREFIX}${itemId}`, "1");
}

/** 清空给定清单项的全部手动确认（新一轮升级检测到时 / 全部完成后调用）。 */
export function clearAcks(
  itemIds: readonly string[],
  storage: VersionStorage = defaultStorage(),
): void {
  for (const itemId of itemIds) {
    safeRemove(storage, `${ACK_PREFIX}${itemId}`);
  }
}

/** 广播 pending 变更：登录检测异步写盘后，已挂载的向导宿主据此重读存储。 */
export function emitUpgradePendingChanged(): void {
  if (typeof window !== "undefined") {
    window.dispatchEvent(new CustomEvent(UPGRADE_PENDING_EVENT));
  }
}
