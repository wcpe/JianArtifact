import {
  ActionIcon,
  Alert,
  Badge,
  Button,
  Group,
  Modal,
  SegmentedControl,
  Stack,
  Switch,
  Table,
  Text,
  Textarea,
  TextInput,
  Tooltip,
} from "@mantine/core";
import { IconEdit, IconNetwork, IconPlugConnected, IconPlus, IconTrash } from "@tabler/icons-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import {
  createOutboundProxy,
  deleteOutboundProxy,
  getSettings,
  listOutboundProxies,
  testOutboundProxy,
  updateOutboundProxy,
  putSettings,
} from "../../api/endpoints";
import type { OutboundProxy, OutboundProxyKind, TestOutboundProxyResult } from "../../api/types";
import { OpsSection } from "../ops/OpsKit";
import { MihomoRuntimeCard, ProxyRowTraffic } from "./MihomoRuntimeCard";
import { invalidateAsyncCache, useAsync } from "../../hooks/useAsync";
import { confirmDanger, notifyError, notifySuccess } from "../../lib/feedback";

// OUTBOUND_PROXY_CACHE_PREFIX 是仓库页面读取代理列表的缓存键前缀。
// RepositoriesPage 用 `repositories:outbound-proxies:${user?.id}`、
// RepositoryDetailPage 用 `repositories:outbound-proxies`，以该前缀可同时覆盖两处。
const OUTBOUND_PROXY_CACHE_PREFIX = "repositories:outbound-proxies";

// invalidateOutboundProxyCaches 在代理池变更后失效仓库页面的代理列表缓存。
//
// 不失效的话，新增后 60s 内仓库配置页的下拉仍是旧列表（新建的代理选不到）；
// 删除/停用后同理，已删除或已停用的代理仍可被选中，保存时才吃 400。
function invalidateOutboundProxyCaches(): void {
  invalidateAsyncCache(OUTBOUND_PROXY_CACHE_PREFIX);
}

const KIND_COLOR: Record<OutboundProxyKind, string> = {
  http: "blue",
  socks5: "teal",
  mihomo: "violet",
};

interface ProxyFormState {
  name: string;
  kind: OutboundProxyKind;
  description: string;
  config: string;
  enabled: boolean;
}

const EMPTY_FORM: ProxyFormState = {
  name: "",
  kind: "socks5",
  description: "",
  config: "",
  enabled: true,
};

/**
 * 全局出站代理池管理分区（嵌入在设置页底部）：
 * 支持 HTTP/HTTPS、SOCKS5/SOCKS5H 与托管 Mihomo 节点协议（YAML 节点或分享链接），
 * 并在界面显式提示宿主机 mihomo 二进制可用状态及支持一键连通性探测。
 */
export function OutboundProxiesSection() {
  const { t } = useTranslation();
  const state = useAsync(listOutboundProxies, [], { cacheKey: "settings:outbound-proxies" });
  const data = state.data;
  // 已配置的 mihomo 路径（实例级设置）。
  //
  // 为什么要单独再拉一次 /settings：代理列表响应里的 `mihomoBinary` 是后端**解析后的
  // 生效路径**，不是用户配置值，而且探测失败时后端会直接省略该字段。编辑弹窗必须用
  // 「配置值」回填——用生效路径回填时，一旦解析失败输入框就是空的，用户点保存就把
  // 原配置写成空串（等于静默清空）。因此这里取 settings 的 `mihomoBin`。
  //
  // 与 SettingsPage 共用 `settings:service` 缓存键：同键同语义（都是 getSettings），
  // 命中缓存时 useAsync 会直接回放并后台静默刷新，不会多打一次请求。
  const settingsState = useAsync(getSettings, [], { cacheKey: "settings:service" });
  // null 表示「还没拿到配置值」（首载中或请求失败）—— 与「配置值就是空串」必须区分：
  // 空串是合法配置（回到自动探测），但未取到值时不能允许用空串覆盖。
  const configuredBin = settingsState.data?.mihomoBin ?? null;
  // 部署期授权（JIAN_MIHOMO_BIN_API）未开时禁用路径编辑入口：后端会以 403
  // mihomo_bin_api_disabled 拒绝，界面提前禁用比让用户填完再报错诚实。
  // 缺省按不可编辑兜底——宁可锁入口，也不能在未知部署上伪装成可写。
  const binEditable = settingsState.data?.mihomoBinEditable ?? false;
  // 后端解析后的生效路径（OutboundProxyList.mihomoBinary，不可用时省略）。
  const effectiveBin = data?.mihomoBinary?.trim() || "";

  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<OutboundProxy | null>(null);
  const [form, setForm] = useState<ProxyFormState>(EMPTY_FORM);
  const [saving, setSaving] = useState(false);

  const [testTargetProxy, setTestTargetProxy] = useState<OutboundProxy | null>(null);
  const [testUrl, setTestUrl] = useState("https://libraries.minecraft.net/");
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<TestOutboundProxyResult | null>(null);
  // Mihomo 二进制路径编辑弹窗（与代理表单分开：它改的是实例级设置，不是某个代理）。
  const [binEditOpen, setBinEditOpen] = useState(false);
  const [binValue, setBinValue] = useState("");
  const [binSaving, setBinSaving] = useState(false);

  const openCreate = () => {
    setEditing(null);
    setForm(EMPTY_FORM);
    setModalOpen(true);
  };

  // 保存 Mihomo 二进制路径。校验放在前端只做「明显非法」的拦截（空字节 / 超长），
  // 是否真的存在、是否可执行交给服务端下一次探测判定——前端无法确认远端文件系统状态，
  // 谎报「路径有效」比不校验更糟。
  const saveMihomoBin = async () => {
    if (binValue.includes("\u0000") || binValue.length > 512) {
      notifyError(t("outboundProxies.mihomoBinInvalid"));
      return;
    }
    setBinSaving(true);
    try {
      await putSettings({ mihomoBin: binValue.trim() });
      setBinEditOpen(false);
      notifySuccess(t("outboundProxies.mihomoBinSaved"));
      // 能力探测在服务端有 30s 缓存，但保存时清过缓存，重新拉一次即可看到新状态。
      invalidateAsyncCache("settings:outbound-proxies");
      state.reload();
      // settings 缓存也要失效并重拉：否则本分区手里的 configuredBin 还是旧值，
      // 再次打开弹窗会回填上一次的内容，用户会以为自己没保存成功。
      invalidateAsyncCache("settings:service");
      settingsState.reload();
    } catch (err) {
      notifyError(err);
    } finally {
      setBinSaving(false);
    }
  };

  // 打开「Mihomo 二进制路径」编辑弹窗。
  //
  // 回填源固定为**已配置值** configuredBin：
  //  - 用生效路径（effectiveBin）回填时，配了但探测失败 → 预填空 → 保存即清空配置；
  //  - 且生效路径可能是相对路径解析/软链接后的结果，回填后用户再保存等于把
  //    「默认探测得到的路径」固化成了显式配置，语义被悄悄改变。
  // 配置值还没取到时宁可不让编辑，也不能给一个空框让人误存。
  const openBinEdit = () => {
    if (configuredBin === null) {
      notifyError(t("outboundProxies.mihomoBinUnavailable"));
      return;
    }
    setBinValue(configuredBin);
    setBinEditOpen(true);
  };

  const openEdit = (proxy: OutboundProxy) => {
    setEditing(proxy);
    setForm({
      name: proxy.name,
      kind: proxy.kind,
      description: proxy.description,
      config: "",
      enabled: proxy.enabled,
    });
    setModalOpen(true);
  };

  const handleSave = () => {
    const trimmedName = form.name.trim();
    if (!trimmedName) {
      notifyError(new Error(t("outboundProxies.nameRequired")));
      return;
    }
    const trimmedConfig = form.config.trim();
    if (!editing && !trimmedConfig) {
      notifyError(new Error(t("outboundProxies.configRequired")));
      return;
    }
    if (editing && editing.kind !== form.kind && !trimmedConfig) {
      notifyError(new Error(t("outboundProxies.configRequiredOnKindChange")));
      return;
    }

    setSaving(true);
    const req = editing
      ? updateOutboundProxy(editing.id, {
          name: trimmedName,
          kind: form.kind,
          description: form.description.trim(),
          enabled: form.enabled,
          ...(trimmedConfig ? { config: trimmedConfig } : {}),
        })
      : createOutboundProxy({
          name: trimmedName,
          kind: form.kind,
          description: form.description.trim(),
          config: trimmedConfig,
          enabled: form.enabled,
        });

    req
      .then(() => {
        notifySuccess(editing ? t("outboundProxies.updated") : t("outboundProxies.created"));
        setModalOpen(false);
        invalidateOutboundProxyCaches();
        state.reload();
      })
      .catch(notifyError)
      .finally(() => setSaving(false));
  };

  const handleDelete = (proxy: OutboundProxy) => {
    confirmDanger({
      title: t("outboundProxies.deleteTitle"),
      message: t("outboundProxies.deleteConfirm", { name: proxy.name }),
      confirmLabel: t("common.delete"),
      cancelLabel: t("common.cancel"),
      onConfirm: () => {
        deleteOutboundProxy(proxy.id)
          .then(() => {
            notifySuccess(t("outboundProxies.deleted"));
            invalidateOutboundProxyCaches();
            state.reload();
          })
          .catch(notifyError);
      },
    });
  };

  const openTest = (proxy: OutboundProxy) => {
    setTestTargetProxy(proxy);
    setTestResult(null);
  };

  const handleRunTest = () => {
    if (!testTargetProxy) return;
    setTesting(true);
    setTestResult(null);
    testOutboundProxy(testTargetProxy.id, { targetUrl: testUrl.trim() || undefined })
      .then((res) => setTestResult(res))
      .catch(notifyError)
      .finally(() => setTesting(false));
  };

  const configPlaceholder =
    form.kind === "http"
      ? "http://127.0.0.1:7890"
      : form.kind === "socks5"
        ? "socks5h://127.0.0.1:7891"
        : "vless://uuid@hk.example.com:443?security=reality&sni=www.microsoft.com&pbk=...#HK\n# 或直接粘贴 Clash / Mihomo YAML 节点配置";

  return (
    <OpsSection
      title={
        <span style={{ display: "inline-flex", alignItems: "center", gap: 6 }}>
          <IconNetwork size={16} />
          <span>{t("outboundProxies.title")}</span>
        </span>
      }
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={openCreate}>
          {t("outboundProxies.add")}
        </Button>
      }
      testId="outbound-proxies-section"
      // flexShrink: 0 不能省：SettingsPage 的内容容器是定高可滚动 flex 列
      // （flex:1; minHeight:0; overflowY:auto），flex 子项默认 flex-shrink:1，
      // 而 Card 自身 overflow:hidden。本区块高度随代理条数增长，一旦整页超出视口
      // 就会被压扁成一行多高，表格后半部分既不可见也点不到。
      // 这是 SettingsPage 运行期策略分区已经踩过并记录过的坑。
      style={{ flexShrink: 0 }}
    >
      <Stack gap="sm">
        <Text size="xs" c="dimmed">
          {t("outboundProxies.description")}
        </Text>
        {/* 本机 Mihomo 运行时信息卡：版本、二进制路径、可用状态与路径编辑入口。
            原先这里只是一个把版本号塞进文案的徽章，用户看不到装在哪、也改不了路径。 */}
        {data ? (
          <MihomoRuntimeCard
            capabilities={data}
            editable={binEditable}
            // 流量观测挂到「优先已启用的」mihomo 代理上：停用的代理通常没有运行实例，
            // 挂在它上面会长期显示「没有运行中的实例」，看着像功能坏了。
            // 没有 mihomo 代理时传 null，面板整体不渲染。
            //
            // 已知取舍（本次不修）：卡片与表格行会对同一个代理各轮询一次
            // /outbound-proxies/{id}/stats，即每 5s 有两个请求打同一端点。
            // 彻底消除需要把轮询提升为外层共享数据源（context 或缓存分发），
            // 会牵连 ProxyRowTraffic 的渲染结构与 props 传递；相对当前收益
            // （单节点本地端点重复 1 次 / 5s）改动面过大，故先记录不重构。
            mihomoProxyId={
              (
                data.items.find((it) => it.kind === "mihomo" && it.enabled) ??
                data.items.find((it) => it.kind === "mihomo")
              )?.id ?? null
            }
            onEditBin={openBinEdit}
          />
        ) : null}

        {state.error ? (
          <Alert color="red" variant="light">
            {t("outboundProxies.loadFailed")}
          </Alert>
        ) : data && data.items.length === 0 ? (
          <Text size="sm" c="dimmed">
            {t("outboundProxies.empty")}
          </Text>
        ) : data ? (
          <Table striped highlightOnHover verticalSpacing="xs">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>{t("outboundProxies.colName")}</Table.Th>
                <Table.Th>{t("outboundProxies.colKind")}</Table.Th>
                <Table.Th>{t("outboundProxies.colPreview")}</Table.Th>
                <Table.Th>{t("outboundProxies.colStatus")}</Table.Th>
                <Table.Th>{t("outboundProxies.colTraffic")}</Table.Th>
                <Table.Th>{t("outboundProxies.colRepos")}</Table.Th>
                <Table.Th ta="right">{t("outboundProxies.colActions")}</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {data.items.map((item) => (
                <Table.Tr key={item.id}>
                  <Table.Td>
                    <Stack gap={2}>
                      <Text size="sm" fw={500}>
                        {item.name}
                      </Text>
                      {item.description ? (
                        <Text size="xs" c="dimmed">
                          {item.description}
                        </Text>
                      ) : null}
                    </Stack>
                  </Table.Td>
                  <Table.Td>
                    <Badge size="xs" variant="light" color={KIND_COLOR[item.kind] ?? "gray"}>
                      {item.kind.toUpperCase()}
                    </Badge>
                  </Table.Td>
                  <Table.Td>
                    <Text size="xs" ff="monospace">
                      {item.endpointPreview}
                    </Text>
                  </Table.Td>
                  <Table.Td>
                    <Badge size="xs" variant="dot" color={item.enabled ? "teal" : "gray"}>
                      {item.enabled ? t("outboundProxies.enabled") : t("outboundProxies.disabled")}
                    </Badge>
                  </Table.Td>
                  <Table.Td>
                    {/* 只有 mihomo 代理有管理 API 可取实时量；其余类型显示占位符，
                        不用 0 冒充（0 会被读成「确实没流量」）。 */}
                    <ProxyRowTraffic proxy={item} />
                  </Table.Td>
                  <Table.Td>
                    {item.boundRepositories.length > 0 ? (
                      <Group gap={4} wrap="wrap">
                        {item.boundRepositories.map((r) => (
                          <Badge key={r} size="xs" variant="outline" color="gray">
                            {r}
                          </Badge>
                        ))}
                      </Group>
                    ) : (
                      <Text size="xs" c="dimmed">
                        —
                      </Text>
                    )}
                  </Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      <Tooltip label={t("outboundProxies.test")}>
                        <ActionIcon
                          variant="subtle"
                          color="blue"
                          aria-label={t("outboundProxies.test")}
                          onClick={() => openTest(item)}
                        >
                          <IconPlugConnected size={16} />
                        </ActionIcon>
                      </Tooltip>
                      <Tooltip label={t("common.edit")}>
                        <ActionIcon
                          variant="subtle"
                          aria-label={t("common.edit")}
                          onClick={() => openEdit(item)}
                        >
                          <IconEdit size={16} />
                        </ActionIcon>
                      </Tooltip>
                      <Tooltip label={t("common.delete")}>
                        <ActionIcon
                          variant="subtle"
                          color="red"
                          aria-label={t("common.delete")}
                          onClick={() => handleDelete(item)}
                        >
                          <IconTrash size={16} />
                        </ActionIcon>
                      </Tooltip>
                    </Group>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        ) : null}
      </Stack>

      {/* 新增 / 编辑出站代理弹窗 */}
      <Modal
        opened={modalOpen}
        onClose={() => setModalOpen(false)}
        title={editing ? t("outboundProxies.editTitle") : t("outboundProxies.createTitle")}
        size="lg"
      >
        <Stack gap="sm">
          <TextInput
            label={t("outboundProxies.fieldName")}
            placeholder="hk-mihomo"
            required
            value={form.name}
            onChange={(e) => setForm({ ...form, name: e.currentTarget.value })}
          />
          <Stack gap={4}>
            <Text size="sm" fw={500}>
              {t("outboundProxies.fieldKind")}
            </Text>
            <SegmentedControl
              value={form.kind}
              onChange={(v) => setForm({ ...form, kind: v as OutboundProxyKind })}
              data={[
                { label: "HTTP / HTTPS", value: "http" },
                { label: "SOCKS5", value: "socks5" },
                { label: "Mihomo (VLESS/VMess/Trojan/SS/Hy2/TUIC)", value: "mihomo" },
              ]}
            />
          </Stack>
          <Textarea
            label={t("outboundProxies.fieldConfig")}
            description={
              editing
                ? t("outboundProxies.fieldConfigEditHint", {
                    preview: editing.endpointPreview,
                  })
                : form.kind === "mihomo"
                  ? t("outboundProxies.fieldConfigMihomoHint")
                  : t("outboundProxies.fieldConfigStandardHint")
            }
            placeholder={configPlaceholder}
            autosize
            minRows={form.kind === "mihomo" ? 4 : 2}
            maxRows={10}
            styles={{ input: { fontFamily: "monospace", fontSize: 12 } }}
            required={!editing || editing.kind !== form.kind}
            value={form.config}
            onChange={(e) => setForm({ ...form, config: e.currentTarget.value })}
          />
          <TextInput
            label={t("outboundProxies.fieldDescription")}
            placeholder={t("outboundProxies.fieldDescriptionPlaceholder")}
            value={form.description}
            onChange={(e) => setForm({ ...form, description: e.currentTarget.value })}
          />
          <Switch
            label={t("outboundProxies.fieldEnabled")}
            checked={form.enabled}
            onChange={(e) => setForm({ ...form, enabled: e.currentTarget.checked })}
          />
          <Group justify="flex-end" mt="xs">
            <Button variant="default" onClick={() => setModalOpen(false)}>
              {t("common.cancel")}
            </Button>
            <Button loading={saving} onClick={handleSave}>
              {t("common.save")}
            </Button>
          </Group>
        </Stack>
      </Modal>

      {/* 连通性测试弹窗 */}
      <Modal
        opened={Boolean(testTargetProxy)}
        onClose={() => setTestTargetProxy(null)}
        title={t("outboundProxies.testTitle", { name: testTargetProxy?.name ?? "" })}
      >
        <Stack gap="sm">
          <TextInput
            label={t("outboundProxies.testTargetUrl")}
            value={testUrl}
            onChange={(e) => setTestUrl(e.currentTarget.value)}
            placeholder="https://libraries.minecraft.net/"
          />
          {testResult ? (
            <Alert color={testResult.ok ? "teal" : "red"} variant="light">
              <Stack gap={2}>
                <Text size="sm" fw={500}>
                  {testResult.ok
                    ? t("outboundProxies.testSuccess", { latency: testResult.latencyMs })
                    : t("outboundProxies.testFailed")}
                </Text>
                <Text size="xs">{testResult.message}</Text>
              </Stack>
            </Alert>
          ) : null}
          <Group justify="flex-end">
            <Button variant="default" onClick={() => setTestTargetProxy(null)}>
              {t("common.close")}
            </Button>
            <Button
              loading={testing}
              leftSection={<IconPlugConnected size={14} />}
              onClick={handleRunTest}
            >
              {t("outboundProxies.runTest")}
            </Button>
          </Group>
        </Stack>
      </Modal>

      {/* Mihomo 二进制路径编辑。与代理表单分开：改的是实例级设置，不是某个代理。 */}
      <Modal
        opened={binEditOpen}
        onClose={() => setBinEditOpen(false)}
        title={t("outboundProxies.mihomoBinTitle")}
        centered
      >
        <Stack gap="sm">
          <Text size="xs" c="dimmed">
            {t("outboundProxies.mihomoBinHelp")}
          </Text>
          <TextInput
            label={t("outboundProxies.mihomoBinLabel")}
            placeholder={t("outboundProxies.mihomoBinPlaceholder")}
            value={binValue}
            onChange={(e) => setBinValue(e.currentTarget.value)}
            data-testid="mihomo-bin-input"
            // 完整路径可能很长，单行输入会看不全，用等宽字体便于核对分隔符。
            styles={{ input: { fontFamily: "monospace", fontSize: 12 } }}
          />
          {/* 生效路径只读展示：输入框里是「你配的」，这里才是「实际用的」。
              两个值分开显示，用户才能判断自己配的路径到底有没有被解析成功。 */}
          {effectiveBin ? (
            <Text size="xs" c="dimmed" data-testid="mihomo-bin-effective">
              {t("outboundProxies.mihomoBinEffective", { path: effectiveBin })}
            </Text>
          ) : null}
          {/* 配了路径却拿不到生效路径 → 解析失败（文件不存在 / 不可执行 / 探测未命中），
              必须显式告警：否则用户看到输入框里「有值」会以为一切正常。
              判定基准是**已保存的配置值**而不是正在输入的 binValue：否则用户刚敲下第一个
              字符就会看到「路径不可用」，而那一刻根本还没保存、也谈不上解析结果。 */}
          {configuredBin?.trim() && !effectiveBin ? (
            <Alert color="yellow" variant="light" data-testid="mihomo-bin-unresolved">
              {t("outboundProxies.mihomoBinUnresolved")}
            </Alert>
          ) : null}
          {/* 两个值不相等不一定是错（相对路径、软链接、指向同一文件的不同写法），
              但用户可能把「别的探测来源命中的路径」误当成自己配的，所以给出提示。 */}
          {configuredBin?.trim() && effectiveBin && configuredBin.trim() !== effectiveBin ? (
            <Alert color="yellow" variant="light" data-testid="mihomo-bin-mismatch">
              {t("outboundProxies.mihomoBinMismatch")}
            </Alert>
          ) : null}
          <Group justify="flex-end">
            <Button variant="default" onClick={() => setBinEditOpen(false)}>
              {t("common.cancel")}
            </Button>
            <Button loading={binSaving} onClick={saveMihomoBin} data-testid="mihomo-bin-save">
              {t("common.save")}
            </Button>
          </Group>
        </Stack>
      </Modal>
    </OpsSection>
  );
}
