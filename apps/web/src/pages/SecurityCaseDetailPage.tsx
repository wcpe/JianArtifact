import {
  Badge,
  Button,
  Card,
  Divider,
  Group,
  SimpleGrid,
  Stack,
  Tabs,
  Text,
  Title,
} from "@mantine/core";
import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useLocation, useNavigate, useParams } from "react-router-dom";
import {
  getSecurityCase,
  getSecurityCaseSection,
  markSecurityCaseRead,
  type SecurityCaseSectionKind,
} from "../api/endpoints";
import { useAuth } from "../auth/AuthContext";
import { RiskTable, RiskValue, SectionStatus, useInvestigation } from "./Investigation";
import { formatUtcToLocal, localZone } from "../lib/timeFormat";

const sections = ["timeline", "uploads", "identity", "actions-evidence"] as const;
type Field = [string, string];
const timeline: Field[] = [
  ["time", "occurredAt"],
  ["event", "eventType"],
  ["outcome", "outcome"],
  ["errorCode", "errorCode"],
  ["source", "clientIp"],
  ["linkKind", "linkKind"],
];
const uploads: Field[] = [
  ["path", "canonicalPath"],
  ["repo", "repository"],
  ["digest", "digest"],
  ["size", "sizeBytes"],
  ["version", "targetVersion"],
];
const identity: Field[] = [
  ["subject", "actorName"],
  ["credential", "credentialId"],
  ["auth", "authMethod"],
  ["source", "clientIp"],
  ["count", "events"],
];
const finding: Field[] = [
  ["rule", "ruleId"],
  ["severity", "severity"],
  ["subject", "subjectKey"],
  ["summary", "summary"],
];
const links: Field[] = [
  ["event", "eventId"],
  ["linkKind", "linkKind"],
  ["linkedBy", "linkedBy"],
];
const evidence: Field[] = [
  ["hold", "holdId"],
  ["digest", "digest"],
  ["bytes", "byteState"],
  ["state", "state"],
];
const timestamps = (value: unknown) => {
  if (typeof value === "number") {
    const date = new Date(value * 1000);
    return Number.isFinite(date.getTime()) ? formatUtcToLocal(date.toISOString()) : "—";
  }
  return typeof value === "string" ? formatUtcToLocal(value) : "—";
};

function Fields({ cols, rows }: { cols: Field[]; rows: unknown[] }) {
  const { t } = useTranslation();
  return (
    <RiskTable
      headers={cols.map(([title]) => t("risk." + title))}
      empty={t("risk.empty")}
      rows={rows.map((raw, i) => {
        const row = raw as Record<string, unknown>;
        return {
          key: String(i),
          cells: cols.map(([, key]) => {
            const value = row[key];
            if (key === "occurredAt") return timestamps(value);
            if (["eventType", "outcome", "severity", "state"].includes(key))
              return (
                <RiskValue
                  key={key}
                  value={value}
                  showCode={key === "eventType" || key === "outcome"}
                />
              );
            return value == null || value === "" ? "—" : String(value);
          }),
        };
      })}
    />
  );
}

function Section({ id, kind }: { id: string; kind: SecurityCaseSectionKind }) {
  const read = useCallback(() => getSecurityCaseSection(id, kind), [id, kind]);
  const state = useInvestigation(read);
  return (
    <Stack>
      <SectionStatus state={state} />
      {state.data && kind === "actions-evidence" && (
        <>
          <Fields
            cols={[["finding", "findingId"], ...finding.filter(([, key]) => key !== "subjectKey")]}
            rows={state.data.findings ?? []}
          />
          <Fields cols={evidence} rows={state.data.holds ?? []} />
        </>
      )}
      {state.data && kind !== "actions-evidence" && (
        <Fields
          cols={kind === "timeline" ? timeline : kind === "uploads" ? uploads : identity}
          rows={state.data.items ?? []}
        />
      )}
    </Stack>
  );
}

export function SecurityCaseDetailPage() {
  const { caseId = "" } = useParams();
  const { user } = useAuth();
  return <CaseView key={JSON.stringify([caseId, user?.id])} id={caseId} />;
}

function CaseView({ id }: { id: string }) {
  const { t } = useTranslation();
  const loc = useLocation(),
    navigate = useNavigate();
  const read = useCallback(() => getSecurityCase(id), [id]);
  const state = useInvestigation(read);
  const detail = state.data,
    c = detail?.case;
  const [tab, setTab] = useState<SecurityCaseSectionKind>("timeline");
  useEffect(() => {
    if (c) void markSecurityCaseRead(id, { seenVersion: c.targetVersion }).catch(() => undefined);
  }, [id, c]);
  return (
    <Stack miw={0} style={{ overflowWrap: "anywhere" }}>
      <Group>
        <Button
          variant="default"
          onClick={() => {
            if (loc.state?.investigation) void navigate(-1);
            else void navigate("/security");
          }}
        >
          {t("risk.back")}
        </Button>
        <Title order={2} size="h3">
          {t("risk.caseTitle")}
        </Title>
      </Group>
      <SectionStatus state={state} />
      {detail && c && (
        <>
          <Card withBorder>
            <Group mb="sm">
              <Text fw={600}>{c.caseId}</Text>
              <Badge
                color={
                  c.severity === "critical" ? "red" : c.severity === "high" ? "orange" : "blue"
                }
              >
                <RiskValue value={c.severity} />
              </Badge>
              <Badge variant="outline">
                <RiskValue value={c.state} />
              </Badge>
            </Group>
            <SimpleGrid cols={{ base: 1, sm: 2 }}>
              {[
                ["caption", c.title],
                ["reason", c.reason],
                ["created", timestamps(c.createdUnix)],
                ["version", c.targetVersion],
              ].map(([key, value]) => (
                <div key={key}>
                  <Text size="xs" c="dimmed">
                    {t("risk." + key)}
                  </Text>
                  <Text size="sm">{value || "—"}</Text>
                </div>
              ))}
            </SimpleGrid>
          </Card>
          <Text size="xs" c="dimmed">
            {t("risk.localTime", { zone: localZone() })}
          </Text>
          <Divider label={t("risk.links")} />
          <Fields cols={finding} rows={detail.findings ?? []} />
          <Fields cols={links} rows={detail.links ?? []} />
          <Tabs
            value={tab}
            onChange={(v) => {
              if (v) setTab(v as SecurityCaseSectionKind);
            }}
            keepMounted={false}
          >
            <Tabs.List>
              {sections.map((kind) => (
                <Tabs.Tab key={kind} value={kind}>
                  {t("risk." + kind)}
                </Tabs.Tab>
              ))}
            </Tabs.List>
            {sections.map((kind) => (
              <Tabs.Panel key={kind} value={kind} pt="sm">
                <Section id={id} kind={kind} />
              </Tabs.Panel>
            ))}
          </Tabs>
        </>
      )}
    </Stack>
  );
}
