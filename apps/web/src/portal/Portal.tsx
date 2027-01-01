import { useCallback, useEffect, useState } from "react";
import { Link, Route, Routes, useLocation, useNavigate, useSearchParams } from "react-router-dom";
import {
  ActionIcon,
  Anchor,
  Badge,
  Button,
  Divider,
  Drawer,
  Group,
  Kbd,
  Modal,
  Text,
  ThemeIcon,
  Tooltip,
} from "@mantine/core";
import { useHotkeys, useMediaQuery } from "@mantine/hooks";
import {
  IconBook2,
  IconCube,
  IconFolders,
  IconPackages,
  IconSearch,
  IconStack2,
} from "@tabler/icons-react";
import { listPublicRepositories } from "../api/endpoints";
import { request } from "../api/client";
import type { PublicRepositoryList } from "../api/types";
import { useLanguage } from "../i18n/useLanguage";
import { nextLanguage, languageLabel } from "../i18n/language";
import { type Item, type Tool, type Artifact, packageLink } from "./model";
import { PublicContext, useLabels, useLoad, type FileRef } from "./context";
import { FilePanel, State } from "./Common";
import { IndexPage, PackagePage } from "./IndexPage";
import { Basket, Guide, Quick } from "./Panels";
import DirectoryPage from "./DirectoryPage";
import "./portal.css";

function SearchRoute() {
  const [p] = useSearchParams();
  return p.has("package") ? (
    <PackagePage key={p.get("repo") + ":" + p.get("package")} />
  ) : (
    <IndexPage />
  );
}
function Site({ list }: { list: PublicRepositoryList }) {
  const [kit, setKit] = useState<Item[]>([]),
    [prefs, setPrefs] = useState<Record<string, Tool>>({ maven: "Maven", npm: "npm" });
  const [layer, setLayer] = useState(""),
    [file, showFile] = useState<FileRef>();
  const { language, setLanguage } = useLanguage(),
    t = useLabels(),
    nav = useNavigate(),
    location = useLocation();
  const small = useMediaQuery("(max-width: 800px)", false, { getInitialValueInEffect: false });
  const browsing = /^\/(?:p|repositories)(?:\/|$)/.test(location.pathname);
  const chooseTool = (tool: Tool) =>
    setPrefs((prev) => ({
      ...prev,
      [["npm", "pnpm", "yarn"].includes(tool) ? "npm" : "maven"]: tool,
    }));
  const tool = (a: Artifact) => prefs[a.kind] ?? "Maven";
  const close = () => setLayer("");
  const quick = () => {
    if (layer === "quick") close();
    else if (!document.querySelector('[role="dialog"]')) setLayer("quick");
  };
  useHotkeys([["mod+k", quick]], []);
  useHotkeys([
    [
      "/",
      () => {
        if (document.querySelector('[role="dialog"]')) return;
        const field = document.querySelector<HTMLInputElement>("[data-search-field]");
        if (field) {
          field.focus();
          field.select();
        } else quick();
      },
    ],
  ]);
  const details = (a: Artifact, v: string) => {
    const index = !browsing && !new URLSearchParams(location.search).has("package");
    void nav(packageLink(a, v), { state: { index } });
    window.scrollTo(0, 0);
  };
  useEffect(() => {
    close();
    showFile(undefined);
  }, [location.key]);
  useEffect(() => {
    document.title = t(browsing ? "browse" : "home") + " · JianArtifact";
  }, [browsing, t]);
  // 页面切换时不继承管理端缓存。清单只存在当前门户实例，匿名授权集合变化后卸载。
  return (
    <PublicContext.Provider
      value={{
        repos: list.items,
        pinned: list.pinnedNames ?? [],
        kit,
        setKit,
        tool,
        chooseTool,
        small,
        showFile,
        details,
      }}
    >
      <div className={"portal app " + (browsing ? "tree" : "index")}>
        <header className="globalBar">
          <div className="wrap globalHead">
            <Anchor component={Link} to="/" className="brand" underline="never">
              <ThemeIcon size={33} radius="md" color="blue.7">
                <IconCube size={23} />
              </ThemeIcon>
              <span>JianArtifact</span>
            </Anchor>
            <Group component="nav" gap={22} className="navtabs">
              <Link
                className={"navBtn " + (!browsing ? "selected" : "")}
                aria-current={!browsing ? "page" : undefined}
                to="/"
              >
                <IconPackages size={17} />
                {t("home")}
              </Link>
              <Link
                className={"navBtn " + (browsing ? "selected" : "")}
                aria-current={browsing ? "page" : undefined}
                to="/repositories"
              >
                <IconFolders size={17} />
                {t("browse")}
              </Link>
            </Group>
            <Group wrap="nowrap" className="topTools" gap={small ? 4 : 12}>
              {small ? (
                <ActionIcon
                  size="lg"
                  variant="subtle"
                  color="gray"
                  aria-label={t("quick")}
                  onClick={quick}
                >
                  <IconSearch size={20} />
                </ActionIcon>
              ) : (
                <Button
                  aria-label={t("quick")}
                  onClick={quick}
                  variant="default"
                  className="cmdKey"
                  leftSection={<IconSearch size={17} />}
                  rightSection={
                    <Kbd size="xs">{/Mac/.test(navigator.platform) ? "⌘ K" : "Ctrl K"}</Kbd>
                  }
                >
                  {t("quick")}
                </Button>
              )}
              <Tooltip label={t("guide")}>
                <ActionIcon
                  variant="subtle"
                  size="lg"
                  color="gray"
                  aria-label={t("guide")}
                  onClick={() => setLayer("guide")}
                >
                  <IconBook2 size={20} />
                </ActionIcon>
              </Tooltip>
              <Divider orientation="vertical" h={22} my="auto" className="sep" />
              <Button
                aria-label={t("kit")}
                data-listcount={kit.length}
                onClick={() => setLayer("kit")}
                size={small ? "xs" : "sm"}
                variant="light"
                leftSection={<IconStack2 size={17} />}
                rightSection={
                  kit.length ? (
                    <Badge size="sm" circle>
                      {kit.length}
                    </Badge>
                  ) : null
                }
              >
                {small ? t("list") : t("kit")}
              </Button>
            </Group>
          </div>
        </header>
        <main>
          <Routes>
            <Route path="/" element={<IndexPage />} />
            <Route path="/search" element={<SearchRoute />} />
            <Route path="/repositories" element={<DirectoryPage />} />
            <Route path="/repositories/:name" element={<DirectoryPage />} />
            <Route path="/p/:name" element={<DirectoryPage />} />
            <Route path="*" element={<State empty={t("missing")} />} />
          </Routes>
        </main>
        <footer className="wrap">
          <Text size="xs">{t("publicOnly")}</Text>
          <Group>
            <Button
              size="compact-xs"
              variant="subtle"
              color="gray"
              onClick={() => setLanguage(nextLanguage(language))}
            >
              {languageLabel(nextLanguage(language))}
            </Button>
            <Anchor size="xs" c="dimmed" href="/admin">
              {t("console")}
            </Anchor>
          </Group>
        </footer>
      </div>
      <Modal
        classNames={{ content: "quickModal" }}
        aria-label={t("quick")}
        opened={layer === "quick"}
        onClose={close}
        centered
        withCloseButton={false}
        size={780}
        padding={0}
        overlayProps={{ backgroundOpacity: 0.45, blur: 3 }}
      >
        {layer === "quick" && <Quick close={close} />}
      </Modal>
      <Drawer
        opened={layer === "kit" || layer === "guide"}
        onClose={close}
        title={t(layer === "guide" ? "guide" : "kit")}
        position="right"
        size="lg"
        padding={small ? "md" : "xl"}
      >
        {layer === "kit" ? <Basket close={close} /> : layer === "guide" ? <Guide /> : null}
      </Drawer>
      {file && <FilePanel item={file} close={() => showFile(undefined)} />}
    </PublicContext.Provider>
  );
}

export default function Portal() {
  const t = useLabels();
  const load = useCallback(async (signal: AbortSignal) => {
    const info = await request<{ bootstrapAllowed: boolean }>("/status", {
      anonymous: true,
      signal,
    });
    if (signal.aborted) return null;
    if (info.bootstrapAllowed) {
      window.location.replace("/admin/setup");
      return null;
    }
    const list = await listPublicRepositories(signal);
    const pins = list.pinnedNames ?? [];
    return {
      ...list,
      items: list.items.slice().sort((a, b) => {
        const left = pins.indexOf(a.name),
          right = pins.indexOf(b.name);
        return (left < 0 ? pins.length : left) - (right < 0 ? pins.length : right);
      }),
    };
  }, []);
  const { data, error, retry } = useLoad(load);

  useEffect(() => {
    if (!data) return;
    const signature = (items: PublicRepositoryList) =>
      JSON.stringify(
        items.items.map((r) => [r.id, r.name, r.format]).sort(([a], [b]) => Number(a) - Number(b)),
      );
    const identity = signature(data);
    const c = new AbortController();
    const refresh = () => {
      if (document.visibilityState !== "visible") return;
      void listPublicRepositories(c.signal).then(
        (latest) => {
          if (!c.signal.aborted && signature(latest) !== identity) retry();
        },
        () => {
          if (!c.signal.aborted) retry();
        },
      );
    };
    window.addEventListener("pageshow", refresh);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      c.abort();
      window.removeEventListener("pageshow", refresh);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [data, retry]);
  if (!data) return <State error={error} retry={retry} />;
  if (!data.items.length) return <StackEmpty label={t("emptySite")} link={t("access")} />;
  return <Site list={data} />;
}
function StackEmpty({ label, link }: { label: string; link: string }) {
  return (
    <Group justify="center" mt="xl">
      <Text>{label}</Text>
      <Anchor href="/admin">{link}</Anchor>
    </Group>
  );
}
