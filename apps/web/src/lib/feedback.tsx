// 通知与确认弹窗的集中封装：统一列表 / 表单页的成功、失败反馈与危险操作二次确认，
// 避免各页重复样板并保持交互一致。
import { Text } from "@mantine/core";
import { modals } from "@mantine/modals";
import { notifications } from "@mantine/notifications";

import { ApiError } from "../api/client";

/** 失败提示：ApiError 取其后端消息，其余转字符串。 */
export function notifyError(err: unknown): void {
  notifications.show({
    color: "red",
    message: err instanceof ApiError ? err.message : String(err),
  });
}

/**
 * 全局通知容器（<Notifications>）的统一配置。
 *
 * 关闭拖拽消失手势（allowDragDismiss）：它会在指针拖动超过阈值后把 document.body 设为
 * user-select: none，通知里的文字因而无法拖选复制（用户反馈的「toast 提示无法拖拽复制」）。
 * 悬停暂停自动关闭仍然生效（pauseResetOnHover 默认 all），可从容拖选复制文案。
 */
export const NOTIFICATIONS_PROPS = {
  position: "top-right",
  allowDragDismiss: false,
} as const;

/** 成功提示（绿色）。 */
export function notifySuccess(message: string): void {
  notifications.show({ color: "green", message });
}

export interface ConfirmOptions {
  title: string;
  message: string;
  confirmLabel: string;
  cancelLabel: string;
  onConfirm: () => void;
}

function openConfirm(
  { title, message, confirmLabel, cancelLabel, onConfirm }: ConfirmOptions,
  dangerous: boolean,
): void {
  modals.openConfirmModal({
    title,
    centered: true,
    children: <Text size="sm">{message}</Text>,
    labels: { confirm: confirmLabel, cancel: cancelLabel },
    ...(dangerous ? { confirmProps: { color: "red" } } : {}),
    onConfirm,
  });
}

/** 普通写操作确认弹窗：保留中性强调色，避免把启动或续传误示为危险操作。 */
export function confirmAction(options: ConfirmOptions): void {
  openConfirm(options, false);
}

/**
 * 危险操作二次确认弹窗：确认按钮红色，替代原生 window.confirm，
 * 与 Mantine 主题 / 暗色一致，且可本地化按钮文案。
 */
export function confirmDanger(options: ConfirmOptions): void {
  openConfirm(options, true);
}
