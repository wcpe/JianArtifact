// 设置页回归测试：
// - 仅保留可保存的服务设置，不展示部署与集群内部信息；
// - 域名白名单粘贴完整 URL 必须归一化为主机名（历史 bug：误报「含非法字符」）；
// - 表单改动后出现「有未保存的改动」，保存成功后回到「已保存」。
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

const api = vi.hoisted(() => ({
  getSettings: vi.fn(),
  putSettings: vi.fn(),
  getSettingHistory: vi.fn(),
  listOutboundProxies: vi.fn(),
  createOutboundProxy: vi.fn(),
  updateOutboundProxy: vi.fn(),
  deleteOutboundProxy: vi.fn(),
  testOutboundProxy: vi.fn(),
}));

vi.mock("../src/api/endpoints", () => api);

import { clearAsyncCache } from "../src/hooks/useAsync";
import { normalizeHostInput, SettingsPage } from "../src/pages/SettingsPage";
import { renderWithProviders } from "./harness";

const baseSettings = {
  anonymousAccess: true,
  publicUrl: "https://repo.example.com",
  upstreamTimeout: 30,
  allowedHosts: [] as string[],
  originTokenEnabled: false,
  originTokenHeader: "",
  originTokenValue: "",
};

describe("normalizeHostInput", () => {
  it("剥离协议 / 路径 / 端口并统一小写", () => {
    expect(normalizeHostInput("https://mirror.example.net")).toBe("mirror.example.net");
    expect(normalizeHostInput("http://Repo.Example.COM:8080/path?x=1")).toBe("repo.example.com");
    expect(normalizeHostInput("repo.example.com:8443")).toBe("repo.example.com");
    expect(normalizeHostInput("10.0.0.3")).toBe("10.0.0.3");
    expect(normalizeHostInput("https://")).toBe("");
  });

  it("IPv6 字面量不被误当端口截断", () => {
    expect(normalizeHostInput("::1")).toBe("::1");
    expect(normalizeHostInput("[::1]:8080")).toBe("::1");
  });
});

describe("设置页", () => {
  beforeEach(() => {
    clearAsyncCache();
    api.getSettings.mockReset().mockResolvedValue({ ...baseSettings });
    // 历史默认给一条记录：既能验证面板展开后真的渲染内容，也避免用例各自铺桩。
    api.getSettingHistory.mockReset().mockResolvedValue({
      key: "blob_gc_interval",
      entries: [
        { ts: "2026-10-31T07:43:42Z", actor: "admin", oldValue: "86400", newValue: "43200" },
      ],
    });
    api.putSettings
      .mockReset()
      .mockImplementation((patch: Record<string, unknown>) =>
        Promise.resolve({ ...baseSettings, ...patch }),
      );
    api.listOutboundProxies.mockReset().mockResolvedValue({
      items: [],
      mihomoAvailable: false,
    });
    api.createOutboundProxy.mockReset();
    api.updateOutboundProxy.mockReset();
    api.deleteOutboundProxy.mockReset();
    api.testOutboundProxy.mockReset();
  });

  it("只展示可保存服务设置，不暴露集群或部署字段", async () => {
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    expect(await screen.findByText("服务设置")).toBeTruthy();
    expect(screen.getAllByTestId("settings-page")).toHaveLength(1);
    expect(screen.getByText("安全防护")).toBeTruthy();
    expect(screen.getByText("允许访问的域名")).toBeTruthy();
    // 「未限制」现在同时出现在白名单分区与顶部概览带的「域名白名单」取值上，故用 getAllByText。
    expect(screen.getAllByText("未限制").length).toBeGreaterThan(0);
    // 保存改为逐项按钮：不再有全局「保存设置」。
    expect(screen.queryByRole("button", { name: "保存设置" })).toBeNull();
    expect(screen.getByRole("button", { name: "保存「对外基础 URL」" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "保存「允许访问的域名」" })).toBeTruthy();
    expect(screen.queryByText("集群")).toBeNull();
    expect(screen.queryByText(/JIAN_/)).toBeNull();
  });

  it("粘贴完整 URL 的域名归一化后入列并提交", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    const input = await screen.findByPlaceholderText("repo.example.com");
    await user.type(input, "https://mirror.example.net/path");
    await user.keyboard("{Enter}");

    // 列表里显示的是归一化后的主机名，且计数随之更新。
    expect(await screen.findByText("mirror.example.net")).toBeTruthy();
    expect(screen.getByText("共 1 条")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "保存「允许访问的域名」" }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    expect(api.putSettings).toHaveBeenCalledWith({ allowedHosts: ["mirror.example.net"] });
  });

  it("改动出现未保存提示，保存成功后消除", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByPlaceholderText("repo.example.com");
    expect(await screen.findByText("已保存")).toBeTruthy();

    // 用开关制造改动（不必依赖某个字段的具体取值）。
    await user.click(screen.getByRole("switch", { name: "回源 Token 校验" }));
    expect(await screen.findByText("有未保存的改动")).toBeTruthy();

    // 打开回源校验后头名与值必填——这是后端的既有约束，前端现在提前拦住。
    // 因此这里先补齐，才能走到「保存成功」。
    await user.click(screen.getByLabelText("请求头名"));
    await user.paste("X-Jian-Origin-Token");
    await user.click(screen.getByLabelText("Token 值"));
    await user.paste("token-value-for-test");

    // 逐项保存：开关、头名、值各自提交一次，全部完成后才回到「已保存」。
    await user.click(screen.getByRole("button", { name: "保存「回源 Token 校验」" }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole("button", { name: "保存「请求头名」" }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(2));
    await user.click(screen.getByRole("button", { name: "保存「Token 值」" }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(3));
    expect(await screen.findByText("已保存")).toBeTruthy();
  });

  // 运行期策略的生效时机各不相同，按类计数以防某项标错时机。
  it("运行期策略进入即铺开，15 项按五组呈现且逐项标注生效时机", async () => {
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    expect(await screen.findByTestId("settings-runtime-policy")).toBeTruthy();
    // 不再有折叠开关：进入页面就应渲染全部输入框，不需要先点「展开编辑」。
    expect(screen.queryByRole("button", { name: "展开编辑" })).toBeNull();
    expect(screen.getByLabelText("孤儿 blob 回收间隔（秒）")).toBeTruthy();
    expect(screen.getByLabelText("回收站容量上限（字节）")).toBeTruthy();
    expect(screen.getByText("发布准入配额")).toBeTruthy();
    // 旧接口未返回配额，表单仍要显示默认条数，且不提供单位切换。
    const repo = screen.getByLabelText<HTMLInputElement>("单仓库未完成上传上限");
    const total = screen.getByLabelText<HTMLInputElement>("全实例未完成上传上限");
    expect(repo.value).toBe("4096条");
    expect(total.value).toBe("32768条");
    expect(screen.queryByLabelText(/未完成上传上限」的单位/)).toBeNull();
    // 5 个作业间隔 / 3 个「下一次作业运行」的保留策略 / 2 个清理类 / 2 个准入配额 / 3 个请求预算。
    // 注意「保留策略」组内本是 4 项，其中回收站保留天数在下一次清理时才生效，
    // 因此这里 3 + 2 而不是 4 + 1。
    expect(screen.getAllByText("从下一次调度起生效（运行中的一轮不打断）")).toHaveLength(5);
    expect(screen.getAllByText("下一次作业运行时生效")).toHaveLength(3);
    expect(screen.getAllByText("下一次清理时生效")).toHaveLength(2);
    expect(screen.getAllByText("下一次发布上传起生效")).toHaveLength(2);
    expect(screen.getAllByText("下一次请求生效")).toHaveLength(3);
  });

  // 展开后卡片被外层 flex 压缩会把内容裁掉：卡片自身 overflow: hidden，
  // 被压到一行多高时其余输入框既不可见也点不到，
  // 仅靠渲染数量断言发现不了（jsdom 不算布局，只能用样式断言兜住）。
  it("运行期策略卡片不参与外层 flex 收缩，内容不被裁掉", async () => {
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    const card = await screen.findByTestId("settings-runtime-policy");
    expect(card.style.flexShrink).toBe("0");
  });

  // 逐项独立保存：只提交被改的那一项，其余键不出现在请求体里
  // （后端是部分更新，漏传即保持原值；误传全部会把别的字段的未保存改动一起提交）。
  it("运行期策略每一项都能单独保存，请求体只含该项", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.putSettings.mockClear();

    // 该字段默认 86400 秒，界面按「最自然的单位」显示为 1 天。
    // 改成 2 天 —— 提交值必须是 172800 秒（单位只是输入方式，落库仍是秒）。
    const input = screen.getByLabelText("孤儿 blob 回收间隔（秒）");
    expect((input as HTMLInputElement).value).toBe("1");
    await user.clear(input);
    await user.type(input, "2");
    await user.click(screen.getByRole("button", { name: "保存「孤儿 blob 回收间隔（秒）」" }));

    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    expect(api.putSettings).toHaveBeenCalledWith({ blobGcInterval: 2 * 86400 });
  });

  it("两项发布准入配额分别按条保存，保留另一项尚未提交的修改", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    const repo = await screen.findByLabelText<HTMLInputElement>("单仓库未完成上传上限");
    const total = screen.getByLabelText<HTMLInputElement>("全实例未完成上传上限");
    await user.clear(repo);
    await user.type(repo, "8192");
    expect(screen.getByText("有未保存的改动")).toBeTruthy();
    await user.clear(total);
    await user.type(total, "65536");

    await user.click(screen.getByRole("button", { name: "保存「单仓库未完成上传上限」" }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    expect(api.putSettings).toHaveBeenCalledWith({ admissionRepoPendingCount: 8192 });
    expect(repo.value).toBe("8192条");
    expect(total.value).toBe("65536条");
    expect(screen.getByText("有未保存的改动")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "保存「全实例未完成上传上限」" }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(2));
    expect(api.putSettings).toHaveBeenCalledWith({ admissionTotalPendingCount: 65536 });
    expect(await screen.findByText("已保存")).toBeTruthy();
    expect(total.value).toBe("65536条");
  });

  it("发布准入配额只允许 1 到 1000000 条，0 不能解除限制", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    const label = "单仓库未完成上传上限";
    const input = await screen.findByLabelText(label);
    const save = screen.getByRole<HTMLButtonElement>("button", { name: `保存「${label}」` });
    for (const [value, valid] of [
      [0, false],
      [1, true],
      [1000000, true],
      [1000001, false],
    ] as const) {
      await user.clear(input);
      await user.type(input, String(value));
      expect(save.disabled).toBe(!valid);
    }
    expect(api.putSettings).not.toHaveBeenCalled();
  });

  it("清空全实例配额后按回车不会提交上一次输入的条数", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    const input = await screen.findByLabelText("全实例未完成上传上限");
    await user.clear(input);
    await user.type(input, "8");
    await user.clear(input);
    await user.keyboard("{Enter}");
    expect(api.putSettings).not.toHaveBeenCalled();
    expect(screen.getByText("全实例未完成上传上限不能为空")).toBeTruthy();
  });

  it("发布准入配额用设置表键查询历史并显示条数", async () => {
    api.getSettingHistory.mockResolvedValueOnce({
      key: "admission_total_pending_count",
      entries: [
        { ts: "2026-10-31T07:43:42Z", actor: "admin", oldValue: "32768", newValue: "65536" },
      ],
    });
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await user.click(
      await screen.findByRole("button", { name: "查看「全实例未完成上传上限」的历史" }),
    );
    expect(api.getSettingHistory).toHaveBeenCalledWith("admission_total_pending_count");
    expect(await screen.findByText("32768 条 → 65536 条")).toBeTruthy();
  });

  // 输入完成即校验：越界要当场给出可填区间，而不是等点保存才弹全局错误。
  it("运行期策略越界时该项立即报错并禁用其保存按钮", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.putSettings.mockClear();

    const label = "搜索总预算（秒）";
    const input = screen.getByLabelText(label);
    await user.clear(input);
    await user.type(input, "99999");
    await user.tab(); // 失焦视为输入完成

    // 越界文案必须当场出现（而不是等点保存才弹全局错误）。
    expect(await screen.findByText("搜索总预算（秒）超出上限 3600")).toBeTruthy();
    // 不可保存：按钮必须处于禁用态（本项目未引入 jest-dom，用原生属性断言）。
    expect(
      (screen.getByRole("button", { name: `保存「${label}」` }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(api.putSettings).not.toHaveBeenCalled();
  });

  // 单位换算：把「1 天」改成「2 天」应提交 172800 秒，
  // 而不是把用户输入的 2 直接当成秒（那会把作业周期从一天改成一瞬）。
  it("时长字段按所选单位换算后提交，界面不出现 86400 这种原始秒数", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.putSettings.mockClear();

    const label = "存储治理清理间隔（秒）";
    const input = screen.getByLabelText(label);
    // 86400 秒自动显示为 1（天），用户不必自己心算。
    expect((input as HTMLInputElement).value).toBe("1");
    await user.clear(input);
    await user.type(input, "2");
    await user.click(screen.getByRole("button", { name: `保存「${label}」` }));

    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    expect(api.putSettings).toHaveBeenCalledWith({ storageCleanupInterval: 172800 });
  });

  // 历史面板：展开要真的展开并展示前后值。
  // 这条钉住一个曾经踩过的坑——写入状态用 settingKey、读取却用字段名，
  // 两边键不一致时按钮点了没反应，而"按钮存在"的断言完全发现不了。
  // 历史必须用**模态框**展示，不能在页面上就地展开。
  // 就地展开会把同一行的相邻字段挤到下一行、整页跳动——用户明确要求过不许改布局。
  it("点开历史会弹出模态框并展示前后值，且不在页面上留内联面板", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    const btn = screen.getByRole("button", { name: "查看「孤儿 blob 回收间隔（秒）」的历史" });

    await user.click(btn);

    // 弹出的是 dialog，不是就地插入的卡片。
    expect(await screen.findByRole("dialog")).toBeTruthy();
    // 历史里的原始秒数按量纲可读化（86400 秒 → 1 天，43200 秒 → 12 小时）。
    expect(await screen.findByText(/1 天 → 12 小时/)).toBeTruthy();
  });

  // 逐项保存只回填这一项，不能把其它未保存的改动算成「已保存」。
  // 曾经用整体签名重算，导致「改 A → 改 B → 只保存 A」后顶部立刻显示已保存，
  // 用户据此离开页面，B 的改动就静默丢了。
  it("保存一项后其它未保存的改动仍然标记为未保存", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.putSettings.mockClear();

    // 改 A（孤儿 blob 回收间隔）：1 天 → 2 天。
    const aLabel = "孤儿 blob 回收间隔（秒）";
    const aInput = screen.getByLabelText(aLabel);
    await user.clear(aInput);
    await user.type(aInput, "2");

    // 改 B（存储治理清理间隔）：1 天 → 3 天，但不保存。
    const bLabel = "存储治理清理间隔（秒）";
    const bInput = screen.getByLabelText(bLabel);
    await user.clear(bInput);
    await user.type(bInput, "3");

    // 只保存 A。
    await user.click(screen.getByRole("button", { name: `保存「${aLabel}」` }));
    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    expect(api.putSettings).toHaveBeenCalledWith({ blobGcInterval: 2 * 86400 });

    // B 仍未保存：它必须仍处于「可保存」状态（未改动时该按钮是禁用的）。
    expect(
      (screen.getByRole("button", { name: `保存「${bLabel}」` }) as HTMLButtonElement).disabled,
    ).toBe(false);
  });

  // 清空输入框不能被静默当成 0：0 在这些项上是「禁用作业 / 不限制」，
  // 与「还没填」语义相反，落库后果完全不同。
  it("清空输入框时该项报错且不可保存，不会静默变成 0", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.putSettings.mockClear();

    const label = "孤儿 blob 回收间隔（秒）";
    const input = screen.getByLabelText(label);
    await user.clear(input);
    await user.tab(); // 失焦视为输入完成

    expect(await screen.findByText("孤儿 blob 回收间隔（秒）不能为空")).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: `保存「${label}」` }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(api.putSettings).not.toHaveBeenCalled();
  });

  // 保存后不能整页刷新：靠父组件 reload 才能更新的话，AsyncBoundary 的
  // LoadingOverlay 会盖住整页，改一个字段就闪一下。
  // 这里断言「保存成功后不再重新拉取设置」——重拉正是那次整页刷新的来源。
  it("保存后不重新拉取设置，避免整页 loading 遮罩", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.getSettings.mockClear();

    const label = "回源超时（秒）";
    const input = screen.getByLabelText(label);
    await user.clear(input);
    await user.type(input, "45");
    await user.click(screen.getByRole("button", { name: "保存「回源超时（秒）」" }));

    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    // 关键断言：保存成功后没有再次 getSettings（即没有触发全局 reload）。
    expect(api.getSettings).not.toHaveBeenCalled();
  });

  // 文本字段与数值字段共用同一套三态反馈：红框 + 原因、绿框 + 可用。
  // 对外 URL 只接受 http/https 绝对地址（后端 validatePublicURL 同口径），
  // 前端提前拦住可以避免「填完点保存才被拒」。
  it("对外 URL 格式非法时红框报错且禁用保存", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    const input = await screen.findByLabelText("对外基础 URL");
    await user.clear(input);
    await user.type(input, "ftp://not-allowed");

    expect(await screen.findByText("对外基础 URL必须是 http/https 开头的完整地址")).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: "保存「对外基础 URL」" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(api.putSettings).not.toHaveBeenCalled();
  });

  // 开启回源校验却不填头名与值，后端必然拒绝；前端现在提前禁用保存。
  it("开启回源校验后头名与值必填，缺失时禁止保存", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await user.click(await screen.findByRole("switch", { name: "回源 Token 校验" }));

    expect(await screen.findByText("请求头名不能为空")).toBeTruthy();
    expect(screen.getByText("Token 值不能为空")).toBeTruthy();
    // 两项各自的保存按钮都被禁用（不存在全局保存按钮可绕过）。
    expect(
      (screen.getByRole("button", { name: "保存「请求头名」" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(
      (screen.getByRole("button", { name: "保存「Token 值」" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  // 光是聚焦/点进输入框不该变绿：绿框的含义是「这一项已改且通过」，
  // 一聚焦就绿会让整页看起来处处已通过，信号随即失效。
  it("聚焦输入框不会变绿，只有改动后才会", async () => {
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    // 描边类挂在 NumberInput 的包裹元素上，用类选择器断言即可（不是内层 input 本身）。
    const input = await screen.findByLabelText("回源超时（秒）");
    await user.click(input); // 只聚焦

    expect(document.querySelector(".ja-field-valid")).toBeNull();
    expect(
      Array.from(document.querySelectorAll("*")).filter(
        (n) => n.children.length === 0 && /校验通过/.test(n.textContent || ""),
      ),
    ).toHaveLength(0);

    // 真正改动后才变绿。
    await user.clear(input);
    await user.type(input, "45");
    expect(document.querySelector(".ja-field-valid")).not.toBeNull();
  });

  // 逐项保存后不再有「整批提交」，但「0 不能被当成空值而吞掉」仍必须成立：
  // 0 在这些项上是「禁用作业 / 不限制」的合法取值。
  it("运行期策略逐项提交时 0 不被当成空值", async () => {
    api.getSettings.mockResolvedValue({ ...baseSettings, blobGcInterval: 0, trashMaxBytes: 0 });
    const user = userEvent.setup();
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await screen.findByTestId("settings-runtime-policy");
    api.putSettings.mockClear();

    // 把「回收站容量上限」改成一个非零值再存，验证提交值是该字段自己的字节数。
    const label = "回收站容量上限（字节）";
    const input = screen.getByLabelText(label);
    await user.clear(input);
    await user.type(input, "3");
    await user.click(screen.getByRole("button", { name: `保存「${label}」` }));

    await waitFor(() => expect(api.putSettings).toHaveBeenCalledTimes(1));
    // 只提交这一个键，且**以字节提交**（不是把界面上的 3 直接当字节）。
    // 具体字节数取决于当前单位（初始值 0 时按 MB 显示，故 3 → 3 MiB），
    // 因此断言「是 3 的整数倍且远大于 3」，而不是钉死某一个单位下的值。
    const payload = api.putSettings.mock.calls[0]?.[0] as { trashMaxBytes?: number };
    expect(Object.keys(payload)).toEqual(["trashMaxBytes"]);
    expect(payload.trashMaxBytes).toBeGreaterThan(1024);
    expect(payload.trashMaxBytes! % 3).toBe(0);
  });
});

describe("mihomo 路径编辑的部署期授权门", () => {
  beforeEach(() => {
    clearAsyncCache();
    api.getSettingHistory.mockReset().mockResolvedValue({ key: "mihomo_bin", entries: [] });
    api.putSettings
      .mockReset()
      .mockImplementation((patch: Record<string, unknown>) =>
        Promise.resolve({ ...baseSettings, ...patch }),
      );
    api.listOutboundProxies.mockReset().mockResolvedValue({
      items: [],
      mihomoAvailable: false,
    });
    api.createOutboundProxy.mockReset();
    api.updateOutboundProxy.mockReset();
    api.deleteOutboundProxy.mockReset();
    api.testOutboundProxy.mockReset();
  });

  it("部署未开放 API 配置时隐藏编辑入口并如实说明", async () => {
    api.getSettings.mockReset().mockResolvedValue({
      ...baseSettings,
      mihomoBin: "",
      mihomoBinEditable: false,
    });
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    // 编辑入口不出现；锁定说明出现（变异验证：把 editable 恒为 true 则本用例转红）。
    await waitFor(() => expect(screen.queryByTestId("mihomo-edit-locked")).toBeTruthy());
    expect(screen.queryByTestId("mihomo-edit-bin")).toBeNull();
  });

  it("部署开放 API 配置时编辑入口可用", async () => {
    api.getSettings.mockReset().mockResolvedValue({
      ...baseSettings,
      mihomoBin: "",
      mihomoBinEditable: true,
    });
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    expect(await screen.findByTestId("mihomo-edit-bin")).toBeTruthy();
    expect(screen.queryByTestId("mihomo-edit-locked")).toBeNull();
  });

  it("旧后端不返回该字段时按不可编辑兜底", async () => {
    // 缺省 false 是刻意的安全方向：宁可锁住入口也不能在未知部署上伪装成可写。
    api.getSettings.mockReset().mockResolvedValue({
      ...baseSettings,
      mihomoBin: "",
    });
    renderWithProviders(<SettingsPage />, { route: "/settings", authenticated: true });

    await waitFor(() => expect(screen.queryByTestId("mihomo-edit-locked")).toBeTruthy());
    expect(screen.queryByTestId("mihomo-edit-bin")).toBeNull();
  });
});
