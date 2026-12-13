// 升级检测的角色门禁测试：升级向导的受众是管理员——
// 轮换 CI 令牌、备份 mfa-factor.key、回滚预案全是管理员运维职责。普通账号登录
// 绝不许触发检测写盘（否则换浏览器/清数据后每次登录都重新打扰无关用户）；
// 管理员登录维持原有行为，作为对照组防「一禁了之」把向导也修没了。
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it, vi } from "vitest";

import { server } from "@jianartifact/devmock/node";

import * as api from "../src/api/endpoints";
import { useAuth } from "../src/auth/AuthContext";
import { LAST_SEEN_VERSION_KEY, UPGRADE_PENDING_KEY } from "../src/components/upgrade/store";
import { renderWithProviders } from "./harness";

// 模拟升级而来的实例：upgraded=true 时无本地基线也会写入 pending。
// 这是最强触发路径——它若被角色门拦住，版本对比路径自然同样被拦。
const upgradedStatusFixture = {
  version: "0.14.0",
  ready: true,
  initialized: true,
  migrationVersion: "0078_x",
  userCount: 2,
  bootstrapAllowed: false,
  oidcEnabled: false,
  upgraded: true,
};

function stubUpgradedInstance(): void {
  server.use(http.get("*/api/v1/status", () => HttpResponse.json(upgradedStatusFixture)));
}

/** 登录驱动夹具：暴露登录按钮与当前会话状态。 */
function LoginHarness() {
  const { login, isAuthenticated, user } = useAuth();
  return (
    <div>
      <button onClick={() => void login("developer", "whatever")}>login-normal</button>
      <button onClick={() => void login("admin", "whatever")}>login-admin</button>
      <span data-testid="auth-state">{isAuthenticated ? user?.username : "anonymous"}</span>
    </div>
  );
}

describe("升级检测的角色门禁", () => {
  it("普通账号登录不探测升级、不写 pending、不记基线", async ({ onTestFinished }) => {
    const getStatus = vi.spyOn(api, "getStatus");
    onTestFinished(() => getStatus.mockRestore());
    const user = userEvent.setup();
    renderWithProviders(<LoginHarness />);

    await user.click(screen.getByText("login-normal"));
    await waitFor(() => {
      expect(screen.getByTestId("auth-state").textContent).toBe("developer");
    });
    // 登录落库时同步决定是否发起异步探测，直接检查调用而不依赖响应耗时。
    expect(getStatus).not.toHaveBeenCalled();
    expect(localStorage.getItem(UPGRADE_PENDING_KEY)).toBeNull();
    expect(localStorage.getItem(LAST_SEEN_VERSION_KEY)).toBeNull();
  });

  it("管理员登录在升级实例上仍写入 pending（对照组：门禁不误伤受众）", async () => {
    stubUpgradedInstance();
    const user = userEvent.setup();
    renderWithProviders(<LoginHarness />);

    await user.click(screen.getByText("login-admin"));
    await waitFor(() => {
      expect(screen.getByTestId("auth-state").textContent).toBe("admin");
    });
    await waitFor(() => {
      expect(localStorage.getItem(UPGRADE_PENDING_KEY)).not.toBeNull();
    });
    expect(localStorage.getItem(LAST_SEEN_VERSION_KEY)).toBe("0.14.0");
  });
});
