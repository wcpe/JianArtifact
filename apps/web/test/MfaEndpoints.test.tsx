// 会话内 MFA 管理端点（FR-180）：绑定形状与 devmock 桩咬合验证。
// 四个端点都要求已登录会话；鉴权沿用 devmock 的 mock.jwt.token。
import { http, HttpResponse } from "msw";
import { describe, expect, it } from "vitest";

import { server } from "@jianartifact/devmock/node";

import { setToken } from "../src/api/client";
import {
  beginMfaEnroll,
  beginMfaStepUp,
  getMfaStatus,
  verifyMfaStepUp,
} from "../src/api/endpoints";
import "../src/i18n";

const TOKEN = "mock.jwt.token";

describe("MFA 会话内管理端点绑定", () => {
  it("beginMfaEnroll 发起登记挑战并返回登记 URI", async () => {
    setToken(TOKEN);

    const res = await beginMfaEnroll();

    expect(res.challengeId).toBeTruthy();
    expect(res.challengeToken).toBeTruthy();
    expect(res.enrollmentUri).toMatch(/^otpauth:\/\/totp\//);
    expect(res.expiresAt).toBeTruthy();
  });

  it("beginMfaStepUp 返回升舱挑战（不含登记 URI）", async () => {
    setToken(TOKEN);

    const res = await beginMfaStepUp();

    expect(res.challengeId).toBeTruthy();
    expect(res.challengeToken).toBeTruthy();
    expect(res.expiresAt).toBeTruthy();
    expect("enrollmentUri" in res).toBe(false);
  });

  it("verifyMfaStepUp 按契约上送 challengeToken 与 otp，并解析强认证水位", async () => {
    setToken(TOKEN);
    let capturedBody: unknown;
    let capturedMethod = "";
    server.use(
      http.post("*/api/v1/auth/mfa/step-up/verify", async ({ request }) => {
        capturedMethod = request.method;
        capturedBody = await request.json();
        return HttpResponse.json({ mfaVerifiedAt: "2026-01-01T00:00:00Z" });
      }),
    );

    const res = await verifyMfaStepUp("tok-abc", "123456");

    expect(capturedMethod).toBe("POST");
    expect(capturedBody).toEqual({ challengeToken: "tok-abc", otp: "123456" });
    expect(res.mfaVerifiedAt).toBe("2026-01-01T00:00:00Z");
  });

  it("getMfaStatus 返回因子状态四元组", async () => {
    setToken(TOKEN);

    const res = await getMfaStatus();

    expect(typeof res.enrolled).toBe("boolean");
    expect(typeof res.enrollmentPending).toBe("boolean");
    expect(typeof res.recoveryCodesRemaining).toBe("number");
    expect(typeof res.mfaRequired).toBe("boolean");
  });

  it("未登录调用 getMfaStatus 抛出归一化错误", async () => {
    setToken(null);

    await expect(getMfaStatus()).rejects.toMatchObject({ code: "forbidden" });
  });
});
