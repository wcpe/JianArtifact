// 登记步二维码降级路径：本地生成失败时静默回退纯文本，组件不崩溃、不渲染占位错误。
// 独立成文件的原因：vi.mock 作用于整个模块图，主测试文件需要真实 qrcode 验证正常路径。
import { MantineProvider } from "@mantine/core";
import { render, screen, waitFor } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import { describe, expect, it, vi } from "vitest";

import "../../i18n";

vi.mock("qrcode", () => ({
  default: {
    toString: vi.fn().mockRejectedValue(new Error("编码失败")),
  },
}));

// 必须在 mock 之后导入被测组件，保证其拿到的是 mock 版 qrcode。
import { EnrollStep } from "./EnrollStep";

const ENROLL_URI =
  "otpauth://totp/JianArtifact:admin?secret=JBSWY3DPEHPK3PXP&issuer=JianArtifact&digits=6&period=30";

describe("EnrollStep 二维码降级", () => {
  it("二维码生成失败时不渲染图片，纯文本 URI 与输入流程不受影响", async () => {
    render(
      <MantineProvider>
        <EnrollStep enrollUri={ENROLL_URI} onConfirm={vi.fn()} />
      </MantineProvider>,
    );

    // 等拒绝的 Promise 落定后断言：无二维码图片、无报错提示，纯文本兜底在。
    await waitFor(() => {
      expect(screen.queryByRole("img", { name: /二维码/ })).toBeNull();
    });
    expect(screen.getByText(ENROLL_URI)).toBeInTheDocument();
    expect(screen.getByLabelText(/一次性口令/)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
