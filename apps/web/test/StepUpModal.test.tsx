// StepUpModal 全局升舱模态行为测试（FR-180 D2）：
// 挑战展示与 OTP 验证成功 / 错码同挑战重试 / 过期挑战死亡收尾 / 未登记因子引导 / 取消语义。
// 后端错误语义（FR-167 防探测）：错码与挑战死亡统一为 invalid_auth_challenge，
// 前端只能靠挑战自带 expiresAt 区分——这里对两种分支各做覆盖。
import { server } from "@jianartifact/devmock/node";
import { http, HttpResponse } from "msw";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it } from "vitest";

import {
  StepUpModalProvider,
  stepUpChallengeExpired,
  useStepUpModal,
} from "../src/auth/StepUpModal";
import type { MfaStepUpChallenge } from "../src/api/types";
import { renderWithProviders } from "./harness";

/** 探针：捕获 openStepUp 触发的 promise 结果，供断言 resolve/reject 语义。 */
function Probe({ onResult }: { onResult: (outcome: string) => void }) {
  const { openStepUp } = useStepUpModal();
  const [fired, setFired] = useState(false);
  return (
    <button
      type="button"
      data-testid="trigger"
      onClick={() => {
        if (fired) return;
        setFired(true);
        openStepUp(new Error("原始 recent_mfa_required")).then(
          () => onResult("resolved"),
          (error) => onResult(`rejected:${error instanceof Error ? error.message : "unknown"}`),
        );
      }}
    >
      触发升舱
    </button>
  );
}

function renderStepUp(onResult: (outcome: string) => void) {
  return renderWithProviders(
    <StepUpModalProvider>
      <Probe onResult={onResult} />
    </StepUpModalProvider>,
    { route: "/users", authenticated: true },
  );
}

/** 让 devmock 的升舱挑战过期时间受控（默认桩给 +10 分钟）。 */
function useChallengeExpiry(expiresAt: string) {
  server.use(
    http.post("*/api/v1/auth/mfa/step-up", () =>
      HttpResponse.json({
        challengeId: "ch-test",
        challengeToken: "tok-test",
        expiresAt,
      }),
    ),
  );
}

describe("stepUpChallengeExpired 本地死亡判定", () => {
  it("过期时刻已过判定为死亡，未来时刻判定为存活，无法解析按存活处理", () => {
    const base: MfaStepUpChallenge = {
      challengeId: "c",
      challengeToken: "t",
      expiresAt: "2026-01-01T00:00:00Z",
    };
    const now = new Date("2026-01-01T00:00:01Z");
    expect(stepUpChallengeExpired(base, now)).toBe(true);
    expect(stepUpChallengeExpired({ ...base, expiresAt: "2026-01-01T00:00:02Z" }, now)).toBe(false);
    // 契约保证 RFC3339，但解析失败时不臆造死亡，交给服务端裁决。
    expect(stepUpChallengeExpired({ ...base, expiresAt: "not-a-date" }, now)).toBe(false);
  });
});

describe("StepUpModal 升舱流程", () => {
  it("输入正确 OTP 验证成功后 resolve 并关闭模态", async () => {
    const outcomes: string[] = [];
    const user = userEvent.setup();
    renderStepUp((outcome) => outcomes.push(outcome));

    await user.click(screen.getByTestId("trigger"));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("安全验证")).toBeTruthy();

    // 输满 6 位自动提交（devmock 桩对任意 OTP 都返回成功）。
    await user.type(within(dialog).getByLabelText(/一次性口令/), "123456");

    await waitFor(() => expect(outcomes).toContain("resolved"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("OTP 错码（挑战未过期）留在同一挑战内提示错误，可继续重试", async () => {
    // 防探测语义：错码与挑战死亡统一为 invalid_auth_challenge；
    // 未过期时前端按错码处理——清空输入、展示提示、不签发新挑战。
    server.use(
      http.post("*/api/v1/auth/mfa/step-up/verify", () =>
        HttpResponse.json(
          { error: { code: "invalid_auth_challenge", message: "挑战校验失败" } },
          { status: 403 },
        ),
      ),
    );
    const outcomes: string[] = [];
    const user = userEvent.setup();
    renderStepUp((outcome) => outcomes.push(outcome));

    await user.click(screen.getByTestId("trigger"));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText(/一次性口令/), "000000");

    expect(await within(dialog).findByText("口令不正确，请重试")).toBeTruthy();
    // 流程仍然存活：未 resolve 也未 reject，输入框已清空等下一轮。
    expect(outcomes).toEqual([]);
    expect((within(dialog).getByLabelText(/一次性口令/) as HTMLInputElement).value).toBe("");
  });

  it("签发即过期的挑战直接展示失效文案，关闭后以原始错误 reject", async () => {
    useChallengeExpiry(new Date(Date.now() - 1000).toISOString());
    const outcomes: string[] = [];
    const user = userEvent.setup();
    renderStepUp((outcome) => outcomes.push(outcome));

    await user.click(screen.getByTestId("trigger"));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText(/验证挑战已失效/)).toBeTruthy();

    await user.click(within(dialog).getByRole("button", { name: "关闭" }));
    await waitFor(() => expect(outcomes.some((o) => o.startsWith("rejected:"))).toBe(true));
  });

  it("未登记因子的账号展示登记引导，不发起 OTP 挑战", async () => {
    server.use(
      http.get("*/api/v1/auth/mfa/status", () =>
        HttpResponse.json({
          enrolled: false,
          enrollmentPending: false,
          recoveryCodesRemaining: 0,
          mfaRequired: true,
        }),
      ),
    );
    const outcomes: string[] = [];
    const user = userEvent.setup();
    renderStepUp((outcome) => outcomes.push(outcome));

    await user.click(screen.getByTestId("trigger"));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText(/尚未登记认证因子/)).toBeTruthy();
    // 引导路径没有 OTP 输入框：无因子账号尝试也必败，不该对着挑战输码。
    expect(within(dialog).queryByLabelText(/一次性口令/)).toBeNull();

    await user.click(within(dialog).getByRole("button", { name: "前往账号安全" }));
    // 跳转登记同时按取消语义收尾：原错误抛回调用方，promise 不悬挂。
    await waitFor(() => expect(outcomes.some((o) => o.startsWith("rejected:"))).toBe(true));
  });

  it("用户主动取消时以原始错误 reject，不再发起验证", async () => {
    const outcomes: string[] = [];
    const user = userEvent.setup();
    renderStepUp((outcome) => outcomes.push(outcome));

    await user.click(screen.getByTestId("trigger"));
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByLabelText(/一次性口令/);

    await user.click(within(dialog).getByRole("button", { name: "取消" }));
    await waitFor(() => expect(outcomes).toContain("rejected:原始 recent_mfa_required"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("重复触发合并为同一挑战：挑战只签发一次，两个等待者共享同一结果", async () => {
    let beginCount = 0;
    server.use(
      http.post("*/api/v1/auth/mfa/step-up", () => {
        beginCount += 1;
        return HttpResponse.json({
          challengeId: "ch-merge",
          challengeToken: "tok-merge",
          expiresAt: new Date(Date.now() + 10 * 60_000).toISOString(),
        });
      }),
    );
    const outcomes: string[] = [];
    const user = userEvent.setup();

    function DoubleProbe() {
      const { openStepUp } = useStepUpModal();
      return (
        <button
          type="button"
          data-testid="trigger"
          onClick={() => {
            // 连续两次触发（模拟并发的两个敏感操作同时撞 recent_mfa_required）：
            // 第二次应并入在途流程，不重复签发挑战。
            openStepUp(new Error("第一次")).then(
              () => outcomes.push("first:resolved"),
              () => outcomes.push("first:rejected"),
            );
            openStepUp(new Error("第二次")).then(
              () => outcomes.push("second:resolved"),
              () => outcomes.push("second:rejected"),
            );
          }}
        >
          双重触发
        </button>
      );
    }
    renderWithProviders(
      <StepUpModalProvider>
        <DoubleProbe />
      </StepUpModalProvider>,
      { route: "/users", authenticated: true },
    );

    await user.click(screen.getByTestId("trigger"));
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByLabelText(/一次性口令/);
    // 合并语义：两次触发只签发一次挑战（第二次并入在途流程）。
    expect(beginCount).toBe(1);

    // 完成验证后两个等待者同时 resolve。
    await user.type(within(dialog).getByLabelText(/一次性口令/), "654321");
    await waitFor(() => expect(outcomes).toContain("first:resolved"));
    expect(outcomes).toContain("second:resolved");
  });
});
