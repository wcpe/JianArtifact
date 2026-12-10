// 共享恢复码展示步：逐行展示、复制全部按钮、确认回调。
// copyToClipboard 走模块替身，避免依赖 jsdom 不实现的 Clipboard API / execCommand。
import { MantineProvider } from "@mantine/core";
import { render, screen, waitFor } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import "../../i18n";
import { copyToClipboard } from "../../lib/clipboard";
import { RecoveryCodesStep } from "./RecoveryCodesStep";

vi.mock("../../lib/clipboard", () => ({
  copyToClipboard: vi.fn(() => Promise.resolve(true)),
}));

const CODES = ["rc-1a2b3c4d", "rc-5e6f7a8b", "rc-9c0d1e2f"];

function renderStep(props: Partial<Parameters<typeof RecoveryCodesStep>[0]> = {}) {
  return render(
    <MantineProvider>
      <RecoveryCodesStep codes={CODES} onDone={vi.fn()} {...props} />
    </MantineProvider>,
  );
}

describe("RecoveryCodesStep", () => {
  beforeEach(() => {
    vi.mocked(copyToClipboard).mockClear();
  });

  it("逐行展示恢复码并渲染醒目警示", () => {
    renderStep();

    // 恢复码逐行拼接在一个代码块内：逐枚断言命中同一块文本（子串匹配）。
    for (const code of CODES) {
      expect(screen.getByText(code, { exact: false })).toBeInTheDocument();
    }
    expect(screen.getByRole("alert")).toHaveTextContent("仅展示一次");
  });

  it("提供复制全部按钮，点击后写入全部恢复码并提示已复制", async () => {
    const user = userEvent.setup();
    renderStep();

    const copyButton = screen.getByRole("button", { name: "复制全部恢复码" });
    expect(copyButton).toBeInTheDocument();

    await user.click(copyButton);

    expect(copyToClipboard).toHaveBeenCalledTimes(1);
    expect(copyToClipboard).toHaveBeenCalledWith(CODES.join("\n"));
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "复制全部恢复码" })).toHaveTextContent(
        "恢复码已复制",
      );
    });
  });

  it("点击确认按钮触发 onDone，doneLabel 可覆盖默认文案", async () => {
    const onDone = vi.fn();
    const user = userEvent.setup();
    renderStep({ onDone });

    await user.click(screen.getByRole("button", { name: "我已保存" }));
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it("自定义 doneLabel 覆盖默认确认文案", () => {
    renderStep({ doneLabel: "已保存，重新登录" });

    expect(screen.getByRole("button", { name: "已保存，重新登录" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "我已保存" })).toBeNull();
  });
});
