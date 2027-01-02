// /admin 子应用由 Admin 统一要求登录，内部路径相对于 BrowserRouter 的 basename。
// 页面组件全部 React.lazy 按路由分割 chunk；AppLayout 保持静态，
// 页内懒加载挂到 AppLayout 内的 Suspense（布局不闪），/setup 等布局外路由由此处兜底。
import { Navigate, Route, Routes, useLocation, useNavigate, useParams } from "react-router-dom";
import { Suspense, lazy, useEffect } from "react";
import { ForbiddenState } from "@jianartifact/ui";

import { AppLayout } from "./AppLayout";
import { RouteFallback } from "../components/RouteFallback";
import { useAuth } from "../auth/AuthContext";
import { useIsAdmin } from "../auth/useIsAdmin";
import { useLoginModal } from "../auth/LoginModal";
import type { ReactNode } from "react";

const AclPage = lazy(() => import("../pages/AclPage").then((m) => ({ default: m.AclPage })));
const DashboardPage = lazy(() =>
  import("../pages/DashboardPage").then((m) => ({ default: m.DashboardPage })),
);
const HostMonitoringPage = lazy(() =>
  import("../pages/HostMonitoringPage").then((m) => ({ default: m.HostMonitoringPage })),
);
const LicensesPage = lazy(() =>
  import("../pages/LicensesPage").then((m) => ({ default: m.LicensesPage })),
);
const AuditLogPage = lazy(() =>
  import("../pages/AuditLogPage").then((m) => ({ default: m.AuditLogPage })),
);
const SecurityPage = lazy(() =>
  import("../pages/SecurityPage").then((m) => ({ default: m.SecurityPage })),
);
const SecurityCaseDetailPage = lazy(() =>
  import("../pages/SecurityCaseDetailPage").then((m) => ({ default: m.SecurityCaseDetailPage })),
);
const MigrationDetailPage = lazy(() =>
  import("../pages/MigrationDetailPage").then((m) => ({ default: m.MigrationDetailPage })),
);
const MigrationsPage = lazy(() =>
  import("../pages/MigrationsPage").then((m) => ({ default: m.MigrationsPage })),
);
const MaintenancePage = lazy(() =>
  import("../pages/MaintenancePage").then((m) => ({ default: m.MaintenancePage })),
);
const TaskCenterPage = lazy(() =>
  import("../pages/TaskCenterPage").then((m) => ({ default: m.TaskCenterPage })),
);
const MigrationWizardPage = lazy(() =>
  import("../pages/MigrationWizardPage").then((m) => ({ default: m.MigrationWizardPage })),
);
const RepositoriesPage = lazy(() =>
  import("../pages/RepositoriesPage").then((m) => ({ default: m.RepositoriesPage })),
);
const RepositoryDetailPage = lazy(() =>
  import("../pages/RepositoryDetailPage").then((m) => ({ default: m.RepositoryDetailPage })),
);
const SearchPage = lazy(() =>
  import("../pages/SearchPage").then((m) => ({ default: m.SearchPage })),
);
const SettingsPage = lazy(() =>
  import("../pages/SettingsPage").then((m) => ({ default: m.SettingsPage })),
);
const SetupPage = lazy(() => import("../pages/SetupPage").then((m) => ({ default: m.SetupPage })));
const TokensPage = lazy(() =>
  import("../pages/TokensPage").then((m) => ({ default: m.TokensPage })),
);
const AccountSecurityPage = lazy(() =>
  import("../pages/AccountSecurityPage").then((m) => ({ default: m.AccountSecurityPage })),
);
const UsersPage = lazy(() => import("../pages/UsersPage").then((m) => ({ default: m.UsersPage })));
const UserGroupsPage = lazy(() =>
  import("../pages/UserGroupsPage").then((m) => ({ default: m.UserGroupsPage })),
);

/** 鉴权守卫：未登录弹登录模态框（不整页跳转），取消则回落仓库列表。 */
function RequireAuth({ children }: { children: ReactNode }) {
  const { isAuthenticated } = useAuth();
  const { openLogin } = useLoginModal();
  const navigate = useNavigate();

  useEffect(() => {
    if (!isAuthenticated) {
      openLogin({ onCancel: () => navigate("/repositories", { replace: true }) });
    }
  }, [isAuthenticated, openLogin, navigate]);

  if (!isAuthenticated) {
    return null;
  }
  return <>{children}</>;
}

/** 管理观测页面即使被普通用户直链访问，也必须保持管理权限边界。 */
function RequireAdmin({ children }: { children: ReactNode }) {
  // 走集中权限工具：角色口径只有一处，不在守卫里另写一遍。
  const isAdmin = useIsAdmin();

  if (!isAdmin) {
    return <ForbiddenState />;
  }
  return <>{children}</>;
}

/** catch-all 与 / 统一落仓库列表（：不分登录态）。 */
function CatchAllRedirect() {
  return <Navigate to="/repositories" replace />;
}

export function AppRoutes() {
  return (
    // 布局外路由（/setup 等）的懒加载兜底；布局内路由由 AppLayout 的 Suspense 承接
    <Suspense fallback={<RouteFallback />}>
      <Routes>
        <Route path="/setup" element={<SetupPage />} />
        {/* 整页登录已删除，/login 兼容重定向到仓库列表 */}
        <Route path="/login" element={<Navigate to="/repositories" replace />} />
        {/* /p/:name 公开链接别名：重定向到内嵌布局的仓库详情页 */}
        <Route path="/p/:name" element={<PublicRedirect />} />
        {/* 后台业务页面共用原布局 */}
        <Route element={<AppLayout />}>
          {/* 已登录用户的仓库和搜索页面 */}
          <Route path="/repositories" element={<RepositoriesPage />} />
          <Route path="/repositories/:name" element={<RepositoryDetailPage />} />
          <Route path="/search" element={<SearchPage />} />
          {/* 受保护路由 */}
          {/* 开源协议页仅管理员可见，路由权限与侧栏入口保持一致。 */}
          <Route
            path="/licenses"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <LicensesPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          {/* 设置页仅管理员可见，路由权限与侧栏入口保持一致。 */}
          <Route
            path="/settings"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <SettingsPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          {/* 审计日志页（入口仅管理员可见；RequireAuth 兜底） */}
          <Route
            path="/audit-logs"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <AuditLogPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          {/* 安全治理 风险调查页（仅管理员） */}
          <Route
            path="/security"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <SecurityPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/security/cases/:caseId"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <SecurityCaseDetailPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/host-monitoring"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <HostMonitoringPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/tasks"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <TaskCenterPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/dashboard"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <DashboardPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/users"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <UsersPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/user-groups"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <UserGroupsPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/tokens"
            element={
              <RequireAuth>
                <TokensPage />
              </RequireAuth>
            }
          />
          {/* 账号安全页：普通用户同样需要登记自己的因子，只 RequireAuth 不加管理员门槛（参照 /tokens）。 */}
          <Route
            path="/account"
            element={
              <RequireAuth>
                <AccountSecurityPage />
              </RequireAuth>
            }
          />
          <Route
            path="/repositories/:name/acl"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <AclPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/migrations"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <MigrationsPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          {/* 维护与清理（仅管理员）：体检 / 清理任务 / 回收站 / 维护作业 */}
          <Route
            path="/maintenance"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <MaintenancePage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/migrations/new"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <MigrationWizardPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
          <Route
            path="/migrations/:id"
            element={
              <RequireAuth>
                <RequireAdmin>
                  <MigrationDetailPage />
                </RequireAdmin>
              </RequireAuth>
            }
          />
        </Route>
        <Route path="*" element={<CatchAllRedirect />} />
      </Routes>
    </Suspense>
  );
}

/** /p/:name 别名重定向：将旧的公开链接导向内嵌布局的仓库详情页。 */
export function publicRepositoryRedirectPath(name: string, search: string): string {
  return `/repositories/${encodeURIComponent(name)}${search}`;
}

function PublicRedirect() {
  const { name = "" } = useParams();
  const location = useLocation();
  return <Navigate to={publicRepositoryRedirectPath(name, location.search)} replace />;
}
