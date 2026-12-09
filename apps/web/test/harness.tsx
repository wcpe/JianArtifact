// 测试渲染夹具：在共享 Provider（Mantine 主题 / i18n / 路由 / 鉴权）下挂载被测组件。
import { AppProvider } from "@jianartifact/ui";
import { ModalsProvider } from "@mantine/modals";
import { Notifications } from "@mantine/notifications";
import { render } from "@testing-library/react";
import type { ReactElement, ReactNode } from "react";
import { MemoryRouter } from "react-router-dom";

import { AuthProvider } from "../src/auth/AuthContext";
import { LoginModalProvider } from "../src/auth/LoginModal";
import { StepUpModalProvider } from "../src/auth/StepUpModal";
import { setToken } from "../src/api/client";
import type { User } from "../src/api/types";
import "../src/i18n";

interface RenderOptions {
  /** 初始路由。 */
  route?: string;
  /** 预置会话令牌以通过受保护端点鉴权。 */
  authenticated?: boolean;
  /** 自定义登录用户快照（默认管理员）；仅 authenticated=true 时生效。 */
  user?: User;
  /** 自定义会话令牌，用于校验不同角色的真实 Mock 鉴权路径。 */
  token?: string;
}

function Providers({ children, route }: { children: ReactNode; route: string }) {
  return (
    <AppProvider>
      <Notifications position="top-right" />
      <ModalsProvider>
        <AuthProvider>
          <LoginModalProvider>
            <MemoryRouter
              initialEntries={[route]}
              // 与 App.tsx 保持一致：关闭 startTransition，让懒加载切换立即回退到骨架
              // （开启时 React 会保留旧页面内容，测试里也会掩盖"切换无反馈"这类问题）。
              //
              // react-router v7 起 `future` 开关已并入正式行为：`v7_startTransition` 移除、
              // `v7_relativeSplatPath` 成为默认，等价配置为 `useTransitions`。此处必须同步
              // 迁移——否则该 prop 被 v7 静默忽略，夹具会退回 startTransition 默认开启，
              // 与 App.tsx 脱节，并让依赖懒加载的用例在负载下超时（`test/` 不在 tsc 范围内，
              // 这类失效不会被类型检查拦住）。
              useTransitions={false}
            >
              {/* 与 App.tsx 一致：升舱模态 Provider 挂在路由内（其引导跳转依赖 useNavigate），
                  UsersPage 等页面经的 withStepUp 接线依赖它在树上。 */}
              <StepUpModalProvider>{children}</StepUpModalProvider>
            </MemoryRouter>
          </LoginModalProvider>
        </AuthProvider>
      </ModalsProvider>
    </AppProvider>
  );
}

/** 与 devmock 种子一致的用户快照；AuthContext 从 localStorage 恢复会话。 */
const MOCK_USER = {
  id: 1,
  username: "admin",
  role: "admin",
  status: "active",
  createdAt: "2026-01-01T00:00:00Z",
};

/** 在完整 Provider 链下渲染组件；authenticated=true 时预置令牌与用户快照。 */
export function renderWithProviders(ui: ReactElement, options: RenderOptions = {}) {
  const { route = "/", authenticated = false, user, token } = options;
  if (authenticated) {
    setToken(token ?? "mock.jwt.token");
    localStorage.setItem("jianartifact.user", JSON.stringify(user ?? MOCK_USER));
  } else {
    setToken(null);
    localStorage.removeItem("jianartifact.user");
  }
  return render(<Providers route={route}>{ui}</Providers>);
}
