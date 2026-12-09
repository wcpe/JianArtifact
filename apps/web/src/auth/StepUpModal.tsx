// 升舱（step-up）模态框：敏感操作被要求「近期强认证」时的全局 OTP 提升入口。
// 与 LoginModalProvider 同构：任一时刻全局只有一个实例，重复触发合并为同一挑战；
// 成功 resolve（withStepUp 随后自动重试原调用），取消/挑战死亡按原错误 reject。
//
// 后端错误语义（FR-167 防探测设计）：OTP 错误、挑战过期、尝试耗尽、会话绑定不符
// 一律返回统一的 invalid_auth_challenge，前端无法区分「错码」与「挑战已死」。
// 因此这里用挑战自带 expiresAt 做本地死亡判定：未过期时的失败按错码处理（同挑战重试），
// 已过期时不再发起请求，直接走死亡收尾。
import { Alert, Anchor, Button, Group, Modal, Stack, Text } from "@mantine/core";
import { IconAlertCircle, IconShieldLock } from "@tabler/icons-react";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";

import { ApiError } from "../api/client";
import { beginMfaStepUp, getMfaStatus, verifyMfaStepUp } from "../api/endpoints";
import type { MfaStepUpChallenge } from "../api/types";
import { OtpInput, OTP_LENGTH } from "../components/mfa/OtpInput";

/** 升舱流程的阶段机。 */
type StepUpPhase =
  | { kind: "closed" }
  // 打开后先读因子状态：未登记与已登记是两条完全不同的路径。
  | { kind: "loading" }
  // 未登记因子：拿不到有效 OTP，尝试也必败，引导去 /account 登记。
  | { kind: "guidance" }
  | { kind: "challenge"; challenge: MfaStepUpChallenge }
  // 挑战已失效（本地过期判定或服务端统一挑战错误收尾）：原操作须重新发起。
  | { kind: "dead" };

interface StepUpWaiter {
  resolve: () => void;
  reject: (error: unknown) => void;
}

export interface StepUpModalContextValue {
  /**
   * 打开升舱流程：成功 resolve；用户取消或挑战失效时以原错误（调用方捕获的
   * recent_mfa_required）reject。重复触发合并到当前在途流程（共享同一次挑战），
   * 不会重复签发挑战。
   */
  openStepUp: (originalError?: unknown) => Promise<void>;
}

const StepUpModalContext = createContext<StepUpModalContextValue | null>(null);

/** 判定升舱挑战是否已过服务端给的过期时刻（RFC3339）。 */
export function stepUpChallengeExpired(
  challenge: MfaStepUpChallenge,
  now: Date = new Date(),
): boolean {
  const expiresAt = Date.parse(challenge.expiresAt);
  if (Number.isNaN(expiresAt)) {
    // 解析不出过期时间时按未过期处理：让服务端裁决，不在前端臆造死亡。
    return false;
  }
  return expiresAt <= now.getTime();
}

export function StepUpModalProvider({ children }: { children: ReactNode }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [phase, setPhase] = useState<StepUpPhase>({ kind: "closed" });
  const [otp, setOtp] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [inlineError, setInlineError] = useState<string | null>(null);
  // 等待者队列：原始错误在第一次触发时捕获，取消/挑战死亡时原样抛回给所有调用方。
  const waitersRef = useRef<StepUpWaiter[]>([]);
  const originalErrorRef = useRef<unknown>(null);
  // 同一流程内的登记状态缓存：因子登记必须换页到 /account 完成，
  // 本模态的生命周期内 enrolled 不可能从 false 变 true，缓存不会失真。
  const enrolledRef = useRef<boolean | null>(null);

  const opened = phase.kind !== "closed";

  /** 完结当前流程：成功则 resolve 全部等待者，失败则以原错误 reject，并复位状态。 */
  const finish = useCallback((outcome: "success" | "failure") => {
    const waiters = waitersRef.current;
    waitersRef.current = [];
    if (outcome === "success") {
      for (const waiter of waiters) waiter.resolve();
    } else {
      for (const waiter of waiters) waiter.reject(originalErrorRef.current);
    }
    originalErrorRef.current = null;
    enrolledRef.current = null;
    setOtp("");
    setInlineError(null);
    setSubmitting(false);
    setPhase({ kind: "closed" });
  }, []);

  const openStepUp = useCallback((originalError?: unknown) => {
    if (waitersRef.current.length === 0) {
      originalErrorRef.current = originalError ?? null;
    }
    return new Promise<void>((resolve, reject) => {
      waitersRef.current.push({ resolve, reject });
      // 已在流程中（任意打开阶段）则合并进同一挑战，不重开模态、不重复签发。
      setPhase((current) => (current.kind === "closed" ? { kind: "loading" } : current));
    });
  }, []);

  // 引导阶段：读因子状态决定走 OTP 挑战还是登记引导。
  useEffect(() => {
    if (phase.kind !== "loading") {
      return;
    }
    let cancelled = false;
    const bootstrap = async () => {
      try {
        if (enrolledRef.current === null) {
          const status = await getMfaStatus();
          enrolledRef.current = status.enrolled;
        }
        if (!enrolledRef.current) {
          if (!cancelled) setPhase({ kind: "guidance" });
          return;
        }
        const challenge = await beginMfaStepUp();
        if (cancelled) return;
        // 拿到的挑战理论上总是未过期（服务端刚签发），但仍过一次本地判定：
        // 时钟漂移或极端网络延迟下，直接展示死挑战文案好过让用户对着死挑战输码。
        if (stepUpChallengeExpired(challenge)) {
          setPhase({ kind: "dead" });
        } else {
          setPhase({ kind: "challenge", challenge });
        }
      } catch {
        // 引导失败（如会话已失效）：整个流程按失败收尾，原错误抛回调用方。
        if (!cancelled) finish("failure");
      }
    };
    void bootstrap();
    return () => {
      cancelled = true;
    };
  }, [phase.kind, finish]);

  /** 挑战死亡收尾：展示「重新发起」文案。 */
  const markDead = useCallback(() => {
    setOtp("");
    setInlineError(null);
    setSubmitting(false);
    setPhase({ kind: "dead" });
  }, []);

  const handleVerify = useCallback(
    (value?: string) => {
      if (phase.kind !== "challenge" || submitting) {
        return;
      }
      const code = (value ?? otp).trim();
      if (code.length !== OTP_LENGTH) {
        return;
      }
      // 本地过期判定优先：过期的挑战必死，不再消耗一次服务端往返。
      if (stepUpChallengeExpired(phase.challenge)) {
        markDead();
        return;
      }
      setSubmitting(true);
      setInlineError(null);
      verifyMfaStepUp(phase.challenge.challengeToken, code)
        .then(() => finish("success"))
        .catch((error: unknown) => {
          setSubmitting(false);
          if (error instanceof ApiError && error.code === "invalid_auth_challenge") {
            // 统一挑战错误：挑战未过期时按错码处理（同挑战内可重试），
            // 已过期则按死亡收尾——两者无法从错误码区分，只能靠 expiresAt。
            if (stepUpChallengeExpired(phase.challenge)) {
              markDead();
            } else {
              setOtp("");
              setInlineError(t("stepUp.otpInvalid"));
            }
            return;
          }
          // 限流/网络/服务端故障：同样留在原挑战内展示错误，可再试。
          setInlineError(error instanceof ApiError ? error.message : String(error));
        });
    },
    [phase, otp, submitting, finish, markDead, t],
  );

  /** 死亡阶段的关闭：拒绝所有等待者（原错误抛回调用方），不复用 finish 的关闭语义差异。 */
  const handleDeadClose = useCallback(() => {
    finish("failure");
  }, [finish]);

  /** 用户主动取消：以原错误拒绝全部等待者。 */
  const handleCancel = useCallback(() => {
    finish("failure");
  }, [finish]);

  /** 未登记引导的跳转：按取消语义以原错误拒绝等待者（操作确实没有完成），随后跳转登记页。 */
  const handleGotoAccount = useCallback(() => {
    finish("failure");
    navigate("/account");
  }, [finish, navigate]);

  const value = useMemo<StepUpModalContextValue>(() => ({ openStepUp }), [openStepUp]);

  return (
    <StepUpModalContext.Provider value={value}>
      {children}
      <Modal opened={opened} onClose={handleCancel} title={t("stepUp.title")} centered>
        <Stack>
          {phase.kind === "loading" ? (
            <Text c="dimmed" size="sm">
              {t("common.loading")}
            </Text>
          ) : null}
          {phase.kind === "guidance" ? (
            <>
              <Alert icon={<IconShieldLock size={16} />} color="yellow" variant="light">
                {t("stepUp.notEnrolledHint")}
              </Alert>
              <Group justify="flex-end">
                <Button variant="default" onClick={handleCancel}>
                  {t("common.cancel")}
                </Button>
                <Button onClick={handleGotoAccount}>{t("stepUp.gotoAccount")}</Button>
              </Group>
            </>
          ) : null}
          {phase.kind === "challenge" ? (
            <>
              <Text size="sm" c="dimmed">
                {t("stepUp.explain")}
              </Text>
              {inlineError ? (
                <Alert icon={<IconAlertCircle size={16} />} color="red" variant="light">
                  {inlineError}
                </Alert>
              ) : null}
              {/* 输满 6 位自动提交：升舱是操作链中的插曲，少一次点击；
                  错码后输入框清空，重新输满会再次触发。 */}
              <OtpInput value={otp} onChange={setOtp} onComplete={handleVerify} autoFocus />
              <Group justify="flex-end">
                <Button variant="default" onClick={handleCancel}>
                  {t("common.cancel")}
                </Button>
                <Button
                  onClick={() => handleVerify()}
                  loading={submitting}
                  disabled={otp.length !== OTP_LENGTH}
                >
                  {t("stepUp.verify")}
                </Button>
              </Group>
            </>
          ) : null}
          {phase.kind === "dead" ? (
            <>
              <Alert icon={<IconAlertCircle size={16} />} color="red" variant="light">
                {t("stepUp.challengeDead")}
              </Alert>
              <Group justify="flex-end">
                <Button onClick={handleDeadClose}>{t("common.close")}</Button>
              </Group>
            </>
          ) : null}
          {phase.kind === "challenge" ? (
            <Anchor component="button" type="button" size="xs" c="dimmed" onClick={handleCancel}>
              {t("stepUp.cancelHint")}
            </Anchor>
          ) : null}
        </Stack>
      </Modal>
    </StepUpModalContext.Provider>
  );
}

/** 读取升舱模态框上下文；必须在 StepUpModalProvider 内使用。 */
export function useStepUpModal(): StepUpModalContextValue {
  const ctx = useContext(StepUpModalContext);
  if (!ctx) {
    throw new Error("useStepUpModal 必须在 StepUpModalProvider 内使用");
  }
  return ctx;
}

/**
 * step-up 拦截包装（FR-180 S2 / 规格 §3.4）。
 *
 * 不是全局 fetch 拦截器——只对显式接线的调用点生效。语义：
 * 1. 原样执行 apiCall；
 * 2. 捕获 `ApiError.code === "recent_mfa_required"` 时打开全局 StepUpModal；
 * 3. 用户完成 OTP 升舱后**自动重试原调用一次且仅一次**——重试仍失败（包括仍 403）
 *    原样抛出，绝不循环；
 * 4. 用户取消或挑战失效时，原始的 recent_mfa_required 错误照常抛出，
 *    由调用方既有的 notifyError 等路径呈现。
 *
 * 其余错误（非 recent_mfa_required）不拦截，原样透传。
 */
export async function withStepUp<T>(
  openStepUp: (originalError?: unknown) => Promise<void>,
  apiCall: () => Promise<T>,
): Promise<T> {
  try {
    return await apiCall();
  } catch (error) {
    if (!(error instanceof ApiError) || error.code !== "recent_mfa_required") {
      throw error;
    }
    // 升舱失败（取消/挑战死亡）时 openStepUp 以原错误 reject——直接透传。
    await openStepUp(error);
    // 重试一次且仅一次：无论成功失败都不再触发第二次升舱。
    return apiCall();
  }
}

/**
 * hook 形态：绑定当前 Provider 的 openStepUp，返回可直接包裹调用点的函数。
 * 页面里 `const stepUp = useStepUp();` 后 `stepUp(() => createUser(input))` 即可。
 */
export function useStepUp(): <T>(apiCall: () => Promise<T>) => Promise<T> {
  const { openStepUp } = useStepUpModal();
  return useCallback(
    <T,>(apiCall: () => Promise<T>) => withStepUp(openStepUp, apiCall),
    [openStepUp],
  );
}
