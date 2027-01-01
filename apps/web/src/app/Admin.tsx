import { useEffect, useState } from "react";
import { useLocation, Navigate } from "react-router-dom";
import { Anchor, Button, Center, Stack } from "@mantine/core";
import { useTranslation } from "react-i18next";
import { useAuth } from "../auth/AuthContext";
import { useLoginModal } from "../auth/LoginModal";
import { getStatus } from "../api/endpoints";
import { RouteFallback } from "../components/RouteFallback";
import { AppRoutes } from "./router";

// 后台入口独立守卫，未登录时不挂载旧布局，也不发起管理页面的数据请求。
export default function Admin() {
  const { pathname } = useLocation();
  const { isAuthenticated } = useAuth();
  const { openLogin } = useLoginModal();
  const { t } = useTranslation();
  const [bootstrap, setBootstrap] = useState<boolean>();
  const setup = pathname === "/setup";
  useEffect(() => {
    document.title = "JianArtifact · " + t("portal.console");
    if (isAuthenticated || setup) return;
    let obsolete = false;
    void getStatus()
      .then((info) => {
        if (!obsolete) setBootstrap(info.bootstrapAllowed);
      })
      .catch(() => {
        if (!obsolete) setBootstrap(false);
      });
    return () => {
      obsolete = true;
    };
  }, [setup, isAuthenticated, t]);
  useEffect(() => {
    if (bootstrap === false && !isAuthenticated && !setup)
      openLogin({ onCancel: () => window.location.replace("/") });
  }, [bootstrap, isAuthenticated, setup, openLogin]);
  if (setup || isAuthenticated) return <AppRoutes />;
  if (bootstrap === undefined) return <RouteFallback />;
  if (bootstrap) return <Navigate replace to="/setup" />;
  return (
    <Center mih="100dvh">
      <Stack align="center">
        <Button onClick={() => openLogin()}>{t("auth.login")}</Button>
        <Anchor href="/">{t("portal.home")}</Anchor>
      </Stack>
    </Center>
  );
}
