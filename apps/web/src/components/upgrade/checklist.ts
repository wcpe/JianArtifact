// 升级行动清单：静态内嵌的结构化数据，不做后端 changelog /
// 多版本数据文件机制——后续版本手工增补（spec §2.2 明确不做机制化）。
//
// 文案不在此处硬编码：标题 / 说明 / 按钮一律走 i18n（upgrade.* 命名空间），
// 这里只放结构性事实（id / 严重度 / 确认类型 / 深跳路径）。
//
// 各项独立、可乱序完成，故用编号卡片而非 Stepper。

/** 严重度：critical 红色 / high 橙色 / info 蓝色。 */
export type UpgradeItemSeverity = "critical" | "high" | "info";

/** 确认类型：realtime 实时联动后端状态（不可手动确认）；manual 阅读后手动确认。 */
export type UpgradeItemConfirmKind = "realtime" | "manual";

export interface UpgradeChecklistItem {
  /** 稳定 id：同时是手动确认 localStorage 键后缀与 i18n 键路径片段。 */
  id: string;
  severity: UpgradeItemSeverity;
  confirm: UpgradeItemConfirmKind;
  /** 深跳路径（无深跳的纯说明项为 null）。 */
  deepLink: string | null;
  /** true 时该项仅管理员适用；非管理员显示「不适用」并可确认跳过。
   * 注意：FR-180 实机修复后向导受众整体收敛为管理员，「不适用」分支当前不可达——
   * 机制保留以备未来受众放宽时复用，不构成对普通用户展示的依据。 */
  adminOnly: boolean;
  /** i18n 键前缀：标题为 `${i18nBase}.title`、说明为 `${i18nBase}.description`。 */
  i18nBase: string;
}

/**
 * 本期五项（0.11.x → 0.14.x 升级窗口）：
 * 顺序即展示顺序——TOTP 登记是强烈建议项（自愿、可确认暂不启用），
 * 回滚预案与密钥备份是「出问题代价极高」类，准入变化是认知类放在最后。
 */
export const UPGRADE_CHECKLIST: readonly UpgradeChecklistItem[] = [
  {
    id: "enable-admin-totp",
    severity: "high",
    confirm: "realtime",
    deepLink: "/account",
    adminOnly: true,
    i18nBase: "upgrade.itemTotp",
  },
  {
    id: "rotate-ci-tokens",
    severity: "high",
    confirm: "manual",
    deepLink: "/tokens",
    adminOnly: false,
    i18nBase: "upgrade.itemTokens",
  },
  {
    id: "backup-mfa-key",
    severity: "high",
    confirm: "manual",
    deepLink: null,
    adminOnly: false,
    i18nBase: "upgrade.itemMfaKey",
  },
  {
    id: "confirm-rollback-plan",
    severity: "high",
    confirm: "manual",
    deepLink: null,
    adminOnly: false,
    i18nBase: "upgrade.itemRollback",
  },
  {
    id: "admission-pipeline-notes",
    severity: "info",
    confirm: "manual",
    deepLink: null,
    adminOnly: false,
    i18nBase: "upgrade.itemAdmission",
  },
];

/** 全部清单项 id（写新一轮 pending 时清空这些确认键）。 */
export const UPGRADE_CHECKLIST_IDS: readonly string[] = UPGRADE_CHECKLIST.map((item) => item.id);
