// 升级向导宿主：挂在 AppLayout 内，负责「Modal + 持久 Banner」的呈现与联动。
//
// 交互口径（spec §2.1 S4 / §3.5）：
// - **受众仅管理员**：行动清单全是管理员运维职责
//   （轮换 CI 令牌 / 备份 mfa-factor.key / 回滚预案），普通账号一律不渲染；
// - 检测到 pending 且管理员登录：登录后的下一个渲染自动弹一次向导 Modal（可关闭）；
//   **用户主动关闭后本轮升级不再自动弹**——关闭落盘（jianartifact.upgrade.dismissed），
//   同时页面顶部常驻黄色 Banner，点击重新打开 Modal，直到全部行动项完成；
// - 五项编号卡片独立可乱序完成；TOTP 项实时联动 getMfaStatus（每次打开 Modal 重查），
//   其余手动确认（单向，不撤销——撤销路径是 localStorage 本身，接受）；
// - 全部项达标 / 确认后：清 pending、Banner 消失、用户不再被打扰。
import {
  Alert,
  Anchor,
  Badge,
  Button,
  Card,
  Group,
  Modal,
  Stack,
  Text,
  ThemeIcon,
} from "@mantine/core";
import {
  IconAlertTriangle,
  IconArrowRight,
  IconCheck,
  IconInfoCircle,
  IconShieldLock,
} from "@tabler/icons-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";

import { getMfaStatus } from "../../api/endpoints";
import { useAuth } from "../../auth/AuthContext";
import { useIsAdmin } from "../../auth/useIsAdmin";
import { notifySuccess } from "../../lib/feedback";
import { UPGRADE_CHECKLIST, UPGRADE_CHECKLIST_IDS, type UpgradeChecklistItem } from "./checklist";
import {
  UPGRADE_PENDING_EVENT,
  clearAcks,
  clearUpgradeDismissed,
  clearUpgradePending,
  isUpgradeDismissed,
  readAck,
  readUpgradePending,
  writeAck,
  writeUpgradeDismissed,
  type UpgradePending,
} from "./store";

/** 严重度 → Mantine 颜色。 */
const SEVERITY_COLOR: Record<UpgradeChecklistItem["severity"], string> = {
  critical: "red",
  high: "orange",
  info: "blue",
};

/** 单卡片完成状态：realtime 项看 mfaEnrolled；其余看手动确认。 */
function itemDone(item: UpgradeChecklistItem, mfaEnrolled: boolean | null): boolean {
  if (item.confirm === "realtime") {
    return mfaEnrolled === true || readAck(item.id);
  }
  return readAck(item.id);
}

/** 编号卡片：状态徽标 + 说明 + 操作按钮（深跳 / 确认）。 */
function UpgradeItemCard({
  item,
  index,
  isAdmin,
  mfaEnrolled,
  mfaQuerying,
  onConfirm,
  onNavigate,
}: {
  item: UpgradeChecklistItem;
  index: number;
  isAdmin: boolean;
  mfaEnrolled: boolean | null;
  /** MFA 查询是否在途——「核实中」提示只在在途时展示，失败后文案不残留。 */
  mfaQuerying: boolean;
  onConfirm: (itemId: string) => void;
  onNavigate: (path: string) => void;
}) {
  const { t } = useTranslation();
  const done = itemDone(item, mfaEnrolled);
  // 实时联动项在非管理员视角下「不适用」：强制 TOTP 是管理员策略，普通账号没有被锁死风险。
  const notApplicable = item.adminOnly && !isAdmin;
  const color = SEVERITY_COLOR[item.severity];
  const showRealtime = item.confirm === "realtime" && !notApplicable;

  return (
    <Card withBorder padding="sm" radius="md" data-testid={`upgrade-item-${item.id}`}>
      <Group wrap="nowrap" align="flex-start" gap="sm">
        <ThemeIcon color={done ? "green" : color} variant="light" size="lg" radius="xl">
          {done ? (
            <IconCheck size={16} />
          ) : (
            <Text size="sm" fw={700}>
              {index + 1}
            </Text>
          )}
        </ThemeIcon>
        <Stack gap={4} style={{ flex: 1, minWidth: 0 }}>
          <Group gap="xs" wrap="wrap">
            <Text size="sm" fw={600}>
              {t(`${item.i18nBase}.title`)}
            </Text>
            {done ? (
              <Badge color="green" variant="light" size="sm">
                {item.confirm === "realtime" && !readAck(item.id)
                  ? t("upgrade.statusAchieved")
                  : t("upgrade.statusConfirmed")}
              </Badge>
            ) : notApplicable ? (
              <Badge color="gray" variant="light" size="sm">
                {t("upgrade.statusNotApplicable")}
              </Badge>
            ) : (
              <Badge color={color} variant="light" size="sm">
                {t("upgrade.statusPending")}
              </Badge>
            )}
          </Group>
          <Text size="xs" c="dimmed" style={{ whiteSpace: "pre-line" }}>
            {/* 不适用场景优先用专门的精简说明；该键缺省时回退完整说明，
                避免新增清单项忘记配 descriptionNa 时直接渲染键名。 */}
            {notApplicable && item.adminOnly
              ? t(`${item.i18nBase}.descriptionNa`, {
                  defaultValue: t(`${item.i18nBase}.description`),
                })
              : t(`${item.i18nBase}.description`)}
          </Text>
          {!done ? (
            <Group gap="xs" mt={4}>
              {item.deepLink && !(item.confirm === "realtime" && notApplicable) ? (
                <Button
                  size="compact-xs"
                  variant="light"
                  color={color}
                  rightSection={<IconArrowRight size={12} />}
                  onClick={() => onNavigate(item.deepLink as string)}
                >
                  {t("upgrade.actionGo")}
                </Button>
              ) : null}
              {/* 手动确认项与非管理员视角的不适用项：直接确认。 */}
              {item.confirm === "manual" || notApplicable ? (
                <Button size="compact-xs" variant="default" onClick={() => onConfirm(item.id)}>
                  {notApplicable ? t("upgrade.actionConfirmNa") : t("upgrade.actionConfirm")}
                </Button>
              ) : null}
              {/* 实时联动项（TOTP 登记）自愿启用：提供「暂不启用」出口，
                  确认后该项按已处理关闭，不再打扰；登记与否仍由实时状态如实展示。 */}
              {showRealtime ? (
                <Button
                  size="compact-xs"
                  variant="subtle"
                  color="gray"
                  onClick={() => onConfirm(item.id)}
                >
                  {t("upgrade.actionAcknowledge")}
                </Button>
              ) : null}
              {showRealtime && mfaEnrolled === null && mfaQuerying ? (
                <Text size="xs" c="dimmed">
                  {t("upgrade.statusChecking")}
                </Text>
              ) : null}
            </Group>
          ) : null}
        </Stack>
      </Group>
    </Card>
  );
}

/**
 * 升级向导宿主：AppLayout 内挂载一次。
 * 无 pending / 未登录时渲染 null，不参与布局。
 */
export function UpgradeWizardHost() {
  const { user } = useAuth();
  const isAdmin = useIsAdmin();
  // 在挂载前拦截非管理员，避免仅隐藏界面却仍清理遗留待办、发出完成提示。
  // 切换账号时重新挂载，隔离自动弹出标记、实时查询及其在途响应。
  if (!user || !isAdmin) {
    return null;
  }
  return <AdminUpgradeWizard key={user.id} />;
}

function AdminUpgradeWizard() {
  const { t } = useTranslation();
  const navigate = useNavigate();

  const [pending, setPending] = useState<UpgradePending | null>(() => readUpgradePending());
  const [modalOpen, setModalOpen] = useState(false);
  // 实时联动状态：null=未知/查询失败或尚未查询，true/false=已查得。
  const [mfaEnrolled, setMfaEnrolled] = useState<boolean | null>(null);
  // 每次页面加载只在登录后自动弹一次；用户手动关闭后由 Banner 承担召回。
  const autoOpenedRef = useRef(false);

  // 订阅 pending 变更：登录检测异步写盘后广播的自定义事件 +
  // storage 事件兜底（其他标签页的确认状态同步）。
  useEffect(() => {
    const refresh = () => setPending(readUpgradePending());
    const onStorage = (event: StorageEvent) => {
      if (event.key?.startsWith("jianartifact.upgrade")) {
        refresh();
      }
    };
    window.addEventListener(UPGRADE_PENDING_EVENT, refresh);
    window.addEventListener("storage", onStorage);
    return () => {
      window.removeEventListener(UPGRADE_PENDING_EVENT, refresh);
      window.removeEventListener("storage", onStorage);
    };
  }, []);

  // 登录后检测到 pending：下一个渲染自动弹一次 Modal。
  // 用户主动关闭（X / Esc / 点遮罩）后本轮升级不再自动弹——关闭已落盘，
  // 后续登录/刷新都不打扰，由 Banner 承担召回（见 writeUpgradeDismissed）。
  useEffect(() => {
    if (pending && !autoOpenedRef.current && !isUpgradeDismissed(pending)) {
      autoOpenedRef.current = true;
      setModalOpen(true);
    }
  }, [pending]);

  // 每次打开 Modal 重新查 MFA 状态（实时联动项的完成判据）；
  // 查询失败静默——该项停留在「待处理」，不阻断其余操作；
  // 「核实中」提示只在查询在途时展示（mfaQuerying），失败后文案不残留。
  const [mfaQuerying, setMfaQuerying] = useState(false);
  useEffect(() => {
    if (!modalOpen) {
      return;
    }
    let cancelled = false;
    setMfaQuerying(true);
    getMfaStatus()
      .then((status) => {
        if (!cancelled) {
          setMfaEnrolled(status.enrolled);
        }
      })
      .catch(() => {
        if (!cancelled) {
          setMfaEnrolled(null);
        }
      })
      .finally(() => {
        if (!cancelled) {
          setMfaQuerying(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [modalOpen]);

  // 手动确认后重渲染读取最新 ack：ack 在 localStorage，这里用本地 state 版本号触发重算。
  const [ackVersion, setAckVersion] = useState(0);
  const handleConfirm = useCallback((itemId: string) => {
    writeAck(itemId);
    setAckVersion((v) => v + 1);
  }, []);

  // 完成判据：全部项达标或确认（ackVersion 参与依赖以在确认后重算）。
  const allDone = useMemo(() => {
    void ackVersion;
    if (!pending) {
      return false;
    }
    return UPGRADE_CHECKLIST.every((item) => itemDone(item, mfaEnrolled));
  }, [pending, mfaEnrolled, ackVersion]);

  // 全部完成：清 pending + ack、关闭 Modal、Banner 随之消失。
  // 只在该次会话内从「未完成」翻转到「完成」时提示一次，初次挂载即完成（理论上不存在）不打扰。
  const wasDoneRef = useRef(false);
  useEffect(() => {
    if (pending && allDone && !wasDoneRef.current) {
      clearUpgradePending();
      clearAcks(UPGRADE_CHECKLIST_IDS);
      clearUpgradeDismissed();
      setPending(null);
      setModalOpen(false);
      notifySuccess(t("upgrade.allDoneNotice"));
    }
    wasDoneRef.current = allDone;
  }, [pending, allDone, t]);

  const handleNavigate = useCallback(
    (path: string) => {
      setModalOpen(false);
      navigate(path);
    },
    [navigate],
  );

  // 主动关闭（X / Esc / 点遮罩）才算「已阅」：落盘后本轮升级不再自动弹。
  // 深跳「前往处理」不走这条路——用户仍在向导流程中，下次登录值得再提醒一次。
  const handleDismissModal = useCallback(() => {
    setModalOpen(false);
    if (pending) {
      writeUpgradeDismissed(pending);
    }
  }, [pending]);

  if (!pending) {
    return null;
  }

  return (
    <>
      {/* 持久 Banner：黄色警示色，点击重新打开向导。
          窄屏适配：Alert 内置 overflow hidden + body 无 min-width 约束时，
          nowrap 文案的 min-content 宽度沿 message/body 逐层上传、flex 链不可压缩，
          「查看清单」会被整体裁掉且不可滚动恢复（#130）。body 与 Text 都补 min-width: 0，
          让 truncate 真正生效：文案省略号截断、入口按钮始终完整可见。 */}
      <Alert
        color="yellow"
        variant="light"
        radius={0}
        py={6}
        icon={<IconAlertTriangle size={16} />}
        styles={{ body: { minWidth: 0 } }}
        data-testid="upgrade-banner"
      >
        <Group justify="space-between" wrap="nowrap" gap="sm">
          <Text size="sm" truncate style={{ flex: 1, minWidth: 0 }}>
            {t("upgrade.bannerText", {
              from: pending.fromVersion || t("upgrade.unknownPrevious"),
              to: pending.toVersion,
            })}
          </Text>
          <Anchor
            component="button"
            size="sm"
            fw={600}
            onClick={() => setModalOpen(true)}
            style={{ flexShrink: 0 }}
          >
            {t("upgrade.bannerAction")}
          </Anchor>
        </Group>
      </Alert>

      <Modal
        opened={modalOpen}
        onClose={handleDismissModal}
        title={
          <Group gap="xs">
            <IconShieldLock size={18} />
            <Text fw={600}>
              {t("upgrade.modalTitle", {
                from: pending.fromVersion
                  ? `v${pending.fromVersion}`
                  : t("upgrade.unknownPrevious"),
                to: pending.toVersion,
              })}
            </Text>
          </Group>
        }
        size="lg"
        centered
      >
        <Stack gap="sm">
          <Alert color="blue" variant="light" icon={<IconInfoCircle size={16} />} py={8}>
            <Text size="xs">{t("upgrade.modalIntro")}</Text>
          </Alert>
          {UPGRADE_CHECKLIST.map((item, index) => (
            <UpgradeItemCard
              key={item.id}
              item={item}
              index={index}
              isAdmin
              mfaEnrolled={mfaEnrolled}
              mfaQuerying={mfaQuerying}
              onConfirm={handleConfirm}
              onNavigate={handleNavigate}
            />
          ))}
        </Stack>
      </Modal>
    </>
  );
}
