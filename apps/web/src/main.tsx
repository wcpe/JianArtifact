// 入口：加载 Mantine 样式与 i18n，开发态启动 MSW 后再挂载应用。
import "@mantine/core/styles.css";
import "@mantine/dates/styles.css";
import "@mantine/charts/styles.css";
import "@mantine/notifications/styles.css";
import "./global.css";

import { StrictMode } from "react";
import { createRoot } from "react-dom/client";

import { parseDependency } from "./portal/model";
import { App } from "./App";
import { resolveEntry } from "./app/entry";
import "./i18n";
import { enableMocking } from "./mocks/enableMocking";

const container = document.getElementById("root");
if (!container) {
  throw new Error("未找到 #root 挂载点");
}

const admin = resolveEntry();
void enableMocking().then(() => {
  const input = document.querySelector<HTMLInputElement>("#initial-query");
  if (input && !admin && location.pathname === "/" && !location.search) {
    const query = input.dataset.dependency
      ? parseDependency(input.dataset.dependency)?.q
      : input.value;
    if (query) {
      history.replaceState(history.state, "", "/?" + new URLSearchParams({ q: query }));
    }
    if (document.activeElement === input) container.dataset.restoreSearch = "true";
  }
  createRoot(container).render(
    <StrictMode>
      <App admin={admin} />
    </StrictMode>,
  );
});
