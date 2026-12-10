// 共享 MFA 组件：6 位一次性口令输入。
// 数字过滤 + 长度截断在 onChange 内完成，天然粘贴友好（粘贴含空格/连字符的口令会被净化），
// 输入满 6 位经 onComplete 通知父组件（是否自动提交由父组件决定）。
import { TextInput } from "@mantine/core";
import { useTranslation } from "react-i18next";

export const OTP_LENGTH = 6;

interface Props {
  /** 受控值：只含数字、长度不超过 6（组件会强制净化输入）。 */
  value: string;
  onChange: (value: string) => void;
  /** 输入满 6 位数字时触发（每次达到满长都会触发一次，回删重输会再次触发）。 */
  onComplete?: (value: string) => void;
  label?: string;
  error?: string;
  disabled?: boolean;
  /** 自动聚焦：在 Mantine Modal 内经 data-autofocus 生效，普通页面经 autoFocus 生效。 */
  autoFocus?: boolean;
}

/** 净化输入：剔除非数字并按 6 位截断（粘贴「123 456」得到「123456」）。 */
export function sanitizeOtp(raw: string): string {
  return raw.replace(/\D/g, "").slice(0, OTP_LENGTH);
}

/** 6 位 OTP 输入框（受控）：numeric 输入模式 + one-time-code 自动填充。 */
export function OtpInput({
  value,
  onChange,
  onComplete,
  label,
  error,
  disabled,
  autoFocus,
}: Props) {
  const { t } = useTranslation();

  const handleChange = (raw: string) => {
    const next = sanitizeOtp(raw);
    if (next === value) {
      return;
    }
    onChange(next);
    if (next.length === OTP_LENGTH) {
      onComplete?.(next);
    }
  };

  return (
    <TextInput
      label={label ?? t("mfa.otpCode")}
      withAsterisk
      value={value}
      onChange={(e) => handleChange(e.currentTarget.value)}
      error={error}
      disabled={disabled}
      inputMode="numeric"
      autoComplete="one-time-code"
      placeholder={t("mfa.otpPlaceholder")}
      // data-autofocus 是 Mantine Modal 的聚焦协议；autoFocus 服务普通页面场景。
      {...(autoFocus ? { "data-autofocus": true, autoFocus: true } : {})}
    />
  );
}
