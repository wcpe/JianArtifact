// 账号安全页（自助登记闭环）
// MFA 状态卡片展示、未登记管理员的建议提示、三步登记向导流转与会话轮换登出。
// devmock 默认 admin 已登记；未登记 / 待确认场景用 server.use 覆盖 /auth/mfa/status。
import { server } from "@jianartifact/devmock/node";
import { http, HttpResponse } from "msw";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { AccountSecurityPage } from "../src/pages/AccountSecurityPage";
import { renderWithProviders } from "./harness";

const STATUS_URL = "*/api/v1/auth/mfa/status";

/** 覆盖因子状态桩：默认全字段可覆写。 */
function mockMfaStatus(patch: Partial<Record<string, unknown>> = {}) {
  server.use(
    http.get(STATUS_URL, () =>
      HttpResponse.json({
        enrolled: false,
        enrollmentPending: false,
        recoveryCodesRemaining: 0,
        mfaRequired: false,
        ...patch,
      }),
    ),
  );
}

describe("账号安全页", () => {
  it("已登记用户正确展示状态四元组", async () => {
    renderWithProviders(<AccountSecurityPage />, { route: "/account", authenticated: true });

    // devmock 默认桩：enrolled=true / enrollmentPending=false / recoveryCodesRemaining=4 / mfaRequired=true。
    expect(await screen.findByText("双因素认证（TOTP）")).toBeTruthy();
    expect(screen.getByText("已登记")).toBeTruthy();
    expect(screen.queryByText("待确认")).toBeNull();
    expect(screen.getByText(/剩余恢复码 4 枚/)).toBeTruthy();
    expect(screen.getByText(/管理员账号：强烈建议启用双因素认证/)).toBeTruthy();
    // 已登记：不出现未登记建议提示；按钮文案为「重新登记」。
    expect(screen.queryByText(/登记完全自愿/)).toBeNull();
    expect(screen.getByRole("button", { name: "重新登记 TOTP" })).toBeTruthy();
  });

  it("未登记的管理员展示建议启用提示与登记入口", async () => {
    mockMfaStatus({ enrolled: false, enrollmentPending: false, mfaRequired: true });
    renderWithProviders(<AccountSecurityPage />, { route: "/account", authenticated: true });

    expect(await screen.findByText(/管理员账号建议启用双因素认证/)).toBeTruthy();
    expect(screen.getByText(/登记完全自愿/)).toBeTruthy();
    expect(screen.getByText("未登记")).toBeTruthy();
    expect(screen.getByRole("button", { name: "登记 TOTP" })).toBeTruthy();
  });

  it("存在未完成的登记时展示待确认状态", async () => {
    mockMfaStatus({ enrolled: false, enrollmentPending: true, mfaRequired: true });
    renderWithProviders(<AccountSecurityPage />, { route: "/account", authenticated: true });

    expect(await screen.findByText("待确认")).toBeTruthy();
    expect(screen.getByText(/存在尚未完成的登记/)).toBeTruthy();
  });

  it("登记向导三步流转：说明 → OTP 确认 → 恢复码 → 完成后登出轮换会话", async () => {
    let enrollCalled = false;
    let confirmBody: { challengeToken?: string; otp?: string } | null = null;
    server.use(
      http.post("*/api/v1/auth/mfa/enroll", () => {
        enrollCalled = true;
        return HttpResponse.json({
          challengeId: "ch-test-01",
          challengeToken: "test-challenge-token",
          expiresAt: new Date(Date.now() + 15 * 60_000).toISOString(),
          enrollmentUri:
            "otpauth://totp/JianArtifact:admin?secret=JBSWY3DPEHPK3PXP&issuer=JianArtifact&digits=6&period=30",
        });
      }),
      http.post("*/api/v1/auth/mfa/enroll/confirm", async ({ request }) => {
        confirmBody = (await request.json()) as { challengeToken?: string; otp?: string };
        return HttpResponse.json({
          recoveryCodes: ["rc-aaaa1111", "rc-bbbb2222", "rc-cccc3333"],
        });
      }),
    );
    const user = userEvent.setup();
    renderWithProviders(<AccountSecurityPage />, { route: "/account", authenticated: true });
    await screen.findByText("双因素认证（TOTP）");
    expect(localStorage.getItem("jianartifact.user")).not.toBeNull();

    // 第一步：说明页，如实告知会话轮换；确认后才发起登记挑战。
    await user.click(screen.getByRole("button", { name: "重新登记 TOTP" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/登记成功后当前会话将被轮换失效/)).toBeTruthy();
    expect(enrollCalled).toBe(false);
    await user.click(within(dialog).getByRole("button", { name: "开始登记" }));

    // 第二步：二维码与纯文本登记地址同时展示，输入首枚 OTP 确认。
    await within(dialog).findByText(/otpauth:\/\/totp\//);
    await within(dialog).findByRole("img", { name: /登记二维码/ });
    expect(enrollCalled).toBe(true);
    await user.type(within(dialog).getByLabelText(/一次性口令/), "123456");
    await user.click(within(dialog).getByRole("button", { name: "确认登记" }));

    // 第三步：恢复码逐行展示 + 「我已保存」确认。
    await within(dialog).findByText(/rc-aaaa1111/);
    expect(within(dialog).queryByRole("img", { name: /登记二维码/ })).toBeNull();
    await waitFor(() =>
      expect(confirmBody).toEqual({ challengeToken: "test-challenge-token", otp: "123456" }),
    );
    expect(confirmBody).not.toBeNull();
    expect(within(dialog).getByText(/rc-bbbb2222/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "我已保存，退出并重新登录" }));

    // 完成后会话轮换：本地会话被清除（下次操作即须重新登录），弹窗关闭。
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(localStorage.getItem("jianartifact.user")).toBeNull());
  });

  it("OTP 确认失败时向导停留在登记步并就地展示错误，可重试", async () => {
    server.use(
      http.post("*/api/v1/auth/mfa/enroll/confirm", () =>
        HttpResponse.json(
          { error: { code: "invalid_auth_challenge", message: "一次性口令不正确" } },
          { status: 401 },
        ),
      ),
    );
    const user = userEvent.setup();
    renderWithProviders(<AccountSecurityPage />, { route: "/account", authenticated: true });
    await screen.findByText("双因素认证（TOTP）");

    await user.click(screen.getByRole("button", { name: "重新登记 TOTP" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("button", { name: "开始登记" }));
    await within(dialog).findByText(/otpauth:\/\/totp\//);
    await user.type(within(dialog).getByLabelText(/一次性口令/), "000000");
    await user.click(within(dialog).getByRole("button", { name: "确认登记" }));

    // 错误就地展示，URI 仍在（同一挑战可重试），没有跳到恢复码步。
    await within(dialog).findByText(/一次性口令不正确/);
    expect(within(dialog).getByText(/otpauth:\/\/totp\//)).toBeTruthy();
    expect(within(dialog).queryByText(/rc-/)).toBeNull();
  });

  it("取消登记向导不影响现有会话", async () => {
    const user = userEvent.setup();
    renderWithProviders(<AccountSecurityPage />, { route: "/account", authenticated: true });
    await screen.findByText("双因素认证（TOTP）");

    await user.click(screen.getByRole("button", { name: "重新登记 TOTP" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("button", { name: "取消" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(localStorage.getItem("jianartifact.user")).not.toBeNull();
  });
});
