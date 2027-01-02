import { useEffect, useRef, useState } from "react";
import { Alert, Button, Code, Drawer, Group, Loader, Stack, Text } from "@mantine/core";
import { IconDownload, IconExternalLink, IconFolder } from "@tabler/icons-react";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";

import { ApiError, getToken } from "../../api/client";
import {
  downloadWebArtifact,
  getRepositoryTree,
  type DownloadTarget,
  type TreeEntry,
} from "../../api/endpoints";
import { assetDownloadUrl, formatBytes } from "../../lib/assetTree";
import { notifyError } from "../../lib/feedback";

export function transferError(t: TFunction, error: unknown) {
  if (error instanceof ApiError) {
    if (error.status === 401) return t("repoDetail.transferSession");
    if (error.status === 403) return t("repoDetail.transferDenied");
    if (error.status === 404) return t("repoDetail.transferMissing");
    if (error.status > 0 && error.message) return error.message;
  }
  return t("repoDetail.transferFailed");
}

interface Props {
  repo: string;
  path: string;
  size: number;
  format?: string;
  compact?: boolean;
}

type SavePicker = (options: { suggestedName: string }) => Promise<DownloadTarget>;

export function WebDownload({ repo, path, size, format = "", compact = false }: Props) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const current = useRef<AbortController | undefined>(undefined);
  const name = path.split("/").at(-1) || "download";
  useEffect(() => () => current.current?.abort(), [repo, path]);
  async function download() {
    if (current.current) return;
    const controller = new AbortController();
    current.current = controller;
    setBusy(true);
    try {
      // 原生保存选择器必须在用户点击时立即启动。大文件直写所选目标，无需在内存中组装。
      const picker = (window as Window & { showSaveFilePicker?: SavePicker }).showSaveFilePicker;
      const target =
        size >= 64 * 1024 * 1024 && picker
          ? await picker.call(window, { suggestedName: name })
          : undefined;
      if (!controller.signal.aborted)
        await downloadWebArtifact(repo, path, target, controller.signal);
    } catch (e) {
      if (!controller.signal.aborted && !(e instanceof DOMException && e.name === "AbortError"))
        notifyError(transferError(t, e));
    } finally {
      current.current = undefined;
      setBusy(false);
    }
  }
  return (
    <Button
      component="a"
      href={assetDownloadUrl(repo, format, path)}
      target="_blank"
      rel="noreferrer"
      size={compact ? "compact-xs" : "xs"}
      variant={compact ? "subtle" : "light"}
      loading={busy}
      aria-busy={busy}
      aria-label={compact ? t("repoDetail.download") + " " + name : undefined}
      style={{ flexShrink: 0 }}
      leftSection={<IconDownload size={14} />}
      onClick={(e: React.MouseEvent<HTMLAnchorElement>) => {
        if (!getToken()) return;
        e.preventDefault();
        void download();
      }}
    >
      {t(busy ? "repoDetail.transferBusy" : "repoDetail.download")}
    </Button>
  );
}

export function WebDirectory({
  repo,
  path,
  format,
}: {
  repo: string;
  path: string;
  format: string;
}) {
  const { t } = useTranslation();
  const [prefix, setPrefix] = useState<string>();
  const start = path.slice(0, path.lastIndexOf("/") + 1);
  return (
    <>
      <Button
        size="xs"
        variant="light"
        onClick={() => setPrefix(start)}
        leftSection={<IconExternalLink size={14} />}
      >
        {t("repoDetail.htmlView")}
      </Button>
      <Drawer
        opened={prefix !== undefined}
        onClose={() => setPrefix(undefined)}
        title={t("repoDetail.folderTitle")}
        position="right"
        size="lg"
      >
        {prefix !== undefined && (
          <DirectoryLevel
            key={JSON.stringify([repo, prefix])}
            repo={repo}
            prefix={prefix}
            format={format}
            onOpen={setPrefix}
          />
        )}
      </Drawer>
    </>
  );
}

// 每次打开目录、进入子目录或重试都重新鉴权；不在新标签页中暴露会话或渲染仓库内容为 HTML。
function DirectoryLevel({
  repo,
  prefix,
  format,
  onOpen,
}: {
  repo: string;
  prefix: string;
  format: string;
  onOpen: (prefix: string) => void;
}) {
  const { t } = useTranslation();
  const [data, setData] = useState<TreeEntry>();
  const [failure, setFailure] = useState<unknown>();
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    const c = new AbortController();
    getRepositoryTree(repo, prefix, { signal: c.signal }).then(
      (next) => {
        if (!c.signal.aborted) setData(next);
      },
      (error) => {
        if (!c.signal.aborted) setFailure(error);
      },
    );
    return () => c.abort();
  }, [repo, prefix, attempt]);
  const parent = prefix.slice(0, prefix.lastIndexOf("/", prefix.length - 2) + 1);
  return (
    <Stack gap="sm">
      <Code style={{ overflowWrap: "anywhere" }}>
        {repo}/{prefix}
      </Code>
      {prefix && (
        <Button variant="subtle" onClick={() => onOpen(parent)}>
          {t("portal.up")}
        </Button>
      )}
      {failure ? (
        <Alert color="red" role="alert">
          {transferError(t, failure)}
          <Button
            size="xs"
            variant="default"
            onClick={() => {
              setFailure(undefined);
              setAttempt((n) => n + 1);
            }}
          >
            {t("common.retry")}
          </Button>
        </Alert>
      ) : null}
      {!failure && !data && <Loader size="sm" aria-label={t("portal.loading")} />}
      {data?.directories.map((dir) => (
        <Button
          key={dir}
          h="auto"
          py="xs"
          styles={{ label: { whiteSpace: "normal", overflowWrap: "anywhere" } }}
          variant="light"
          leftSection={<IconFolder size={16} />}
          onClick={() => onOpen(dir)}
        >
          {dir.slice(prefix.length)}
        </Button>
      ))}
      {data?.files.map((file) => (
        <Group key={file.path} justify="space-between" gap="xs" wrap="nowrap">
          <Text size="sm" style={{ overflowWrap: "anywhere", minWidth: 0 }}>
            {file.path.slice(prefix.length)}
          </Text>
          <Text size="xs" c="dimmed">
            {formatBytes(file.size)}
          </Text>
          <WebDownload repo={repo} path={file.path} size={file.size} format={format} compact />
        </Group>
      ))}
      {data && !data.directories.length && !data.files.length && (
        <Text size="sm">{t("common.empty")}</Text>
      )}
    </Stack>
  );
}
