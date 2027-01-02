// /108：旧批删入口回归到统一资产操作 API，选择方式改为树行交互。
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { beforeEach, describe, expect, it } from "vitest";

import { store } from "@jianartifact/devmock";
import { server } from "@jianartifact/devmock/node";
import { RepoBrowser } from "../src/components/repo/RepoBrowser";
import type { User } from "../src/api/types";
import { renderWithProviders } from "./harness";

// 各测试独立覆盖 tree 响应，预览也应读取同一虚拟目录。
beforeEach(() => {
  server.use(
    http.post("*/api/v1/repositories/:name/delete-preview", async ({ request, params }) => {
      const body = (await request.json()) as { targets: { path: string }[] };
      const paths = body.targets.map((t) => t.path);
      return HttpResponse.json({
        repository: params.name,
        format: "raw",
        type: "hosted",
        revision: "a".repeat(64),
        bytes: 42,
        paths,
        rewrites: [],
        deleted: paths.length,
        aclCount: 0,
        aliases: [],
      });
    }),
  );
});
const NON_ADMIN_USER: User = {
  id: 2,
  username: "developer",
  role: "user",
  status: "active",
  createdAt: "2026-01-02T00:00:00Z",
};

const JAR_PATH = "com/example/app/1.0.0/app-1.0.0.jar";
const POM_PATH = "com/example/app/1.0.0/app-1.0.0.pom";

async function expandToVersion(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByText("com"));
  await user.click(await screen.findByText("example"));
  await user.click(await screen.findByText("app"));
  await user.click(await screen.findByText("1.0.0"));
}

function renderBrowser(authenticated: boolean, user?: User) {
  return renderWithProviders(
    <RepoBrowser repoName="maven-releases" forcedFormat="raw" forcedType="hosted" />,
    { route: "/", authenticated, user },
  );
}

describe("右键资产操作", () => {
  it("仓库信息查询会跨页拼接而不是只读取固定一页", async () => {
    const requests: URL[] = [];
    server.use(
      http.get("*/api/v1/repositories", ({ request }) => {
        const url = new URL(request.url);
        requests.push(url);
        const page = Number(url.searchParams.get("page") ?? "1");
        return HttpResponse.json({
          items: [
            {
              id: page,
              name: page === 2 ? "maven-releases" : `repo-${page}`,
              format: "maven",
              type: "hosted",
              visibility: "public",
              createdAt: "2026-01-02T00:00:00Z",
            },
          ],
          total: 101,
        });
      }),
    );

    renderBrowser(true);
    await screen.findByText("com");
    await waitFor(() => expect(requests.length).toBe(2));
    expect(requests.map((url) => url.searchParams.get("page_size"))).toEqual(["100", "100"]);
    expect(requests.map((url) => url.searchParams.get("page"))).toEqual(["1", "2"]);
  });

  it("管理态通过仓库别名进入浏览器时仍保留上传能力", async () => {
    store.updateRepository("maven-releases", { aliases: ["maven-legacy"] });
    renderWithProviders(<RepoBrowser repoName="maven-legacy" allowUpload />, {
      route: "/repositories/maven-legacy",
      authenticated: true,
    });

    expect(await screen.findByRole("button", { name: "上传制品" })).toBeTruthy();
  });

  it("管理员多选后不显示删除所选工具栏，右键删除调用统一 API 并清空选择", async () => {
    const user = userEvent.setup();
    let body: { action: string; targets: { type: string; path: string }[] } | null = null;
    server.use(
      http.post("*/api/v1/repositories/:name/assets/operations", async ({ request }) => {
        body = (await request.json()) as typeof body;
        return HttpResponse.json({ operationId: "op-1", affected: 2 });
      }),
    );
    renderBrowser(true);
    await expandToVersion(user);
    await user.click(screen.getByText("app-1.0.0.jar"));
    fireEvent.click(screen.getByText("app-1.0.0.pom"), { ctrlKey: true });

    expect(screen.queryByRole("button", { name: /删除所选/ })).toBeNull();
    fireEvent.contextMenu(screen.getByText("app-1.0.0.jar"));
    await user.click(await screen.findByRole("menuitem", { name: "删除" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(await within(dialog).findByRole("button", { name: "删除制品" }));

    await waitFor(() =>
      expect(body).toEqual({
        action: "delete",
        revision: "a".repeat(64),
        overrideReason: "管理员资产操作",
        targets: [
          { type: "raw_path", path: JAR_PATH },
          { type: "raw_path", path: POM_PATH },
        ],
      }),
    );
  });

  it("非管理员不显示右键危险操作或复选框", async () => {
    const user = userEvent.setup();
    renderBrowser(true, NON_ADMIN_USER);
    await expandToVersion(user);
    expect(screen.queryByRole("checkbox")).toBeNull();
    expect(screen.queryByRole("button", { name: /删除所选/ })).toBeNull();
    fireEvent.contextMenu(screen.getByText("app-1.0.0.jar"));
    expect(screen.queryByRole("menu")).toBeNull();
  });

  it("右键统一操作失败时页面仍不显示工具栏", async () => {
    const user = userEvent.setup();
    server.use(
      http.post("*/api/v1/repositories/:name/assets/operations", () =>
        HttpResponse.json({ error: { code: "conflict", message: "操作失败" } }, { status: 409 }),
      ),
    );
    renderBrowser(true);
    await expandToVersion(user);
    await user.click(screen.getByText("app-1.0.0.jar"));
    expect(screen.queryByRole("button", { name: /删除所选/ })).toBeNull();
    fireEvent.contextMenu(screen.getByText("app-1.0.0.jar"));
    await user.click(await screen.findByRole("menuitem", { name: "删除" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(await within(dialog).findByRole("button", { name: "删除制品" }));
    await waitFor(() => expect(screen.getByText("操作失败")).toBeTruthy());
    expect(screen.queryByRole("button", { name: /删除所选/ })).toBeNull();
  });
});

describe("非 hosted 仓库的写操作门控", () => {
  // proxy 的制品是上游缓存、group 的是成员聚合，二者都不承载本地写入。
  // 此前删除入口只判 isAdmin，于是管理员能选中制品点删除，请求打到后端才被拒
  //（且当时回的是「资源已存在」）。这条守卫钉住入口本身不出现。
  it.each(["proxy", "group"] as const)("%s 仓库不提供右键删除入口", async (repoType) => {
    const user = userEvent.setup();
    renderWithProviders(
      <RepoBrowser repoName="maven-releases" forcedFormat="raw" forcedType={repoType} />,
      // 不传 user：夹具默认以管理员身份渲染，断言点就是「即便是管理员也不给写入口」。
      { route: "/", authenticated: true },
    );
    await expandToVersion(user);
    // 不出现多选复选框，右键也不弹菜单。
    expect(screen.queryByRole("checkbox")).toBeNull();
    fireEvent.contextMenu(screen.getByText("app-1.0.0.jar"));
    expect(screen.queryByRole("menu")).toBeNull();
    expect(screen.queryByRole("button", { name: /删除所选/ })).toBeNull();
  });
});
