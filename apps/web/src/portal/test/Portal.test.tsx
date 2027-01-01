import { screen, within, waitFor, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";
import { server } from "@jianartifact/devmock/node";
import { renderWithProviders } from "../../../test/harness";
import Portal from "../Portal";
import Admin from "../../app/Admin";

function fixtures() {
  const headers: (string | null)[] = [];
  server.use(
    http.get("/api/v1/status", () => HttpResponse.json({ bootstrapAllowed: false })),
    http.get("/api/v1/public/repositories", ({ request }) => {
      headers.push(request.headers.get("authorization"));
      return HttpResponse.json({
        items: [{ id: 1, name: "files", format: "raw", type: "hosted" }],
        total: 1,
        pinnedNames: [],
      });
    }),
    http.get("/api/v1/search", ({ request }) => {
      headers.push(request.headers.get("authorization"));
      return HttpResponse.json({
        items: [],
        total: 1,
        packages: [
          {
            kind: "file",
            coordinate: "files",
            versions: [],
            files: [
              {
                repository: "files",
                name: "guide.txt",
                path: "docs/guide.txt",
                updatedAt: "2026-01-01T00:00:00Z",
                size: 4,
                fileKind: "other",
              },
              {
                repository: "hidden",
                name: "private.txt",
                path: "private.txt",
                size: 4,
                fileKind: "other",
              },
            ],
          },
        ],
      });
    }),
  );
  return headers;
}
describe("门户与管理入口隔离", () => {
  it("已登录浏览首页仍只读公开资源，清单和快捷搜索不替换当前页", async () => {
    const headers = fixtures();
    renderWithProviders(<Portal />, { authenticated: true });
    const user = userEvent.setup();
    const item = await screen.findByRole("article");
    expect(await within(item).findByText("guide.txt")).toBeTruthy();
    expect(screen.queryByText("private.txt")).toBeNull();
    expect(document.querySelector(".mantine-AppShell-root")).toBeNull();
    expect(within(item).getByRole("link", { name: /下载/ }).getAttribute("href")).toBe(
      "/repository/files/docs/guide.txt",
    );
    await user.click(within(item).getByRole("button", { name: /加入清单/ }));
    expect(screen.getByRole("button", { name: "依赖清单" }).getAttribute("data-listcount")).toBe(
      "1",
    );
    await user.keyboard("{Control>}k{/Control}");
    expect(await screen.findByRole("option")).toBeTruthy();
    await user.keyboard("{Escape}");
    await screen.findByRole("article");
    expect(headers.length).toBeGreaterThanOrEqual(3);
    expect(headers.every((x) => x === null)).toBe(true);
  });
  it("关闭匿名后展示登录入口，不请求搜索结果", async () => {
    const headers = fixtures();
    server.use(
      http.get("/api/v1/public/repositories", () =>
        HttpResponse.json({ error: { code: "unauthenticated" } }, { status: 401 }),
      ),
    );
    renderWithProviders(<Portal />);
    expect(
      (await screen.findByRole("link", { name: "登录后访问管理面板" })).getAttribute("href"),
    ).toBe("/admin");
    expect(headers).toHaveLength(0);
    expect(screen.queryByRole("article")).toBeNull();
  });
  it("旧公开链接可按别名定位，按层读取真实目录路径", async () => {
    fixtures();
    server.use(
      http.get("/api/v1/public/repositories", () =>
        HttpResponse.json({
          items: [{ id: 1, name: "files", aliases: ["old"], format: "raw", type: "hosted" }],
          total: 1,
          pinnedNames: [],
        }),
      ),
      http.get("/api/v1/repositories/files/tree", ({ request }) =>
        new URL(request.url).searchParams.get("prefix") === "docs/"
          ? HttpResponse.json({
              directories: [],
              files: [{ path: "docs/readme.txt", size: 7, hash: "abc", updatedAt: "" }],
            })
          : HttpResponse.json({ directories: ["docs"], files: [] }),
      ),
    );
    renderWithProviders(<Portal />, { route: "/p/old?highlight=docs%2Freadme.txt" });
    const button = await screen.findByRole("button", { name: "readme.txt" });
    expect(button.closest("tr")?.getAttribute("data-highlight")).toBe("true");
    expect(screen.getByRole("link", { name: "下载 readme.txt" }).getAttribute("href")).toBe(
      "/repository/files/docs/readme.txt",
    );
  });
  it("未登录不能加载后台仓库页面", async () => {
    fixtures();
    renderWithProviders(<Admin />, { route: "/repositories" });
    expect(await screen.findByRole("dialog")).toBeTruthy();
    expect(document.querySelector(".mantine-AppShell-root")).toBeNull();
  });
});

describe("服务端包页", () => {
  it("第 10001 页仍能显示结果，筛选从第一页开始，检索参数不丢失", async () => {
    fixtures();
    const calls: URLSearchParams[] = [];
    server.use(
      http.get("/api/v1/search", ({ request }) => {
        const query = new URL(request.url).searchParams;
        calls.push(query);
        const name = "p" + query.get("page") + ".txt";
        return HttpResponse.json({
          items: [],
          total: 1000000,
          packageTotal: 100000,
          packages: [
            {
              kind: "file",
              coordinate: name,
              versions: [],
              files: [
                {
                  repository: "files",
                  path: name,
                  name,
                  size: 42,
                  fileKind: "other",
                  updatedAt: "2026-01-01T00:00:00Z",
                },
              ],
            },
          ],
        });
      }),
    );
    renderWithProviders(<Portal />, { route: "/search?q=demo&page=10001" });
    const user = userEvent.setup();
    expect(await screen.findByText("p10001.txt", { selector: "a.packageName" })).toBeTruthy();
    expect(calls.at(-1)?.get("package_scope")).toBe("repository");
    expect(calls.at(-1)?.get("page_size")).toBe("8");
    await user.click(screen.getByLabelText("隐藏开发快照"));
    expect(await screen.findByText("p1.txt", { selector: "a.packageName" })).toBeTruthy();
    expect(calls.at(-1)?.get("hide_snapshots")).toBe("true");
    expect(calls.at(-1)?.get("q")).toBe("demo");
  });
});

describe("首屏与搜索交互", () => {
  it("站点状态和公开列表并行加载，未确认权限时可以输入但没有结果", async () => {
    const headers = fixtures();
    let release = () => {};
    const wait = new Promise<void>((resolve) => {
      release = resolve;
    });
    let checking = false;
    server.use(
      http.get("/api/v1/status", async () => {
        checking = true;
        await wait;
        return HttpResponse.json({ bootstrapAllowed: false });
      }),
    );
    renderWithProviders(<Portal />);
    const input = screen.getByLabelText("搜索包名、完整坐标或文件路径");
    try {
      fireEvent.change(input, { target: { value: "guide" } });
      await waitFor(() => {
        expect(checking).toBe(true);
        expect(headers).toHaveLength(1);
      });
      expect(screen.queryByRole("article")).toBeNull();
    } finally {
      release();
    }
    expect(await screen.findByRole("article")).toBeTruthy();
    expect((input as HTMLInputElement).value).toBe("guide");
  });
  it("取消慢查询不会进入失败状态，可重试且迟到结果无效", async () => {
    fixtures();
    let aborted = false,
      started = false;
    server.use(
      http.get("/api/v1/search", async ({ request }) => {
        started = true;
        await new Promise<void>((resolve) =>
          request.signal.addEventListener("abort", () => {
            aborted = true;
            resolve();
          }),
        );
        return HttpResponse.json({ total: 0, packages: [] });
      }),
    );
    renderWithProviders(<Portal />);
    await waitFor(() => expect(started).toBe(true));
    fireEvent.click(screen.getByRole("button", { name: "取消" }));
    await waitFor(() => expect(aborted).toBe(true));
    expect(await screen.findByText("已取消，条件已保留。")).toBeTruthy();
    fixtures();
    fireEvent.click(screen.getByRole("button", { name: "重试" }));
    expect(await screen.findByRole("article")).toBeTruthy();
  });
  it("冒号文本在坐标无结果时走字面查询；回车不重新打开迟到的建议", async () => {
    fixtures();
    const queries: URLSearchParams[] = [];
    server.use(
      http.get("/api/v1/search", ({ request }) => {
        const p = new URL(request.url).searchParams;
        queries.push(p);
        const path = "sample:note";
        return HttpResponse.json(
          p.has("coordinate")
            ? { packageTotal: 0, packages: [] }
            : {
                packageTotal: 1,
                packages: [
                  {
                    coordinate: path,
                    kind: "file",
                    files: [
                      {
                        repository: "files",
                        path,
                        name: path,
                        fileKind: "other",
                        updatedAt: "2026-01-01",
                      },
                    ],
                  },
                ],
              },
        );
      }),
    );
    renderWithProviders(<Portal />);
    const input = screen.getByLabelText("搜索包名、完整坐标或文件路径");
    fireEvent.change(input, { target: { value: "sample:note" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(await screen.findByText("sample:note", { selector: ".packageName" })).toBeTruthy();
    expect(queries.at(-2)?.get("coordinate")).toBe("sample:note");
    expect(queries.at(-1)?.get("q")).toBe("sample:note");
    expect(screen.queryByRole("option")).toBeNull();
  });
  it("可放宽版本并撤销，不丢失其他筛选", async () => {
    fixtures();
    server.use(
      http.get("/api/v1/search", () => HttpResponse.json({ packageTotal: 0, packages: [] })),
    );
    renderWithProviders(<Portal />, {
      route: "/search?q=org.demo:tool:9.9&repository=files&stable=1",
    });
    fireEvent.click(await screen.findByRole("button", { name: "不限版本" }));
    const input = screen.getByLabelText("搜索包名、完整坐标或文件路径");
    expect((input as HTMLInputElement).value).toBe("org.demo:tool");
    fireEvent.click(screen.getByRole("button", { name: "撤销" }));
    expect((input as HTMLInputElement).value).toBe("org.demo:tool:9.9");
    expect(
      (screen.getByLabelText("隐藏开发快照", { selector: "input" }) as HTMLInputElement).checked,
    ).toBe(true);
  });
  it("访问范围变更后丢弃旧清单与来源", async () => {
    fixtures();
    renderWithProviders(<Portal />);
    const item = await screen.findByRole("article");
    fireEvent.click(within(item).getByRole("button", { name: /加入清单/ }));
    server.use(
      http.get("/api/v1/public/repositories", () =>
        HttpResponse.json({ error: { code: "unauthenticated" } }, { status: 401 }),
      ),
      http.get("/api/v1/search", () =>
        HttpResponse.json({ total: 0, packageTotal: 0, packages: [] }),
      ),
    );
    fireEvent.change(screen.getByLabelText("搜索包名、完整坐标或文件路径"), {
      target: { value: "revoked" },
    });
    expect(await screen.findByText("此站点已关闭匿名访问")).toBeTruthy();
    expect(screen.queryByText("files")).toBeNull();
    expect(document.querySelector("[data-listcount]")).toBeNull();
  });
});

it("检索明确返回 401 时即使仓库列表仍缓存旧结果也立即清空公开视图", async () => {
  fixtures();
  renderWithProviders(<Portal />);
  const item = await screen.findByRole("article");
  fireEvent.click(within(item).getByRole("button", { name: /加入清单/ }));
  server.use(
    http.get("/api/v1/search", () =>
      HttpResponse.json({ error: { code: "unauthenticated" } }, { status: 401 }),
    ),
  );
  fireEvent.change(screen.getByLabelText("搜索包名、完整坐标或文件路径"), {
    target: { value: "blocked" },
  });
  expect(await screen.findByText("此站点已关闭匿名访问")).toBeTruthy();
  expect(screen.queryByText("files")).toBeNull();
  expect(document.querySelector("[data-listcount]")).toBeNull();
});
