// 升级向导存储层单元测试：版本检测三分支、pending 读写与手动确认键。
// 全部走内存 Storage 桩——纯函数设计的目的就是这里不需要 jsdom 之外任何装置。
import { beforeEach, describe, expect, it } from "vitest";

import {
  ACK_PREFIX,
  LAST_SEEN_VERSION_KEY,
  UPGRADE_PENDING_KEY,
  clearAcks,
  clearUpgradePending,
  detectVersionChange,
  isUpgradeDismissed,
  readAck,
  readUpgradePending,
  writeAck,
  writeUpgradeDismissed,
} from "./store";

const ITEM_IDS = ["enable-admin-totp", "rotate-ci-tokens"] as const;

/** 内存版 Storage 桩：实现 store 依赖的最小接口。 */
function memoryStorage(): Storage {
  const map = new Map<string, string>();
  return {
    get length() {
      return map.size;
    },
    clear: () => map.clear(),
    getItem: (key: string) => map.get(key) ?? null,
    key: (index: number) => [...map.keys()][index] ?? null,
    removeItem: (key: string) => {
      map.delete(key);
    },
    setItem: (key: string, value: string) => {
      map.set(key, value);
    },
  };
}

describe("detectVersionChange", () => {
  let storage: Storage;

  beforeEach(() => {
    storage = memoryStorage();
  });

  it("升级实例无基线时写入 pending 而不是静默（升级验收回归）", () => {
    // 服务端判据 instanceUpgraded=true：实例是升级而来——静默记基线等于
    // 向导对真正需要它的升级运维从不触发。fromVersion 不可考记空串。
    const result = detectVersionChange(storage, "0.14.0", ITEM_IDS, true);

    expect(result.kind).toBe("changed");
    expect(storage.getItem(LAST_SEEN_VERSION_KEY)).toBe("0.14.0");
    const pending = readUpgradePending(storage);
    expect(pending).not.toBeNull();
    expect(pending?.fromVersion).toBe("");
    expect(pending?.toVersion).toBe("0.14.0");
  });

  it("全新安装实例无基线时仍然静默（instanceUpgraded=false 显式传入）", () => {
    const result = detectVersionChange(storage, "0.14.0", ITEM_IDS, false);

    expect(result.kind).toBe("first-run");
    expect(readUpgradePending(storage)).toBeNull();
  });

  it("首次运行只记录基线、不写 pending（存量用户不打扰）", () => {
    const result = detectVersionChange(storage, "0.14.0", ITEM_IDS);

    expect(result.kind).toBe("first-run");
    expect(storage.getItem(LAST_SEEN_VERSION_KEY)).toBe("0.14.0");
    expect(storage.getItem(UPGRADE_PENDING_KEY)).toBeNull();
  });

  it("版本与基线一致时无任何动作", () => {
    storage.setItem(LAST_SEEN_VERSION_KEY, "0.14.0");

    const result = detectVersionChange(storage, "0.14.0", ITEM_IDS);

    expect(result.kind).toBe("unchanged");
    expect(storage.getItem(UPGRADE_PENDING_KEY)).toBeNull();
    // 基线不被改写
    expect(storage.getItem(LAST_SEEN_VERSION_KEY)).toBe("0.14.0");
  });

  it("版本变化时写入 pending 并就地推进基线", () => {
    storage.setItem(LAST_SEEN_VERSION_KEY, "0.11.0");

    const result = detectVersionChange(storage, "0.14.0", ITEM_IDS);

    expect(result.kind).toBe("changed");
    if (result.kind !== "changed") return;
    expect(result.pending.fromVersion).toBe("0.11.0");
    expect(result.pending.toVersion).toBe("0.14.0");
    // detectedAt 是合法 ISO 时间
    expect(Number.isNaN(Date.parse(result.pending.detectedAt))).toBe(false);
    // 持久化内容一致
    const persisted = readUpgradePending(storage);
    expect(persisted).toEqual(result.pending);
    // 基线立即推进：中途放弃清单也不会在下次登录被重复判定
    expect(storage.getItem(LAST_SEEN_VERSION_KEY)).toBe("0.14.0");
  });

  it("版本变化时清空上一轮的手动确认键", () => {
    storage.setItem(LAST_SEEN_VERSION_KEY, "0.11.0");
    writeAck("enable-admin-totp", storage);
    writeAck("rotate-ci-tokens", storage);
    expect(readAck("enable-admin-totp", storage)).toBe(true);

    detectVersionChange(storage, "0.14.0", ITEM_IDS);

    expect(readAck("enable-admin-totp", storage)).toBe(false);
    expect(readAck("rotate-ci-tokens", storage)).toBe(false);
  });

  it("空版本号跳过检测（什么也不写）", () => {
    const result = detectVersionChange(storage, "  ", ITEM_IDS);

    expect(result.kind).toBe("unchanged");
    expect(storage.getItem(LAST_SEEN_VERSION_KEY)).toBeNull();
    expect(storage.getItem(UPGRADE_PENDING_KEY)).toBeNull();
  });
});

describe("readUpgradePending", () => {
  it("无记录时返回 null", () => {
    expect(readUpgradePending(memoryStorage())).toBeNull();
  });

  it("JSON 损坏时按无 pending 处理（不抛错）", () => {
    const storage = memoryStorage();
    storage.setItem(UPGRADE_PENDING_KEY, "{not-json");

    expect(readUpgradePending(storage)).toBeNull();
  });

  it("字段缺失时按损坏处理", () => {
    const storage = memoryStorage();
    storage.setItem(UPGRADE_PENDING_KEY, JSON.stringify({ fromVersion: "0.11.0" }));

    expect(readUpgradePending(storage)).toBeNull();
  });
});

describe("手动确认键", () => {
  it("writeAck / readAck 往返", () => {
    const storage = memoryStorage();

    expect(readAck("rotate-ci-tokens", storage)).toBe(false);
    writeAck("rotate-ci-tokens", storage);
    expect(readAck("rotate-ci-tokens", storage)).toBe(true);
    // 非 "1" 的值不算确认
    storage.setItem(`${ACK_PREFIX}other`, "yes");
    expect(readAck("other", storage)).toBe(false);
  });

  it("clearAcks 只清理给定项", () => {
    const storage = memoryStorage();
    writeAck("enable-admin-totp", storage);
    writeAck("rotate-ci-tokens", storage);

    clearAcks(["enable-admin-totp"], storage);

    expect(readAck("enable-admin-totp", storage)).toBe(false);
    expect(readAck("rotate-ci-tokens", storage)).toBe(true);
  });

  it("clearUpgradePending 清除 pending 记录", () => {
    const storage = memoryStorage();
    storage.setItem(LAST_SEEN_VERSION_KEY, "0.11.0");
    detectVersionChange(storage, "0.14.0", ITEM_IDS);
    expect(readUpgradePending(storage)).not.toBeNull();

    clearUpgradePending(storage);

    expect(readUpgradePending(storage)).toBeNull();
  });
});

describe("「已阅关闭」标记", () => {
  it("writeUpgradeDismissed / isUpgradeDismissed 往返，且只对同一轮 pending 生效", () => {
    const storage = memoryStorage();
    const pending = {
      fromVersion: "0.11.0",
      toVersion: "0.14.0",
      detectedAt: "2026-06-01T00:00:00Z",
    };

    expect(isUpgradeDismissed(pending, storage)).toBe(false);
    writeUpgradeDismissed(pending, storage);
    expect(isUpgradeDismissed(pending, storage)).toBe(true);

    // 新一轮升级（detectedAt 或目标版本变化）自动失配，重新允许自动弹出
    expect(isUpgradeDismissed({ ...pending, detectedAt: "2026-07-01T00:00:00Z" }, storage)).toBe(
      false,
    );
    expect(isUpgradeDismissed({ ...pending, toVersion: "0.15.0" }, storage)).toBe(false);
  });

  it("检测到新版本变化时清掉上一轮的「已阅关闭」标记", () => {
    const storage = memoryStorage();
    storage.setItem(LAST_SEEN_VERSION_KEY, "0.11.0");
    detectVersionChange(storage, "0.14.0", ITEM_IDS);
    const first = readUpgradePending(storage);
    expect(first).not.toBeNull();
    writeUpgradeDismissed(first!, storage);
    expect(isUpgradeDismissed(first!, storage)).toBe(true);

    detectVersionChange(storage, "0.15.0", ITEM_IDS);

    const next = readUpgradePending(storage);
    expect(next).not.toBeNull();
    expect(isUpgradeDismissed(next!, storage)).toBe(false);
  });
});
