// 用户管理代签认领票 UI 测试（FR-180 D5）：
// 行操作与自签发禁用 / reason 必填与签发明文一次展示 / 撞 recent_mfa_required 时
// 升舱模态接管并自动重试成功（D2+D5 汇合的端到端场景）。
import { server } from "@jianartifact/devmock/node";
import { http, HttpResponse } from "msw";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { UsersPage } from "../src/pages/UsersPage";
import { StepUpModalProvider } from "../src/auth/StepUpModal";
import { renderWithProviders } from "./harness";

function renderUsersPage() {
  // StepUpModalProvider 必须在路由内（useNavigate）；harness 的 MemoryRouter 在更外层。
  return renderWithProviders(
    <StepUpModalProvider>
      <UsersPage />
    </StepUpModalProvider>,
    { route: "/users", authenticated: true },
  );
}

/** 找到某个用户名所在行。 */
async function findRow(username: string): Promise<HTMLElement> {
  const cell = await screen.findByText(username);
  const row = cell.closest("tr");
  if (!row) throw new Error(`找不到 ${username} 所在行`);
  return row;
}

/** 打开指定用户行的代签 reason 弹窗。 */
async function openClaimDialog(user: ReturnType<typeof userEvent.setup>, username: string) {
  const row = await findRow(username);
  await user.click(within(row).getByRole("button", { name: "重置 MFA" }));
  return await screen.findByRole("dialog");
}

describe("用户管理 · 代签 MFA 认领票", () => {
  it("行内出现重置 MFA 操作，且不能给自己签发（按钮禁用）", async () => {
    renderUsersPage();

    // 当前登录人是 admin（harness 默认快照 id=1）：admin 行禁用，developer 行可用。
    const adminRow = await findRow("admin");
    expect(
      (within(adminRow).getByRole("button", { name: "重置 MFA" }) as HTMLButtonElement).disabled,
    ).toBe(true);

    const devRow = await findRow("developer");
    expect(
      (within(devRow).getByRole("button", { name: "重置 MFA" }) as HTMLButtonElement).disabled,
    ).toBe(false);
  });

  it("reason 必填：空原因禁止提交，签发后明文仅展示一次", async () => {
    const user = userEvent.setup();
    renderUsersPage();
    const dialog = await openClaimDialog(user, "developer");

    expect(within(dialog).getByText("签发 MFA 认领票")).toBeTruthy();
    // 弹窗内讲清代签后果并点名目标账号。
    expect(within(dialog).getByText(/developer/)).toBeTruthy();

    const submit = within(dialog).getByRole("button", { name: "签发认领票" }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);

    await user.type(within(dialog).getByLabelText(/签发原因/), "手机丢失，已视频核实");
    expect(submit.disabled).toBe(false);
    await user.click(submit);

    // 明文一次展示：票明文、复制按钮与账号/有效期元信息。
    expect(await screen.findByText("tk-mockplaintextticket")).toBeTruthy();
    expect(await screen.findByText("认领票（仅展示一次）")).toBeTruthy();
    expect(screen.getByRole("button", { name: "复制" })).toBeTruthy();
    expect(screen.getByText(/适用账号 developer/)).toBeTruthy();
  });

  it("撞 recent_mfa_required 时弹出升舱验证，完成后自动重试签发成功", async () => {
    // devmock 默认不模拟水位：这里第一次回 403 recent_mfa_required、第二次放行，
    // 验证 withStepUp 的「升舱 + 自动重试一次」闭环。
    let calls = 0;
    server.use(
      http.post("*/api/v1/users/:id/mfa/claim-ticket", () => {
        calls += 1;
        if (calls === 1) {
          return HttpResponse.json(
            { error: { code: "recent_mfa_required", message: "需要近期强认证" } },
            { status: 403 },
          );
        }
        return HttpResponse.json(
          {
            ticketId: "tki-after-stepup",
            ticket: "tk-after-stepup",
            username: "developer",
            expiresAt: new Date(Date.now() + 15 * 60_000).toISOString(),
          },
          { status: 201 },
        );
      }),
    );
    const user = userEvent.setup();
    renderUsersPage();
    const dialog = await openClaimDialog(user, "developer");

    await user.type(within(dialog).getByLabelText(/签发原因/), "工单#42 核实本人");
    await user.click(within(dialog).getByRole("button", { name: "签发认领票" }));

    // 升舱模态接管：输 OTP 完成验证（devmock 对任意 OTP 返回成功）。
    expect(await screen.findByText("安全验证")).toBeTruthy();
    await user.type(screen.getByLabelText(/一次性口令/), "123456");

    // 自动重试成功：票明文展示，且端点恰好被调用两次（首次 403 + 重试成功）。
    expect(await screen.findByText("tk-after-stepup")).toBeTruthy();
    expect(calls).toBe(2);
  });

  it("升舱取消时签发不执行，错误照常抛回", async () => {
    server.use(
      http.post("*/api/v1/users/:id/mfa/claim-ticket", () =>
        HttpResponse.json(
          { error: { code: "recent_mfa_required", message: "需要近期强认证" } },
          { status: 403 },
        ),
      ),
    );
    const user = userEvent.setup();
    renderUsersPage();
    const dialog = await openClaimDialog(user, "developer");

    await user.type(within(dialog).getByLabelText(/签发原因/), "取消场景");
    await user.click(within(dialog).getByRole("button", { name: "签发认领票" }));

    // 升舱模态出现后取消：reason 弹窗仍在（签发失败未关闭），错误通知出现。
    // 注意此时页面上有两个「取消」按钮（reason 弹窗的处于禁用态），须在升舱弹窗内定位。
    expect(await screen.findByText("安全验证")).toBeTruthy();
    const otpInput = screen.getByLabelText(/一次性口令/);
    const stepDialog = otpInput.closest('[role="dialog"]');
    if (!stepDialog) throw new Error("找不到升舱弹窗");
    await user.click(within(stepDialog).getByRole("button", { name: "取消" }));

    await waitFor(() => expect(screen.queryByText("安全验证")).toBeNull());
    // 没有签发成功：看不到票明文；reason 弹窗保留，可修正后重试。
    expect(screen.queryByText(/tk-mock/)).toBeNull();
    await waitFor(() => expect(screen.getByText(/需要近期强认证/)).toBeTruthy());
  });
});
