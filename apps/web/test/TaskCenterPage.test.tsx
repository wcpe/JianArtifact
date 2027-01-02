import { screen, fireEvent, waitFor, within } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { describe, it, expect } from "vitest";
import { server } from "@jianartifact/devmock/node";
import { AppRoutes } from "../src/app/router";
import { renderWithProviders } from "./harness";
import { useLocation, useNavigate, Route, Routes } from "react-router-dom";

const time = "2027-01-01T10:00:00Z";
function AuditDestination() {
  const loc = useLocation(),
    navigate = useNavigate();
  return <button onClick={() => navigate(-1)}>{loc.search}</button>;
}
function tasks() {
  const writes: string[] = [];
  const empty = () => HttpResponse.json({ items: [], total: 0 });
  server.use(
    http.get("*/api/v1/backups", () =>
      HttpResponse.json({
        items: [{ packageId: "bk-package", status: "packing", createdAt: time, sizeBytes: 1024 }],
        total: 1,
      }),
    ),
    http.get("*/api/v1/backups/imports", () =>
      HttpResponse.json({
        items: [
          {
            importId: "imp-example",
            createdAt: time,
            updatedAt: time,
            status: "pending_restart",
            sourceUrl: "sensitive-input",
          },
        ],
        total: 1,
      }),
    ),
    http.get("*/api/v1/migrations", empty),
    http.get("*/api/v1/maintenance/jobs", () => HttpResponse.json({ jobs: [] })),
    http.get("*/api/v1/maintenance/clean-tasks", () =>
      HttpResponse.json({
        items: [
          {
            ID: 15,
            Kind: "empty_dirs",
            Status: "failed",
            ProcessedItems: 2,
            TotalItems: 3,
            FreedBytes: 0,
            CreatedAt: time,
            ErrorMessage: "storage offline",
          },
        ],
        total: 1,
      }),
    ),
    http.post("*/api/v1/maintenance/*", ({ request }) => {
      writes.push(request.url);
      return HttpResponse.json({});
    }),
  );
  return writes;
}
describe("任务中心", () => {
  it("管理员入口呈现服务端任务，部分失败和等待重启不标成成功", async () => {
    tasks();
    renderWithProviders(<AppRoutes />, { authenticated: true, route: "/tasks" });
    const host = await screen.findByTestId("task-center", undefined, { timeout: 7000 });
    expect(await within(host).findByText("bk-package")).toBeTruthy();
    expect(await within(host).findByText("待重启")).toBeTruthy();
    expect(await within(host).findByText("部分失败")).toBeTruthy();
    expect(host.textContent).not.toContain("sensitive-input");
    expect(host.textContent).not.toContain("已完成");
  }, 12000);
  it("拒绝、需要强认证、损坏响应分别提示，其他区不受影响，仅重试读取", async () => {
    const writes = tasks();
    server.use(
      http.get("*/api/v1/migrations", () =>
        HttpResponse.json({ error: { code: "forbidden", message: "denied" } }, { status: 403 }),
      ),
      http.get("*/api/v1/backups", () =>
        HttpResponse.json(
          { error: { code: "recent_mfa_required", message: "challenge" } },
          { status: 403 },
        ),
      ),
      http.get("*/api/v1/maintenance/jobs", () => HttpResponse.json({})),
    );
    renderWithProviders(<AppRoutes />, { authenticated: true, route: "/tasks" });
    expect(await screen.findByText("没有读取权限")).toBeTruthy();
    expect(await screen.findByText("需重新验证")).toBeTruthy();
    expect(await screen.findByText("未取得有效任务数据")).toBeTruthy();
    expect(await screen.findByText("部分失败")).toBeTruthy();
    server.use(
      http.get("*/api/v1/maintenance/jobs", () =>
        HttpResponse.json({ jobs: [{ name: "gc", running: true }] }),
      ),
    );
    fireEvent.click(screen.getByRole("button", { name: "重试读取" }));
    expect(await screen.findByText("gc")).toBeTruthy();
    expect(writes).toEqual([]);
  });
  it("带上任务标识和时间的审计链接，返回后保留来源、选中项与进度", async () => {
    const { TaskCenterPage } = await import("../src/pages/TaskCenterPage");
    tasks();
    renderWithProviders(
      <Routes>
        <Route path="/tasks" element={<TaskCenterPage />} />
        <Route path="/audit-logs" element={<AuditDestination />} />
      </Routes>,
      { authenticated: true, route: "/tasks?source=cleanup&task=cleanup%3A15" },
    );
    expect(await screen.findByText("storage offline")).toBeTruthy();
    const link = screen.getByRole("link", { name: "相关审计" });
    const url = new URL(link.getAttribute("href")!, window.location.origin);
    expect(url.searchParams.get("q")).toBe("任务=15;");
    expect(url.searchParams.get("action")).toBe("maintenance.cleanup");
    expect(url.searchParams.get("range")).toBe("custom");
    fireEvent.click(link);
    fireEvent.click(await screen.findByRole("button", { name: /range=custom/ }));
    expect(await screen.findByText("storage offline")).toBeTruthy();
    expect(screen.queryByText("bk-package")).toBeNull();
    await waitFor(() => expect(document.body.textContent).toContain("2 / 3"));
  });
  it("翻页或新增任务将当前记录挤出列表时，仍按标识读取并展示进度", async () => {
    const { TaskCenterPage } = await import("../src/pages/TaskCenterPage");
    tasks();
    server.use(
      http.get("*/api/v1/maintenance/clean-tasks/28", () =>
        HttpResponse.json({
          ID: 28,
          Kind: "empty_dirs",
          Status: "running",
          ProcessedItems: 7,
          TotalItems: 20,
          FreedBytes: 0,
          CreatedAt: time,
          ErrorMessage: null,
        }),
      ),
    );
    renderWithProviders(<TaskCenterPage />, {
      authenticated: true,
      route: "/tasks?source=cleanup&task=cleanup%3A28",
    });
    expect(await screen.findByText("7 / 20")).toBeTruthy();
    expect(await screen.findByText("2 / 3")).toBeTruthy();
  });
  it("没有有效受理时间的成功回执不可冒充已完成", async () => {
    const { TaskCenterPage } = await import("../src/pages/TaskCenterPage");
    tasks();
    server.use(
      http.get("*/api/v1/backups", () =>
        HttpResponse.json({ items: [{ packageId: "unverified", status: "done" }], total: 1 }),
      ),
    );
    renderWithProviders(<TaskCenterPage />, { authenticated: true, route: "/tasks?source=backup" });
    expect(await screen.findByText("未取得有效任务数据")).toBeTruthy();
    expect(screen.queryByText("已完成")).toBeNull();
  });
  it("普通用户不能直链读取后台任务", async () => {
    tasks();
    renderWithProviders(<AppRoutes />, {
      authenticated: true,
      user: { id: 9, username: "viewer", role: "user", createdAt: time, status: "active" },
      route: "/tasks",
    });
    expect(await screen.findByTestId("state-forbidden")).toBeTruthy();
    expect(screen.queryByTestId("task-center")).toBeNull();
  });
});
