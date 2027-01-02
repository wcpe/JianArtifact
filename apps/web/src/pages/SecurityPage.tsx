import { useCallback, useState, useEffect, useRef } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import {
  Alert,
  Anchor,
  Button,
  Card,
  Group,
  SimpleGrid,
  Stack,
  Text,
  TextInput,
  Title,
} from "@mantine/core";
import { IconRefresh, IconSearch } from "@tabler/icons-react";
import { useTranslation } from "react-i18next";
import {
  getSecurityCases,
  getSecurityEvents,
  getSecurityFindings,
  transitionSecurityCase,
  type SecurityCase,
} from "../api/endpoints";
import { useStepUp } from "../auth/StepUpModal";
import { useAuth } from "../auth/AuthContext";
import { RiskValue, RiskTable, SectionStatus, useInvestigation } from "./Investigation";
import { exactTime, formatUtcToLocal, localZone } from "../lib/timeFormat";

const fields = ["ip", "eventType", "digest", "outcome"] as const;
const empty = { ip: "", eventType: "", digest: "", outcome: "" };
interface ReturnState {
  filters: typeof empty;
  caseId: string;
  anchorY: number;
  userId: number;
}
export function SecurityPage() {
  const { user } = useAuth();
  return <Queue key={user?.id} userId={user?.id ?? 0} />;
}

function Queue({ userId }: { userId: number }) {
  const { t } = useTranslation();
  const location = useLocation(),
    navigate = useNavigate();
  // 只在同一身份的浏览器历史条目中还原筛选，不把来源 IP、摘要写入共享链接。
  const previous = location.state?.investigation as ReturnState | undefined;
  const initial = previous?.userId === userId ? previous : undefined;
  const [filters, apply] = useState(initial?.filters ?? empty);
  const [draft, edit] = useState(filters);
  const [busy, setBusy] = useState("");
  const [failed, setFailed] = useState(false);
  const stepUp = useStepUp();
  const readEvents = useCallback(async () => {
    const to = new Date();
    const from = new Date(to.getTime() - 86400000);
    const res = await getSecurityEvents({
      from: from.toISOString(),
      to: to.toISOString(),
      ip: filters.ip || undefined,
      eventType: filters.eventType || undefined,
      digest: filters.digest || undefined,
      outcome: filters.outcome || undefined,
      limit: 50,
    });
    return res.items;
  }, [filters]);
  const events = useInvestigation(readEvents);
  const cases = useInvestigation(getSecurityCases);
  const findings = useInvestigation(getSecurityFindings);
  const groups = [cases, findings, events];
  const retryRestricted = () => {
    for (const group of groups) if (group.error?.code === "recent_mfa_required") group.reload();
  };
  const refresh = () => groups.forEach((s) => s.reload());
  const restored = useRef(false);
  useEffect(() => {
    if (!initial || restored.current || !cases.data || findings.loading || events.loading) return;
    const link = document.getElementById("case-" + initial.caseId);
    if (!link) return;
    restored.current = true;
    link.focus({ preventScroll: true });
    const delta = link.getBoundingClientRect().top - initial.anchorY;
    if (delta) window.scrollBy(0, delta);
  }, [initial, cases.data, events.loading, findings.loading]);
  const act = async (c: SecurityCase, action: "claim" | "close") => {
    if (busy) return;
    setBusy(c.caseId);
    setFailed(false);
    try {
      await stepUp(() =>
        transitionSecurityCase(c.caseId, {
          action,
          targetVersion: c.targetVersion,
          reason: action === "close" ? t("risk.manualClose") : undefined,
          resolutionCode: action === "close" ? "resolved" : undefined,
        }),
      );
      cases.reload();
    } catch {
      setFailed(true);
    } finally {
      setBusy("");
    }
  };
  return (
    <Stack gap="md" miw={0} style={{ overflowWrap: "anywhere" }}>
      <Group justify="space-between">
        <Title order={2} size="h3">
          {t("risk.title")}
        </Title>
        <Button variant="default" leftSection={<IconRefresh size={16} />} onClick={refresh}>
          {t("risk.refresh")}
        </Button>
      </Group>
      {failed && <Alert color="red">{t("risk.actionError")}</Alert>}
      <Card withBorder>
        <Stack gap="sm">
          <Title order={3} size="h4">
            {t("risk.cases")}
          </Title>
          <SectionStatus state={cases} retryRestricted={retryRestricted} />
          {cases.data && ((!cases.error && !cases.loading) || cases.data.length > 0) && (
            <RiskTable
              headers={["case", "severity", "state", "version", "action"].map((k) =>
                t("risk." + k),
              )}
              rows={cases.data.map((c) => {
                const path = "/security/cases/" + encodeURIComponent(c.caseId);
                const action =
                  c.state === "open" ? "claim" : c.state === "claimed" ? "close" : null;
                return {
                  key: c.caseId,
                  cells: [
                    <Anchor
                      key="case"
                      id={"case-" + c.caseId}
                      component={Link}
                      to={path}
                      onClick={(e) => {
                        if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey || e.button !== 0)
                          return;
                        e.preventDefault();
                        const state = {
                          investigation: {
                            filters,
                            caseId: c.caseId,
                            userId,
                            anchorY: e.currentTarget.getBoundingClientRect().top,
                          },
                        };
                        void navigate("/security", { replace: true, state });
                        void navigate(path, { state });
                      }}
                    >
                      {c.title || c.caseId}
                    </Anchor>,
                    <RiskValue key="severity" value={c.severity} />,
                    <RiskValue key="state" value={c.state} />,
                    c.targetVersion,
                    action ? (
                      <Button
                        key="act"
                        color={action === "close" ? "red" : "blue"}
                        variant="light"
                        disabled={!!busy || !!cases.error || cases.loading}
                        loading={busy === c.caseId}
                        onClick={() => void act(c, action)}
                      >
                        {t("risk." + action)}
                      </Button>
                    ) : (
                      "—"
                    ),
                  ],
                };
              })}
              empty={t("risk.emptyCases")}
            />
          )}
        </Stack>
      </Card>
      <Card withBorder>
        <Stack gap="sm">
          <Title order={3} size="h4">
            {t("risk.findings")}
          </Title>
          <SectionStatus state={findings} retryRestricted={retryRestricted} />
          {findings.data &&
            ((!findings.error && !findings.loading) || findings.data.length > 0) && (
              <RiskTable
                headers={["rule", "severity", "subject", "summary", "case"].map((k) =>
                  t("risk." + k),
                )}
                rows={findings.data.map((f) => ({
                  key: f.findingId,
                  cells: [
                    f.ruleId + " v" + f.ruleVersion,
                    <RiskValue key="severity" value={f.severity} />,
                    f.subjectKey,
                    f.summary,
                    f.caseId ?? "—",
                  ],
                }))}
                empty={t("risk.emptyFindings")}
              />
            )}
        </Stack>
      </Card>
      <Card withBorder>
        <Stack gap="sm">
          <Title order={3} size="h4">
            {t("risk.events")}
          </Title>
          <Text size="xs" c="dimmed">
            {t("risk.localTime", { zone: localZone() })}
          </Text>
          <form
            onSubmit={(e) => {
              e.preventDefault();
              apply({ ...draft });
            }}
          >
            <SimpleGrid cols={{ base: 1, xs: 2, lg: 5 }} spacing="xs">
              {fields.map((key) => (
                <TextInput
                  key={key}
                  label={t("risk." + key)}
                  value={draft[key]}
                  onChange={(e) => edit({ ...draft, [key]: e.currentTarget.value })}
                />
              ))}
              <Button
                style={{ alignSelf: "end" }}
                leftSection={<IconSearch size={16} />}
                type="submit"
              >
                {t("risk.filter")}
              </Button>
            </SimpleGrid>
          </form>
          <SectionStatus state={events} retryRestricted={retryRestricted} />
          {events.data && ((!events.error && !events.loading) || events.data.length > 0) && (
            <RiskTable
              headers={["time", "eventType", "outcome", "subject", "ip", "errorCode"].map((k) =>
                t("risk." + k),
              )}
              rows={events.data.map((e) => ({
                key: e.eventId,
                cells: [
                  <time key="time" title={exactTime(e.occurredAt)}>
                    {formatUtcToLocal(e.occurredAt) || "—"}
                  </time>,
                  <RiskValue key="type" value={e.eventType} showCode />,
                  <RiskValue key="outcome" value={e.outcome} showCode />,
                  e.actorNameSnapshot ?? e.actorUserId ?? "—",
                  e.clientIp ?? "—",
                  e.errorCode ?? "—",
                ],
              }))}
              empty={t("risk.emptyEvents")}
            />
          )}
        </Stack>
      </Card>
    </Stack>
  );
}
