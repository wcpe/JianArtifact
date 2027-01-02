// 访问令牌：列表 + 新建（明文仅回显一次）+ 吊销。
import {
  Alert,
  Badge,
  Box,
  Button,
  Code,
  Group,
  Modal,
  Select,
  Stack,
  Table,
  Text,
  TextInput,
} from "@mantine/core";
import { useForm } from "@mantine/form";
import { useDisclosure, useMediaQuery } from "@mantine/hooks";
import { IconClock, IconHistory, IconKey, IconPlus, IconTrash } from "@tabler/icons-react";
import { EmptyState } from "@jianartifact/ui";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { PageShell } from "../app/PageShell";
import { AsyncBoundary } from "../components/AsyncBoundary";
import { CopyTextButton } from "../components/CopyTextButton";
import { OpsHelpButton, OpsKpiBand } from "../components/ops/OpsKit";
import { createToken, deleteToken, listTokens } from "../api/endpoints";
import type { TokenCreated } from "../api/types";
import { useAsync } from "../hooks/useAsync";
import { confirmDanger, notifyError, notifySuccess } from "../lib/feedback";
import { formatUtcToLocal, formatUtcToLocalDate, parseUtc } from "../lib/timeFormat";

/** 过期提醒阈值：距过期不足 7 天（含）视为「即将过期」，与契约默认 30 天有效期配套。 */
const EXPIRY_SOON_THRESHOLD_MS = 7 * 24 * 60 * 60 * 1000;

/** 令牌有效期可选档位（天）；契约上限 90，默认 30。 */
const EXPIRES_DAY_OPTIONS = [7, 30, 60, 90] as const;

/** 过期状态：never = 无过期时间（旧凭据未设有效期）；soon = 7 天内过期；expired = 已过期。 */
export type TokenExpiryState = "never" | "valid" | "soon" | "expired";

/**
 * 依据过期时间判定令牌过期状态。
 * 时间比较基于毫秒时间戳，与具体时区无关——expiresAt 一律按 UTC 解析，
 * 与 now 的差值即为真实剩余时长，不受浏览器本地时区影响。
 */
export function tokenExpiryState(
  expiresAt: string | null | undefined,
  now: Date,
): TokenExpiryState {
  if (!expiresAt) return "never";
  const date = parseUtc(expiresAt);
  if (!date) return "valid";
  const diff = date.getTime() - now.getTime();
  if (diff < 0) return "expired";
  if (diff <= EXPIRY_SOON_THRESHOLD_MS) return "soon";
  return "valid";
}

/** 距过期剩余天数（向下取整），供「N 天内过期」文案使用。 */
export function daysUntilExpiry(expiresAt: string, now: Date): number {
  const date = parseUtc(expiresAt);
  if (!date) return 0;
  return Math.max(0, Math.floor((date.getTime() - now.getTime()) / (24 * 60 * 60 * 1000)));
}

export function TokensPage() {
  const { t } = useTranslation();
  const state = useAsync(listTokens, [], { cacheKey: "tokens:list" });
  // 顶部概览带口径：直接由当前列表派生，保证与表格同源；数据未就绪时显示「—」而不是假 0。
  // 概览带只取日期（`formatUtcToLocalDate`）：完整时间戳在窄屏会被 ellipsis 截成「2026-0…」，
  // 表格里仍保留完整时刻。
  const tokens = state.data?.items ?? [];
  const ready = state.data !== null;
  // 窄屏（< 48em）：4 列在 390px 下会把创建时间压成两行，操作按钮也只剩竖排空间。
  const isNarrow = useMediaQuery("(max-width: 48em)") ?? false;
  const latest = tokens.length
    ? formatUtcToLocalDate(
        tokens.reduce((max, tk) => (tk.createdAt > max.createdAt ? tk : max)).createdAt,
      )
    : "—";
  const earliest = tokens.length
    ? formatUtcToLocalDate(
        tokens.reduce((min, tk) => (tk.createdAt < min.createdAt ? tk : min)).createdAt,
      )
    : "—";
  const [createOpened, createModal] = useDisclosure(false);
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<TokenCreated | null>(null);

  const form = useForm({
    // 有效期默认 30 天，与契约默认口径一致；用户可改选 7/60/90。
    initialValues: { name: "", expiresDays: "30" },
    validate: { name: (v) => (v.trim() ? null : t("tokens.name")) },
  });

  const handleCreate = form.onSubmit((values) => {
    setCreating(true);
    // Select 的取值恒为有限档位之一；解析失败时回退 undefined，后端按契约默认 30 天。
    const parsedDays = Number.parseInt(values.expiresDays, 10);
    createToken(values.name, Number.isNaN(parsedDays) ? undefined : parsedDays)
      .then((token) => {
        createModal.close();
        form.reset();
        setCreated(token);
        state.reload();
      })
      .catch(notifyError)
      .finally(() => setCreating(false));
  });

  const handleRevoke = (id: number, name: string) => {
    confirmDanger({
      title: t("tokens.revoke"),
      message: t("tokens.deleteConfirm", { name }),
      confirmLabel: t("tokens.revoke"),
      cancelLabel: t("common.cancel"),
      onConfirm: () => {
        deleteToken(id)
          .then(() => {
            notifySuccess(t("tokens.revoked"));
            state.reload();
          })
          .catch(notifyError);
      },
    });
  };

  return (
    <>
      {/* 列表页统一范式：页头操作固定，表格在视口内滚动 + 表头吸顶。 */}
      <PageShell>
        <Stack gap="md" style={{ flex: 1, minHeight: 0 }}>
          {/* 顶部概览带：页内大标题移除后，由它承担原来标题的视觉重量——左侧是当前
              用户名下令牌的构成（口径来自当前列表，未就绪时显示「—」而不是假的 0），
              右侧是唯一的主操作。 */}
          <OpsKpiBand
            variant="strip"
            label={t("tokens.summaryLabel")}
            // 窄屏单列：签发日期（10 字符）在 2 列布局里会被 ellipsis 截断，单列才放得下。
            // 窄屏 2 列：原来 base:1 让三个指标竖着堆三行、独占近半屏；
            // 3 列会把 2026-01-22 这类完整日期裁掉（实测 scrollWidth 107 > 90），故用 2 列。
            cols={isNarrow ? { base: 2, xs: 2 } : { base: 1, xs: 2, sm: 3 }}
            items={[
              {
                label: t("tokens.summaryTotal"),
                value: ready ? String(tokens.length) : "—",
                icon: <IconKey size={16} />,
                hint: t("tokens.summaryHint"),
              },
              {
                label: t("tokens.summaryLatest"),
                value: ready && tokens.length ? latest : "—",
                icon: <IconClock size={16} />,
                hint: t("tokens.summaryHint"),
              },
              {
                label: t("tokens.summaryEarliest"),
                value: ready && tokens.length ? earliest : "—",
                icon: <IconHistory size={16} />,
                hint: t("tokens.summaryHint"),
              },
            ]}
            actions={
              <>
                {/* 使用与安全说明搬到工具栏按钮上（气泡里），不再占页面布局。 */}
                <OpsHelpButton
                  title={t("tokens.usageTitle")}
                  items={[
                    {
                      label: t("tokens.usageAuthLabel", { defaultValue: "如何认证" }),
                      value: t("tokens.usageAuth"),
                    },
                    {
                      label: t("tokens.usageOnceLabel", { defaultValue: "明文只显示一次" }),
                      value: t("tokens.usageOnce"),
                    },
                    {
                      label: t("tokens.usageRevokeLabel", { defaultValue: "吊销即失效" }),
                      value: t("tokens.usageRevoke"),
                    },
                    {
                      label: t("tokens.usageScopeLabel", { defaultValue: "权限范围" }),
                      value: t("tokens.usageScope"),
                    },
                  ]}
                />
                <Button leftSection={<IconPlus size={14} />} onClick={createModal.open}>
                  {t("tokens.create")}
                </Button>
              </>
            }
          />

          <Box style={{ flex: 1, minHeight: 0, overflowY: "auto" }}>
            <AsyncBoundary state={state}>
              {(list) =>
                list.items.length === 0 ? (
                  <EmptyState message={t("tokens.empty")} />
                ) : (
                  <Table
                    striped={!isNarrow}
                    withRowBorders
                    highlightOnHover
                    stickyHeader
                    verticalSpacing={isNarrow ? "md" : "xs"}
                  >
                    <Table.Thead>
                      <Table.Tr>
                        {/* 窄屏只留「名称 + 操作」：4 列在 390px 下会把创建时间压成两行；
                            id 与创建时间落到名称下方副文本，操作按钮也一并挪到那里（全宽排布）。 */}
                        {isNarrow ? null : <Table.Th>{t("tokens.id")}</Table.Th>}
                        <Table.Th>{t("tokens.name")}</Table.Th>
                        {isNarrow ? null : <Table.Th>{t("tokens.createdAt")}</Table.Th>}
                        {isNarrow ? null : <Table.Th>{t("tokens.expiresAt")}</Table.Th>}
                        {isNarrow ? null : <Table.Th>{t("common.actions")}</Table.Th>}
                      </Table.Tr>
                    </Table.Thead>
                    <Table.Tbody>
                      {list.items.map((token) => {
                        // 过期状态在行渲染内就地判定：now 取渲染时刻一次即可，
                        // 页面非实时刷新，与 createdAt 列的口径一致。
                        const now = new Date();
                        const expiry = tokenExpiryState(token.expiresAt, now);
                        // 状态徽标：仅「即将过期 / 已过期」需要警示，其余状态不额外着色。
                        const expiryBadge =
                          expiry === "expired" ? (
                            <Badge color="red" variant="light" size="sm">
                              {t("tokens.expiredBadge")}
                            </Badge>
                          ) : expiry === "soon" ? (
                            <Badge color="yellow" variant="light" size="sm">
                              {t("tokens.expirySoonBadge", {
                                days: daysUntilExpiry(token.expiresAt ?? "", now),
                              })}
                            </Badge>
                          ) : null;
                        // 过期时间的文本展示：未设有效期（过渡期旧凭据）显示「永不过期」。
                        const expiryText = token.expiresAt
                          ? isNarrow
                            ? formatUtcToLocalDate(token.expiresAt)
                            : formatUtcToLocal(token.expiresAt)
                          : t("tokens.neverExpires");
                        const revoke = (
                          <Button
                            size={isNarrow ? "xs" : "compact-xs"}
                            variant="subtle"
                            color="red"
                            leftSection={<IconTrash size={14} />}
                            onClick={() => handleRevoke(token.id, token.name)}
                            aria-label={t("tokens.revokeNamed", { name: token.name })}
                          >
                            {t("tokens.revoke")}
                          </Button>
                        );
                        return (
                          <Table.Tr key={token.id}>
                            {isNarrow ? null : <Table.Td>{token.id}</Table.Td>}
                            <Table.Td>
                              <Stack gap={isNarrow ? 12 : 4}>
                                <Text size="sm">{token.name}</Text>
                                {isNarrow ? (
                                  <Text size="xs" c="dimmed" truncate>
                                    #{token.id} · {formatUtcToLocal(token.createdAt)}
                                  </Text>
                                ) : null}
                                {/* 窄屏折叠：过期时间与状态徽标并入名称下方副文本，
                                    避免在 390px 宽度下为单列信息再占一整列。 */}
                                {isNarrow ? (
                                  <Group gap={6} wrap="nowrap">
                                    <Text size="xs" c="dimmed" truncate>
                                      {t("tokens.expiresAtShort")} {expiryText}
                                    </Text>
                                    {expiryBadge}
                                  </Group>
                                ) : null}
                                {/* 操作按钮必须包在 Group 里：Stack 默认 align="stretch" 会把按钮
                                    拉满整行、文字居中，看起来像一条居中的空按钮。 */}
                                {isNarrow ? <Group gap={8}>{revoke}</Group> : null}
                              </Stack>
                            </Table.Td>
                            {isNarrow ? null : (
                              <Table.Td>{formatUtcToLocal(token.createdAt)}</Table.Td>
                            )}
                            {isNarrow ? null : (
                              <Table.Td>
                                <Group gap={6} wrap="nowrap">
                                  <Text size="sm">{expiryText}</Text>
                                  {expiryBadge}
                                </Group>
                              </Table.Td>
                            )}
                            {isNarrow ? null : <Table.Td>{revoke}</Table.Td>}
                          </Table.Tr>
                        );
                      })}
                    </Table.Tbody>
                  </Table>
                )
              }
            </AsyncBoundary>
          </Box>
        </Stack>
      </PageShell>

      <Modal opened={createOpened} onClose={createModal.close} title={t("tokens.create")}>
        <form onSubmit={handleCreate}>
          <TextInput label={t("tokens.name")} withAsterisk {...form.getInputProps("name")} />
          {/* 有效期档位取自契约约束（默认 30、上限 90），allowDeselect=false 保证恒有取值，
              不会产生 undefined 落回默认档之外的歧义。 */}
          <Select
            mt="sm"
            label={t("tokens.expiresDaysLabel")}
            data={EXPIRES_DAY_OPTIONS.map((days) => ({
              value: String(days),
              label: t("tokens.expiresDaysOption", { days }),
            }))}
            allowDeselect={false}
            {...form.getInputProps("expiresDays")}
          />
          <Group justify="flex-end" mt="md">
            <Button variant="default" onClick={createModal.close}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" loading={creating}>
              {t("common.create")}
            </Button>
          </Group>
        </form>
      </Modal>

      <Modal
        opened={created !== null}
        onClose={() => setCreated(null)}
        title={t("tokens.plaintextTitle")}
      >
        <Alert color="yellow" variant="light" mb="sm">
          {t("tokens.plaintextHint")}
        </Alert>
        <Group justify="space-between" wrap="nowrap">
          <Code style={{ wordBreak: "break-all" }}>{created?.token}</Code>
          <CopyTextButton value={created?.token ?? ""} />
        </Group>
        {/* 回显过期时间：明文关闭后无法再看令牌，但过期时间是列表可查的非敏感信息，
            此处一并展示便于当场核对所选有效期是否生效。 */}
        {created?.expiresAt ? (
          <Text size="sm" c="dimmed" mt="sm">
            {t("tokens.plaintextExpiresAt", { at: formatUtcToLocal(created.expiresAt) })}
          </Text>
        ) : null}
        <Group justify="flex-end" mt="md">
          <Button onClick={() => setCreated(null)}>{t("common.close")}</Button>
        </Group>
      </Modal>
    </>
  );
}
