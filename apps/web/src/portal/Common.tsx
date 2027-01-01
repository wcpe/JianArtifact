import { useClipboard } from "@mantine/hooks";
import { useState, useMemo } from "react";
import {
  ActionIcon,
  Anchor,
  Button,
  Code,
  Textarea,
  Drawer,
  Group,
  Loader,
  Modal,
  Paper,
  Select,
  Stack,
  Text,
  Title,
  ThemeIcon,
  Tooltip,
  Center,
  SegmentedControl,
  CloseButton,
  TextInput,
  Kbd,
} from "@mantine/core";
import {
  IconCheck,
  IconCopy,
  IconDownload,
  IconFileText,
  IconPackage,
  IconBrandNpm,
  IconPlus,
  IconDatabase,
  IconSearch,
  IconHash,
  IconArrowBackUp,
} from "@tabler/icons-react";
import { useLocation, useNavigate } from "react-router-dom";
import { ApiError } from "../api/client";
import { formatBytes } from "../lib/format";
import {
  type Artifact,
  type Item,
  type Tool,
  addItem,
  assetUrl,
  buildSnippet,
  coordinate,
  parseDependency,
  primaryFile,
  repoUrl,
  safePath,
  tools,
} from "./model";
import { type FileRef, useDirectory, useLabels, useLoad, usePortal } from "./context";

export function State({
  error,
  retry,
  empty,
}: {
  error?: unknown;
  retry?: () => void;
  empty?: string;
}) {
  const t = useLabels();
  const denied = error instanceof ApiError && [401, 403].includes(error.status);
  const missing = error instanceof ApiError && error.status === 404;
  return (
    <Center py="xl" role="status">
      <Stack gap="sm" align="center">
        {error || empty ? (
          <Text size="sm" c="dimmed">
            {empty ?? t(denied ? "denied" : missing ? "missing" : "failed")}
          </Text>
        ) : (
          <Loader size="sm" aria-label={t("loading")} />
        )}
        {denied && <Anchor href="/admin">{t("access")}</Anchor>}
        {error && retry ? (
          <Button size="xs" variant="default" onClick={retry}>
            {t("retry")}
          </Button>
        ) : null}
      </Stack>
    </Center>
  );
}

export function Mark({ a }: { a: Artifact }) {
  const Icon = a.kind === "maven" ? IconPackage : a.kind === "npm" ? IconBrandNpm : IconFileText;
  return (
    <ThemeIcon
      size={42}
      radius="md"
      color={a.kind === "maven" ? "blue" : a.kind === "npm" ? "orange" : "teal"}
      variant="light"
    >
      <Icon size={24} stroke={1.8} />
    </ThemeIcon>
  );
}
export function Copy({
  value,
  label,
  tiny = false,
  primary = false,
}: {
  value: string;
  label?: string;
  tiny?: boolean;
  primary?: boolean;
}) {
  const t = useLabels();
  const clipboard = useClipboard({ timeout: 1400 });
  const [manual, setManual] = useState<string>();
  const text = clipboard.copied ? t("copied") : (label ?? t("copy"));
  const copy = async () => {
    try {
      await clipboard.copy(value);
    } catch {
      setManual(value);
    }
  };
  return (
    <>
      {tiny ? (
        <Tooltip label={text}>
          <ActionIcon
            variant="subtle"
            color={clipboard.copied ? "teal" : "gray"}
            aria-label={text}
            onClick={() => void copy()}
          >
            {clipboard.copied ? <IconCheck size={16} /> : <IconCopy size={16} />}
          </ActionIcon>
        </Tooltip>
      ) : (
        <Button
          size="xs"
          variant={primary ? "filled" : "default"}
          leftSection={<IconCopy size={15} />}
          onClick={() => void copy()}
        >
          {text}
        </Button>
      )}
      <Modal
        opened={!!manual || !!clipboard.error}
        onClose={() => {
          setManual(undefined);
          clipboard.reset();
        }}
        title={t("copyFallback")}
        centered
      >
        <Textarea
          data-autofocus
          aria-label={t("copy")}
          readOnly
          autosize
          minRows={2}
          maxRows={9}
          value={manual ?? value}
          onFocus={(e) => e.currentTarget.select()}
        />
      </Modal>
    </>
  );
}
export function Download({
  url,
  name,
  tiny = false,
}: {
  url: string;
  name: string;
  tiny?: boolean;
}) {
  const t = useLabels();
  return tiny ? (
    <Tooltip label={t("download") + " " + name}>
      <ActionIcon
        component="a"
        href={url}
        download={name}
        aria-label={t("download") + " " + name}
        color="gray"
        variant="subtle"
      >
        <IconDownload size={17} />
      </ActionIcon>
    </Tooltip>
  ) : (
    <Button
      component="a"
      href={url}
      download={name}
      leftSection={<IconDownload size={16} />}
      size="xs"
    >
      {t("download")}
    </Button>
  );
}
export function Add({ a, v, tiny = false }: Item & { tiny?: boolean }) {
  const { kit, setKit } = usePortal(),
    t = useLabels();
  const current = kit.find((x) => x.a.id === a.id && x.v === v);
  const replace = kit.some(
    (x) => x.a.kind === a.kind && x.a.name === a.name && (a.kind !== "file" || a.repo === x.a.repo),
  );
  const label = t(current ? "remove" : replace ? "replace" : "add");
  const act = () =>
    setKit((prev) => (current ? prev.filter((x) => x.a.id !== a.id) : addItem(prev, { a, v })));
  const i = current ? (
    <IconCheck size={16} />
  ) : replace ? (
    <IconArrowBackUp size={16} />
  ) : (
    <IconPlus size={16} />
  );
  return tiny ? (
    <Tooltip label={label}>
      <ActionIcon
        data-add
        aria-label={label + " " + coordinate(a, v)}
        aria-pressed={!!current}
        color={current ? "blue" : "gray"}
        variant={current ? "light" : "subtle"}
        onClick={act}
      >
        {i}
      </ActionIcon>
    </Tooltip>
  ) : (
    <Button size="xs" leftSection={i} aria-pressed={!!current} variant="default" onClick={act}>
      {label}
    </Button>
  );
}
export function Versions({ a, v, onChange }: Item & { onChange: (v: string) => void }) {
  const t = useLabels();
  if (!v) return null;
  return (
    <Select
      className="verselect"
      aria-label={a.name + " " + t("select")}
      data={a.versions}
      value={v}
      size="xs"
      allowDeselect={false}
      onChange={(n) => {
        if (n) onChange(n);
      }}
      w={v.length > 10 ? 165 : 111}
      comboboxProps={{ width: 188 }}
    />
  );
}
export function Address({ value }: { value: string }) {
  const t = useLabels();
  return (
    <Group gap={8} wrap="nowrap" className="addr">
      <IconDatabase size={16} />
      <Code className="flex1 wraptext">{value}</Code>
      <Copy tiny label={t("copyURL")} value={value} />
    </Group>
  );
}
export function CodeBox({ text }: { text: string }) {
  const t = useLabels();
  return (
    <Paper className="codebox" radius="md" withBorder>
      <Group wrap="nowrap" justify="space-between" className="cbar">
        <Text size="xs" fw={600}>
          {t("usage")}
        </Text>
        <Copy value={text} />
      </Group>
      <Code block>{text}</Code>
    </Paper>
  );
}
export function Snippets({ a, v }: Item) {
  const { tool, chooseTool } = usePortal(),
    t = useLabels();
  return (
    <Stack gap={12}>
      {v && primaryFile(a, v) ? (
        <>
          <SegmentedControl
            data={tools(a)}
            value={tool(a)}
            onChange={(n) => chooseTool(n as Tool)}
            size="xs"
            className="toolswitch"
          />
          <CodeBox text={buildSnippet(a, v, tool(a))} />
        </>
      ) : (
        <Text size="sm">{t(v ? "primaryMissing" : "onlyText")}</Text>
      )}
      <Address value={v ? repoUrl(a.fmt, a.repo) : buildSnippet(a, v, tool(a))} />
    </Stack>
  );
}
export function SearchField({
  value,
  onChange,
  onPaste,
  folder = false,
}: {
  value: string;
  onChange: (q: string) => void;
  onPaste?: (q: string, tool: Tool) => void;
  folder?: boolean;
}) {
  const { small } = usePortal(),
    t = useLabels();
  const [invalidPaste, setInvalidPaste] = useState(false);
  const navigate = useNavigate(),
    loc = useLocation();
  return (
    <>
      <TextInput
        className="finder"
        size={folder ? "sm" : "md"}
        aria-label={t(folder ? "filterFolder" : "search")}
        placeholder={t(folder ? "filterFolder" : small ? "compact" : "search")}
        value={value}
        data-search-field
        autoComplete="off"
        spellCheck={false}
        leftSection={<IconSearch size={18} />}
        onChange={(e) => onChange(e.currentTarget.value)}
        onPaste={(e) => {
          const txt = e.clipboardData.getData("text");
          const d = parseDependency(txt);
          if (d) {
            e.preventDefault();
            if (onPaste) onPaste(d.q, d.tool);
            else
              navigate("/search?" + new URLSearchParams({ q: d.q }), {
                state: { from: loc.pathname },
              });
          } else if (txt.includes("\n") || /^\s*(?:<|npm |pnpm |yarn |implementation)/.test(txt)) {
            e.preventDefault();
            setInvalidPaste(true);
          }
        }}
        rightSection={
          value ? (
            <CloseButton aria-label={t("clear")} onClick={() => onChange("")} />
          ) : small ? null : (
            <Kbd size="xs">/</Kbd>
          )
        }
      />
      <Modal
        opened={invalidPaste}
        onClose={() => setInvalidPaste(false)}
        title={t("paste")}
        centered
      >
        {t("pasteError")}
      </Modal>
    </>
  );
}
export function FileRows({ a, v }: Item) {
  const t = useLabels(),
    { showFile } = usePortal();
  return (
    <div>
      {(["mainFile", "extras", "checksums"] as const).map((group) => {
        const files = a.files[v]?.filter(
          (f) =>
            (f === primaryFile(a, v)
              ? "mainFile"
              : f.fileKind === "checksum" || /\.(?:md5|sha\d+|asc)$/i.test(f.name)
                ? "checksums"
                : "extras") === group,
        );
        if (!files?.length) return null;
        return (
          <div key={group}>
            <Text mt="xs" size="xs" fw={600}>
              {t(group)}
            </Text>
            {files.map((f) => {
              const open = () => showFile({ repo: a.repo, path: f.path });
              return (
                <Group key={f.path} className="frow" wrap="nowrap" gap="xs">
                  <Anchor
                    component="button"
                    ta="left"
                    className="flex1 wraptext"
                    size="sm"
                    onClick={open}
                  >
                    {f.name}
                  </Anchor>
                  <Text size="xs" c="dimmed">
                    {formatBytes(f.size)}
                  </Text>
                  <ActionIcon
                    variant="subtle"
                    color="gray"
                    aria-label={t("fileHash")}
                    onClick={open}
                  >
                    <IconHash size={16} />
                  </ActionIcon>
                  <Download url={assetUrl(a.fmt, a.repo, f.path)} name={f.name} tiny />
                </Group>
              );
            })}
          </div>
        );
      })}
    </div>
  );
}
const limit = 128 * 1024;
async function textPreview(url: string, signal: AbortSignal) {
  const r = await fetch(url, {
    credentials: "omit",
    cache: "no-store",
    signal: AbortSignal.any([signal, AbortSignal.timeout(15000)]),
    redirect: "error",
    headers: { Range: "bytes=0-" + limit },
  });
  if (!r.ok || !r.body) throw new Error("preview");
  const reader = r.body.getReader();
  const dec = new TextDecoder();
  let size = 0,
    out = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.length;
      if (size > limit) throw new Error("limit");
      out += dec.decode(value, { stream: true });
    }
  } finally {
    await reader.cancel();
  }
  return out + dec.decode();
}
export function FilePanel({ item, close }: { item: FileRef; close: () => void }) {
  const { repos } = usePortal(),
    t = useLabels();
  const repo = repos.find((r) => r.name === item.repo);
  const prefix = item.path.slice(0, item.path.lastIndexOf("/") + 1);
  const dir = useDirectory(item.repo, prefix, !!repo && !item.file);
  const f = item.file ?? dir.data?.files.find((x) => x.path === item.path);
  const url = repo && f && safePath(f.path) ? assetUrl(repo.format, repo.name, f.path) : "";
  const canRead =
    f &&
    f.size > 0 &&
    f.size <= limit &&
    /\.(md|txt|xml|pom|json|ya?ml|log|properties|csv|toml|sha1|sha256|sha512|md5)$/i.test(f.path);
  const load = useMemo(
    () => (url && canRead ? (signal: AbortSignal) => textPreview(url, signal) : null),
    [url, canRead],
  );
  const preview = useLoad(load);
  const name = item.path.split("/").at(-1)!;
  return (
    <Drawer opened onClose={close} title={t("fileDetail")} position="right" size="lg">
      {f && url ? (
        <Stack gap="lg">
          <Title order={4} className="wraptext">
            {name}
          </Title>
          <Text size="sm" className="wraptext" c="dimmed">
            {repo?.name} · {formatBytes(f.size)} · {item.path}
          </Text>
          <Group>
            <Download url={url} name={name} />
            <Copy label={t("copyURL")} value={window.location.origin + url} />
          </Group>
          {f.hash && (
            <>
              <Group justify="space-between">
                <Text fw={600} size="sm">
                  SHA-256
                </Text>
                <Copy value={f.hash} label={t("copyHash")} />
              </Group>
              <Code block className="codewrap" data-digest>
                {f.hash}
              </Code>
            </>
          )}
          <Text fw={600} size="sm">
            {t("text")}
          </Text>
          {load ? (
            preview.data !== undefined ? (
              <Code block className="codewrap">
                {preview.data}
              </Code>
            ) : (
              <State error={preview.error} retry={preview.retry} />
            )
          ) : (
            <Text size="sm" c="dimmed">
              {t("noPreview")}
            </Text>
          )}
        </Stack>
      ) : dir.loading || !!dir.error ? (
        <State error={dir.error} retry={dir.retry} />
      ) : (
        <State empty={t("noFiles")} />
      )}
    </Drawer>
  );
}
