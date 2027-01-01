// 两套路由在文档入口处分流。后台的绝对 Link / navigate 统一由 BrowserRouter 补上 basename。
export const isAdminPath = (path: string) => /^\/admin(?:\/|$)/.test(path);
export function legacyAdminPath(path: string) {
  if (
    /^\/(?:setup|login|licenses|settings|audit-logs|host-monitoring|security|dashboard|users|user-groups|tokens|account|migrations|maintenance)(?:\/|$)/.test(
      path,
    ) ||
    /^\/repositories\/[^/]+\/acl\/?$/.test(path)
  )
    return "/admin" + path;
  return null;
}
export function resolveEntry() {
  const { pathname, search, hash } = window.location;
  const legacy = legacyAdminPath(pathname);
  if (legacy) window.history.replaceState(window.history.state, "", legacy + search + hash);
  return isAdminPath(window.location.pathname);
}
