import { useCallback, useState, useEffect, type ReactNode } from "react";
import { Alert, Button, Card, Group, Loader, Stack, Table, Text } from "@mantine/core";
import { useMediaQuery } from "@mantine/hooks";
import { useTranslation } from "react-i18next";
import { ApiError } from "../api/client";
import { REFRESH_EVENT } from "../hooks/useAsync";
import { useStepUpModal } from "../auth/StepUpModal";
import { formatUtcToLocal } from "../lib/timeFormat";

interface QueryState<T> {
  loading: boolean;
  data?: T;
  error?: ApiError;
  received?: string;
}

// 同页各区独立取数。请求代次改变时忽略旧结果，权限拒绝立即清除受限内容。
export function useInvestigation<T>(read: () => Promise<T>) {
  const [round, bump] = useState(0);
  const reload = useCallback(() => bump((n) => n + 1), []);
  const [result, set] = useState<QueryState<T> & { read: typeof read }>({ read, loading: true });
  useEffect(() => {
    let current = true;
    window.addEventListener(REFRESH_EVENT, reload);
    set((prev) =>
      prev.read === read ? { ...prev, loading: true, error: undefined } : { read, loading: true },
    );
    void read()
      .then((data) => {
        if (data === null || data === undefined) throw new ApiError("invalid_response", "", 0);
        if (current) set({ read, loading: false, data, received: new Date().toISOString() });
      })
      .catch((e: unknown) => {
        if (!current) return;
        const error = e instanceof ApiError ? e : new ApiError("unknown", "", 0);
        set((prev) =>
          prev.read === read && (error.status === 0 || error.status >= 500)
            ? { ...prev, loading: false, error }
            : { read, error, loading: false },
        );
      });
    return () => {
      current = false;
      window.removeEventListener(REFRESH_EVENT, reload);
    };
  }, [read, round, reload]);
  const state: QueryState<T> = result.read === read ? result : { loading: true };
  return { ...state, reload };
}

export function SectionStatus({
  state,
  retryRestricted,
}: {
  state: QueryState<unknown> & { reload: () => void };
  retryRestricted?: () => void;
}) {
  const { t } = useTranslation();
  const { openStepUp } = useStepUpModal();
  const [checking, setChecking] = useState(false);
  const { error, loading, reload, received } = state;
  if (loading)
    return (
      <Group role="status" gap="xs">
        <Loader size="xs" />
        <Text size="sm">{t("risk.loading")}</Text>
      </Group>
    );
  if (!error) return null;
  const mfa = error.code === "recent_mfa_required";
  const key = mfa
    ? "require"
    : error.status === 403 || error.status === 401
      ? "denied"
      : error.code === "timeout" || error.status === 504 || error.status === 408
        ? "timeout"
        : "failure";
  const retry = async () => {
    if (!mfa) {
      reload();
      return;
    }
    setChecking(true);
    try {
      await openStepUp(error);
      (retryRestricted ?? reload)();
    } catch {
      // 用户取消或挑战失效时保留受限提示，不能把尚未授权的数据视作空结果。
    } finally {
      setChecking(false);
    }
  };
  return (
    <Alert role="alert" color="yellow">
      <Group justify="space-between" gap="xs">
        <Stack gap={3}>
          <Text size="sm">{t("risk." + key)}</Text>
          {received && (
            <Text size="sm">
              {t("risk.stale")} {t("risk.caseLoaded", { time: formatUtcToLocal(received) })}
            </Text>
          )}
          {mfa && retryRestricted && <Text size="sm">{t("risk.verifySections")}</Text>}
          <Text size="xs" c="dimmed">
            {error.code}
          </Text>
        </Stack>
        <Button size="sm" variant="light" loading={checking} onClick={() => void retry()}>
          {t(mfa ? "risk.verify" : "risk.retry")}
        </Button>
      </Group>
    </Alert>
  );
}

const codes: Record<string, string> = {
  "auth.attempt": "attempt",
  "auth.account_access_changed": "accessChanged",
  "auth.password_changed": "credentialChanged",
  "auth.session_created": "session",
  "protocol.write_denied": "writeDenied",
  "asset.change_committed": "assetChange",
  "asset.response_observed": "response",
  "admission.candidate_staged": "staged",
  denied: "deniedResult",
  failed: "failed",
  pending: "pending",
  succeeded: "succeeded",
  unknown: "unknown",
  ok: "succeeded",
  success: "succeeded",
  failure: "failed",
  open: "open",
  claimed: "claimed",
  closed: "closed",
  low: "low",
  medium: "medium",
  high: "high",
  critical: "critical",
};
export function RiskValue({ value, showCode = false }: { value: unknown; showCode?: boolean }) {
  const { t } = useTranslation();
  if (!value) return <>—</>;
  const code = String(value);
  if (!Object.hasOwn(codes, code)) return <>{code}</>;
  return (
    <>
      <span>{t("risk." + codes[code])}</span>
      {showCode && (
        <Text size="xs" c="dimmed" component="span" display="block">
          {code}
        </Text>
      )}
    </>
  );
}

type Row = { key: string; cells: ReactNode[] };
export function RiskTable({
  headers,
  rows,
  empty,
}: {
  headers: string[];
  rows: Row[];
  empty: string;
}) {
  const narrow = useMediaQuery("(max-width: 48em)", false, { getInitialValueInEffect: false });
  if (!rows.length)
    return (
      <Text size="sm" c="dimmed" role="status">
        {empty}
      </Text>
    );
  if (narrow)
    return (
      <Stack gap="xs">
        {rows.map((row) => (
          <Card key={row.key} withBorder padding="sm">
            <Stack gap="xs">
              {row.cells.map((cell, i) => (
                <div key={headers[i]}>
                  <Text c="dimmed" size="xs">
                    {headers[i]}
                  </Text>
                  <div>{cell}</div>
                </div>
              ))}
            </Stack>
          </Card>
        ))}
      </Stack>
    );
  return (
    <Table.ScrollContainer minWidth={720} type="native">
      <Table striped highlightOnHover verticalSpacing="xs" layout="fixed">
        <Table.Thead>
          <Table.Tr>
            {headers.map((header) => (
              <Table.Th key={header}>{header}</Table.Th>
            ))}
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {rows.map((row) => (
            <Table.Tr key={row.key}>
              {row.cells.map((cell, i) => (
                <Table.Td key={headers[i]}>{cell}</Table.Td>
              ))}
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Table.ScrollContainer>
  );
}
