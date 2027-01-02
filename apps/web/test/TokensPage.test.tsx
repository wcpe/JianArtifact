// 访问令牌页（附带修复）：过期时间列渲染、临期/已过期徽标、
// 窄屏折叠副文本，以及创建弹窗有效期选择透传 expiresDays。
// 种子令牌覆盖四种状态：ci=已过期、publisher-bot=3 天内临期、nightly-publisher=正常、
// backup-cron=未设有效期（永不过期）。
import { http, HttpResponse } from "msw";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { server } from "@jianartifact/devmock/node";
import { describe, expect, it, vi } from "vitest";

import { TokensPage, tokenExpiryState, daysUntilExpiry } from "../src/pages/TokensPage";
import { renderWithProviders } from "./harness";

/**
 * 把 window.matchMedia 临时桩成窄屏：`max-width: 48em` 查询命中（TokensPage 的 isNarrow）。
 * 与 RepositoryDetailPage 同口径：用例结束前必须还原，避免泄漏到后续用例。
 */
function mockNarrowViewport() {
  return vi.spyOn(window, "matchMedia").mockImplementation(
    (query: string) =>
      ({
        matches: query.includes("max-width: 48em"),
        media: query,
        onchange: null,
        addListener: () => {},
        removeListener: () => {},
        addEventListener: () => {},
        removeEventListener: () => {},
        dispatchEvent: () => false,
      }) as MediaQueryList,
  );
}

/** 取令牌名称所在行（宽屏表格行）。 */
function rowOf(name: string): HTMLElement {
  const cell = screen.getByText(name);
  const row = cell.closest("tr");
  if (!row) throw new Error(`未找到 ${name} 所在行`);
  return row;
}

describe("tokenExpiryState 纯函数边界", () => {
  const now = new Date("2026-02-01T00:00:00Z");

  it("未设过期时间为 never（过渡期旧凭据）", () => {
    expect(tokenExpiryState(undefined, now)).toBe("never");
    expect(tokenExpiryState(null, now)).toBe("never");
    expect(tokenExpiryState("", now)).toBe("never");
  });

  it("已过期为 expired", () => {
    expect(tokenExpiryState("2026-01-31T23:59:59Z", now)).toBe("expired");
  });

  it("7 天整与 7 天内均为 soon，超过 7 天为 valid", () => {
    // 恰 7 天（含）→ soon：与规格「7 天内过期黄色」口径一致。
    expect(tokenExpiryState("2026-02-08T00:00:00Z", now)).toBe("soon");
    expect(tokenExpiryState("2026-02-03T12:00:00Z", now)).toBe("soon");
    // 超过 7 天一秒 → valid。
    expect(tokenExpiryState("2026-02-08T00:00:01Z", now)).toBe("valid");
    expect(tokenExpiryState("2026-03-03T00:00:00Z", now)).toBe("valid");
  });

  it("非法时间串不崩溃，按 valid 处理", () => {
    expect(tokenExpiryState("not-a-date", now)).toBe("valid");
  });

  it("daysUntilExpiry 向下取整剩余天数", () => {
    expect(daysUntilExpiry("2026-02-04T12:00:00Z", now)).toBe(3);
    expect(daysUntilExpiry("2026-02-02T00:00:00Z", now)).toBe(1);
  });
});

describe("访问令牌页", () => {
  it("宽屏渲染过期时间列，已过期红色徽标、临期黄色徽标、永不过期文本各归其行", async () => {
    renderWithProviders(<TokensPage />, { route: "/tokens", authenticated: true });

    // 表头存在过期时间列。
    expect(await screen.findByText("过期时间")).toBeTruthy();

    // 等列表加载完成（名称出现）。
    await screen.findByText("ci");

    // ci：已过期 2 天 → 红色「已过期」徽标，且只在它所在行。
    expect(within(rowOf("ci")).getByText("已过期")).toBeTruthy();
    // publisher-bot：3 天内临期 → 黄色「N 天后过期」徽标（天数取整随渲染时刻微差，用正则）。
    expect(within(rowOf("publisher-bot")).getByText(/^\d+ 天后过期$/)).toBeTruthy();
    // nightly-publisher：45 天后过期 → 无徽标；行内恰有两处完整时间文本
    // （创建时间列 + 过期时间列），证明过期列渲染的是格式化时间而非占位符。
    // 注意不能用 getByText 单查：创建时间与过期时间同为 `YYYY-MM-DD HH:mm:ss` 格式会多命中。
    expect(within(rowOf("nightly-publisher")).queryByText(/过期$/)).toBeNull();
    expect(
      within(rowOf("nightly-publisher")).getAllByText(/\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/),
    ).toHaveLength(2);
    // backup-cron：未设有效期 → 过期列为「永不过期」，行内只剩创建时间一处完整时间。
    expect(within(rowOf("backup-cron")).getByText("永不过期")).toBeTruthy();
    expect(
      within(rowOf("backup-cron")).getAllByText(/\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/),
    ).toHaveLength(1);
  });

  it("已过期徽标全页唯一（只有 ci 一枚），不污染其他行", async () => {
    renderWithProviders(<TokensPage />, { route: "/tokens", authenticated: true });
    await screen.findByText("ci");

    expect(screen.getAllByText("已过期").length).toBe(1);
    expect(screen.getAllByText(/^\d+ 天后过期$/).length).toBe(1);
    expect(screen.getAllByText("永不过期").length).toBe(1);
  });

  it("窄屏折叠为名称下方副文本：无独立过期时间列，徽标仍在", async () => {
    const spy = mockNarrowViewport();
    try {
      renderWithProviders(<TokensPage />, { route: "/tokens", authenticated: true });
      await screen.findByText("ci");

      // 独立列头消失（过期信息折叠进名称单元格）。
      expect(screen.queryByText("过期时间")).toBeNull();
      // 副文本以「过期」前缀 + 日期粒度呈现。
      expect(within(rowOf("ci")).getByText(/^过期 \d{4}-\d{2}-\d{2}$/)).toBeTruthy();
      // 状态徽标在窄屏同样保留。
      expect(within(rowOf("ci")).getByText("已过期")).toBeTruthy();
      expect(within(rowOf("publisher-bot")).getByText(/^\d+ 天后过期$/)).toBeTruthy();
    } finally {
      spy.mockRestore();
    }
  });

  it("创建弹窗默认 30 天，改选 90 天后 POST 体携带 expiresDays=90 并回显过期时间", async () => {
    let capturedBody: Record<string, unknown> | null = null;
    server.use(
      http.post("*/api/v1/tokens", async ({ request }) => {
        capturedBody = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(
          {
            id: 99,
            name: capturedBody?.name,
            token: "jat_testplain",
            createdAt: "2026-02-01T00:00:00Z",
            expiresAt: "2026-05-02T00:00:00Z",
          },
          { status: 201 },
        );
      }),
    );
    const user = userEvent.setup();
    renderWithProviders(<TokensPage />, { route: "/tokens", authenticated: true });
    await screen.findByText("ci");

    await user.click(screen.getByRole("button", { name: "新建令牌" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByRole("textbox", { name: "名称" }), "deploy-key");

    // 默认档位 30 天已选中；改选 90 天。
    const select = within(dialog).getByRole("combobox", { name: "有效期" });
    expect((select as HTMLInputElement).value).toBe("30 天");
    await user.click(select);
    await user.click(await screen.findByRole("option", { name: "90 天" }));

    await user.click(within(dialog).getByRole("button", { name: "新建" }));

    await waitFor(() => expect(capturedBody).toEqual({ name: "deploy-key", expiresDays: 90 }));

    // 明文回显弹窗补充过期时间信息（便于当场核对所选有效期生效）。
    // 创建弹窗已关闭，此时页面上只剩明文弹窗一个 dialog。
    const plaintextDialog = await screen.findByRole("dialog");
    expect(within(plaintextDialog).getByText("令牌已创建")).toBeTruthy();
    expect(within(plaintextDialog).getByText(/^过期时间：/)).toBeTruthy();
  });

  it("创建弹窗不改选时按默认 30 天提交 expiresDays=30", async () => {
    let capturedBody: Record<string, unknown> | null = null;
    server.use(
      http.post("*/api/v1/tokens", async ({ request }) => {
        capturedBody = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(
          {
            id: 100,
            name: "ci-bot",
            token: "jat_defaultplain",
            createdAt: "2026-02-01T00:00:00Z",
            expiresAt: "2026-03-03T00:00:00Z",
          },
          { status: 201 },
        );
      }),
    );
    const user = userEvent.setup();
    renderWithProviders(<TokensPage />, { route: "/tokens", authenticated: true });
    await screen.findByText("ci");

    await user.click(screen.getByRole("button", { name: "新建令牌" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByRole("textbox", { name: "名称" }), "ci-bot");
    await user.click(within(dialog).getByRole("button", { name: "新建" }));

    await waitFor(() => expect(capturedBody).toEqual({ name: "ci-bot", expiresDays: 30 }));
  });
});
describe("吊销访问令牌", () => {
  it("可见动作与读屏名称一致，取消不会修改令牌，确认后刷新列表", async () => {
    let revoked = false;
    server.use(
      http.get("*/api/v1/tokens", () =>
        HttpResponse.json({
          items: revoked ? [] : [{ id: 7, name: "qa-builder", createdAt: "2026-01-01 00:00:00" }],
        }),
      ),
      http.delete("*/api/v1/tokens/7", () => {
        revoked = true;
        return new HttpResponse(null, { status: 204 });
      }),
    );
    const user = userEvent.setup();
    renderWithProviders(<TokensPage />, { authenticated: true });
    const revoke = await screen.findByRole("button", { name: "吊销令牌 qa-builder" });
    await user.click(revoke);
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("qa-builder");
    expect(dialog.textContent).toContain("失效");
    await user.click(within(dialog).getByRole("button", { name: "取消" }));
    expect(revoked).toBe(false);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(revoke);
    await user.click(
      within(await screen.findByRole("dialog")).getByRole("button", { name: "吊销令牌" }),
    );
    await waitFor(() => expect(revoked).toBe(true));
    await waitFor(() => expect(screen.queryByText("qa-builder")).toBeNull());
  });
});
