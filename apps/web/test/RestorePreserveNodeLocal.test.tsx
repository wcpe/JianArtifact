// 跨机搬迁开关（preserveNodeLocal）的守卫测试。
//
// 守的是什么（BUG-0002 的修复面）：
//   - 本机包恢复弹窗：开关默认**关**（同机灾难恢复是主场景，保真是目的）；
//     勾选后请求体带 preserveNodeLocal: true。
//   - URL 拉取面板：开关默认**开**（跨机传输是主场景），且必须**显式传值**——
//     省略会让服务端按通道默认开，用户「关掉」的动作就丢了。
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { RestoreFromPackageModal } from "../src/components/backup/RestoreFromPackageModal";
import { UrlImportPanel } from "../src/components/backup/UrlImportPanel";
import type { BackupPackage } from "../src/api/types";
import * as endpoints from "../src/api/endpoints";
import { renderWithProviders } from "./harness";

afterEach(() => {
  vi.restoreAllMocks();
});

function buildPackage(): BackupPackage {
  return {
    packageId: "bk-20261014-120000-a1b2c3",
    mode: "hot",
    origin: "manual",
    status: "done",
    sizeBytes: 4 * 1024 * 1024,
    createdAt: "2026-10-14T12:00:00Z",
  };
}

describe("跨机搬迁开关（preserveNodeLocal）", () => {
  it("本机包恢复弹窗：开关默认关，勾选后请求带 preserveNodeLocal: true", async () => {
    const spy = vi.spyOn(endpoints, "restoreFromLocalPackage").mockResolvedValue({
      importId: "imp-x",
      origin: "local",
      status: "queued",
      operator: "admin",
      overwrite: true,
      deep: false,
      createdAt: "2026-10-14T12:00:00Z",
      updatedAt: "2026-10-14T12:00:00Z",
    } as never);

    renderWithProviders(
      <RestoreFromPackageModal pkg={buildPackage()} onClose={vi.fn()} frozen={false} />,
      { route: "/migrations?tab=backups", authenticated: true },
    );

    const dialog = await screen.findByRole("dialog");
    const user = userEvent.setup();

    // 默认关：同机保真是本通道的主场景，默认不该动节点本地设置的语义。
    const toggle = within(dialog).getByTestId("restore-preserve-node-local");
    expect((toggle as HTMLInputElement).checked).toBe(false);

    await user.click(toggle);
    await user.click(within(dialog).getByTestId("restore-start"));

    await waitFor(() => {
      expect(spy).toHaveBeenCalledWith(
        "bk-20261014-120000-a1b2c3",
        expect.objectContaining({ preserveNodeLocal: true }),
      );
    });
  });

  it("本机包恢复弹窗：不勾选时请求不带该字段（省略即服务端默认关）", async () => {
    const spy = vi.spyOn(endpoints, "restoreFromLocalPackage").mockResolvedValue({
      importId: "imp-x",
    } as never);

    renderWithProviders(
      <RestoreFromPackageModal pkg={buildPackage()} onClose={vi.fn()} frozen={false} />,
      { route: "/migrations?tab=backups", authenticated: true },
    );

    const dialog = await screen.findByRole("dialog");
    const user = userEvent.setup();
    await user.click(within(dialog).getByTestId("restore-start"));

    await waitFor(() => {
      expect(spy).toHaveBeenCalledWith(
        "bk-20261014-120000-a1b2c3",
        expect.objectContaining({ preserveNodeLocal: undefined }),
      );
    });
  });

  it("URL 拉取面板：开关默认开；关闭后请求显式带 false（不能省略）", async () => {
    const spy = vi.spyOn(endpoints, "importBackupFromURL").mockResolvedValue({
      importId: "imp-y",
    } as never);

    renderWithProviders(<UrlImportPanel />, {
      route: "/migrations?tab=backups",
      authenticated: true,
    });

    const user = userEvent.setup();
    const toggle = screen.getByTestId("url-import-preserve-node-local");
    // 默认开：URL 拉取典型是跨机传输，目标机节点本地配置默认该保住。
    expect((toggle as HTMLInputElement).checked).toBe(true);

    await user.type(
      screen.getByPlaceholderText("https://example.com/backups/bk.tar.gz"),
      "https://backup.example.com/pkg.tar.gz",
    );
    await user.click(toggle);
    await user.click(screen.getByRole("button", { name: /导入|开始/i }));

    await waitFor(() => {
      expect(spy).toHaveBeenCalledWith(expect.objectContaining({ preserveNodeLocal: false }));
    });
  });
});
