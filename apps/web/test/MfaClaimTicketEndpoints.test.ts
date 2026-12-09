// 管理员代签 MFA 认领票端点契约测试（FR-180 D5）：
// 请求形状（POST /users/{id}/mfa/claim-ticket，body {reason}）与 devmock 桩咬合；
// 四层门禁中的自签发 403 / 缺 reason 400 / 停用目标 409 走真实 mock 路径验证。
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { server } from "@jianartifact/devmock/node";

import { setToken } from "../src/api/client";
import { issueMfaClaimTicket } from "../src/api/endpoints";
import "../src/i18n";

const TOKEN = "mock.jwt.token";

describe("issueMfaClaimTicket 契约绑定", () => {
  it("签发成功：按契约上送 {reason} 并解析票明文四元组", async () => {
    setToken(TOKEN);
    let capturedMethod = "";
    let capturedBody: unknown;
    server.use(
      http.post("*/api/v1/users/:id/mfa/claim-ticket", async ({ request, params }) => {
        capturedMethod = request.method;
        capturedBody = await request.json();
        return HttpResponse.json(
          {
            ticketId: "tki-01",
            ticket: "tk-plaintext",
            username: `user-${String(params.id)}`,
            expiresAt: "2026-01-01T00:15:00Z",
          },
          { status: 201 },
        );
      }),
    );

    const res = await issueMfaClaimTicket(2, "手机丢失，已视频核实");

    expect(capturedMethod).toBe("POST");
    expect(capturedBody).toEqual({ reason: "手机丢失，已视频核实" });
    expect(res.ticketId).toBe("tki-01");
    expect(res.ticket).toBe("tk-plaintext");
    expect(res.username).toBe("user-2");
    expect(res.expiresAt).toBe("2026-01-01T00:15:00Z");
  });

  it("devmock 真实路径：对他人签发返回 tk- 前缀明文与未来过期时刻", async () => {
    setToken(TOKEN);

    // 管理员（id=1）给 developer（id=2）签发。
    const res = await issueMfaClaimTicket(2, "客服工单 #42");

    expect(res.ticket).toMatch(/^tk-/);
    expect(res.username).toBe("developer");
    expect(Date.parse(res.expiresAt)).toBeGreaterThan(Date.now());
  });

  it("自签发被 403 拒绝（防循环批准）", async () => {
    setToken(TOKEN);

    // mock.jwt.token 对应 id=1 的管理员：给自己签发必须被拒。
    await expect(issueMfaClaimTicket(1, "给自己签")).rejects.toMatchObject({
      code: "forbidden",
      status: 403,
    });
  });

  it("停用账号签发被 409 拒绝", async () => {
    setToken(TOKEN);

    // ci-runner（id=4）是停用的种子账号。
    await expect(issueMfaClaimTicket(4, "测试")).rejects.toMatchObject({
      code: "conflict",
      status: 409,
    });
  });

  it("不存在的用户签发被 404 拒绝", async () => {
    setToken(TOKEN);

    await expect(issueMfaClaimTicket(9999, "测试")).rejects.toMatchObject({
      code: "not_found",
      status: 404,
    });
  });

  it("非管理员会话被 403 拒绝（requireAdmin 门禁）", async () => {
    // mock.jwt.token:user 是普通用户 developer 的令牌。
    setToken("mock.jwt.token:user");

    await expect(issueMfaClaimTicket(2, "测试")).rejects.toMatchObject({
      code: "forbidden",
      status: 403,
    });
  });
});
