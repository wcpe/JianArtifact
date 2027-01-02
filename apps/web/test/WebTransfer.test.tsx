import { fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { renderWithProviders } from "./harness";
import { getToken, setToken, AUTH_EXPIRED_EVENT, getNetworkActivityCount } from "../src/api/client";
import { uploadRawAsset, downloadWebArtifact } from "../src/api/endpoints";
import { RepoFileDetail } from "../src/components/repo/RepoFileDetail";

const path = "子目录/a + b/test #?.txt";
const repo = "private box";
const target = "/api/v1/repositories/private%20box/content?" + new URLSearchParams({ path });
const original = getToken();
const actor = "fixture-web-session";
afterEach(() => {
  setToken(original);
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("管理文件传输", () => {
  it("Raw 上传将会话放在管理请求头，保留原文件与特殊相对路径", async () => {
    setToken(actor);
    const file = new File(["content"], "name.txt", { type: "text/plain" });
    const send = vi
      .fn()
      .mockResolvedValue(
        Response.json(
          { repository: repo, path, size: file.size, hash: "digest", contentType: "text/plain" },
          { status: 201 },
        ),
      );
    vi.stubGlobal("fetch", send);
    await uploadRawAsset(repo, path, file);
    expect(send).toHaveBeenCalledWith(
      target,
      expect.objectContaining({
        method: "PUT",
        body: file,
        headers: expect.objectContaining({ Authorization: "Bearer " + actor }),
      }),
    );
  });
  it("下载流直接写入目标；会话及原始响应不进入 URL", async () => {
    setToken(actor);
    const input = new Uint8Array([0, 1, 255, 33]);
    const send = vi
      .fn()
      .mockResolvedValue(
        new Response(input, { headers: { "Content-Type": "application/octet-stream" } }),
      );
    vi.stubGlobal("fetch", send);
    const output: number[] = [];
    const handle = {
      createWritable: () =>
        Promise.resolve(
          new WritableStream<Uint8Array>({
            write(bytes) {
              output.push(...bytes);
            },
          }),
        ),
    };
    await downloadWebArtifact(repo, path, handle);
    expect(output).toEqual([...input]);
    expect(send).toHaveBeenCalledWith(
      target,
      expect.objectContaining({
        method: "GET",
        cache: "no-store",
        redirect: "error",
        headers: expect.objectContaining({ Authorization: "Bearer " + actor }),
      }),
    );
    expect(getNetworkActivityCount()).toBe(0);
  });
  it("401 触发重新登录，报错不被保存为文件", async () => {
    setToken(actor);
    const listener = vi.fn();
    window.addEventListener(AUTH_EXPIRED_EVENT, listener);
    try {
      vi.stubGlobal(
        "fetch",
        vi
          .fn()
          .mockResolvedValue(
            Response.json(
              { error: { code: "unauthenticated", message: "会话已失效" } },
              { status: 401 },
            ),
          ),
      );
      const createWritable = vi.fn();
      await expect(downloadWebArtifact(repo, path, { createWritable })).rejects.toMatchObject({
        status: 401,
      });
      expect(listener).toHaveBeenCalledOnce();
      expect(createWritable).not.toHaveBeenCalled();
    } finally {
      window.removeEventListener(AUTH_EXPIRED_EVENT, listener);
    }
  });
  it("查看目录通过会话 tree 接口逐层读取，每次打开重新验证", async () => {
    const asset = { path, size: 7, hash: "example", updatedAt: "2026-01-01T00:00:00Z" };
    renderWithProviders(
      <RepoFileDetail repoName={repo} format="raw" asset={asset} usage={null} />,
      { authenticated: true },
    );
    setToken(actor);
    const send = vi
      .fn()
      .mockResolvedValueOnce(Response.json({ directories: [], files: [asset] }))
      .mockResolvedValueOnce(
        Response.json({ error: { code: "forbidden", message: "无访问权限" } }, { status: 403 }),
      );
    vi.stubGlobal("fetch", send);
    const open = screen.getByRole("button", { name: "HTML 查看" });
    fireEvent.click(open);
    expect(await screen.findByText("test #?.txt")).toBeTruthy();
    expect(send).toHaveBeenCalledWith(
      "/api/v1/repositories/private%20box/tree?" + new URLSearchParams({ prefix: "子目录/a + b/" }),
      expect.objectContaining({
        headers: expect.objectContaining({ Authorization: "Bearer " + actor }),
      }),
    );
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    fireEvent.click(open);
    await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.queryByText("test #?.txt")).toBeNull();
  });
});
