import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { server } from "@jianartifact/devmock/node";
import { afterEach, describe, expect, it, vi } from "vitest";
import { Route, Routes } from "react-router-dom";
import { renderWithProviders } from "./harness";
import { AppRoutes } from "../src/app/router";
import { SecurityPage } from "../src/pages/SecurityPage";
import { SecurityCaseDetailPage } from "../src/pages/SecurityCaseDetailPage";
import { formatUtcToLocal } from "../src/lib/timeFormat";
import i18n from "../src/i18n";
import { DashboardRangePicker } from "../src/components/observability/DashboardRangePicker";

const events = "*/api/v1/observability/audit/security-events";
const cases = "*/api/v1/security/cases";
const findings = "*/api/v1/security/findings";
const item = {
  eventId: "e-test",
  eventType: "auth.attempt",
  outcome: "denied",
  occurredAt: "2026-04-30 19:21:44",
};
const alertCase = {
  caseId: "c-test",
  title: "Sample",
  targetVersion: 1,
  severity: "high",
  state: "open",
};
const failed = (status: number, code: string) =>
  HttpResponse.json({ error: { code, message: "error" } }, { status });
function start() {
  renderWithProviders(
    <Routes>
      <Route path="/security" element={<SecurityPage />} />
      <Route path="/security/cases/:caseId" element={<SecurityCaseDetailPage />} />
    </Routes>,
    { route: "/security", authenticated: true },
  );
}
function setup() {
  const count = { events: 0, findings: 0, cases: 0 };
  server.use(
    http.get(events, () => {
      count.events++;
      return HttpResponse.json({ items: [item] });
    }),
    http.get(cases, () => {
      count.cases++;
      return HttpResponse.json([alertCase]);
    }),
    http.get(findings, () => {
      count.findings++;
      return HttpResponse.json([]);
    }),
  );
  return count;
}
afterEach(async () => {
  vi.restoreAllMocks();
  await i18n.changeLanguage("zh");
});
describe("风险调查", () => {
  it("分区失败不覆盖已加载的事件，重试只读取失败分区", async () => {
    const count = setup();
    server.use(http.get(cases, () => failed(503, "unavailable"), { once: true }));
    start();
    expect(await screen.findByText("auth.attempt")).toBeTruthy();
    expect(screen.getByText("认证尝试")).toBeTruthy();
    expect(screen.getByText(formatUtcToLocal(item.occurredAt))).toBeTruthy();
    expect(screen.queryByText("窗口内无事件")).toBeNull();
    expect(screen.queryByText("无案件")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "重试" }));
    await screen.findByText("Sample");
    expect(count).toEqual({ events: 1, cases: 1, findings: 1 });
  });
  it("取消验证保留筛选，再验证后仅恢复待验证分区", async () => {
    const count = setup();
    let approved = false;
    server.use(
      http.get(cases, () =>
        approved ? HttpResponse.json([alertCase]) : failed(403, "recent_mfa_required"),
      ),
      http.post("*/api/v1/auth/mfa/step-up/verify", () => {
        approved = true;
        return HttpResponse.json({ verified: true });
      }),
    );
    start();
    const user = userEvent.setup();
    await screen.findByText("auth.attempt");
    const input = screen.getByLabelText("事件类型");
    fireEvent.change(input, { target: { value: "auth.attempt" } });
    await user.click(screen.getByRole("button", { name: "应用筛选" }));
    await waitFor(() => expect(count.events).toBe(2));
    await user.click(await screen.findByRole("button", { name: "重新验证" }));
    const modal = await screen.findByRole("dialog");
    await user.click(await within(modal).findByRole("button", { name: "取消" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.queryByText("无案件")).toBeNull();
    await user.click(screen.getByRole("button", { name: "重新验证" }));
    await user.type(await screen.findByLabelText(/一次性口令/), "123456");
    await screen.findByText("Sample");
    expect(count.events).toBe(2);
    expect(count.findings).toBe(1);
    expect((input as HTMLInputElement).value).toBe("auth.attempt");
  });
  it("超时标识旧数据并区分权限拒绝和真实空态", async () => {
    setup();
    start();
    await screen.findByText("Sample");
    server.use(
      http.get(cases, () => failed(504, "timeout")),
      http.get(events, () => failed(403, "forbidden")),
    );
    fireEvent.click(screen.getByRole("button", { name: "刷新" }));
    await screen.findByText("请求超时");
    expect(screen.getByText(/上次成功加载/)).toBeTruthy();
    expect(screen.getByText("Sample")).toBeTruthy();
    expect(await screen.findByText("没有查看权限")).toBeTruthy();
    expect(screen.getByText("无命中")).toBeTruthy();
    expect(screen.queryByText("auth.attempt")).toBeNull();
    expect(screen.queryByText("窗口内无事件")).toBeNull();
  });
  it("案件详情失败保留错误，返回保留已提交条件", async () => {
    setup();
    server.use(
      http.get(cases + "/c-test", () =>
        HttpResponse.json({ case: alertCase, findings: [], links: [] }),
      ),
      http.put(cases + "/c-test/read", () => new HttpResponse(null, { status: 204 })),
      http.get(cases + "/c-test/timeline", () => failed(503, "unavailable")),
    );
    start();
    const user = userEvent.setup();
    fireEvent.change(screen.getByLabelText("事件类型"), { target: { value: "auth.attempt" } });
    await user.click(screen.getByRole("button", { name: "应用筛选" }));
    await user.click(await screen.findByRole("link", { name: "Sample" }));
    expect(await screen.findByText("加载失败")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "返回风险调查" }));
    expect(((await screen.findByLabelText("事件类型")) as HTMLInputElement).value).toBe(
      "auth.attempt",
    );
  });
  it("窄屏隐藏宽表，保留原始标识、说明与操作；英文没有中文空态", async () => {
    setup();
    await i18n.changeLanguage("en");
    vi.spyOn(window, "matchMedia").mockImplementation(
      (media) =>
        ({
          media,
          matches: media.includes("max-width"),
          addEventListener() {},
          removeEventListener() {},
        }) as MediaQueryList,
    );
    start();
    expect(await screen.findByText("Authentication attempt")).toBeTruthy();
    expect(screen.getByText("auth.attempt")).toBeTruthy();
    expect(screen.getByText("No findings")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Claim" })).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
  });
  it("日历加载中文月份和星期", async () => {
    renderWithProviders(
      <DashboardRangePicker
        value={{ preset: "24h", from: "2026-03-31T00:00:00Z", to: "2026-04-01T00:00:00Z" }}
        onChange={() => {}}
      />,
    );
    fireEvent.click(screen.getByRole("button"));
    await waitFor(() => expect(document.body.textContent).toMatch(/[一二三四五六七八九十]月/));
    expect(document.body.textContent).not.toMatch(
      /January|February|March|April|May|June|July|August|September|October|November|December/,
    );
  });
});

describe("风险调查导航", () => {
  it("管理员侧栏及审计中心都可进入风险调查", async () => {
    setup();
    renderWithProviders(<AppRoutes />, { route: "/audit-logs", authenticated: true });
    const audit = await screen.findByTestId("audit-workbench");
    const target = within(audit).getByRole("link", { name: "风险调查" });
    expect(target.getAttribute("href")).toBe("/security");
    expect(document.querySelector('.mantine-AppShell-navbar a[href="/security"]')).toBeTruthy();
    fireEvent.click(target);
    expect(await screen.findByText("Sample")).toBeTruthy();
    expect(screen.getByTestId("app-breadcrumbs").textContent).toContain("风险调查");
  });
  it.each(["/security", "/security/cases/sample"])(
    "普通用户无调查入口且直链 %s 被拦截",
    async (route) => {
      renderWithProviders(<AppRoutes />, {
        route,
        authenticated: true,
        user: {
          id: 2,
          username: "reader",
          role: "user",
          status: "active",
          createdAt: "2026-01-01T00:00:00Z",
        },
      });
      expect(await screen.findByTestId("state-forbidden")).toBeTruthy();
      expect(document.querySelector('.mantine-AppShell-navbar a[href="/security"]')).toBeNull();
    },
  );
});
