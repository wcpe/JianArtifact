// 共享因子登记步：URI 展示、OTP 校验、确认回调、自动提交与错误/取消分支。
import { MantineProvider } from "@mantine/core";
import { render, screen } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import "../../i18n";
import { EnrollStep } from "./EnrollStep";

const ENROLL_URI =
  "otpauth://totp/JianArtifact:admin?secret=JBSWY3DPEHPK3PXP&issuer=JianArtifact&digits=6&period=30";

function renderStep(props: Partial<Parameters<typeof EnrollStep>[0]> = {}) {
  return render(
    <MantineProvider>
      <EnrollStep enrollUri={ENROLL_URI} onConfirm={vi.fn()} {...props} />
    </MantineProvider>,
  );
}

describe("EnrollStep", () => {
  it("展示登记 URI 与手动录入说明", () => {
    renderStep();

    expect(screen.getByText(ENROLL_URI)).toBeInTheDocument();
    expect(screen.getByText(/手动输入/)).toBeInTheDocument();
  });

  it("为登记 URI 本地生成二维码图片，纯文本 URI 仍作为兜底展示", async () => {
    renderStep();

    // 二维码是异步生成的 SVG data URL，需等待其出现。
    const qrImage = await screen.findByRole("img", { name: /二维码/ });
    expect(qrImage).toBeInTheDocument();
    expect(qrImage).toHaveAttribute("src", expect.stringContaining("data:image/svg+xml"));

    // 纯文本入口保留：扫码失败时手动录入路径不受影响。
    expect(screen.getByText(ENROLL_URI)).toBeInTheDocument();
  });

  it("OTP 不满 6 位时确认按钮禁用，满 6 位后可点击并回调净化后的口令", async () => {
    const onConfirm = vi.fn();
    const user = userEvent.setup();
    renderStep({ onConfirm });

    const confirmButton = screen.getByRole("button", { name: "确认登记" });
    expect(confirmButton).toBeDisabled();

    await user.type(screen.getByLabelText(/一次性口令/), "12345");
    expect(confirmButton).toBeDisabled();

    await user.type(screen.getByLabelText(/一次性口令/), "6");
    expect(confirmButton).toBeEnabled();

    await user.click(confirmButton);
    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm).toHaveBeenCalledWith("123456");
  });

  it("输入非数字字符被净化，不影响确认流程", async () => {
    const onConfirm = vi.fn();
    const user = userEvent.setup();
    renderStep({ onConfirm });

    await user.type(screen.getByLabelText(/一次性口令/), "12ab3456");
    await user.click(screen.getByRole("button", { name: "确认登记" }));

    expect(onConfirm).toHaveBeenCalledWith("123456");
  });

  it("autoSubmit 开启时输入满 6 位自动确认", async () => {
    const onConfirm = vi.fn();
    const user = userEvent.setup();
    renderStep({ onConfirm, autoSubmit: true });

    await user.type(screen.getByLabelText(/一次性口令/), "123456");

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm).toHaveBeenCalledWith("123456");
  });

  it("autoSubmit 缺省时不自动确认", async () => {
    const onConfirm = vi.fn();
    const user = userEvent.setup();
    renderStep({ onConfirm });

    await user.type(screen.getByLabelText(/一次性口令/), "123456");

    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("传入 error 时渲染警示，传入 onCancel 时取消按钮触发回调", async () => {
    const onCancel = vi.fn();
    const user = userEvent.setup();
    renderStep({ error: "口令不正确", onCancel });

    expect(screen.getByText("口令不正确")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "取消" }));
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it("不传 onCancel 时不渲染取消按钮", () => {
    renderStep();

    expect(screen.queryByRole("button", { name: "取消" })).toBeNull();
  });
});
