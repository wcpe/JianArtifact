// 共享 MFA 组件：因子登记步。
// 纯文本展示 otpauth 登记 URI（仅展示一次）+ 手动录入说明 + 6 位 OTP 输入 + 确认按钮。
// 登录模态框与设置页登记引导共用；OTP 本地管理，确认时把净化后的口令交给 onConfirm。
import { Alert, Button, Code, Group, Stack, Text } from "@mantine/core";
import { IconAlertCircle } from "@tabler/icons-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { OtpInput, OTP_LENGTH } from "./OtpInput";

interface Props {
  /** otpauth:// 登记 URI（后端只下发一次，纯文本展示供手动录入）。 */
  enrollUri: string;
  /** 用户输入首枚 OTP 后确认登记；口令已净化（纯数字 6 位）。 */
  onConfirm: (otp: string) => void;
  loading?: boolean;
  /** 外部错误（如确认失败的服务端消息）；为空不渲染警示。 */
  error?: string | null;
  /** 提供时渲染取消按钮（登录流用）；设置页等内嵌场景可不传。 */
  onCancel?: () => void;
  /**
   * 输入满 6 位即自动提交（等价点击确认）。
   * 默认 false：登录流等行为不变场景保持手动确认。
   */
  autoSubmit?: boolean;
}

/** 因子登记步：URI 展示 + 首枚 OTP 确认。 */
export function EnrollStep({ enrollUri, onConfirm, loading, error, onCancel, autoSubmit }: Props) {
  const { t } = useTranslation();
  const [otp, setOtp] = useState("");

  const confirm = (code: string) => {
    if (code.length !== OTP_LENGTH || loading) {
      return;
    }
    onConfirm(code);
  };

  return (
    <Stack>
      <Text size="sm">{t("mfa.enrollUriHint")}</Text>
      {/* otpauth URI 只能纯文本展示：没有二维码库，手动录入是唯一兜底路径。 */}
      <Code block>{enrollUri}</Code>
      <Text size="xs" c="dimmed">
        {t("mfa.manualEntryHint")}
      </Text>
      {error ? (
        <Alert icon={<IconAlertCircle size={16} />} color="red" variant="light">
          {error}
        </Alert>
      ) : null}
      <OtpInput
        value={otp}
        onChange={setOtp}
        onComplete={autoSubmit ? confirm : undefined}
        disabled={loading}
        autoFocus
      />
      <Group justify="flex-end">
        {onCancel ? (
          <Button variant="default" onClick={onCancel}>
            {t("common.cancel")}
          </Button>
        ) : null}
        <Button onClick={() => confirm(otp)} loading={loading} disabled={otp.length !== OTP_LENGTH}>
          {t("mfa.confirmEnroll")}
        </Button>
      </Group>
    </Stack>
  );
}
