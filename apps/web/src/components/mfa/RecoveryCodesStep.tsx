// 共享 MFA 组件：一次性恢复码展示步。
// 恢复码仅展示一次、丢失无法找回：醒目警示 + 逐行展示 + 一键复制全部 + 「我已保存」确认。
import { Alert, Button, Code, Group, Stack } from "@mantine/core";
import { IconAlertTriangle } from "@tabler/icons-react";
import { useTranslation } from "react-i18next";

import { CopyTextButton } from "../CopyTextButton";

interface Props {
  /** 一次性恢复码批次（后端只下发一次）。 */
  codes: string[];
  /** 用户确认已保存后回调（登录流回口令步 / 设置页收尾）。 */
  onDone: () => void;
  /** 确认按钮文案；默认 mfa.codesDone（登录流可传入含「重新登录」语义的文案）。 */
  doneLabel?: string;
}

/** 恢复码展示步：警示 + 复制全部 + 确认收尾。 */
export function RecoveryCodesStep({ codes, onDone, doneLabel }: Props) {
  const { t } = useTranslation();
  return (
    <Stack>
      <Alert icon={<IconAlertTriangle size={16} />} color="orange" variant="light">
        {t("mfa.recoveryCodesHint")}
      </Alert>
      <Code block>{codes.join("\n")}</Code>
      <Group justify="flex-end">
        <CopyTextButton
          value={codes.join("\n")}
          label={t("mfa.copyAllCodes")}
          copiedLabel={t("mfa.codesCopied")}
          aria-label={t("mfa.copyAllCodes")}
        />
        <Button onClick={onDone}>{doneLabel ?? t("mfa.codesDone")}</Button>
      </Group>
    </Stack>
  );
}
