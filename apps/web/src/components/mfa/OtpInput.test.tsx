// 共享 OTP 输入：数字净化、6 位截断、满长回调。
import { MantineProvider } from "@mantine/core";
import { render, screen } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";

import "../../i18n";
import { OtpInput, sanitizeOtp } from "./OtpInput";

/** 受控夹具：父组件持值，接近真实使用方式。 */
function Harness({ onComplete }: { onComplete?: (value: string) => void }) {
  const [value, setValue] = useState("");
  return (
    <MantineProvider>
      <OtpInput value={value} onChange={setValue} onComplete={onComplete} />
    </MantineProvider>
  );
}

function otpBox(): HTMLInputElement {
  return screen.getByLabelText(/一次性口令/) as HTMLInputElement;
}

describe("sanitizeOtp", () => {
  it("剔除非数字并按 6 位截断", () => {
    expect(sanitizeOtp("12ab 34-56")).toBe("123456");
    expect(sanitizeOtp("1234567")).toBe("123456");
    expect(sanitizeOtp("")).toBe("");
    expect(sanitizeOtp("abc")).toBe("");
  });
});

describe("OtpInput", () => {
  it("输入时净化非数字字符", async () => {
    const user = userEvent.setup();
    render(<Harness />);

    await user.type(otpBox(), "12ab");

    expect(otpBox().value).toBe("12");
  });

  it("超过 6 位的输入被截断", async () => {
    const user = userEvent.setup();
    render(<Harness />);

    await user.type(otpBox(), "12345678");

    expect(otpBox().value).toBe("123456");
  });

  it("满 6 位时触发 onComplete，未满不触发", async () => {
    const onComplete = vi.fn();
    const user = userEvent.setup();
    render(<Harness onComplete={onComplete} />);

    await user.type(otpBox(), "12345");
    expect(onComplete).not.toHaveBeenCalled();

    await user.type(otpBox(), "6");
    expect(onComplete).toHaveBeenCalledTimes(1);
    expect(onComplete).toHaveBeenCalledWith("123456");
  });

  it("粘贴含空格的口令被净化为纯数字（粘贴友好）", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    const box = otpBox();
    box.focus();

    await user.paste("123 456");

    expect(box.value).toBe("123456");
  });
});
