// 登记步二维码降级路径：本地生成失败时静默回退纯文本，组件不崩溃、不渲染占位错误。
// 独立成文件的原因：vi.mock 作用于整个模块图，主测试文件需要真实 qrcode 验证正常路径。
import { MantineProvider } from "@mantine/core";
import { act, render, screen } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import "../../i18n";

const encodeQr = vi.hoisted(() => vi.fn<(uri: string) => Promise<string>>());
vi.mock("qrcode", () => ({ default: { toString: encodeQr } }));

// 必须在 mock 之后导入被测组件，保证其拿到的是 mock 版 qrcode。
import { EnrollStep } from "./EnrollStep";

const ENROLL_URI =
  "otpauth://totp/JianArtifact:admin?secret=JBSWY3DPEHPK3PXP&issuer=JianArtifact&digits=6&period=30";

function step(uri: string) {
  return (
    <MantineProvider>
      <EnrollStep enrollUri={uri} onConfirm={vi.fn()} />
    </MantineProvider>
  );
}

describe("EnrollStep 二维码降级", () => {
  it("二维码生成失败时不渲染图片，纯文本 URI 与输入流程不受影响", async () => {
    encodeQr.mockRejectedValueOnce(new Error("编码失败"));
    await act(async () => {
      render(step(ENROLL_URI));
    });

    expect(encodeQr).toHaveBeenCalledWith(ENROLL_URI, expect.objectContaining({ type: "svg" }));
    expect(screen.queryByRole("img", { name: /二维码/ })).toBeNull();
    expect(screen.getByText(ENROLL_URI)).toBeInTheDocument();
    expect(screen.getByLabelText(/一次性口令/)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("登记地址改变时立即丢弃旧二维码与口令，不等待新图生成", async () => {
    const user = userEvent.setup();
    const nextUri = ENROLL_URI.replace(":admin", ":alice");
    let finish!: (svg: string) => void;
    const nextQr = new Promise<string>((resolve) => {
      finish = resolve;
    });
    encodeQr.mockResolvedValueOnce("<svg>old</svg>").mockReturnValueOnce(nextQr);
    const { rerender } = render(step(ENROLL_URI));
    await screen.findByRole("img", { name: /二维码/ });
    await user.type(screen.getByLabelText(/一次性口令/), "123456");

    rerender(step(nextUri));
    expect(screen.getByText(nextUri)).toBeInTheDocument();
    expect(screen.queryByRole("img", { name: /二维码/ })).toBeNull();
    expect(screen.getByLabelText(/一次性口令/)).toHaveValue("");
    expect(screen.getByRole("button", { name: "确认登记" })).toBeDisabled();

    await act(async () => {
      finish("<svg>new</svg>");
      await nextQr;
    });
    expect(screen.getByRole("img", { name: /二维码/ })).toHaveAttribute(
      "src",
      expect.stringContaining(encodeURIComponent("<svg>new</svg>")),
    );
  });
});
