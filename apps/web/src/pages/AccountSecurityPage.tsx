// 账号安全页（/account 自助登记闭环）：MFA 状态卡片 + TOTP 自助登记向导。
// 普通用户同样需要登记自己的因子，故路由只要求登录、不要求管理员。
//
// 关键安全语义（与 security-two-factor-authentication.md 一致）：
// - 登记 URI 纯文本展示、不做二维码（安全规格的刻意决定，见 security-two-factor-authentication.md）；
// - 确认登记成功后服务端轮换会话（账号代次提升，所有旧会话作废），
//   用户必须重新登录——向导说明页与收尾动作都如实告知，不伪装无感完成；
// - 恢复码仅在确认响应里下发一次，逐行展示 + 一键复制，关闭即永失。
import { Alert, Badge, Button, Card, Group, Modal, Stack, Stepper, Text } from "@mantine/core";
import { useDisclosure } from "@mantine/hooks";
import { IconAlertTriangle, IconInfoCircle, IconKey, IconShieldLock } from "@tabler/icons-react";
import { useCallback, useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "../api/client";
import { beginMfaEnroll, confirmMfaEnroll, getMfaStatus } from "../api/endpoints";
import { PageShell } from "../app/PageShell";
import { useAuth } from "../auth/AuthContext";
import { AsyncBoundary, ContentSkeleton } from "../components/AsyncBoundary";
import { EnrollStep } from "../components/mfa/EnrollStep";
import { RecoveryCodesStep } from "../components/mfa/RecoveryCodesStep";
import { useAsync } from "../hooks/useAsync";
import { notifyError, notifySuccess } from "../lib/feedback";

/** 登记向导的状态机：intro（说明）→ enroll（录入与验证）→ codes（恢复码展示）。 */
type WizardStep = "intro" | "enroll" | "codes";

export function AccountSecurityPage() {
  const { t } = useTranslation();
  const { logout } = useAuth();
  const status = useAsync(getMfaStatus, [], { cacheKey: "account:mfa-status" });

  const [wizardOpened, wizard] = useDisclosure(false);
  const [step, setStep] = useState<WizardStep>("intro");
  const [challengeToken, setChallengeToken] = useState("");
  const [enrollUri, setEnrollUri] = useState("");
  const [recoveryCodes, setRecoveryCodes] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  // 在途错误就地展示：begin 失败停留在说明步警示，confirm 失败由 EnrollStep 的 error 承载，
  // 同一挑战未用尽前用户可直接重试，不必重开向导。
  const [error, setError] = useState<string | null>(null);

  const resetWizard = useCallback(() => {
    setStep("intro");
    setChallengeToken("");
    setEnrollUri("");
    setRecoveryCodes([]);
    setBusy(false);
    setError(null);
  }, []);

  const errorMessage = (err: unknown) => (err instanceof ApiError ? err.message : String(err));

  // 登记成功后会话已被服务端轮换：无论是「我已保存」收尾还是中途关闭弹窗，
  // 只要确认已经兑现，就必须走同一条收尾路径——本地登出并引导重新登录，
  // 否则用户会拿着已作废的会话继续操作、在下一次请求才被 401 踢出。
  const finishAndRotateSession = useCallback(() => {
    wizard.close();
    resetWizard();
    notifySuccess(t("account.finishNotice"));
    void logout();
  }, [wizard, resetWizard, logout, t]);

  const closeWizard = useCallback(() => {
    // 已确认登记的关闭视同收尾：恢复码永失是用户自己的选择，但会话轮换必须执行到位。
    if (recoveryCodes.length > 0) {
      finishAndRotateSession();
      return;
    }
    wizard.close();
    resetWizard();
  }, [recoveryCodes.length, finishAndRotateSession, wizard, resetWizard]);

  // 打开向导时复位到说明步，避免残留上一次的挑战或恢复码。
  const openWizard = () => {
    resetWizard();
    wizard.open();
  };

  // 说明步确认：此刻才发起登记挑战（otpauth URI 仅在下发的这一次可展示）。
  const handleBegin = () => {
    setBusy(true);
    setError(null);
    beginMfaEnroll()
      .then((res) => {
        setChallengeToken(res.challengeToken);
        setEnrollUri(res.enrollmentUri);
        setStep("enroll");
      })
      .catch((err: unknown) => {
        setError(errorMessage(err));
        notifyError(err);
      })
      .finally(() => setBusy(false));
  };

  // OTP 确认：成功后进入恢复码步；失败留在登记步就地展示错误（挑战未用尽可重试）。
  const handleConfirm = (otp: string) => {
    setBusy(true);
    setError(null);
    confirmMfaEnroll(challengeToken, otp)
      .then((res) => {
        setRecoveryCodes(res.recoveryCodes);
        setStep("codes");
      })
      .catch((err: unknown) => {
        setError(errorMessage(err));
      })
      .finally(() => setBusy(false));
  };

  const stepIndex = step === "intro" ? 0 : step === "enroll" ? 1 : 2;

  return (
    <>
      <PageShell>
        <AsyncBoundary state={status} skeleton={<ContentSkeleton rows={3} />}>
          {(mfa) => (
            <Stack gap="md" maw={720}>
              <Card withBorder radius="md" padding="lg">
                <Stack gap="sm">
                  {/* 未登记的管理员看到建议性提示：不再是锁定警告（MFA 自愿），
                      但敏感操作 step-up 的事实性影响仍需如实告知。 */}
                  {mfa.mfaRequired && !mfa.enrolled ? (
                    <Alert icon={<IconAlertTriangle size={16} />} color="orange" variant="light">
                      {t("account.enrollRequiredAlert")}
                    </Alert>
                  ) : null}
                  <Group justify="space-between" wrap="nowrap">
                    <Group gap="xs" wrap="nowrap">
                      <IconShieldLock size={20} />
                      <Text fw={600}>{t("account.mfaCardTitle")}</Text>
                    </Group>
                    {mfa.enrolled ? (
                      <Badge color="green" variant="light">
                        {t("account.enrolledBadge")}
                      </Badge>
                    ) : mfa.enrollmentPending ? (
                      <Badge color="yellow" variant="light">
                        {t("account.pendingBadge")}
                      </Badge>
                    ) : (
                      <Badge color="gray" variant="light">
                        {t("account.notEnrolledBadge")}
                      </Badge>
                    )}
                  </Group>
                  <Text size="sm" c="dimmed">
                    {mfa.mfaRequired ? t("account.policyRequired") : t("account.policyOptional")}
                  </Text>
                  {mfa.enrolled ? (
                    <Text size="sm">
                      {t("account.recoveryCodesCount", { count: mfa.recoveryCodesRemaining })}
                    </Text>
                  ) : null}
                  {!mfa.enrolled && mfa.enrollmentPending ? (
                    <Alert icon={<IconInfoCircle size={16} />} color="yellow" variant="light">
                      {t("account.pendingHint")}
                    </Alert>
                  ) : null}
                  <Group justify="flex-start">
                    <Button
                      leftSection={<IconKey size={16} />}
                      variant={mfa.enrolled ? "light" : "filled"}
                      onClick={openWizard}
                    >
                      {mfa.enrolled ? t("account.reEnrollButton") : t("account.enrollButton")}
                    </Button>
                  </Group>
                </Stack>
              </Card>
            </Stack>
          )}
        </AsyncBoundary>
      </PageShell>

      {/* 登记向导：Modal 内嵌 Stepper（照 BackupCreateModal 先例）。
          恢复码步禁止点击外部 / Esc 误关——误关等于恢复码永失；主动点关闭仍走会话轮换收尾。 */}
      <Modal
        opened={wizardOpened}
        onClose={closeWizard}
        title={t("account.wizardTitle")}
        size="lg"
        centered
        closeOnClickOutside={step !== "codes"}
        closeOnEscape={step !== "codes"}
      >
        <Stack gap="md">
          <Stepper active={stepIndex} size="sm" allowNextStepsSelect={false}>
            <Stepper.Step label={t("account.stepIntro")} />
            <Stepper.Step label={t("account.stepEnroll")} />
            <Stepper.Step label={t("account.stepCodes")} />
          </Stepper>

          {step === "intro" ? (
            <Stack gap="sm">
              <Text size="sm">{t("account.introWhy")}</Text>
              {/* 会话轮换是设计行为：必须如实说明，不得伪装成无感完成。 */}
              <Alert icon={<IconAlertTriangle size={16} />} color="orange" variant="light">
                {t("account.introRotation")}
              </Alert>
              {/* 重新登记会作废旧因子与旧恢复码，这一条只有已登记用户需要看到。 */}
              {status.data?.enrolled ? (
                <Alert icon={<IconInfoCircle size={16} />} color="blue" variant="light">
                  {t("account.introReEnroll")}
                </Alert>
              ) : null}
              {error ? (
                <Alert icon={<IconAlertTriangle size={16} />} color="red" variant="light">
                  {error}
                </Alert>
              ) : null}
              <Group justify="flex-end">
                <Button variant="default" onClick={closeWizard}>
                  {t("common.cancel")}
                </Button>
                <Button onClick={handleBegin} loading={busy}>
                  {t("account.introStart")}
                </Button>
              </Group>
            </Stack>
          ) : null}

          {step === "enroll" ? (
            // 复用共享登记步：URI 纯文本展示（不做二维码）+ 首枚 OTP 确认；
            // 保持手动确认（不开 autoSubmit），误输入不白白消耗挑战次数。
            <EnrollStep
              enrollUri={enrollUri}
              onConfirm={handleConfirm}
              loading={busy}
              error={error}
              onCancel={closeWizard}
            />
          ) : null}

          {step === "codes" ? (
            // 恢复码仅此一次展示；确认按钮文案带登出语义，收尾即轮换会话。
            <RecoveryCodesStep
              codes={recoveryCodes}
              onDone={finishAndRotateSession}
              doneLabel={t("account.codesDoneRelogin")}
            />
          ) : null}
        </Stack>
      </Modal>
    </>
  );
}
