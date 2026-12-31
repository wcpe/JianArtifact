// 通知（toast）的拖拽消失手势在指针拖动超过阈值后会把 body 设为 user-select: none，
// 导致通知文案无法拖选复制。这里锁住全局通知容器的配置关闭该手势，防止回归。
import { describe, expect, it } from "vitest";

import { NOTIFICATIONS_PROPS } from "./feedback";

describe("通知容器配置", () => {
  it("关闭拖拽消失手势（allowDragDismiss=false），保证 toast 文案可拖选复制", () => {
    expect(NOTIFICATIONS_PROPS.allowDragDismiss).toBe(false);
  });

  it("保持右上角展示位置不变", () => {
    expect(NOTIFICATIONS_PROPS.position).toBe("top-right");
  });
});
