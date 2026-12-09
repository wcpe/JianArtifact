// withStepUp 拦截语义单元测试（FR-180 D2，规格 §3.4）：
// 直通 / 非升舱错误透传 / recent_mfa_required 触发升舱并重试一次且仅一次 / 取消原错误透传。
// openStepUp 用测试替身注入，不渲染 UI——模态本身的交互由 StepUpModal.test.tsx 覆盖。
import { describe, expect, it, vi } from "vitest";

import { ApiError } from "../src/api/client";
import { withStepUp } from "../src/auth/StepUpModal";

function recentMfaError(): ApiError {
  return new ApiError("recent_mfa_required", "需要近期强认证", 403);
}

describe("withStepUp", () => {
  it("调用成功时直通结果，不触发升舱", async () => {
    const openStepUp = vi.fn().mockResolvedValue(undefined);
    const apiCall = vi.fn().mockResolvedValue("ok");

    const result = await withStepUp(openStepUp, apiCall);

    expect(result).toBe("ok");
    expect(openStepUp).not.toHaveBeenCalled();
    expect(apiCall).toHaveBeenCalledTimes(1);
  });

  it("非 recent_mfa_required 的 ApiError 原样抛出，不触发升舱", async () => {
    const openStepUp = vi.fn().mockResolvedValue(undefined);
    const forbidden = new ApiError("forbidden", "无权限", 403);
    const apiCall = vi.fn().mockRejectedValue(forbidden);

    await expect(withStepUp(openStepUp, apiCall)).rejects.toBe(forbidden);
    expect(openStepUp).not.toHaveBeenCalled();
    expect(apiCall).toHaveBeenCalledTimes(1);
  });

  it("非 ApiError 的异常原样抛出，不触发升舱", async () => {
    const openStepUp = vi.fn().mockResolvedValue(undefined);
    const boom = new TypeError("network down");
    const apiCall = vi.fn().mockRejectedValue(boom);

    await expect(withStepUp(openStepUp, apiCall)).rejects.toBe(boom);
    expect(openStepUp).not.toHaveBeenCalled();
  });

  it("recent_mfa_required 时升舱成功后自动重试一次并返回重试结果", async () => {
    const openStepUp = vi.fn().mockResolvedValue(undefined);
    const apiCall = vi
      .fn<() => Promise<string>>()
      .mockRejectedValueOnce(recentMfaError())
      .mockResolvedValueOnce("issued");

    const result = await withStepUp(openStepUp, apiCall);

    expect(result).toBe("issued");
    expect(openStepUp).toHaveBeenCalledTimes(1);
    // 原始错误对象传给 openStepUp（供取消/失败时原样抛回调用方）。
    expect(openStepUp.mock.calls[0]?.[0]).toBeInstanceOf(ApiError);
    expect(apiCall).toHaveBeenCalledTimes(2);
  });

  it("重试仍失败（包括仍是 recent_mfa_required）时原样抛出，绝不循环升舱", async () => {
    const openStepUp = vi.fn().mockResolvedValue(undefined);
    const first = recentMfaError();
    const second = recentMfaError();
    const apiCall = vi.fn().mockRejectedValueOnce(first).mockRejectedValueOnce(second);

    await expect(withStepUp(openStepUp, apiCall)).rejects.toBe(second);
    // 升舱只触发一次：第二次 recent_mfa_required 不再进入 openStepUp。
    expect(openStepUp).toHaveBeenCalledTimes(1);
    expect(apiCall).toHaveBeenCalledTimes(2);
  });

  it("用户取消/挑战死亡时 openStepUp 以原错误 reject，不再重试调用", async () => {
    const original = recentMfaError();
    // 模态语义：取消/死亡时以第一次触发时捕获的原始错误 reject。
    const openStepUp = vi.fn().mockImplementation((err: unknown) => Promise.reject(err));
    const apiCall = vi.fn().mockRejectedValueOnce(original);

    await expect(withStepUp(openStepUp, apiCall)).rejects.toBe(original);
    expect(apiCall).toHaveBeenCalledTimes(1);
  });

  it("并发的多个 recent_mfa_required 调用各自走升舱+重试，合并与否由 Provider 决定", async () => {
    // 合并语义在 StepUpModalProvider（等待者队列），withStepUp 不做去重：
    // 每个调用方各自走「升舱一次 + 重试一次」。这里两个并发调用初次都 403、重试都成功。
    const openStepUp = vi.fn().mockResolvedValue(undefined);
    let count = 0;
    const apiCall = vi.fn<() => Promise<string>>(() => {
      count += 1;
      // 前两次是双方的初始调用（都撞 recent_mfa_required），后两次是各自的重试。
      return count <= 2 ? Promise.reject(recentMfaError()) : Promise.resolve(`ok-${count}`);
    });

    const results = await Promise.all([
      withStepUp(openStepUp, apiCall),
      withStepUp(openStepUp, apiCall),
    ]);

    expect(results.sort()).toEqual(["ok-3", "ok-4"]);
    expect(openStepUp).toHaveBeenCalledTimes(2);
    expect(apiCall).toHaveBeenCalledTimes(4);
  });
});
