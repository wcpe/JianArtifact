import {
  Alert,
  Badge,
  Box,
  Button,
  Group,
  Loader,
  Pagination,
  Paper,
  Select,
  Stack,
  Text,
  Title,
} from "@mantine/core";
import { IconRefresh } from "@tabler/icons-react";
import { useTranslation } from "react-i18next";
import { Link, useSearchParams } from "react-router-dom";
import { type ApiError } from "../api/client";
import { getMigrationReport } from "../api/endpoints";
import { PageShell } from "../app/PageShell";
import { useAuth } from "../auth/AuthContext";
import { useStepUpModal } from "../auth/StepUpModal";
import { dispatchRefresh, useAsync, useVisibleRefresh } from "../hooks/useAsync";
import { formatBytes } from "../lib/format";
import { formatUtcToLocal } from "../lib/timeFormat";
import {
  taskSources,
  taskPage,
  readSelectedTask,
  taskAuditPath,
  sourcePath,
  TASK_SIZE,
  type Phase,
  type TaskRow,
  type TaskSource,
} from "../lib/taskCenter";

const active = (phase: Phase) => phase === "queued" || phase === "running";
const attention = (phase: Phase) =>
  ["failed", "partial", "interrupted", "pending_restart", "unknown"].includes(phase);

function Problem({ error, reload }: { error: ApiError; reload: () => void }) {
  const { t } = useTranslation();
  const { openStepUp } = useStepUpModal();
  const verify = error.code === "recent_mfa_required";
  const label = verify
    ? "verify"
    : error.status === 401
      ? "anonymous"
      : error.status === 403
        ? "forbidden"
        : error.code === "invalid_task_data"
          ? "invalid"
          : "unavailable";
  const retry = () => {
    if (verify) void openStepUp(error).then(reload, () => {});
    else reload();
  };
  return (
    <Alert color="orange" role="alert">
      <Stack gap={6}>
        <Text size="sm">{t("tasks." + label)}</Text>
        <details>
          <summary>{t("tasks.technical")}</summary>
          <Text size="xs" style={{ overflowWrap: "anywhere" }}>
            {error.status || "—"} · {error.code} · {error.message}
          </Text>
        </details>
        {label !== "forbidden" && label !== "anonymous" && (
          <Button size="compact-sm" w="fit-content" variant="default" onClick={retry}>
            {t(verify ? "tasks.verifyNow" : "tasks.retry")}
          </Button>
        )}
      </Stack>
    </Alert>
  );
}

function MigrationProgress({ id }: { id: string }) {
  const { t } = useTranslation();
  const state = useAsync(() => getMigrationReport(Number(id)), [id]);
  const error = state.refreshError ?? state.error;
  useVisibleRefresh(() => {
    if (!error && state.data?.status === "running" && !state.refreshing) state.reload();
  }, 8000);
  if (error) return <Problem error={error} reload={state.reload} />;
  if (state.loading) return <Loader size="xs" />;
  const raw = state.data?.totals;
  const [copied, skipped, failed] = [raw?.copied, raw?.skipped, raw?.failed];
  if (
    !raw ||
    typeof copied !== "number" ||
    typeof skipped !== "number" ||
    typeof failed !== "number"
  )
    return <Text size="xs">{t("tasks.noProgress")}</Text>;
  return (
    <Text size="sm" c={failed ? "red" : undefined}>
      {failed > 0 && copied + skipped > 0 ? t("tasks.partial") + " · " : ""}
      {t("tasks.counts", { copied, skipped, failed })}
    </Text>
  );
}

function Row({ row }: { row: TaskRow }) {
  const { t } = useTranslation();
  const [params, set] = useSearchParams();
  const key = row.source + ":" + row.id;
  const selected = params.get("task") === key;
  const toggle = () => {
    const next = new URLSearchParams(params);
    if (selected) next.delete("task");
    else next.set("task", key);
    set(next, { replace: true });
  };
  const count = row.progress;
  const unit = count?.bytes ? formatBytes : String;
  return (
    <Paper
      withBorder
      p="sm"
      radius="sm"
      data-task-state={row.status}
      style={{ minWidth: 0, overflowWrap: "anywhere" }}
    >
      <Group gap="sm" justify="space-between">
        <Group gap="xs" style={{ minWidth: 0, flex: 1 }}>
          <Badge
            color={
              attention(row.status)
                ? "orange"
                : row.status === "done"
                  ? "green"
                  : active(row.status)
                    ? "blue"
                    : "gray"
            }
          >
            {t("tasks." + row.status)}
          </Badge>
          <Text fw={600} size="sm">
            {row.id}
          </Text>
          {count && (
            <Text size="sm">
              {unit(count.current)} / {unit(count.total)}
            </Text>
          )}
          <Text size="xs" c="dimmed">
            {formatUtcToLocal(row.changed ?? row.created) || "—"}
          </Text>
        </Group>
        <Button
          size="compact-sm"
          variant="subtle"
          aria-expanded={selected}
          aria-label={t(selected ? "tasks.close" : "tasks.details") + " " + row.id}
          onClick={toggle}
        >
          {t(selected ? "tasks.close" : "tasks.details")}
        </Button>
      </Group>
      {selected && (
        <Stack mt="xs" gap="xs">
          <Text size="xs">
            {t("tasks.raw")} · {row.raw}
          </Text>
          {row.detail && (
            <Text size="sm" c="red">
              {row.detail}
            </Text>
          )}
          {row.source === "migration" && <MigrationProgress id={row.id} />}
          <Text size="sm">{t("tasks.help_" + row.source)}</Text>
          <Group gap="xs">
            <Button component={Link} to={sourcePath(row)} size="xs">
              {t("tasks.sourcePage")}
            </Button>
            <Button component={Link} to={taskAuditPath(row)} variant="default" size="xs">
              {t("tasks.audit")}
            </Button>
          </Group>
        </Stack>
      )}
    </Paper>
  );
}

function SelectedTask({ source, id }: { source: TaskSource; id: string }) {
  const { t } = useTranslation();
  const state = useAsync(() => readSelectedTask(source, id), [source, id]);
  const error = state.refreshError ?? state.error;
  useVisibleRefresh(() => {
    if (!error && !state.loading && !state.refreshing && state.data && active(state.data.status))
      state.reload();
  }, 8000);
  if (error) return <Problem error={error} reload={state.reload} />;
  return state.data ? (
    <Row row={state.data} />
  ) : (
    <Loader size="xs" aria-label={t("tasks.loading")} />
  );
}

function Section({
  source,
  page,
  riskOnly,
}: {
  source: TaskSource;
  page: number;
  riskOnly: boolean;
}) {
  const { t } = useTranslation();
  const [params, set] = useSearchParams();
  const state = useAsync(() => taskPage(source, page), [source, page]);
  const error = state.refreshError ?? state.error;
  const current = state.data;
  const selection = params.get("task") ?? "";
  const id = selection.startsWith(source + ":") ? selection.slice(source.length + 1) : "";
  const showSelected = source !== "job" && !!id && !current?.rows.some((r) => r.id === id);
  const rows = current?.rows.filter((r) => r.id === id || !riskOnly || attention(r.status)) ?? [];
  const pageCount = Math.ceil((current?.total ?? 0) / TASK_SIZE);
  const live = current?.rows.some((r) => active(r.status));
  useVisibleRefresh(
    () => {
      if (!error && !state.loading && !state.refreshing) state.reload();
    },
    live ? 8000 : 60000,
  );
  const change = (n: number) => {
    const next = new URLSearchParams(params);
    next.set(source + "Page", String(n));
    next.delete("task");
    set(next);
  };
  return (
    <Stack gap={8} component="section" aria-label={t("tasks." + source)} style={{ minWidth: 0 }}>
      <Group justify="space-between" gap="xs">
        <Title order={3} size="md">
          {t("tasks." + source)}
        </Title>
        {!error && current && (
          <Text size="xs" c="dimmed">
            {t("tasks.at")} {formatUtcToLocal(current.at)}
          </Text>
        )}
      </Group>
      {error ? (
        <Problem error={error} reload={state.reload} />
      ) : !current ? (
        <Loader aria-label={t("tasks.loading")} size="xs" />
      ) : (
        <>
          {showSelected && <SelectedTask key={id} source={source} id={id} />}
          {!rows.length && !showSelected && (
            <Text size="sm" c="dimmed">
              {t(riskOnly ? "tasks.noAttention" : "tasks.empty")}
            </Text>
          )}
          {rows.map((row) => (
            <Row key={row.id} row={row} />
          ))}
          {source !== "job" && (pageCount > 1 || page > 1) && (
            <Group justify="space-between">
              <Text size="xs">{t("tasks.total", { count: current.total })}</Text>
              {page > pageCount ? (
                <Button variant="default" size="xs" onClick={() => change(1)}>
                  {t("portal.firstPage")}
                </Button>
              ) : (
                <Pagination
                  value={page}
                  onChange={change}
                  total={pageCount}
                  size="sm"
                  siblings={0}
                />
              )}
            </Group>
          )}
        </>
      )}
    </Stack>
  );
}

export function TaskCenterPage() {
  const { t } = useTranslation();
  const { user } = useAuth();
  const [params, set] = useSearchParams();
  const selected = taskSources.find((k) => k === params.get("source")) ?? "all";
  const riskOnly = params.get("risk") === "1";
  const change = (key: string, value: string) => {
    const next = new URLSearchParams(params);
    if (value) next.set(key, value);
    else next.delete(key);
    next.delete("task");
    set(next);
  };
  return (
    <PageShell testId="task-center" gap={12}>
      <Group gap="xs">
        <Select
          aria-label={t("tasks.source")}
          size="sm"
          w={175}
          allowDeselect={false}
          value={selected}
          onChange={(v) => change("source", v === "all" ? "" : (v ?? ""))}
          data={["all", ...taskSources].map((k) => ({ value: k, label: t("tasks." + k) }))}
        />
        <Button
          variant={riskOnly ? "filled" : "default"}
          aria-pressed={riskOnly}
          size="sm"
          onClick={() => change("risk", riskOnly ? "" : "1")}
        >
          {t("tasks.risk")}
        </Button>
        <Button
          leftSection={<IconRefresh size={16} />}
          variant="light"
          size="sm"
          onClick={() => dispatchRefresh()}
        >
          {t("tasks.refresh")}
        </Button>
      </Group>
      <Box style={{ flex: 1, minHeight: 0, overflowY: "auto" }}>
        <Stack gap="lg">
          <Text size="sm" c="dimmed">
            {t("tasks.note")}
          </Text>
          {taskSources
            .filter((k) => selected === "all" || selected === k)
            .map((source) => {
              const n = Number(params.get(source + "Page"));
              const page = Number.isSafeInteger(n) && n > 0 ? n : 1;
              return (
                <Section
                  key={[user?.id, source, page].join(":")}
                  source={source}
                  page={page}
                  riskOnly={riskOnly}
                />
              );
            })}
        </Stack>
      </Box>
    </PageShell>
  );
}
