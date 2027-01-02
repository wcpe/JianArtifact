import { useEffect, useRef, useState } from "react";
import { Alert, Button, Code, Group, Modal, Stack, Text, TextInput } from "@mantine/core";
import { useTranslation } from "react-i18next";
import type { AssetOperationTarget, DeletePreview } from "../../api/types";
import { ApiError } from "../../api/client";
import { previewDeletion, applyAssetOperation, deleteRepository } from "../../api/endpoints";
import { notifyError } from "../../lib/feedback";
import { formatBytes } from "../../lib/format";

interface Props {
  name: string;
  targets?: AssetOperationTarget[];
  onClose: () => void;
  onDone: (affected: number) => void;
}

function Paths({ label, items }: { label: string; items: string[] }) {
  if (!items.length) return null;
  return (
    <Stack gap={4}>
      <Text size="sm" fw={600}>
        {label} · {items.length}
      </Text>
      <Stack
        gap={3}
        mah="18dvh"
        style={{ overflowY: "auto" }}
        role="region"
        aria-label={label}
        tabIndex={0}
      >
        {items.map((path, i) => (
          <Code key={i} style={{ overflowWrap: "anywhere", whiteSpace: "pre-wrap" }}>
            {path}
          </Code>
        ))}
      </Stack>
    </Stack>
  );
}

// DELETE 和制品操作均只允许从已加载的预览发起，重试按钮只会重新读取计划。
export function DeletePlan({ name, targets, onClose, onDone }: Props) {
  const { t } = useTranslation();
  const [plan, setPlan] = useState<DeletePreview>();
  const [attempt, reload] = useState(0);
  const [typed, type] = useState("");
  const [problem, setProblem] = useState("");
  const [saving, setSaving] = useState(false);
  const submitted = useRef(false);
  useEffect(() => {
    const controller = new AbortController();
    setPlan(undefined);
    setProblem("");
    type("");
    previewDeletion(name, targets, controller.signal)
      .then((result) => {
        if (controller.signal.aborted) return;
        if (!result.revision || !result.repository || result.deleted !== result.paths.length) {
          setProblem(t("deletion.failed"));
          return;
        }
        setPlan(result);
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted) return;
        setProblem(
          err instanceof ApiError
            ? err.code === "operation_limit"
              ? t("deletion.limit")
              : err.message
            : t("deletion.failed"),
        );
      });
    return () => controller.abort();
  }, [name, targets, attempt, t]);
  const verify = !!plan && !targets && plan.deleted > 0;
  const ready = plan && (!verify || typed === plan.repository);
  async function confirm() {
    if (!plan || !ready || submitted.current) return;
    submitted.current = true;
    setSaving(true);
    try {
      if (targets) {
        const res = await applyAssetOperation(name, {
          action: "delete",
          targets,
          revision: plan.revision,
        });
        onDone(res.affected);
      } else {
        await deleteRepository(name, plan.revision);
        onDone(plan.deleted);
      }
      onClose();
    } catch (err) {
      if (err instanceof ApiError && err.code === "delete_preview_changed") {
        setPlan(undefined);
        type("");
        setProblem(t("deletion.blocked"));
      } else {
        notifyError(err);
        onClose();
      }
    } finally {
      submitted.current = false;
      setSaving(false);
    }
  }
  return (
    <Modal
      opened
      centered
      size="lg"
      title={t("deletion.title")}
      onClose={() => {
        if (!submitted.current) onClose();
      }}
      withCloseButton={!saving}
      closeOnClickOutside={!saving}
      closeOnEscape={!saving}
    >
      <Stack gap="sm" style={{ overflowWrap: "anywhere" }}>
        <Text fw={600}>{plan?.repository ?? name}</Text>
        {problem ? (
          <Alert color="red" role="alert">
            {problem}
          </Alert>
        ) : !plan ? (
          <Text role="status">{t("deletion.loading")}</Text>
        ) : (
          <>
            <Text size="sm">
              {plan.format} · {plan.type} ·{" "}
              {t("deletion.scope", { count: plan.deleted, size: formatBytes(plan.bytes) })}
            </Text>
            <Alert color="red">
              {t("deletion.permanent")}
              {!targets && <Text size="sm">{t("deletion.drop", { count: plan.aclCount })}</Text>}
            </Alert>
            {targets ? (
              <Paths label={t("deletion.selected")} items={targets.map((x) => x.path)} />
            ) : (
              <Paths label={t("deletion.aliases")} items={plan.aliases} />
            )}
            <Paths label={t("deletion.files")} items={plan.paths} />
            <Paths label={t("deletion.rewrites")} items={plan.rewrites} />
            {verify && (
              <TextInput
                autoComplete="off"
                label={t("deletion.typeName")}
                value={typed}
                disabled={saving}
                onChange={(e) => type(e.currentTarget.value)}
              />
            )}
          </>
        )}
        <Group justify="flex-end" gap="sm">
          <Button variant="default" onClick={onClose} disabled={saving} data-autofocus>
            {t("common.cancel")}
          </Button>
          {problem ? (
            <Button onClick={() => reload((n) => n + 1)}>{t("deletion.retry")}</Button>
          ) : (
            plan && (
              <Button
                color="red"
                disabled={!ready || saving}
                loading={saving}
                onClick={() => void confirm()}
              >
                {t(targets ? "deletion.assets" : "deletion.repo")}
              </Button>
            )
          )}
        </Group>
      </Stack>
    </Modal>
  );
}
