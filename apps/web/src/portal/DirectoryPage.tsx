import { useEffect, useMemo, useState } from "react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import {
  Anchor,
  Accordion,
  Pagination,
  Breadcrumbs,
  Button,
  Code,
  Drawer,
  Group,
  NavLink,
  Paper,
  Stack,
  Table,
  Text,
  Title,
  Tree,
  useTree,
  type TreeNodeData,
} from "@mantine/core";
import { useDisclosure } from "@mantine/hooks";
import {
  IconDatabase,
  IconFolders,
  IconFolder,
  IconFolderOpen,
  IconChevronDown,
  IconChevronRight,
  IconFile,
  IconStarFilled,
} from "@tabler/icons-react";
import { getRepositoryTree, type TreeEntry } from "../api/endpoints";
import { formatBytes } from "../lib/format";
import { parseMavenGav } from "../lib/coordinates";
import { usePortal, useLabels, useDirectory, useResults } from "./context";
import { assetUrl, browseLink, repoUrl, safePath } from "./model";
import { Entry } from "./IndexPage";
import { Waiting } from "./QueryBox";
import { type Repository } from "../api/types";
import { CodeBox, Address, Copy, Download, SearchField, State } from "./Common";

const dirLink = (name: string, path: string) =>
  browseLink(name) + "?prefix=" + encodeURIComponent(path);
const base = (path: string) => path.split("/").at(-1)!;
const full = (r: string, path: string) => r + "/" + path;
function treeData(value: string, label: string, children: Map<string, string[]>): TreeNodeData {
  const dirs = children.get(value);
  return {
    label,
    value,
    hasChildren: !dirs || dirs.length > 0,
    children: dirs?.map((path) =>
      treeData(value.split("/")[0]! + "/" + path, base(path), children),
    ),
  };
}
function coordinateLink(fmt: string, path: string, repo: string) {
  if (fmt === "maven") {
    const gav = parseMavenGav(path);
    if (!gav || !base(path).startsWith(gav.artifactId + "-")) return null;
    return (
      "/search?" +
      new URLSearchParams({
        repo,
        package: gav.groupId + ":" + gav.artifactId,
        v: gav.version,
        kind: fmt,
      })
    );
  }
  if (fmt === "npm" && path.includes("/-/") && path.endsWith(".tgz")) {
    const pkg = path.split("/-/")[0]!;
    if (!base(path).startsWith(base(pkg) + "-")) return null;
    const v = base(path).slice(base(pkg).length + 1, -4);
    return "/search?" + new URLSearchParams({ repo, package: pkg, v, kind: fmt });
  }
  return null;
}
export default function DirectoryPage() {
  const { repos, small, showFile, pinned } = usePortal(),
    t = useLabels();
  const navigate = useNavigate(),
    [params] = useSearchParams();
  const { name: requested = "" } = useParams();
  const repo =
    repos.find((r) => r.name === requested) ?? repos.find((r) => r.aliases?.includes(requested));
  const name = repo?.name ?? requested;
  const highlight = params.get("highlight") ?? "";
  const path = highlight
    ? highlight.slice(0, Math.max(0, highlight.lastIndexOf("/")))
    : (params.get("prefix") ?? "").replace(/\/+$/, "");
  const valid = !!repo && (!path || safePath(path)) && (!highlight || safePath(highlight));
  const [keyword, setKeyword] = useState(""),
    [opened, { open, close }] = useDisclosure(false);
  const packageView =
    !!repo && ["maven", "npm"].includes(repo.format) && !params.has("prefix") && !highlight;
  const result = useDirectory(name, path ? path + "/" : "", valid && !packageView);
  const [dirs, setDirs] = useState<Map<string, string[]>>(new Map());
  const put = (key: string, entry: TreeEntry) =>
    setDirs((old) => {
      const prefix = key.slice(key.indexOf("/") + 1);
      // 仅接纳当前目录的直接子项。检索前缀不能让其他层级进入本节点。
      const children = entry.directories
        .map((p) => p.replace(/\/+$/, ""))
        .filter((child) => safePath(child) && child === (prefix ? prefix + "/" : "") + base(child));
      return new Map(old).set(key, children);
    });
  const key = full(name, path);
  const selected = useMemo(() => (valid ? [key] : []), [key, valid]);
  const navigateFolder = (s: string) => {
    const [r, ...tail] = s.split("/");
    if (r) {
      void navigate(dirLink(r, tail.join("/")));
      close();
    }
  };
  const tree = useTree({
    selectedState: selected,
    onSelectedStateChange: (values) => {
      if (values.length) navigateFolder(values[0]!);
    },
    onLoadChildren: async (value) => {
      const [r, ...tail] = value.split("/");
      if (!r || !repos.some((item) => item.name === r)) return;
      const node = await getRepositoryTree(r, tail.length ? tail.join("/") + "/" : "", {
        anonymous: true,
      });
      put(value, node);
    },
  });
  useEffect(() => {
    setKeyword("");
  }, [key]);
  useEffect(() => {
    if (result.data) put(key, result.data);
  }, [key, result.data]);
  // 直达深层文件时，沿路径恢复祖先节点，只按需获取用户打开的分支。
  useEffect(() => {
    if (!valid || packageView) return;
    const controller = new AbortController();
    const parents = path.split("/").filter(Boolean);
    const keys = Array.from({ length: parents.length + 1 }, (_, i) =>
      full(name, parents.slice(0, i).join("/")),
    );
    tree.setExpandedState({
      ...tree.expandedState,
      ...Object.fromEntries(keys.map((k) => [k, true])),
    });
    // 祖先按顺序恢复，不为一个深链同时发出大量请求。当前目录独立加载。
    async function restore() {
      for (const ancestor of keys.slice(0, -1)) {
        if (controller.signal.aborted) return;
        const prefix = ancestor.slice(name.length + 1);
        try {
          const result = await getRepositoryTree(name, prefix ? prefix + "/" : "", {
            anonymous: true,
            signal: controller.signal,
          });
          if (!controller.signal.aborted) put(ancestor, result);
        } catch {
          // 祖先不可用时仍可通过面包屑访问当前目录。
          return;
        }
      }
    }
    void restore();
    return () => controller.abort();
  }, [name, path, valid, packageView]);
  const nodes = useMemo(
    () => repos.map((r) => treeData(full(r.name, ""), r.name, dirs)),
    [repos, dirs],
  );
  const panel = (
    <Stack gap="sm">
      <Text fw={650}>{t("contents")}</Text>
      <Tree
        data={nodes}
        tree={tree}
        selectOnClick
        allowRangeSelection={false}
        withLines
        levelOffset={16}
        renderNode={({ node, expanded, hasChildren, elementProps, isRoot, isLoading }) => (
          <Group {...elementProps} wrap="nowrap" gap={6}>
            {hasChildren ? (
              expanded ? (
                <IconChevronDown size={14} />
              ) : (
                <IconChevronRight size={14} />
              )
            ) : (
              <span style={{ width: 14 }} />
            )}
            {isRoot ? (
              <IconDatabase size={16} />
            ) : expanded ? (
              <IconFolderOpen size={17} />
            ) : (
              <IconFolder size={17} />
            )}
            <Text size="sm" truncate title={String(node.label)} fw={isRoot ? 600 : 450}>
              {node.label}
              {isLoading ? " …" : ""}
            </Text>
            {isRoot && pinned.includes(String(node.label)) && (
              <IconStarFilled size={12} color="#d89012" />
            )}
          </Group>
        )}
      />
    </Stack>
  );
  const crumbs = path.split("/").filter(Boolean);
  const matches = (s: string) => base(s).toLowerCase().includes(keyword.trim().toLowerCase());
  const folders = result.data?.directories.map((d) => d.replace(/\/+$/, "")).filter(matches) ?? [];
  const files = result.data?.files.filter((f) => safePath(f.path) && matches(f.path)) ?? [];
  const match = files.find((f) => f.path === highlight);
  useEffect(() => {
    if (match)
      document.querySelector('[data-highlight="true"]')?.scrollIntoView?.({ block: "center" });
  }, [match]);
  const packageRoute =
    repo &&
    (match
      ? coordinateLink(repo.format, match.path, name)
      : repo.format === "maven"
        ? files.map((f) => coordinateLink(repo.format, f.path, name)).find(Boolean)
        : null);
  return (
    <div className="wrap directory">
      <aside>{!small && panel}</aside>
      <section className="min0 folderMain">
        <Group mb="md" wrap="nowrap">
          {small && (
            <Button
              variant="default"
              onClick={open}
              size="sm"
              leftSection={<IconFolders size={16} />}
            >
              {t("contents")}
            </Button>
          )}
          {!packageView ? (
            <SearchField folder value={keyword} onChange={setKeyword} />
          ) : (
            <Title order={3} className="wraptext">
              {name}
            </Title>
          )}
        </Group>
        <Breadcrumbs className="paths" separator={<IconChevronRight size={14} />}>
          <Anchor component={Link} size="sm" to="/repositories">
            {t("allRepos")}
          </Anchor>
          {repo && (
            <Anchor component={Link} size="sm" to={browseLink(name)}>
              {name}
            </Anchor>
          )}
          {repo &&
            crumbs.map((s, i) => (
              <Anchor
                size="sm"
                component={Link}
                key={i}
                to={dirLink(name, crumbs.slice(0, i + 1).join("/"))}
              >
                {s}
              </Anchor>
            ))}
        </Breadcrumbs>
        {repo && valid && (
          <RepoIntro repo={repo} path={highlight || path} query={keyword} packages={packageView} />
        )}
        {!name ? (
          <Stack mt="xl" gap="xs">
            <Title order={3}>{t("contents")}</Title>
            {repos
              .filter((r) => matches(r.name))
              .map((r) => (
                <NavLink
                  key={r.name}
                  component={Link}
                  to={browseLink(r.name)}
                  label={r.name}
                  description={[r.format, r.type, r.description].filter(Boolean).join(" · ")}
                  leftSection={<IconDatabase size={18} />}
                  rightSection={
                    pinned.includes(r.name) ? (
                      <IconStarFilled size={15} color="#d89012" />
                    ) : (
                      <IconChevronRight size={16} />
                    )
                  }
                />
              ))}
            {!repos.some((r) => matches(r.name)) && <State empty={t("empty")} />}
          </Stack>
        ) : !valid || !repo ? (
          <State empty={t("missing")} />
        ) : packageView ? (
          <RepoPackages key={repo.id} repo={repo} />
        ) : !result.data ? (
          <State error={result.error} retry={result.retry} />
        ) : (
          <Stack mt="lg">
            <Group justify="space-between">
              <Title order={3} className="wraptext">
                {path ? base(path) : repo.name}
              </Title>
              {packageRoute && (
                <Button component={Link} to={packageRoute} variant="default" size="xs">
                  {t("usage")}
                </Button>
              )}
            </Group>
            {highlight && !match && !keyword && (
              <Text size="sm" c="dimmed">
                {t("noFiles")}
              </Text>
            )}
            <Paper withBorder className="filepaper">
              <Table verticalSpacing="sm" horizontalSpacing={small ? 8 : 15} highlightOnHover>
                <Table.Thead>
                  <Table.Tr>
                    <Table.Th>{t("name")}</Table.Th>
                    {!small && <Table.Th>SHA-256</Table.Th>}
                    <Table.Th>{t("size")}</Table.Th>
                    <Table.Th ta="right">{t("actions")}</Table.Th>
                  </Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {path && (
                    <Table.Tr>
                      <Table.Td colSpan={small ? 3 : 4}>
                        <Anchor
                          component={Link}
                          to={dirLink(name, crumbs.slice(0, -1).join("/"))}
                          size="sm"
                        >
                          .. {t("up")}
                        </Anchor>
                      </Table.Td>
                    </Table.Tr>
                  )}
                  {folders.filter(safePath).map((d) => (
                    <Table.Tr key={d}>
                      <Table.Td colSpan={small ? 3 : 4}>
                        <Anchor component={Link} size="sm" to={dirLink(name, d)}>
                          <Group gap={8} wrap="nowrap">
                            <IconFolder size={18} color="#bd8814" />
                            <span className="wraptext">{base(d)}</span>
                          </Group>
                        </Anchor>
                      </Table.Td>
                    </Table.Tr>
                  ))}
                  {files.map((f) => {
                    const url = assetUrl(repo.format, name, f.path);
                    return (
                      <Table.Tr key={f.path} data-highlight={f.path === highlight}>
                        <Table.Td>
                          <Group gap={8} wrap="nowrap">
                            {!small && <IconFile size={18} />}
                            <Anchor
                              className="wraptext"
                              ta="left"
                              component="button"
                              onClick={() => showFile({ repo: name, path: f.path, file: f })}
                            >
                              {base(f.path)}
                            </Anchor>
                          </Group>
                        </Table.Td>
                        {!small && (
                          <Table.Td>
                            <Group gap={3} wrap="nowrap">
                              <Code>{f.hash.slice(0, 10)}…</Code>
                              <Copy value={f.hash} tiny label={t("copyHash")} />
                            </Group>
                          </Table.Td>
                        )}
                        <Table.Td>
                          <Text size="xs" c="dimmed">
                            {formatBytes(f.size)}
                          </Text>
                        </Table.Td>
                        <Table.Td>
                          <Group justify="flex-end" wrap="nowrap" gap={2}>
                            <Copy value={window.location.origin + url} tiny label={t("copyURL")} />
                            <Download url={url} name={base(f.path)} tiny />
                          </Group>
                        </Table.Td>
                      </Table.Tr>
                    );
                  })}
                </Table.Tbody>
              </Table>
              {!folders.length && !files.length && (
                <State
                  empty={t(
                    keyword ? "empty" : repo.type === "hosted" ? "folderEmpty" : "emptyCache",
                  )}
                />
              )}
            </Paper>
          </Stack>
        )}
      </section>
      <Drawer title={t("contents")} opened={opened} onClose={close} size={310}>
        {panel}
      </Drawer>
    </div>
  );
}

function RepoIntro({
  repo,
  path,
  query,
  packages,
}: {
  repo: Repository;
  path: string;
  query: string;
  packages: boolean;
}) {
  const t = useLabels();
  const url = repoUrl(repo.format, repo.name);
  const go = new URLSearchParams({ repository: repo.name });
  if (query) go.set("q", query);
  const example =
    repo.format === "maven"
      ? 'repositories {\n  maven { url = uri("' + url + '") }\n}'
      : repo.format === "npm"
        ? "registry=" + url
        : url;
  return (
    <Stack gap="sm" mt="md">
      {repo.description && (
        <Text size="sm" className="wraptext">
          {repo.description}
        </Text>
      )}
      {repo.type !== "hosted" && (
        <Text size="sm" c="dimmed">
          {t("cacheOnly")}
        </Text>
      )}
      <Address value={url} />
      <Group gap="xs">
        <Button component={Link} size="xs" to={"/search?" + go} state={{ fromDirectory: true }}>
          {t("searchRepo")}
        </Button>
        {["maven", "npm"].includes(repo.format) && (
          <Button
            variant="default"
            size="xs"
            component={Link}
            to={packages ? dirLink(repo.name, "") : browseLink(repo.name)}
          >
            {t(packages ? "directoryView" : "packageView")}
          </Button>
        )}
        {path && <Copy label={t("repoPath")} value={path} />}
      </Group>
      {path && <Code className="wraptext">{path}</Code>}
      <Accordion variant="contained" radius="md">
        <Accordion.Item value="read">
          <Accordion.Control>{t("repoHelp")}</Accordion.Control>
          <Accordion.Panel>
            <CodeBox text={example} />
          </Accordion.Panel>
        </Accordion.Item>
      </Accordion>
    </Stack>
  );
}

function RepoPackages({ repo }: { repo: Repository }) {
  const [params, set] = useSearchParams();
  const page = Math.max(1, parseInt(params.get("page") || "1", 10) || 1);
  const result = useResults("", { repo: repo.name, kind: repo.format, sort: "date", page });
  const t = useLabels();
  const [pick, choose] = useState("");
  if (result.error) return <State error={result.error} retry={result.retry} />;
  if (!result.data) return <Waiting key={String(result.cancelled) + page} {...result} />;
  if (!result.data.rows.length)
    return page > 1 ? (
      <Button onClick={() => set({})}>{t("firstPage")}</Button>
    ) : (
      <State empty={t(repo.type === "hosted" ? "noVisible" : "emptyCache")} />
    );
  return (
    <Stack gap="xs" mt="lg">
      {result.data.rows.map((a) => (
        <Entry
          key={a.id}
          a={a}
          q=""
          pick={pick}
          select={(v) => choose(JSON.stringify([a.id, v]))}
        />
      ))}
      {result.data.total > 8 && (
        <Pagination
          value={page}
          size="sm"
          siblings={0}
          total={Math.ceil(result.data.total / 8)}
          onChange={(n) => set({ page: String(n) })}
        />
      )}
    </Stack>
  );
}
