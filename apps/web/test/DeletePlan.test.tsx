import { server } from "@jianartifact/devmock/node";
import { screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { expect, it, vi } from "vitest";
import { DeletePlan } from "../src/components/repo/DeletePlan";
import { renderWithProviders } from "./harness";

const preview = {
  repository: "libs",
  format: "maven",
  type: "hosted",
  paths: ["org/app/1/app-1.jar"],
  rewrites: ["org/app/maven-metadata.xml"],
  bytes: 642,
  deleted: 1,
  aclCount: 2,
  aliases: ["old"],
  revision: "a".repeat(64),
};
it("非空仓必须核对仓名，取消不会发起删除", async () => {
  const remove = vi.fn(),
    close = vi.fn(),
    done = vi.fn(),
    user = userEvent.setup();
  server.use(
    http.post("*/repositories/libs/delete-preview", () =>
      HttpResponse.json({ ...preview, rewrites: [] }),
    ),
    http.delete("*/repositories/libs", () => {
      remove();
      return new HttpResponse(null, { status: 204 });
    }),
  );
  renderWithProviders(<DeletePlan name="libs" onClose={close} onDone={done} />, {
    authenticated: true,
  });
  const field = await screen.findByLabelText("输入仓库名以确认");
  const button = screen.getByRole("button", { name: "删除仓库" }) as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  await user.type(field, "old");
  expect(button.disabled).toBe(true);
  await user.clear(field);
  await user.type(field, "libs");
  expect(button.disabled).toBe(false);
  await user.click(screen.getByRole("button", { name: "取消" }));
  expect(close).toHaveBeenCalledOnce();
  expect(remove).not.toHaveBeenCalled();
  expect(done).not.toHaveBeenCalled();
});
it("旧预览冲突后必须手动刷新再确认，重试只读取计划", async () => {
  const user = userEvent.setup(),
    done = vi.fn(),
    close = vi.fn(),
    revisions: string[] = [];
  let previews = 0;
  server.use(
    http.post("*/repositories/libs/delete-preview", () =>
      HttpResponse.json({ ...preview, revision: String(++previews).repeat(64) }),
    ),
    http.post("*/repositories/libs/assets/operations", async ({ request }) => {
      revisions.push(((await request.json()) as { revision: string }).revision);
      return revisions.length === 1
        ? HttpResponse.json(
            { error: { code: "delete_preview_changed", message: "changed" } },
            { status: 409 },
          )
        : HttpResponse.json({ operationId: "ok", affected: 2 });
    }),
  );
  renderWithProviders(
    <DeletePlan
      name="libs"
      targets={[{ type: "maven_version", path: "org/app/1" }]}
      onDone={done}
      onClose={close}
    />,
    { authenticated: true },
  );
  const modal = within(await screen.findByRole("dialog"));
  expect(await modal.findByText(preview.paths[0]!)).toBeTruthy();
  expect(modal.getByText(preview.rewrites[0]!)).toBeTruthy();
  await user.click(modal.getByRole("button", { name: "删除制品" }));
  await user.click(await modal.findByRole("button", { name: "重新预览" }));
  const confirm = await modal.findByRole("button", { name: "删除制品" });
  expect(revisions).toEqual(["1".repeat(64)]);
  await user.click(confirm);
  await waitFor(() => expect(done).toHaveBeenCalledWith(2));
  expect(revisions).toEqual(["1".repeat(64), "2".repeat(64)]);
});
