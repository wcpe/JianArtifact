# 功能规格：平滑升级向导与 MFA Web 自助闭环

> 状态：开发中　·　关联 PRD：FR-180　·　分支：feat/upgrade-wizard-mfa

## 1. 背景与目标

v0.12.0 引入 TOTP 双因子能力后（[FR-167](security-two-factor-authentication.md)，经用户决策定为**管理员强烈建议但自愿**，密码正确即签完整会话、不设登录拦截），升级上来的管理员可以正常登录干活，但几件事撞在一起：

- **登记无路可点**：`POST /api/v1/auth/mfa/enroll` 本就仅需当前会话、不需要任何票据（登记正是给无因子账号用的）——但前端完全没有调用 `/auth/mfa/enroll`、`/enroll/confirm`、`/step-up`、`/step-up/verify`、`/status`（[openapi.yaml](../../api/openapi.yaml) 契约已齐备）任何一个端点的 UI，`endpoints.ts` 零绑定。
- **敏感操作大面积 403**：用户管理（建用户 / 改密）、安全案件处置、准入裁决等敏感操作都要求近期强认证，缺少新鲜 MFA 时返回 `recent_mfa_required`，前端对这个错误码零处理，管理员升级后几乎无法干活。
- **救助只能 SSH 上机**：规格预留的「近期 MFA 管理员 Web 端代签认领票」API 不存在，丢失因子的用户只能由运维在服务器上跑 CLI 发票。
- **令牌轮换是升级后必做动作却没有抓手**：迁移 0076 把全部旧令牌统一回填为 30 天过期，而 TokensPage 既不展示 `expiresAt`（契约已有该字段），创建也不能设 `expiresDays`（契约已支持，默认 30 天、上限 90 天）。
- **前端无任何版本升级提示机制**：管理员不知道升完级之后该干什么、按什么顺序干。

本 FR（P2）在已有后端契约之上补齐前端自助闭环与一个唯一的代签端点，并用升级向导把「升级后必须做的安全动作」按序呈现给管理员。FR-180 的价值不在于解除锁死（登录本就不被拦截），而在于：让自愿的 TOTP 加固有完整的登记闭环可点、让敏感操作的 step-up 拦截可自助通过、把「丢因子只能 SSH 上机」的恢复通道 Web 化、并让管理员知道升完级该按什么顺序做什么，消除 0.11.0 → 0.14.0 升级窗口内的迷失。

## 2. 需求（要什么）

### 2.1 范围内：四个子特性 + 一项附带修复

#### S1 · MFA Web 自助闭环（/account 账号安全页）

- 新建 `/account` 顶层路由：RequireAuth、**非 adminOnly**（普通用户同样需要登记自己的因子），参照 `/tokens` 先例；`AccountMenu` 加入口。
- 页面内容：
  - **MFA 状态卡片**：`GET /auth/mfa/status` → `enrolled` / `enrollmentPending` / `recoveryCodesRemaining` / `mfaRequired`；管理员未登记时显示建议性橙色提示（强烈建议而非强制，语气与升级向导清单第一项一致）。
  - **TOTP 登记向导**：Modal 内嵌 Stepper（照 `BackupCreateModal` 先例），三步——
    1. 说明（为什么登记、会话将被轮换）；
    2. `enrollmentUri` 本地生成二维码展示 + 纯文本 `<Code block>` 兜底（**推翻** [security-two-factor-authentication.md](security-two-factor-authentication.md) §6 原纯文本刻意决定：二维码与屏幕明文 URI 内容等价，无新增暴露面）+ 输入首枚 OTP 确认；
    3. 恢复码逐行 `<Code block>` 一次展示 + CopyTextButton + 「我已保存」确认。
  - 完成登记后明确提示：**登记成功会轮换会话**（账号 epoch 递增使旧会话失效，须重新登录）——这是设计行为，文案必须如实说明，不得伪装成「无感完成」。
- `LoginModal` 现有的 enroll / codes 两步**抽成共享组件** `components/mfa/`，登录流与自助登记共用一份实现，不复制粘贴。

#### S2 · step-up 全局拦截

- `endpoints.ts` 补齐 `beginMfaEnroll` / `confirmMfaEnroll` / `beginMfaStepUp` / `verifyMfaStepUp` / `getMfaStatus` 绑定。
- 新增 `withStepUp` 助手包装 API 调用：捕获 `ApiError.code === "recent_mfa_required"` → 打开全局 `StepUpModal`（与 `LoginModalProvider` 同构的全局 Provider）→ 用户输 OTP 完成 `/step-up` + `/step-up/verify` → **自动重试原调用一次**；用户取消则原错误照常抛出。
- 挑战失败可重试（服务端上限 5 次，用尽后按 §6 待定项的文案提示）。
- 第一期接线的高价值调用点：UsersPage 全部变更操作（建用户 / 改密 / 重置口令 / 删除 / 发布策略）、SecurityPage 案件认领结案、代签认领票签发；其余端点维持现状错误提示，不强行全面铺开。（原稿曾列「准入裁决操作」，实现期核实前端不存在准入裁决入口——后端有端点但从未接线，故从接线点中移除。）

#### S3 · 管理员 Web 代签认领票

- 新增端点 `POST /api/v1/users/{id}/mfa/claim-ticket`，门禁四层：
  1. `requireAdmin`；
  2. `requireRecentMfa`（近 5 分钟强认证，复用既有窗口口径）；
  3. **禁止自签发**——`p.UserID == id` 时 403（防循环批准：自己给自己签票等于绕过认领约束）；
  4. 目标用户存在且 active。
- `reason` 必填并进审计；复用 `SecurityMfaService.IssueClaimTicket(username, repository.ClaimPurposeAdmin, issuedBy, reason)`——票绑定账号 epoch、15 分钟、5 次尝试、明文仅返回一次、重签作废同用途旧票（语义见 [FR-167 规格](security-two-factor-authentication.md)，不在此重复）。
- 签发写安全事件。
- UsersPage 用户行新增「重置 MFA（签发认领票）」操作；票明文一次展示 + CopyTextButton（照 TokensPage 明文 Modal 先例）。

#### S4 · 平滑升级向导（纯前端，无后端 changelog 机制）

- **检测**：登录后（`AuthContext` `persistSession` 处）取 `getStatus().version` 与 localStorage `jianartifact.lastSeenVersion` 对比——版本变化则置升级 pending 标记。无本地基线时按服务端 `/api/v1/status` 的 `upgraded` 分路：**全新安装**（迁移同批，时间跨度 < 1 小时）只记录基线、绝不打扰；**升级而来的实例**（迁移批次跨批）即使在当前版本首次登录也判定为升级并弹出向导——上一版本号不可考，按「上个版本」展示。判据在服务端是因为「实例是否升级」只有迁移历史知道，浏览器本地存储无法区分新装与升级；若沿用「无基线一律静默」，向导会对真正需要它的升级运维从不触发。
- **呈现**：**受众仅管理员**——行动清单（轮换 CI 令牌、备份 mfa-factor.key、回滚预案）全是管理员运维职责，普通账号无权也无关执行。**管理员**登录后检测到 pending → 弹升级向导 Modal（可关闭）；**用户主动关闭（X / Esc / 点遮罩）即视为已阅并落盘，本轮升级后续登录/刷新不再自动弹**——Banner 承担召回（点击「查看清单」重新打开，直至全部确认完毕）。非管理员账号即使 localStorage 残留 pending 也一律不渲染（残留记录保留，待管理员在本浏览器登录时完成清单）。
- **主体为升级行动清单**：编号卡片（不用 Stepper——各项独立、可乱序完成），本期五项：
  1. **为管理员账号启用 TOTP**（high 橙色，强烈建议但自愿）：内嵌登记向导入口，完成状态**实时联动** `getMfaStatus().enrolled`；同时提供「我已了解，暂不启用」手动确认出口——登记是自愿加固，不强制阻断向导收尾；
  2. **轮换 CI/自动化 API Token**：说明迁移 0076 已把旧令牌统一回填 30 天过期；深跳 `/tokens`；列表有近 7 天过期项时黄色提醒；手动确认；
  3. **备份 MFA 因子密钥**：`mfa-factor.key` 丢失 = 已登记因子（含恢复码）全部不可用——未登记账号不受影响照常登录，但若所有管理员均已登记因子，只能由本机 CLI `admin mfa-claim` 逐人签发认领票恢复，成本高昂；必须纳入备份且**不随制品备份包导出**（与 FR-167/ADR-0027 的包内不含密钥口径一致）；纯说明 + 手动确认；
  4. **回滚预案确认**：32 个迁移无 down migration，无备份无法回滚；纯说明 + 手动确认；
  5. **准入管线行为变化说明**：`admission_unavailable` 返回 503 需客户端重试、并发容量有限（默认值与调法见 docs/OPERATIONS.md）；纯说明 + 手动确认。
- 清单内容**静态内嵌**前端结构化数组，不做后端 changelog / 多版本数据文件机制；后续版本手工增补。
- 手动确认存 localStorage `jianartifact.upgrade.ack.<itemId>`，**不上后端**（多设备各确认各的，刻意接受）。
- 全部确认后：Banner 消失、pending 清除、`lastSeenVersion` 基线更新。

#### 附带修复 · TokensPage 增强（零后端改动）

- 表格加「过期时间」列：`expiresAt` 格式化，窄屏折叠为副文本；7 天内过期黄色、已过期红色 Badge。
- 创建弹窗加有效期选择：Select 7 / 30 / 60 / 90 天，传 `expiresDays`，默认 30——契约已支持。

### 2.2 不做（范围外）

- **恢复码独立重发端点**：契约未定义；重登记即重发（新一批覆盖旧批的语义已在 FR-167 定义）。
- 令牌 purpose / scopes 选择 UI。
- 升级内容的多版本数据文件机制（只嵌当前批次）。
- 无令牌用户的 MFA 门禁改造。
- `/auth/mfa/enroll` 登记入口**不要求 step-up**：登记本来就是给无因子账号的，要求 TOTP step-up 构成循环依赖；与后端现状一致。

## 3. 设计（怎么做）

### 3.1 前端架构事实（沿用，不发明新机制）

- React 19 + Mantine 9 + react-router-dom 7；无独立状态库（Context + `useAsync`）。
- API 层 `src/api/client.ts` 统一 `request<T>`，401 派 `AUTH_EXPIRED_EVENT` 为先例；反馈走 `lib/feedback.tsx` 的 `notifySuccess` / `notifyError` / `confirmDanger`。
- 分步向导先例：`BackupCreateModal`（Modal 内嵌 Stepper）、`MigrationWizardPage`；全局 Modal Provider 先例：`LoginModalProvider`。
- i18n `zh.ts` / `en.ts` 双写，`I18nKeys.test.ts` 保证键完整性。
- 类型来自 `@jianartifact/devmock/schema`（openapi-typescript 生成），不手写契约类型。

### 3.2 后端与契约

- [openapi.yaml](../../api/openapi.yaml) 是唯一真源（ADR-0004）：MFA 五个端点已在契约内，本批**唯一的契约变更**是新增 `POST /api/v1/users/{id}/mfa/claim-ticket`。
- 契约变更后：`apps/server` 下 `task gen` 重生成 `api.gen.go`；devmock 包 `pnpm gen` 重生成 `schema.gen.ts`，mock 实现同步覆盖新端点。
- 代签端点不做新的票据体系：复用 `SecurityMfaService.IssueClaimTicket` 与既有 `claim_admin` 用途，FR-167 已定义的票生命周期（绑定 epoch / 15 分钟 / 5 次 / 明文一次 / 重签作废）原样继承。

### 3.3 路由注册防线

按 FR-178 的 SPA 回退白名单机制：`spaRoutePrefixes`（`apps/server/internal/httpserver/server.go`）是允许回退 `index.html` 的路由首段白名单，与前端 `router.tsx` 顶层路由一一对应。新增顶层路由 `/account` **必须同步登记**，否则直接访问 / 刷新 / 深链一律 404；验收时逐一核对。

### 3.4 step-up 拦截的形态

`withStepUp` 不是全局 fetch 拦截器——只对显式接线的调用点生效，避免无 MFA 因子用户在不相关端点上被弹窗轰炸。`StepUpModal` 与 `LoginModalProvider` 同构：任一时刻全局只有一个实例，重复触发合并为同一挑战，成功后原调用自动重试一次且只重试一次（重试仍 403 则错误抛回调用方，不循环）。

### 3.5 升级向导的检测与存储口径

- 版本对比只发生在登录成功后（`persistSession`），未登录不做任何探测；**检测仅管理员登录时执行**（v0.13.0 实机缺陷修复：普通账号登录既不写 pending 也不记基线，否则无关用户会被反复打扰——基线本就是检测副产物，普通用户永远用不上）。管理员首次登录照常触发，不受普通账号先登录的影响（服务端 `upgraded` 判据跨批持久，不依赖谁先登录）。
- 四个 localStorage 键：`jianartifact.lastSeenVersion`（基线）、升级 pending 标记、`jianartifact.upgrade.dismissed`（本轮「已阅关闭」记录，值与 `toVersion|detectedAt` 绑定）、`jianartifact.ack` 系列手动确认键。全部前端本地状态，重装浏览器 / 换设备会重新走一遍向导——刻意接受，比「在后端记账但记录漂移」简单且无误伤。
- 清单项分两类完成信号：**实时联动型**（TOTP 项，查 `getMfaStatus()`）与**手动确认型**（其余四项，用户读完后勾选）。TOTP 项在实时联动之外额外保留「我已了解，暂不启用」手动确认出口——登记自愿，用户明确知悉后可以跳过；其余手动项只保留勾选确认。

### 3.6 与 FR-167 的约束一致性

本规格是 [FR-167 规格](security-two-factor-authentication.md) 的**前端消费层**，其安全语义一律以该规格为准：TOTP 参数、挑战状态机、恢复码单次性、票据生命周期、种子加密与「密钥不随备份导出」、近期强认证窗口、纯文本 otpauth URI 等，本文件**引用而不重复**。凡本规格与其冲突处，以 FR-167 为准并回报修正本文件。

## 4. 任务拆分

- [x] **A · 规格与契约先行**：openapi.yaml 新增 `claim-ticket` 端点；契约测试先红（devmock 缺实现）。
- [x] **B · 后端端点实现**：handler + 四层门禁 + 审计事件；`task gen` 重生成；服务端测试（含自签发 403、无近期 MFA 403、非 admin 403、目标不存在 / 非 active）。
- [x] **C · 前端 MFA 基础**：`endpoints.ts` 五个绑定；`LoginModal` enroll/codes 两步抽成 `components/mfa/` 共享组件；登录流复用验证无回归。
- [x] **D1 · /account 页**：路由 + `spaRoutePrefixes` 登记 + AccountMenu 入口 + 状态卡片 + 登记向导 + 会话轮换提示。
- [x] **D2 · step-up 全局拦截**：`withStepUp` + `StepUpModal` Provider + 高价值调用点接线（与 D5 由同一执行者完成）。
- [x] **D3 · 升级向导**：检测逻辑 + Modal + Banner + 五项清单 + localStorage 确认状态。
- [x] **D4 · TokensPage 增强**：过期时间列 + 有效期选择。
- [x] **D5 · UsersPage 代签 UI**：行操作 + 明文一次展示 Modal（与 D2 串行协调）。
- [ ] **E · 验收与文档同步**：中英文案、I18nKeys 测试、devmock 对齐、端到端走查；PRD 状态、ARCHITECTURE、API、CHANGELOG。

## 5. 验收标准

### 自动化 / 本地可验证

- **自助登记全流程**：未登记用户登录 → 进 `/account` 发起登记 → enrollmentUri 纯文本展示 → OTP 确认 → 恢复码一次展示且可复制 → 明确提示会话轮换 → 重新登录走 `mfa_required` 挑战 → 拿到完整会话。
- **step-up 拦截**：三处高价值调用点在 `recent_mfa_required` 时弹出 StepUpModal，完成后**原操作自动重试成功、用户无需重做表单**；取消则原错误照常呈现；挑战失败可重试、5 次用尽有明确文案。
- **管理员代签**：无近期 MFA 被拒 403；给自己签发被拒 403；票明文仅在签发响应出现一次；签发产生可查的安全审计事件；持票用户经登录框 MFA 挑战步的「使用认领票」锚点进入 claim 步完成重绑登记（入口是手动锚点而非自动裁决——登录不再签发 `claim_required`）。
- **升级向导**：模拟版本变化后管理员首次登录向导弹出、Banner 持久；TOTP 项完成状态实时联动 `getMfaStatus().enrolled`；令牌项可深跳 `/tokens`；全部确认后不再打扰；**主动关闭（X / Esc / 点遮罩）后本轮升级不再自动弹**（重新挂载 = 下次登录不弹、Banner 常驻、点击「查看清单」仍可召回；新一轮升级 `detectedAt` 变化自动失配可再弹；全部完成清除关闭标记）；**版本不变绝不弹出，首次运行只记基线不打扰**；**普通账号登录不触发检测写盘、即使残留 pending 也不渲染向导**（v0.13.0 实机缺陷回归用例覆盖——该缺陷恰是既有「非管理员可见不适用项」用例固化了错误行为，验证门盲区已下沉为自动化测试）。
- **升级公告条窄屏不裁剪**：窄屏（如 375px）下 Banner 文本正常省略号截断，「查看清单」入口完整可见可点，内容不触发横向溢出（`scrollWidth === clientWidth`；修复前 375px 实测溢出 29px、锚点右缘超出 Banner 28px 被裁掉）。
- **TokensPage**：7 天内过期黄色、已过期红色高亮；创建弹窗选 90 天后端接受、`expiresAt` 正确回显。
- 中英文无缺失键（`I18nKeys.test.ts` 通过）；窄屏不破版。
- `/account` 直接 URL 访问 / 刷新不 404（`spaRoutePrefixes` 已登记）。

### 实机（须用户确认）

- 用真实 0.11.0 数据走一遍完整升级流程演练：升级后管理员登录与日常管理操作不受影响、step-up 引导路径可用、向导与清单可执行、文案无误导、无遗漏行动项。**此条须用户确认通过**，单元 / e2e 全绿不替代。

## 6. 风险 / 待定

- ~~**无 MFA 因子用户撞 `recent_mfa_required` 的后端行为**：预期是引导登记而非死循环，以实现期核实为准；若后端现状是直接 403 且无引导路径，需在 step-up 流程中识别该情形并引导去 `/account`。~~ **已决（实现期核实）**：后端 `BeginStepUp` 对无活跃因子账号按统一挑战错误（`ErrSecurityChallengeRejected`）拒绝，**不为未登记账号单开分支**，不构成死循环；前端 `StepUpModal` 在引导阶段读取因子状态，未登记时不发起必败的 OTP 挑战，改显「当前账号尚未登记认证因子，请先到账号安全页完成登记」并提供「前往账号安全」出口（按取消语义收尾后跳转 `/account`）。对已登记因子（含恢复码）全部不可用、因而无法通过登录挑战的账号，恢复路径是代签认领票（Web 代签或 CLI），与本流程互补。
- ~~**step-up 挑战 5 次上限用尽的文案**：需明确告知「挑战已失效，请重新发起操作」，避免用户对着死挑战反复输入。~~ **已决（实现期核实）**：文案已落地（i18n `stepUp.challengeDead`：「验证挑战已失效（过期或尝试次数用尽）。请关闭后重新发起该操作。」），挑战死亡即关闭弹窗并把原错误抛回调用方，用户重新发起操作时会获得全新挑战。
- **升级清单静态内嵌的维护成本**：每次发版手工增补；按年度级频率可接受，若版本节奏加快需重估。
- **`spaRoutePrefixes` 漏登记导致 404**：FR-178 白名单的已知代价，验收防线是「每个新路由直接 URL 访问实测」，已在 §5 列为显式验收项。
- ~~**devmock schema 与 mock 需同步新端点**：契约测试先红的意义在于此，漏同步会在 A 阶段暴露。~~ **已决**：devmock schema.gen.ts 已重生成且 mock 已实现（A/B 阶段完成）。
