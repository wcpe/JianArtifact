//  路由级代码分割：懒加载路由经 Suspense 解析后正常渲染（守护测试）。
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { AppRoutes, publicRepositoryRedirectPath } from "../src/app/router";
import { renderWithProviders } from "./harness";

describe("路由懒加载", () => {
  it.each([
    ["审计中心", "/audit-logs"],
    ["业务仪表盘", "/dashboard"],
    ["主机监控", "/host-monitoring"],
    ["用户管理", "/users"],
    // 用户组同样仅管理员可直达。
    ["用户组管理", "/user-groups"],
    ["设置", "/settings"],
    ["开源协议", "/licenses"],
    ["迁移列表", "/migrations"],
    ["新建迁移", "/migrations/new"],
    ["迁移详情", "/migrations/1"],
    ["仓库访问控制", "/repositories/maven-releases/acl"],
  ])("普通用户直链%s保持管理权限 403", async (_name, route) => {
    renderWithProviders(<AppRoutes />, {
      route,
      authenticated: true,
      user: {
        id: 2,
        username: "member",
        role: "user",
        status: "active",
        createdAt: "2026-01-01T00:00:00Z",
      },
    });

    expect(await screen.findByTestId("state-forbidden")).toBeTruthy();
  });

  it("公开别名重定向保留开发态场景查询参数", () => {
    expect(publicRepositoryRedirectPath("raw-hosted", "?__mock=empty")).toBe(
      "/repositories/raw-hosted?__mock=empty",
    );
  });

  it("旧 ACL 深链重定向到详情页 ACL 页签", async () => {
    renderWithProviders(<AppRoutes />, {
      route: "/repositories/maven-releases/acl?highlight=com/example",
      authenticated: true,
    });

    // 懒加载路由 + 重定向链，给足等待窗（并发跑全量时首包 chunk 明显变慢）。
    const aclTab = await screen.findByRole("tab", { name: "ACL" }, { timeout: 10_000 });
    expect(aclTab.getAttribute("aria-selected")).toBe("true");
  });

  it("迁移详情 empty 场景经完整路由仍停留在详情页", async () => {
    const route = "/migrations/1?__mock=empty";
    window.history.replaceState({}, "", route);
    renderWithProviders(<AppRoutes />, { route, authenticated: true });

    expect(await screen.findByText("当前没有可迁移仓库，也尚无执行报告。")).toBeTruthy();
  });

  it.each([
    ["normal", "/migrations/1?__mock=normal", "详情 #1"],
    ["error", "/migrations/1?__mock=error", "state-error"],
  ])("迁移详情 %s 场景经完整路由可达", async (_scenario, route, expected) => {
    window.history.replaceState({}, "", route);
    renderWithProviders(<AppRoutes />, { route, authenticated: true });

    if (expected === "state-error") {
      expect(await screen.findByTestId(expected)).toBeTruthy();
      return;
    }
    expect(await screen.findByText(expected)).toBeTruthy();
  });

  it("登录访问 /host-monitoring 渲染当前主机监控页", async () => {
    renderWithProviders(<AppRoutes />, { route: "/host-monitoring", authenticated: true });

    // 页面大标题已移除；位置由全局页眉面包屑表达（运维 / 主机监控）。
    const breadcrumbs = await screen.findByTestId("app-breadcrumbs");
    expect(within(breadcrumbs).getByText("主机监控")).toBeTruthy();
    // 该页含 recharts 实时图表：首屏需"路由懒加载 + MSW 首请求落库 + 图表 measure"三连，
    // 并行全量下会偶发变慢（串行实测仅 1.1–1.4s，原 5s 上限本有约 3.5 倍余量，故 flaky
    // 成因是并行争抢而非常态过慢）。等待上限取 8s（并行下有 5 倍以上余量）、用例级超时 12s，
    // 均低于全局 testTimeout 15s；真回归仍会稳定断言失败。
    expect(await screen.findByText("采样正常，主机指标可用", {}, { timeout: 8_000 })).toBeTruthy();
  }, 12_000);

  it("登录访问 /licenses 经懒加载渲染协议页", async () => {
    renderWithProviders(<AppRoutes />, { route: "/licenses", authenticated: true });
    // lazy chunk 解析完成后出现分段标题（数据来自 devmock /api/v1/licenses）
    expect(await screen.findByText(/后端依赖 · Go \(\d+\)/)).toBeTruthy();
  });

  it("匿名访问 /licenses 被鉴权守卫拦截，不渲染协议清单", async () => {
    renderWithProviders(<AppRoutes />, { route: "/licenses" });
    // RequireAuth 弹登录模态框；协议清单内容不出现
    expect(await screen.findAllByText(/登录/)).toBeTruthy();
    expect(screen.queryByText(/后端依赖/)).toBeNull();
  });

  it("匿名访问 /repositories 经懒加载渲染仓库列表", async () => {
    renderWithProviders(<AppRoutes />, { route: "/repositories" });
    // 匿名可见 public 仓库
    expect(await screen.findByText("npm-proxy")).toBeTruthy();
  });

  it("登录访问 /account 经懒加载渲染账号安全页", async () => {
    renderWithProviders(<AppRoutes />, { route: "/account", authenticated: true });

    // devmock 默认桩为已登记状态；出现卡片标题即证明懒加载路由可达。
    expect(await screen.findByText("双因素认证（TOTP）")).toBeTruthy();
  });

  it("普通用户可直达 /account（自助登记不受管理员门槛限制）", async () => {
    renderWithProviders(<AppRoutes />, {
      route: "/account",
      authenticated: true,
      user: {
        id: 2,
        username: "member",
        role: "user",
        status: "active",
        createdAt: "2026-01-01T00:00:00Z",
      },
    });

    expect(await screen.findByText("双因素认证（TOTP）")).toBeTruthy();
    expect(screen.queryByTestId("state-forbidden")).toBeNull();
  });

  it("匿名访问 /account 被鉴权守卫拦截并弹登录框", async () => {
    renderWithProviders(<AppRoutes />, { route: "/account" });

    // RequireAuth 弹登录模态框；账号安全内容不出现
    expect(await screen.findAllByText(/登录/)).toBeTruthy();
    expect(screen.queryByText("双因素认证（TOTP）")).toBeNull();
  });

  it("账户菜单提供账号安全入口并跳转 /account", async () => {
    renderWithProviders(<AppRoutes />, { route: "/repositories", authenticated: true });

    const accountButton = await screen.findByRole("button", { name: "admin（管理员）" });
    accountButton.focus();
    await userEvent.keyboard("{Enter}");
    await userEvent.click(await screen.findByRole("menuitem", { name: "账号安全" }));

    expect(await screen.findByText("双因素认证（TOTP）")).toBeTruthy();
  });
});
