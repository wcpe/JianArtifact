import { useState, useLayoutEffect, useRef } from "react";
import {
  Link,
  useLocation,
  useNavigate,
  useSearchParams,
  useNavigationType,
} from "react-router-dom";
import { useDisclosure } from "@mantine/hooks";
import {
  Anchor,
  Badge,
  Button,
  Checkbox,
  Divider,
  Drawer,
  Group,
  NavLink,
  Pagination,
  Paper,
  Select,
  Stack,
  Switch,
  Tabs,
  Text,
  Title,
} from "@mantine/core";
import {
  IconArrowsSort,
  IconArrowLeft,
  IconBrandNpm,
  IconClipboard,
  IconCoffee,
  IconDatabase,
  IconFile,
  IconFileText,
  IconFilter,
  IconFolder,
  IconPackages,
  IconX,
} from "@tabler/icons-react";
import { formatStamp } from "../lib/format";
import { usePortal, useLabels, useResults } from "./context";
import { Add, Copy, Download, FileRows, Mark, Snippets, State, Versions } from "./Common";
import {
  type Artifact,
  assetUrl,
  browseLink,
  buildSnippet,
  chooseFile,
  channel,
  primaryFile,
  splitCoordinate,
  coordinate,
  packageLink,
  parseDependency,
  short,
} from "./model";
import { QueryBox, Waiting } from "./QueryBox";
import { Paste } from "./Panels";

const pageSize = 8;
export function Entry({
  a,
  q,
  pick,
  select,
}: {
  a: Artifact;
  q: string;
  pick: string;
  select: (v: string) => void;
}) {
  const { showFile, tool, details } = usePortal(),
    t = useLabels();
  const v = a.versions.find((v) => pick === JSON.stringify([a.id, v])) ?? a.versions[0]!;
  const term = q.trim().toLowerCase();
  const reason =
    splitCoordinate(q) && a.kind !== "file"
      ? "matchCoord"
      : term === v.toLowerCase()
        ? "matchVersion"
        : a.kind !== "file" && short(a).toLowerCase().includes(term)
          ? "matchName"
          : a.files[v]?.some((x) => x.name.toLowerCase().includes(term))
            ? "matchFile"
            : "matchPath";
  const f = chooseFile(a, v),
    raw = a.kind === "file";
  return (
    <article className="result" data-entry={a.id}>
      <Mark a={a} />
      <Stack gap={6} className="flex1">
        <Group gap={9}>
          <Anchor
            component={Link}
            className="packageName"
            to={packageLink(a, v)}
            onClick={(e) => {
              if (!e.ctrlKey && !e.metaKey && !e.shiftKey && !e.altKey) {
                e.preventDefault();
                details(a, v);
              }
            }}
          >
            {raw ? short(a) : a.name}
          </Anchor>
          <Badge
            variant="light"
            color={a.fmt === "npm" ? "orange" : a.fmt === "maven" ? "blue" : "teal"}
            tt="none"
            radius="sm"
          >
            {a.fmt === "maven" ? "Maven" : a.fmt}
          </Badge>
          {q && (
            <Text size="xs" c="dimmed">
              {t(reason)}
            </Text>
          )}
          {v && channel(v) !== "release" && (
            <Badge color="orange" variant="light">
              {t(channel(v))}
            </Badge>
          )}
        </Group>
        <Text size="sm" c="dimmed" className="wraptext">
          {f.path}
        </Text>
        <Group className="meta" gap={14}>
          <Anchor
            component={Link}
            size="xs"
            c="inherit"
            to={browseLink(a.repo, f.path)}
            title={t("openRepo")}
          >
            <Group gap={5}>
              {raw ? <IconFolder size={14} /> : <IconDatabase size={14} />}
              {a.repo}
            </Group>
          </Anchor>
          <span>{formatStamp(f.updatedAt)}</span>
          {v && (
            <span>
              {t("versions")} · {a.versions.length}
            </span>
          )}
        </Group>
      </Stack>
      <Group gap={6} className="rowtools" justify="flex-end">
        <Versions a={a} v={v} onChange={select} />
        {raw || !primaryFile(a, v) ? (
          <Button
            variant="default"
            size="xs"
            leftSection={<IconFileText size={15} />}
            onClick={() => showFile({ repo: a.repo, path: f.path })}
          >
            {t("preview")}
          </Button>
        ) : (
          <Copy
            label={a.kind === "npm" ? t("copyCmd") : t("copyDep")}
            value={buildSnippet(a, v, tool(a))}
          />
        )}
        {primaryFile(a, v) ? (
          <Download url={assetUrl(a.fmt, a.repo, f.path)} name={f.name} tiny />
        ) : (
          <Button size="xs" variant="subtle" onClick={() => details(a, v)}>
            {t("files")}
          </Button>
        )}
        {primaryFile(a, v) && <Add a={a} v={v} tiny />}
      </Group>
    </article>
  );
}

export function IndexPage() {
  const { small, repos, chooseTool, pending, positions } = usePortal(),
    t = useLabels();
  const [params, setParams] = useSearchParams();
  const loc = useLocation(),
    navigate = useNavigate(),
    navigation = useNavigationType();
  const restored = useRef("");
  const [undo, setUndo] = useState<string>();
  const [syntax, toggleSyntax] = useState(false);
  const q = params.get("q") ?? "",
    fmt = params.get("format") ?? "",
    stable = params.get("stable") === "1";
  const src = params.getAll("repository"),
    sort = params.get("sort") || (q ? "match" : "date");
  const [filters, { open, close }] = useDisclosure(false);
  const [paste, show] = useState(false);
  const page = Math.max(1, parseInt(params.get("page") || "1", 10) || 1);
  const result = useResults(q, {
    page,
    pageSize,
    sources: src,
    sort,
    format: fmt,
    hideSnapshots: stable,
  });
  const formats = [...new Set(repos.map((r) => r.format))].sort();
  function adjust(patch: Record<string, string | string[]>, reversible = false) {
    setUndo(reversible ? params.toString() : undefined);
    const next = new URLSearchParams(params);
    next.delete("page");
    next.delete("picked");
    for (const [key, val] of Object.entries(patch)) {
      next.delete(key);
      for (const v of Array.isArray(val) ? val : [val]) if (v) next.append(key, v);
    }
    setParams(next, { replace: true, state: loc.state });
  }
  const reset = () => adjust({ format: "", repository: [], stable: "", sort: "" }, true);
  const exact = splitCoordinate(q);
  const selection = params.get("picked") ?? "";
  const select = (a: Artifact, v: string) => {
    const next = new URLSearchParams(params);
    next.set("picked", JSON.stringify([a.id, v]));
    setParams(next, { replace: true, state: loc.state });
  };
  const filtered = !!(fmt || src.length || stable);
  const rows = result.data?.rows ?? [];
  const total = result.data?.total ?? 0;
  const count = Math.ceil(total / pageSize);
  useLayoutEffect(() => {
    return () => {
      const focus = document.activeElement?.closest<HTMLElement>("[data-entry]")?.dataset.entry;
      if (positions.size >= 40) positions.delete(positions.keys().next().value!);
      positions.set(loc.key, { top: window.scrollY, focus });
    };
  }, [loc.key, positions]);
  useLayoutEffect(() => {
    if (!result.data || navigation !== "POP" || restored.current === loc.key) return;
    const pos = positions.get(loc.key);
    if (!pos) return;
    restored.current = loc.key;
    const link = Array.from(document.querySelectorAll<HTMLElement>("[data-entry]"))
      .find((el) => el.dataset.entry === pos.focus)
      ?.querySelector<HTMLElement>(".packageName");
    link?.focus({ preventScroll: true });
    window.scrollTo(0, pos.top);
  }, [loc.key, navigation, positions, result.data]);
  const chooser = (
    <Stack gap={22}>
      <Group justify="space-between">
        <Title order={4}>{t("filter")}</Title>
        <Button variant="subtle" size="compact-sm" onClick={reset}>
          {t("reset")}
        </Button>
      </Group>
      <div>
        <Text className="sideTitle">{t("format")}</Text>
        {["", ...formats].map((k) => {
          const Icon = !k
            ? IconPackages
            : k === "maven"
              ? IconCoffee
              : k === "npm"
                ? IconBrandNpm
                : IconFile;
          return (
            <NavLink
              component="button"
              key={k}
              active={fmt === k}
              onClick={() => adjust({ format: k })}
              label={!k ? t("all") : k === "maven" ? "Maven" : k}
              leftSection={<Icon size={18} />}
            />
          );
        })}
      </div>
      <Divider />
      <div>
        <Text className="sideTitle">{t("repo")}</Text>
        <Checkbox.Group value={src} onChange={(vals) => adjust({ repository: vals })}>
          <Stack gap={14} mt={14} className="repoChecks">
            <Text size="xs" c="dimmed">
              {t("facetFiles")}
            </Text>
            {repos.map((r) => (
              <Checkbox
                key={r.name}
                value={r.name}
                label={
                  <span className="wraptext">
                    {r.name}{" "}
                    {result.data && (
                      <span className="facet" title={t("facetFiles")}>
                        · {result.data.facets.find((f) => f.repository === r.name)?.count ?? 0}
                      </span>
                    )}
                  </span>
                }
                size="sm"
              />
            ))}
          </Stack>
        </Checkbox.Group>
      </div>
      <Divider />
      <Switch
        label={t("hide")}
        checked={stable}
        onChange={(e) => adjust({ stable: e.currentTarget.checked ? "1" : "" })}
        size="sm"
      />
      {small && (
        <Button onClick={close}>
          {t("showResults")} · {total}
        </Button>
      )}
    </Stack>
  );
  return (
    <div className="wrap indexGrid">
      {!small && <aside>{chooser}</aside>}
      <section className="min0">
        {loc.state?.fromDirectory && (
          <Button variant="subtle" size="xs" mb="sm" onClick={() => void navigate(-1)}>
            {t("returnRepo")}
          </Button>
        )}
        <div className="queryrow">
          <QueryBox
            value={q}
            rows={rows}
            submit={() => {
              if (result.error || result.cancelled) result.retry();
            }}
            onChange={(s) => adjust({ q: s })}
            onSource={(name) => adjust({ repository: [...new Set([...src, name])], q: "" })}
            paste={(text, tool) => {
              chooseTool(tool);
              adjust({ q: text });
            }}
          />
          <Button
            size={small ? "sm" : "md"}
            variant="default"
            onClick={() => show(true)}
            leftSection={<IconClipboard size={17} />}
          >
            {t("paste")}
          </Button>
        </div>
        <Group gap="xs" mb="sm" className="conditions">
          {[
            ...(fmt ? [{ label: fmt, remove: () => adjust({ format: "" }, true) }] : []),
            ...src.map((r) => ({
              label: r,
              remove: () => adjust({ repository: src.filter((x) => x !== r) }, true),
            })),
            ...(stable ? [{ label: t("hide"), remove: () => adjust({ stable: "" }, true) }] : []),
          ].map((chip, i) => (
            <Button
              key={i}
              size="compact-sm"
              className="activeFilter"
              variant="light"
              aria-label={t("removeFilter") + " " + chip.label}
              rightSection={<IconX size={13} />}
              onClick={chip.remove}
            >
              {chip.label}
            </Button>
          ))}
          {undo !== undefined && (
            <Button
              size="compact-xs"
              variant="light"
              onClick={() => {
                setParams(undo, { replace: true, state: loc.state });
                setUndo(undefined);
              }}
            >
              {t("undo")}
            </Button>
          )}
          <Button
            size="compact-xs"
            variant="subtle"
            onClick={() => toggleSyntax(!syntax)}
            aria-expanded={syntax}
          >
            {t("syntax")}
          </Button>
          {q && (
            <Copy
              tiny
              value={
                window.location.origin +
                loc.pathname +
                "?" +
                new URLSearchParams(
                  [...params].filter(([k]) =>
                    ["q", "repository", "format", "stable", "sort", "page", "picked"].includes(k),
                  ),
                )
              }
              label={t("queryLink")}
            />
          )}
        </Group>
        {syntax && (
          <Text size="sm" className="wraptext" mb="sm">
            {t("syntaxHint")}
          </Text>
        )}
        <Group justify="space-between" gap="sm" className="resultHead">
          <Group gap={9}>
            <Title order={3}>{t(q ? "results" : "public")}</Title>
            {result.data && (
              <Badge color="gray" variant="light" size="lg" radius="sm">
                {total}
              </Badge>
            )}
          </Group>
          <Group gap="xs">
            {small && (
              <Button
                variant="default"
                leftSection={<IconFilter size={15} />}
                size="xs"
                onClick={open}
              >
                {t("filter")}
                {filtered ? " •" : ""}
              </Button>
            )}
            <Select
              aria-label={t("sort")}
              w={small ? 110 : 140}
              size="sm"
              leftSection={small ? undefined : <IconArrowsSort size={16} />}
              allowDeselect={false}
              value={sort}
              onChange={(n) => adjust({ sort: n ?? "" })}
              data={[
                { value: "match", label: t("relevance") },
                { value: "date", label: t("recent") },
                { value: "name", label: t("byName") },
              ]}
            />
          </Group>
        </Group>
        <Text size="xs" c="dimmed" mb="xs" role="status">
          {result.data && t("total", { count: total })} {q && sort === "match" && t("whySort")}{" "}
          {result.data?.literal && rows.length > 0 ? t("fileFallback") : ""}
        </Text>
        {result.data?.truncated && <Text role="alert">{t("limited")}</Text>}
        {pending || result.error ? (
          <State error={result.error} retry={result.retry} />
        ) : !result.data ? (
          <Waiting
            key={loc.search + String(result.cancelled)}
            cancel={result.cancel}
            cancelled={result.cancelled}
            retry={result.retry}
          />
        ) : !rows.length && page > 1 ? (
          <Button mt="lg" onClick={() => adjust({ page: "1" })}>
            {t("firstPage")}
          </Button>
        ) : !rows.length ? (
          <Stack align="center" py={42} role="status">
            <Text>{t("empty")}</Text>
            <Text size="sm" c="dimmed">
              {t(fmt && !formats.some((f) => f === fmt) ? "formatUnavailable" : "onlyCached")}
            </Text>
            <Group justify="center">
              {exact?.version && (
                <Button onClick={() => adjust({ q: exact.name }, true)}>{t("allVersions")}</Button>
              )}
              {filtered && (
                <Button variant="default" onClick={reset}>
                  {t("clearFilter")}
                </Button>
              )}
              {q && (
                <Button variant="default" onClick={() => adjust({ q: "" }, true)}>
                  {t("clearQuery")}
                </Button>
              )}
            </Group>
          </Stack>
        ) : (
          rows.map((a) => (
            <Entry key={a.id} a={a} q={q} pick={selection} select={(v) => select(a, v)} />
          ))
        )}
        {count > 1 && (
          <Group mt={22} justify="space-between">
            <Text size="sm" c="dimmed">
              {t("total", { count: total })}
            </Text>
            <Pagination
              size="sm"
              total={count}
              siblings={small ? 0 : 1}
              value={page}
              onChange={(p) => {
                adjust({ page: String(p) });
                window.scrollTo(0, 0);
              }}
            />
          </Group>
        )}
      </section>
      <Drawer opened={filters} onClose={close} size={310} title={t("home")}>
        {chooser}
      </Drawer>
      <Paste
        opened={paste}
        close={() => show(false)}
        submit={(text) => {
          const d = parseDependency(text);
          if (d) {
            chooseTool(d.tool);
            adjust({ q: d.q });
          }
        }}
      />
    </div>
  );
}
export function PackagePage() {
  const { small, repos } = usePortal(),
    t = useLabels(),
    [params, set] = useSearchParams(),
    loc = useLocation(),
    navigate = useNavigate();
  const name = params.get("package") || "",
    requestedRepo = params.get("repo") || "",
    repo =
      repos.find((r) => r.name === requestedRepo || r.aliases?.includes(requestedRepo))?.name ??
      requestedRepo,
    kind = params.get("kind");
  const memberPage = Math.max(1, Number(params.get("members")) || 1);
  const res = useResults("", {
    coordinate: name,
    kind: kind ?? undefined,
    repo,
    pageSize: 1,
    memberPage,
  });
  const requested = params.get("v") ?? "";
  const needsVersion =
    !!requested && !!res.data && !res.data.rows.some((row) => row.versions.includes(requested));
  const focused = useResults("", {
    coordinate: name,
    kind: kind ?? undefined,
    repo,
    pageSize: 1,
    version: requested,
    enabled: needsVersion,
  });
  const members = Math.ceil((res.data?.members ?? 0) / (res.data?.memberSize ?? 100));
  const payload = needsVersion ? focused : res;

  const a = payload.data?.rows.find((a) => a.repo === repo && a.kind === kind && a.name === name);
  const v = params.get("v") ?? a?.versions[0] ?? "";
  const change = (x: string) => {
    const next = new URLSearchParams(params);
    next.set("v", x);
    set(next, { replace: true, state: loc.state });
  };
  const back = (
    <Anchor
      component="button"
      size="sm"
      onClick={() => {
        if (loc.state?.index || loc.state?.browsing) void navigate(-1);
        else void navigate("/");
      }}
    >
      <Group gap={6}>
        <IconArrowLeft size={16} />
        {t(loc.state?.browsing ? "returnRepo" : "back")}
      </Group>
    </Anchor>
  );
  if (!a || !a.versions.includes(v))
    return (
      <Stack className="wrap" pt="lg">
        {back}
        {requested && res.data?.rows[0] && payload.data && (
          <Button onClick={() => change(res.data!.rows[0]!.versions[0]!)}>
            {t("versionGone")}
          </Button>
        )}
        <State
          empty={payload.data ? t("missing") : undefined}
          error={payload.error}
          retry={payload.retry}
        />
      </Stack>
    );
  const f = chooseFile(a, v);
  return (
    <div className="wrap indexDetail">
      <Paper withBorder p={small ? "md" : "xl"}>
        <Stack gap="lg">
          <div>{back}</div>
          {members > 1 && (
            <Group>
              <Text size="xs">{t("memberPage")}</Text>
              <Pagination
                size="xs"
                total={members}
                value={memberPage}
                onChange={(n) => {
                  const next = new URLSearchParams(params);
                  next.delete("v");
                  next.set("members", String(n));
                  set(next, { replace: true, state: loc.state });
                }}
              />
            </Group>
          )}
          <Group wrap="nowrap">
            <Mark a={a} />
            <div className="flex1">
              <Title order={2} className="wraptext">
                {short(a)}
              </Title>
              <Text size="sm" c="dimmed" className="wraptext">
                {coordinate(a, v)} · {a.repo} · {t("sourceScope")} {v && " · " + t(channel(v))}
              </Text>
            </div>
          </Group>
          <Group gap="xs">
            <Versions a={a} v={v} onChange={change} />
            {v && <Copy value={coordinate(a, v)} label={t("copyCoord")} />}
            <Copy value={window.location.origin + packageLink(a, v)} label={t("share")} />
            {primaryFile(a, v) && (
              <>
                <Download url={assetUrl(a.fmt, a.repo, f.path)} name={f.name} />
                <Add a={a} v={v} />
              </>
            )}
          </Group>
          <Tabs defaultValue="use" key={a.id + v}>
            <Tabs.List mb="md">
              <Tabs.Tab value="use">{t("use")}</Tabs.Tab>
              {v && <Tabs.Tab value="history">{t("history")}</Tabs.Tab>}
            </Tabs.List>
            <Tabs.Panel value="use">
              <Snippets a={a} v={v} />
            </Tabs.Panel>
            <Tabs.Panel value="history">
              {a.versions.map((x) => (
                <Group className="frow" key={x} justify="space-between">
                  <Text size="sm" className="wraptext">
                    {x}
                  </Text>
                  <Button size="xs" variant="light" disabled={v === x} onClick={() => change(x)}>
                    {t(v === x ? "current" : "switch")}
                  </Button>
                </Group>
              ))}
            </Tabs.Panel>
          </Tabs>
        </Stack>
      </Paper>
      <Stack gap="md">
        <Paper withBorder p="lg">
          <Text fw={650} mb="md">
            {t("repo")}
          </Text>
          <Text size="sm" className="wraptext">
            {a.repo}
          </Text>
          <Divider my="md" />
          <Button component={Link} to={browseLink(a.repo, f.path)} fullWidth variant="light">
            {t("openRepo")}
          </Button>
        </Paper>
        <Paper withBorder p="lg">
          <Text fw={650}>{t("verify")}</Text>
          <FileRows a={a} v={v} />
        </Paper>
      </Stack>
    </div>
  );
}
