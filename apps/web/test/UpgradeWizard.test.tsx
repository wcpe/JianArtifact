// 升级向导组件测试：Modal 五项渲染、TOTP 实时联动、手动确认闭环与 Banner 生命周期。
// MSW 由全局 setup 装配；/auth/mfa/status 的 devmock 默认桩返回 enrolled=true，
// 需要未登记态时用 server.use 覆盖。
// 断言沿用项目主流风格：不引入 jest-dom，存在性用 toBeTruthy / toBeNull。
import { http, HttpResponse } from "msw";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { server } from "@jianartifact/devmock/node";

import { UpgradeWizardHost } from "../src/components/upgrade/UpgradeWizardHost";
import { UPGRADE_CHECKLIST_IDS } from "../src/components/upgrade/checklist";
import {
  UPGRADE_DISMISSED_KEY,
  UPGRADE_PENDING_KEY,
  readAck,
  writeAck,
} from "../src/components/upgrade/store";
import type { User } from "../src/api/types";
import { renderWithProviders } from "./harness";

const PENDING = JSON.stringify({
  fromVersion: "0.11.0",
  toVersion: "0.14.0",
  detectedAt: "2026-06-01T00:00:00Z",
});

const ADMIN_USER: User = {
  id: 1,
  username: "admin",
  role: "admin",
  status: "active",
  webLoginDisabled: false,
  createdAt: "2026-01-01T00:00:00Z",
};

const NORMAL_USER: User = {
  id: 2,
  username: "alice",
  role: "user",
  status: "active",
  webLoginDisabled: false,
  createdAt: "2026-01-01T00:00:00Z",
};

/** 覆盖 MFA 状态桩为指定 enrolled 值。 */
function stubMfaStatus(enrolled: boolean): void {
  server.use(
    http.get("*/api/v1/auth/mfa/status", () =>
      HttpResponse.json({
        enrolled,
        enrollmentPending: false,
        recoveryCodesRemaining: 4,
        mfaRequired: true,
      }),
    ),
  );
}

function seedPending(): void {
  localStorage.setItem(UPGRADE_PENDING_KEY, PENDING);
}

async function closeModal(user: ReturnType<typeof userEvent.setup>): Promise<void> {
  await user.keyboard("{Escape}");
  await waitFor(() => {
    expect(screen.queryByText(/升级向导：/)).toBeNull();
  });
}

describe("升级向导", () => {
  it("pending 存在时自动弹出 Modal 并渲染五项行动清单", async () => {
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    expect(await screen.findByText(/升级向导：v0\.11\.0 → v0\.14\.0/)).toBeTruthy();
    for (const id of [
      "enable-admin-totp",
      "rotate-ci-tokens",
      "backup-mfa-key",
      "confirm-rollback-plan",
      "admission-pipeline-notes",
    ]) {
      expect(screen.getByTestId(`upgrade-item-${id}`)).toBeTruthy();
    }
    expect(screen.getByText("为管理员账号登记 TOTP 两步验证（可选）")).toBeTruthy();
    expect(screen.getByText("轮换 CI 与自动化 API Token")).toBeTruthy();
    expect(screen.getByText("备份 MFA 因子密钥")).toBeTruthy();
    expect(screen.getByText("确认回滚预案")).toBeTruthy();
    expect(screen.getByText("了解准入管线行为变化")).toBeTruthy();
  });

  it("管理员视角：TOTP 项 enrolled=true 时显示「已达标」，且无手动确认按钮", async () => {
    // devmock 默认桩即 enrolled: true，无需覆盖
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    const card = await screen.findByTestId("upgrade-item-enable-admin-totp");
    await waitFor(() => {
      expect(within(card).queryByText("已达标")).toBeTruthy();
    });
    expect(within(card).queryByText("确认已完成")).toBeNull();
  });

  it("管理员视角：TOTP 项 enrolled=false 时保持待处理", async () => {
    stubMfaStatus(false);
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    const card = await screen.findByTestId("upgrade-item-enable-admin-totp");
    await waitFor(() => {
      expect(within(card).queryByText("待处理")).toBeTruthy();
    });
    expect(within(card).queryByText("已达标")).toBeNull();
  });

  it("管理员视角：TOTP 项可手动确认「暂不启用」，确认后按已处理关闭", async () => {
    // MFA 登记自愿：未登记管理员可以确认跳过该项（登记引导仍在，但不再无从退出）。
    stubMfaStatus(false);
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    const card = await screen.findByTestId("upgrade-item-enable-admin-totp");
    await waitFor(() => {
      expect(within(card).queryByText("待处理")).toBeTruthy();
    });
    const user = userEvent.setup();
    await user.click(within(card).getByText("我已了解，暂不启用"));

    await waitFor(() => {
      expect(within(card).queryByText("已确认")).toBeTruthy();
    });
    expect(localStorage.getItem("jianartifact.upgrade.ack.enable-admin-totp")).toBe("1");
  });

  it("非管理员视角：向导完全不渲染（行动项均为管理员运维职责）", () => {
    // 向导的受众是管理员——轮换 CI 令牌、备份 mfa-factor.key、
    // 回滚预案全是服务器侧运维动作，普通账号无权也无关执行。即使 localStorage 里残留
    // pending（管理员曾在本浏览器登录、或修复前版本写入），也不许对普通账号弹出。
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: NORMAL_USER });

    expect(screen.queryByTestId("upgrade-banner")).toBeNull();
    expect(screen.queryByText(/升级向导：/)).toBeNull();
    expect(screen.queryByTestId("upgrade-item-enable-admin-totp")).toBeNull();
  });

  it("非管理员不清理管理员残留的待办与确认记录，即使所有项都已确认", () => {
    seedPending();
    for (const id of UPGRADE_CHECKLIST_IDS) {
      writeAck(id);
    }

    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: NORMAL_USER });

    expect(localStorage.getItem(UPGRADE_PENDING_KEY)).toBe(PENDING);
    for (const id of UPGRADE_CHECKLIST_IDS) {
      expect(readAck(id)).toBe(true);
    }
  });

  it("全部确认后 Banner 不出现、pending 被清除", async () => {
    // enrolled=true（默认桩）+ 四个手动项确认 ⇒ 全部完成
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    await screen.findByText(/升级向导：/);
    const user = userEvent.setup();
    // 四个手动确认项逐个点击「确认已完成」
    const confirmButtons = await screen.findAllByText("确认已完成");
    expect(confirmButtons).toHaveLength(4);
    for (const button of confirmButtons) {
      await user.click(button);
    }

    await waitFor(() => {
      expect(screen.queryByTestId("upgrade-banner")).toBeNull();
    });
    expect(screen.queryByText(/升级向导：/)).toBeNull();
    expect(localStorage.getItem(UPGRADE_PENDING_KEY)).toBeNull();
  });

  it("关闭 Modal 后 Banner 常驻，点击 Banner 动作重新打开", async () => {
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    await screen.findByText(/升级向导：/);
    const user = userEvent.setup();
    await closeModal(user);

    // Banner 出现且包含版本提示
    const banner = await screen.findByTestId("upgrade-banner");
    expect(banner.textContent).toContain("实例已升级至 v0.14.0");

    // 点击「查看清单」重新打开 Modal
    await user.click(screen.getByText("查看清单"));
    expect(await screen.findByText(/升级向导：/)).toBeTruthy();
  });

  it("手动确认持久化：重开 Modal 后已确认项保持「已确认」", async () => {
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    await screen.findByText(/升级向导：/);
    const user = userEvent.setup();
    const card = screen.getByTestId("upgrade-item-rotate-ci-tokens");
    await user.click(within(card).getByText("确认已完成"));
    expect(await within(card).findByText("已确认")).toBeTruthy();

    await closeModal(user);
    await user.click(screen.getByText("查看清单"));

    const cardAgain = await screen.findByTestId("upgrade-item-rotate-ci-tokens");
    await waitFor(() => {
      expect(within(cardAgain).queryByText("已确认")).toBeTruthy();
    });
    expect(localStorage.getItem("jianartifact.upgrade.ack.rotate-ci-tokens")).toBe("1");
  });

  it("主动关闭后本轮升级不再自动弹（重新挂载 = 下次登录），Banner 仍常驻可召回", async () => {
    seedPending();
    const first = renderWithProviders(<UpgradeWizardHost />, {
      authenticated: true,
      user: ADMIN_USER,
    });

    await screen.findByText(/升级向导：/);
    const user = userEvent.setup();
    await closeModal(user);
    await screen.findByTestId("upgrade-banner");
    // 关闭动作已落盘
    expect(localStorage.getItem(UPGRADE_DISMISSED_KEY)).not.toBeNull();

    // 重新挂载 = 下次登录/刷新：不再自动弹，但 Banner 常驻
    first.unmount();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    expect(await screen.findByTestId("upgrade-banner")).toBeTruthy();
    expect(screen.queryByText(/升级向导：/)).toBeNull();

    // Banner 召回仍可手动打开
    await user.click(screen.getByText("查看清单"));
    expect(await screen.findByText(/升级向导：/)).toBeTruthy();
  });

  it("完成全部行动项后清除「已阅关闭」标记", async () => {
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    await screen.findByText(/升级向导：/);
    const user = userEvent.setup();
    await closeModal(user);
    await user.click(await screen.findByText("查看清单"));
    await screen.findByText(/升级向导：/);
    expect(localStorage.getItem(UPGRADE_DISMISSED_KEY)).not.toBeNull();

    const confirmButtons = await screen.findAllByText("确认已完成");
    for (const button of confirmButtons) {
      await user.click(button);
    }

    await waitFor(() => {
      expect(screen.queryByTestId("upgrade-banner")).toBeNull();
    });
    expect(localStorage.getItem(UPGRADE_DISMISSED_KEY)).toBeNull();
  });

  it("无 pending 时什么都不渲染", () => {
    renderWithProviders(<UpgradeWizardHost />, { authenticated: true, user: ADMIN_USER });

    expect(screen.queryByTestId("upgrade-banner")).toBeNull();
    expect(screen.queryByText(/升级向导：/)).toBeNull();
  });

  it("未登录时不渲染（即使有 pending）", () => {
    seedPending();
    renderWithProviders(<UpgradeWizardHost />, { authenticated: false });

    expect(screen.queryByTestId("upgrade-banner")).toBeNull();
    expect(screen.queryByText(/升级向导：/)).toBeNull();
  });
});
