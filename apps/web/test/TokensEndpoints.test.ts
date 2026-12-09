// API Token 端点绑定：createToken 的 expiresDays 传参与 expiresAt 回显（FR-180 附带修复）。
// 契约口径：expiresDays 可选、默认 30 天、上限 90 天；不传时请求体不得携带该键（向后兼容）。
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { server } from "@jianartifact/devmock/node";

import { setToken } from "../src/api/client";
import { createToken, listTokens } from "../src/api/endpoints";
import "../src/i18n";

const TOKEN = "mock.jwt.token";

describe("API Token 端点绑定", () => {
  it("listTokens 返回的种子令牌带 expiresAt（含未设有效期的旧凭据）", async () => {
    setToken(TOKEN);

    const res = await listTokens();

    expect(res.items.length).toBeGreaterThan(0);
    // 种子里既有带过期时间的令牌，也有未设有效期的（backup-cron）。
    const withExpiry = res.items.filter((item) => item.expiresAt);
    const withoutExpiry = res.items.filter((item) => !item.expiresAt);
    expect(withExpiry.length).toBeGreaterThan(0);
    expect(withoutExpiry.length).toBeGreaterThan(0);
    for (const item of withExpiry) {
      // RFC3339 形状：解析后必须是合法时间。
      expect(Number.isNaN(Date.parse(item.expiresAt!))).toBe(false);
    }
  });

  it("createToken 传 expiresDays 时请求体携带该字段，响应回显对应过期时间", async () => {
    setToken(TOKEN);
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
            expiresAt: "2026-05-01T00:00:00Z",
          },
          { status: 201 },
        );
      }),
    );

    const res = await createToken("deploy-key", 90);

    expect(capturedBody).toEqual({ name: "deploy-key", expiresDays: 90 });
    expect(res.expiresAt).toBe("2026-05-01T00:00:00Z");
  });

  it("createToken 不传 expiresDays 时请求体省略该键（与旧调用语义一致）", async () => {
    setToken(TOKEN);
    let capturedBody: Record<string, unknown> | null = null;
    server.use(
      http.post("*/api/v1/tokens", async ({ request }) => {
        capturedBody = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(
          { id: 100, name: "legacy-call", token: "jat_legacy", createdAt: "2026-02-01T00:00:00Z" },
          { status: 201 },
        );
      }),
    );

    await createToken("legacy-call");

    // undefined 的 expiresDays 必须被序列化省略，不能落成 null 或 0——
    // 否则后端会按字面量处理而不是走契约默认 30 天。
    expect(capturedBody).toEqual({ name: "legacy-call" });
    expect(capturedBody && "expiresDays" in capturedBody).toBe(false);
  });

  it("createToken 经 devmock 真实落库：默认 30 天有效期且列表可查", async () => {
    setToken(TOKEN);

    const before = Date.now();
    const created = await createToken("ci-bot");

    expect(created.expiresAt).toBeTruthy();
    const expiresMs = Date.parse(created.expiresAt!);
    const THIRTY_DAYS_MS = 30 * 24 * 60 * 60 * 1000;
    // 过期时间应落在「创建时刻 + 30 天」附近（秒级误差容忍）。
    expect(expiresMs).toBeGreaterThan(before + THIRTY_DAYS_MS - 5000);
    expect(expiresMs).toBeLessThan(Date.now() + THIRTY_DAYS_MS + 5000);

    const list = await listTokens();
    const stored = list.items.find((item) => item.name === "ci-bot");
    expect(stored?.expiresAt).toBe(created.expiresAt);
  });

  it("createToken 经 devmock 真实落库：指定 7 天有效期被原样采纳", async () => {
    setToken(TOKEN);

    const before = Date.now();
    const created = await createToken("short-lived", 7);

    const expiresMs = Date.parse(created.expiresAt!);
    const SEVEN_DAYS_MS = 7 * 24 * 60 * 60 * 1000;
    expect(expiresMs).toBeGreaterThan(before + SEVEN_DAYS_MS - 5000);
    expect(expiresMs).toBeLessThan(Date.now() + SEVEN_DAYS_MS + 5000);
  });
});
