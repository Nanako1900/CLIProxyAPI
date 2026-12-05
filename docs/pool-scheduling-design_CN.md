# 每号池独立调度：开发设计

状态：目标设计，独立调度第一版已在本分支实现；范围、限制与测试见[实现与验收记录](pool-scheduling-implementation_CN.md)。审查基线：`coolify@5b2406ed4da59f033bc3d2bb76286a0493af4fe2`（PR #27、#28 合并后）。

本轮交付包括现状审查、后端契约、迁移与验收方案，以及[前端交互设计](pool-scheduling-ui_CN.md)。本文描述完整目标；可用字段、接口及尚未实现的能力以实现记录为准。现有调用地址和隔离约束继续以 [Account pools](account-pools.md) 为准。

## 1. 设计结论

以号池作为唯一调度工作区。每个池拥有独立的在线策略、候选策略、会话状态、重试预算、并发配额、额度数据视图、发布版本和运行统计。

“路由编排”成为池内在线策略编辑器；“额度影子模式”成为池内策略试验的一种状态。两者共用后端候选集和决策引擎。号池管理不再另设一个与路由页面竞争的策略入口。

保留一个凭据管理器和执行器注册表，在其中引入 `PoolRuntime`。凭据刷新、真实上游健康和额度事实仍只有一个权威来源。为每个池复制完整 Manager 会重复刷新、污染额度状态，也不能提供更可靠的隔离。

### 必须成立的边界

1. `/pools/{id}` 及鉴权结果确定池；模型、请求体、客户端头和插件输出不能改变它。
2. 初次选择、重试、别名展开、额度降级和灰度流量只使用该池成员。池耗尽时不借用其他池。
3. 修改 A 池的策略、实验、日志参数或名称，不重置 B 池的轮询、黏性或统计。
4. 影子评估只读取快照，不增加上游请求、不占执行名额、不改变在线调度器的游标。
5. 页面中的池名、候选账户、总数、统计分母、时间范围和生效版本始终一致。
6. 只有持久化、运行时发布及读回确认完成，页面才能显示“已生效”。

“独立”保证逻辑调度和状态归属。共同 CPU、网络、数据库及同一上游组织的物理限额仍可能产生资源竞争；需要硬资源隔离的客户应使用不同进程/部署。不会把独立池包装成额外的上游额度。

## 2. 现状审查

以下为代码审查结果，不是线上实例的诊断。前端审查使用 `web/management/build.sh` 固定的上游版本 `953fb2444350c6c36052dda46cac0abce6b23ea6` 及本仓库 overlay。

| 范围 | 当前实现与证据 | 缺口及影响 | 处理决定 |
| --- | --- | --- | --- |
| 池内策略 | `internal/config/account_pools.go: AccountPool` 只含 ID、名称、启用和策略 | 无法按池设置黏性、重试或影子参数 | 一个完整 `PoolPolicy` |
| 状态重建 | `sdk/cliproxy/auth/account_pools.go: reconcilePoolSelectorsLocked` 比较整个 `Routing` | 改全局影子配置也会重建所有池的 selector，丢失既有黏性/轮询状态 | 只按本池策略子版本失效 |
| 重试 | `conductor_selection.go: retrySettings` 读 Manager 的全局原子值 | 策略虽然按池，重试预算仍为全局；凭据还可独立覆盖 | 请求持有池策略，覆盖关系显式化 |
| 路由看板 | 上游 `features/routing/logic.ts`、`services/api/routing.ts` 读取全部账户并修改全局配置 | 没有池维度；兼容组可能包含多个池；修改优先级分散写入账户和配置 | 池级编排，稳定成员引用，一次发布 |
| 路由预览 | 前端 `resolveRoute` 自行估算层级和流量比例 | 无法完整模拟黏性、运行时限制和插件能力；易与后端漂移 | 后端提供同引擎解释接口 |
| 影子执行 | `quota_shadow.go: observeQuotaShadowSelection` 在实际选择后再次取候选集 | 两次取样可能不处于同一状态版本；窗口与策略匹配不完整 | 决策前建立一次不可变快照 |
| 零权重比较 | `quotaShadowCandidates` 用通用 availability；在线 weighted selector 另有正权重过滤 | 影子可能评估在线策略已排除的账户/层级 | 共用过滤器，明确结构性差异 |
| 影子数据 | `quota_shadow_status.go` 是单 recorder、单计数器和全局最近 200 条 | 热门池挤出其他池事件，无法得到完整池级统计 | 每池有界队列、计数器、时间窗口 |
| 影子页面 | `ShadowResults.tsx` 只对 `recent` 应用池筛选，指标读全局 `status` | 筛选池后，顶部数字不代表该池 | 服务端筛选和聚合，禁止用最近 N 条推算总数 |
| 额度数据 | `quota_signals.go` 的被动解析支持 Claude、Codex、Devin；插件另有 `QuotaProvider` | Kiro 等插件有额度页面，不代表已接入影子排序；未知数据不能当满额 | 统一有能力声明的额度快照契约 |
| 未知额度 | `evaluateQuotaShadowCandidate` 缺数据时 `longRemaining` 初始为 1；已过 reset 被视为恢复 | 用于实调度前需要新鲜度、作用域、过期未确认语义 | 保守回退，禁止复制旧假设上线 |
| 其他共享状态 | `conductor_models.go` 的别名轮转 key 使用 auth/provider/model；Manager 还声明 provider 游标 | 应逐条检查实际读写调用，特别是迁池后的状态延续；不能据字段存在直接认定跨池泄漏 | 状态归属清单和交错执行测试 |
| 已有保障 | pool context、执行 admission、刷新保留成员、忙账户迁移围栏、配置 ETag | 这些是新系统的基础，不能在重构中绕开 | 复用并扩展现有回归测试 |

源文件入口：[池配置](../internal/config/account_pools.go)、[池执行](../sdk/cliproxy/auth/account_pools.go)、[选择与重试](../sdk/cliproxy/auth/conductor_selection.go)、[影子计算](../sdk/cliproxy/auth/quota_shadow.go)、[影子统计](../sdk/cliproxy/auth/quota_shadow_status.go)、[影子前端](../web/management/overlay/src/features/quotaShadow/ShadowResults.tsx)、[前端构建说明](../web/management/README.md)。

## 3. 统一领域模型

| 对象 | 权威职责 | 不应承载 |
| --- | --- | --- |
| `CredentialRecord` | 上游身份、令牌、刷新、模型能力、真实健康和额度事实 | 池页面的临时排序草稿 |
| `PoolDefinition` | 不可变 slug、内部实例 UUID、名称、启用、成员规则、协议能力 | 全局继承开关造成的隐式策略变更 |
| `PoolPolicy` | 层级、权重、选择算法、黏性、重试、准入参数 | 客户端 API Key 或上游令牌 |
| `PoolRuntime` | 已编译策略、池内索引、selector、绑定、准入、实验状态和指标 | 凭据令牌的另一份可写副本 |
| `PoolExperiment` | 基线版本、完整候选策略、影子/灰度状态和评估窗口 | 另一个可覆盖在线策略的全局开关 |
| `DecisionSnapshot` | 某一池、模型、请求时点的候选及排除理由 | 对在线状态的可写引用 |
| `AdmissionLease` | 最后验证后的执行许可及不可变归属 | 用客户端取消代替执行结束 |
| `PolicyRevision` | 可审查差异、操作者、发布结果、回滚来源 | 凭据原文和用户请求正文 |

内部池实例 UUID 防止删池重建后旧缓存/历史归属复活。公开地址继续使用 slug；禁止为另一个客户复用退休 slug。所有创建缓存的入口先验证池存在。

### 状态归属及生命周期

| 状态 | key / 归属 | 何时更新或失效 |
| --- | --- | --- |
| 轮询游标、加权额度 | 池实例、算法状态版本、provider、route-model | 本池算法/成员/相关权重变化 |
| 别名轮转 | 池实例、成员代数、credential、alias | 该成员迁移或别名目标改变 |
| 黏性 | 池实例、可信 principal 摘要、session 摘要；值含 credential、成员代数和到期时间 | 按本池 TTL、撤权、移除、故障策略处理 |
| 排队及并发 | 池实例；池内可再按 principal 限制 | admission 获取/归还；重启重新计数 |
| 实验游标 | 池实例、experiment-id、candidate-revision | 候选版本变化；不接触在线游标 |
| 观测事件与计数 | 执行 admission 时的池实例、版本、experiment arm | 事件写入，不因之后迁池改归属 |
| 冷却、失效令牌、额度事实 | credential / 已验证的上游配额主体 | 上游结果、刷新或明确恢复；迁池不清零 |
| 运行中请求 | pool lease + credential lease | 真正上游执行结束时释放，包括取消后的 drain |

`policy_revision` 标识内容；`selection_epoch`、`affinity_epoch`、`experiment_revision` 分别控制局部状态。改名称/观测参数不改变 selector epoch。改权重可重置本池加权游标，但保留仍合法的会话绑定。撤权、禁用和成员变化属于实时硬约束。

## 4. 单一调度管线

```mermaid
flowchart TD
  A[入口与可信鉴权] --> B[确定池与检查协议能力]
  B --> C[获取本池策略快照与准入预算]
  C --> D[池内模型解析与候选快照]
  D --> E[硬约束及会话绑定检查]
  E --> F[优先级层与算法选择]
  D -. 同一快照 .-> S[只读候选策略评估]
  F --> G[最终复核版本 成员 授权 容量]
  G --> H[执行器及现有 payload 最终屏障]
  H --> I[真实结果 额度事实 释放 lease]
  I --> J[本池统计与决策记录]
  S -. 只写观测 .-> J
  I --> K{允许且可安全重试?}
  K -->|是 同一池| D
  K -->|否| L[返回结果或明确错误]
```

### 决策顺序

1. **可信范围**：确定池实例和 principal；未指定池只支持明确默认池或拒绝。先验证再索引，不从请求参数创建运行时。
2. **策略快照**：一次请求固定已发布策略及实验分组；重试不途中新换策略。禁用、撤权、成员移出等硬约束每次 admission 重新检查。
3. **模型解析**：按本池模型能力处理 alias、`auto` 和 provider 列表；模型不支持与暂时不可用分别报告。相同模型名在不同池可以映射不同上游目标。
4. **硬过滤**：成员、运行时/source 一致、启用、能力、模型、令牌健康、实际冷却、tried、插件契约、最终准入容量。确定的 upstream 配额拒绝也属硬限制。
5. **会话约束**：合法绑定优先保留，包括原先绑定在较低优先级的账户。`rebind-on=never` 仍保留现有“不切账户”语义；失效后返回错误。不能靠绑定绕过成员/模型/禁用检查。
6. **新绑定排序**：无合法绑定才选择最高可用优先级层，再执行该层算法；软额度偏好不自动跨层。最高层全部硬不可用时才进入下一层。
7. **最终准入**：在有界临界区内重新核验池/成员代数、权限、模型、drain 和容量，原子取得 pool+credential lease。过期选择最多重新构建一次快照；持续变化返回可重试冲突，不能无限自旋。
8. **执行与结果**：所有 HTTP、stream、count、fallback 入口统一持 lease；复用既有执行器和 payload 最终屏障。已建立上游连接后不添加新的网络超时。

优先级层使用稳定 tier ID，不要求前端向每个 OAuth 文件写整数。迁移时保存原 priority；同一池内旧整数相等的账户进入同层。组里不同池的 API Key 按单个 credential 展开，绝不拖动整个混合池组。

权重只影响 weighted 算法。权重为 0 在 weighted 算法中被排除，必须在选最高层之前处理。round-robin/fill-first 下权重不生效，UI 明示；“停止新会话/排空”使用独立 drain 状态，不能靠切换权重猜测。

### 重试与限流

| 情况 | 行为 |
| --- | --- |
| 客户端非法请求、模型/协议不支持 | 不轮换账户重试，不记账户故障 |
| 401/403 等经 provider 分类的凭据故障 | 依现有分类隔离对应凭据，可在本池切换；不是所有 403 都无条件重试 |
| 确认的额度 429 | 按可信 reset / Retry-After 记录真实冷却，在同池尝试下一个候选 |
| 短暂 5xx/传输失败 | 仅在可重放且尚未提交响应时，按池预算重试 |
| 流已向客户端发出业务内容 | 不把另一账户输出拼接进当前流；返回终止/错误事件 |
| 所有候选冷却 | 依据本池最早实际恢复时间返回可信 Retry-After，不能被其他池可用账户干扰 |
| 队列满/获取资格超时 | 在连接上游前返回明确准入错误；不启动隐形后台请求 |

保留 `request-retry` 为初始轮之后的额外轮数、`max-retry-credentials` 为每轮唯一账户上限（旧 0=全部）。新增总 attempt 上限独立计数，覆盖同账户 bootstrap、fallback 等实际发送；迁移不悄悄把旧 0 改成新数值。

凭据级 request-retry override 在新池中迁移为显式成员 override，且不能突破池级总上限。UI 同时显示基础值、覆盖来源和最终上限。

池并发/队列限制和真实 credential 并发同时生效。队列长度有界，按池内 principal 公平出队；一个池的 shadow 队列拥堵不占其他池执行名额。实例级资源保护单独显示来源；超额时不能伪称池内额度不足。

## 5. 额度策略及插件账户

### 统一快照

每个 `QuotaSnapshot` 至少包含：`credential_ref`、`quota_subject_ref`、source、source sequence、observed_at、expires_at、适用 model/provider/scope、window type、duration、reset_at、used fraction、状态和可信度。归一化层拒绝 NaN、越界比例、未知单位、倒序覆盖和不合理时钟偏移。

每个窗口状态为 `fresh / stale / unknown / expired_unconfirmed / rejected`。无数据、超过时效、仅有余额或无法确定模型作用域，都不是“100% 剩余额度”。跨 provider 的百分比不能直接相加成池的“可用请求数”。

数据来源优先级：可验证的被动响应信号 > provider/plugin 的结构化只读额度查询 > 管理展示字段。后两者只有完成 scope、单位、有效期映射后才能参与调度。较旧的结果不覆盖较新快照；token refresh 不清除仍有效的真实冷却。

Kiro 等插件首先支持普通池内策略。现有 `QuotaBucket` 只有 window、remaining fraction、reset 等展示信息，缺少完整调度契约；不能仅凭字段名称启用额度排序。新增可选 scheduling-quota capability，声明 scope、时效、窗口语义和稳定上游主体。未声明的插件显示“额度数据未接入，使用基础策略”。

主动查询独立后台执行、显式启用，按池限频并按配额主体去重；请求路径不等待查询。只在凭据获取阶段设置仓库允许的超时，建立上游连接后遵守现有网络契约；查询失败/熔断只使数据过期。绝不调用 ResetQuota 来实现“自动恢复”。

### 四种在线算法

| 算法 | 池内语义 |
| --- | --- |
| round-robin | 最高可用层内轮转，状态仅在该池推进 |
| weighted-round-robin | 最高正权重可用层内平滑加权轮转 |
| fill-first | 最高可用层按稳定顺序取首个合法账户 |
| quota-aware | 满足数据条件时执行额度偏好；否则回到该池指定的基础算法 |

`quota-aware` 第一版只允许在新绑定/允许重绑时参与，不主动挪动健康会话。先保留所有硬约束和 priority，再做以下比较：

1. 本层全部候选具有适用且 fresh 的额度数据才启用额度排序；任一未知/过期则整个层回退到基础算法，记录 `quota_data_incomplete`。这避免把未知账户当满额，也避免把它们永久饿死。
2. 低于软阈值的候选优先。建议初始阈值 90%、恢复阈值 80%；这是待验证默认值。状态仅由该池策略阈值和窗口数据推导，不改变上游冷却。
3. 仅在确认固定窗口、窗口长度和 reset 可信时，使用“预计过期未用份额”作为偏好。未确认的 rolling 窗口不使用该指标。
4. 再比较适用长窗口剩余份额；相同分桶由基础 selector 轮转，不用账户 ID 长期固定取胜。
5. 全部仅达软阈值时仍在该层选最合适候选；软阈值不制造人为停机。所有硬不可用时才进入下一优先级层或返回无候选。

影子中沿用的 `perish=max(0, remaining-time_to_reset/duration)` 只是相对启发式，不能证明真实消费速度或节省次数。其生产启用须通过窗口校验和实际灰度结果；开发版先默认关闭 perish 偏好。

### 配额主体与重复账号

稳定的已验证 provider account/org/project 身份用于检测跨池重复账户。已知同一物理配额主体被导入两池时，预检阻止启用“物理账户独占”；运行时发现冲突则隔离冲突成员并解释原因。未知身份标为“仅验证凭据隔离”。邮箱、文件名、套餐标签或 token 字符串不能作为物理身份凭据。

迁移保留旧系统 credential 隔离保证，不把历史账户静默删除。需先解决身份冲突再宣告 account-level 独占。原 [Account pool design](account-pools-design.md) 中的身份设计属于约束，不应误报为当前已实现的检测能力。

## 6. 影子、灰度与发布

一池一份在线策略，一份可选实验。候选也是完整 `PoolPolicy`，不是几项暗中覆盖在线策略的开关。

```mermaid
stateDiagram-v2
  [*] --> Draft
  Draft --> Shadow: 校验并启动影子
  Shadow --> Draft: 修改候选，产生新版本
  Shadow --> Canary: 人工确认真实流量比例
  Canary --> Canary: 审查后扩大比例
  Canary --> Promoted: 人工发布为在线策略
  Canary --> Paused: 触发回退或人工暂停
  Shadow --> Paused: 停止评估
  Paused --> Shadow: 新一轮评估
  Promoted --> RolledBack: 发布已验证历史策略为新版本
```

### 影子比较的准确边界

- 在线和候选读取同一个 decision snapshot，分别用自己的 selector 状态投影；影子状态可以演进，但与真实轮询/黏性表隔离。
- 第一版支持“相同真实历史下的单次决策比较”。它不能模拟替代历史的真实额度消耗；跨请求反事实回放只标为离线估计。
- 区分“同候选集可比”“因策略/会话约束不同而不可比”“额度数据不足”“仅一个候选”；一致率的分母只含可比决策。
- `decision_id` 关联实际选择、重试 attempt 和最终结果；实际请求失败不能算作影子失败，影子命中另一个账号也不能算作影子成功。
- 记录在线版本、候选版本、成员/目录版本、额度快照版本、样本率与丢样数。没有完整覆盖时显示质量不足。
- `pool_id` 必须从 admission context 取，不能在结果到达时用账户当前池反查。

### 灰度

分配单位为可信 principal+会话，无会话标识才使用单请求随机 ID。使用带服务端盐的稳定 hash 进行分桶；盐和 experiment ID 在实验中保持不变。客户端不能通过传一个任意 pool/header 选择试验组。

既有会话继续遵守其绑定，只有新会话或按策略重绑时进入灰度。比例是“符合条件的新会话比例”，不是精确 token/请求占比；UI 必须显示实际覆盖。第一版建议按 1% → 5% → 25% → 100% 人工推进，不自动晋级。

切换到候选后，整次请求及重试固定该 arm，不能因候选失败悄悄再试基线来美化指标。安全降级到基础算法属于同一 candidate policy 的已定义行为，单独计数。

准入门槛包括：零越池、持久化可用、已解释的未知额度、相同模型/provider 的可比数据、丢样率、成功/429/5xx/TTFT 和缓存命中。样本不足的状态是“证据不足”，不自动判定通过。阈值和最小样本由实验声明，不能事后调分母。

自动回退仅用于已配置且样本足够的实际灰度退化；默认人工回退。检测到隔离不变量破坏必须在执行前拒绝，必要时暂停受影响池/适配器的准入并告警，不能假设换回旧策略就消除实现缺陷。合法的已有 credential 绑定继续使用；不符合回退后硬约束的绑定按 rebind 策略处理，已在途执行不被强杀。

暂停灰度只更新 `experiment_revision`，让新的合格分组回到既有基线，不重置在线 selector。候选晋级后再回滚才会将历史策略发布为新的 `policy_revision`。两类动作都保留审计。另行发布在线策略会原子暂停旧实验并使其基线失效，不能继续混用旧比较窗口。

## 7. 配置、持久化和并发

### 配置提案

新池必须保存完整策略；“从模板创建”复制模板当时的值，不保持动态继承。模板修改只影响以后创建的池。全局旧路由只管理未迁移的 legacy 范围。

以下仅为新 schema 示例，不可粘贴到当前生产配置：

```yaml
routing:
  account-pools:
    enabled: true
    unscoped: { mode: deny }
    pools:
      - id: gpt
        instance-id: 51d3d3ae-5816-4fbf-82ef-364591d029b1
        name: GPT
        enabled: true
        scheduling:
          schema-version: 1
          active-policy:
            selection: { algorithm: weighted-round-robin }
            affinity: { enabled: true, ttl: 1h, subagents: true, rebind-on: quota }
            retry:
              extra-rounds: 0
              max-credentials-per-round: 3
              max-attempts-total: 3
              max-acquire-wait: 5s
            admission: { max-in-flight: 32, max-queued: 64 }
            tiers:
              - id: primary
                priority: 100
                members:
                  - { credential-ref: cred-example-a, weight: 2 }
                  - { credential-ref: cred-example-b, weight: 1 }
            unlisted-members: disabled
          experiment:
            mode: off
            candidate-policy: null
          observation: { sample-rate: 1, retention-days: 7 }
```

新结构与池旧 `strategy` 同时存在则校验拒绝；迁移器明确移动旧值并删除旧字段。候选非空时也必须是完整策略，base revision 必须匹配现在线上版本。额度算法额外要求 `fallback-algorithm`、freshness、软阈值/恢复阈值和窗口偏好规则。

`credential-ref` 是不含密钥的稳定宿主 ID，不是前端数组下标。OAuth 与 file-backed 插件保存宿主标识；API Key 配置项增加独立 ID，不能直接把 key 摘要当公开可枚举身份。旧成员可迁移成稳定 ref，轮换密钥保留身份但增加 credential version。

成员关系仍只有一处权威来源：当前 OAuth `pool_id` / API Key `pool-id`。策略 tier 只是池成员的排序引用，不能添加成员。新加入但未列入策略的账户按 `unlisted-members` 明确隔离或放到固定兜底层；默认不自动承接流量。移出账户自动使旧池策略引用无效，旧版本回滚也不能恢复其成员权限。

### 发布事务

1. 读取本池定义及强 ETag，编辑只产生浏览器内草稿。
2. 服务端校验完整策略、稳定 refs、源可写性、协议、成员版本及实验关系，返回规范化差异和影响范围。
3. 发布带 `If-Match` 与 `Idempotency-Key`；key 使用客户端在审查时生成的随机操作 UUID，同时作为 `operation_id`。幂等记录按管理主体、池实例和操作 ID 隔离；同 key+相同内容返回原结果，不同内容返回 409。预检不等于授权，发布必须重新校验。
4. 控制面持有有序的配置/池变更锁，重新读取源，只替换本池配置，保留其他配置和未知可保留字段；排序变更不逐一重写 OAuth 文件。
5. 按存储后端完成准备记录、权威配置提交和审计提交，再原子发布 PoolRuntime。锁内不执行上游网络，也不等待 stream drain。
6. 返回 `operation_id`、`persisted_revision`、`effective_revision`。进程崩溃重启按持久化配置恢复，并结合准备记录完成审计；绝不把内存版本当成功依据。

配置仍是唯一策略真相，历史/操作日志用于恢复、审计和回滚，不是第二个可覆盖配置的策略库。对于单 YAML 文件，各池写入在短全局 commit 锁下串行，但 ETag 只覆盖本池依赖。ETag 包含池实例、持久化单调递增的控制版本、成员版本及规范化策略摘要，不能仅对内容取 hash 而允许 A → B → A 后复用旧审查。并发改 A、B 池可分别成功，不能因为“整个 pools 数组替换”丢失另一个池。

本地文件实现不能假设配置与日志两个文件可一起原子替换。顺序固定为：准备记录写入并 sync → 新配置临时文件 sync、rename、父目录 sync → 提交记录 sync → runtime 指针发布。准备记录保存操作 ID、前后版本/摘要与脱敏策略差异，不复制凭据秘密。

| 中断位置 | 恢复行为 |
| --- | --- |
| 准备后、配置替换前 | 配置仍为旧版本，操作标为未提交；不重放旧草稿覆盖后来变更 |
| 配置替换后、提交记录前 | 对照权威配置版本/摘要完成审计；无法确认时标 pending 并保留旧有效状态 |
| 提交记录后、runtime 发布前 | 从已提交配置编译并发布，操作读回不能提前显示 effective |
| runtime 发布后、响应前 | 按同一操作 ID 返回既有结果，不二次发布或再次增加版本 |

安全字段来源不确定时禁止新准入；普通策略发布 pending 时可继续使用已验证的旧有效快照。恢复遇到后来合法版本时以权威配置为准，将旧操作标为被替代；不回写旧准备内容。

外部文件修改也经过同一 compiler 和发布器；非法新版本保留旧有效版本并报告 drift。安全字段变化若无法确认当前来源，拒绝新 admission。用户不要直接依赖未经过该网关的 `/config` 写入绕过 CAS。

存储最低契约：本地 atomic replace + sync；Postgres 事务；Git/object store 必须确认权威端写入成功。后端不具备 required durability/CAS 时返回 `storage_capability_unsupported`，不以本地镜像写成功冒充完成。

### 迁池、停池与删除

迁池按稳定池实例顺序加锁并冻结该 credential 新 admission；忙账户返回 409，或由显式 drain 操作等待结束。更新源成功后发布新成员代数，清理旧池绑定/排序缓存；保留真实额度和冷却。日志按原 admission 归属落库。

禁用池立即拒绝新准入，允许在途结束。删除保留“先禁用、空成员、无在途”的现有约束，并新增无活动实验/队列/待处理发布。保留墓碑与审计，清理具名 grants，不删除凭据和 wildcard grants。

恢复历史策略先校验当前成员，不能恢复历史成员关系、已撤销授权或已失效令牌。回滚也走 CAS+发布流程。

## 8. 管理 API 提案

全部新接口位于 `/v8/management`，使用现有管理鉴权、`Cache-Control: no-store` 和安全错误映射。池选择不是管理鉴权；现有管理密钥是实例管理员，不能声称已提供租户管理员 RBAC。

| 方法及相对路径 | 契约 |
| --- | --- |
| `GET /account-pools` | 池摘要、能力、configured/effective revision；不返回凭据秘密 |
| `GET /account-pools/by-id/{id}/workspace` | 一致的池策略、成员摘要、模型目录版本、实验摘要、待完成操作、强 ETag |
| `POST /account-pools/by-id/{id}/policy/validate` | 校验草稿，返回规范化差异、阻断/警告、受影响状态 |
| `PUT /account-pools/by-id/{id}/policy` | 完整策略 CAS 发布，必须 If-Match + Idempotency-Key |
| `POST /account-pools/by-id/{id}/explain` | 指定模型/协议和可选模拟绑定，读取草稿或在线策略，零副作用 |
| `PUT /account-pools/by-id/{id}/experiment` | 设置候选、影子或灰度；明确基线/候选版本及流量比例 |
| `POST /account-pools/by-id/{id}/promotions` | 把审核的候选版本发布为在线版本，不改变 membership |
| `POST /account-pools/by-id/{id}/rollbacks` | 将历史策略作为新版本发布，返回成员兼容性检查 |
| `GET /account-pools/by-id/{id}/operations/{operation_id}` | 操作结果，可用于网络中断后的读回确认 |
| `GET /account-pools/by-id/{id}/metrics?window=15m` | 服务端池级聚合；返回 window 起止、覆盖、epoch 和重启信息 |
| `GET /account-pools/by-id/{id}/decisions?cursor=...` | 池级 cursor 分页，过滤在服务端执行 |
| `GET /account-pools/by-id/{id}/revisions` | 无密钥的差异、版本、操作者和发布状态 |

单池新接口统一使用静态前缀 `/account-pools/by-id/{id}`，与已有 `/account-pools/credentials`、`/status` 等接口分开。注册测试必须覆盖完整 Gin 路由树，不改用 v0，也不改变已有接口语义。

实验修改、晋级、回滚与成员变更同样走 CAS、幂等及审计网关，不能只有在线策略接口受到保护。已有 v8 创建/禁用/删除与成员接口保留兼容字段并接入该网关；已迁移号池的写请求缺少前置版本时统一返回 428，旧客户端可读取但不能绕过并发保护写入。迁移须同步部署支持新契约的管理面板。只读 explain/validate 不占用操作 ID，也不能发布状态。

### explain 示例

请求：`{"model":"gpt-6-astra","protocol":"responses","policy_source":"active"}`。

响应字段：`pool_id`、`pool_instance_id`、`policy_revision`、`membership_revision`、`catalog_revision`、`snapshot_at`、`would_select`、`reason_code`、`candidate_count`、`excluded[]`、`quota_freshness`、`binding_effect`、`advisory=true`。

它不创建 session、不推进 cursor、不占 quota、不更新 cooldown；并发真实流量可能改变最终实际选择，所以不能显示为“下一次保证命中”。完整排除列表有分页/上限，列表截断不改变实际筛选和计数。

### 写入及错误

| HTTP / code | 前端处理 |
| --- | --- |
| 428 `precondition_required` | 重新读取当前版本，不发送无条件覆盖 |
| 412 `policy_conflict` | 保留草稿，显示基础/当前/草稿差异，用户重新审查 |
| 409 `credential_busy` / `membership_changed` | 显示具体阻断成员，不能靠重试按钮循环写 |
| 409 `experiment_baseline_changed` | 停止旧比较，重新基于当前版本建立实验 |
| 422 `invalid_policy` | 定位字段，禁止发布；不回显秘密源内容 |
| 202 `policy_activation_pending` | 已持久化的异步操作显示“已保存，等待生效”，按 operation 读回 |
| 501 `capability_unsupported` | 展示真实能力限制，不降级到未隔离执行 |

写响应丢失时状态为“结果未确认”，用提交前已知的操作 UUID 查询 operation，再读取 effective revision；不能新生成 key 盲目重试。页面重载后通过 workspace 的待完成操作恢复观察。操作记录至少保留到完成后 7 天；超过保留期的查询不能承诺返回原结果，客户端必须重新读取并审查，不能把旧 key 当作新的发布意图。

## 9. 可观测性、数据保留和安全

每池展示实际 request 和 attempt 两种口径，重试成功请求不能同时计为两个成功请求。stream 只有确认结束才记完成；取消、首字节延迟和上游执行时间单独计。

指标包括：请求量、成功率、429/5xx、首字节、在途/排队、会话命中/重绑、按原因无候选、quota fallback、影子可比数、差异率、数据覆盖、丢样率、灰度真实流量。聚合维度必须含 pool instance、policy revision、model/protocol、experiment arm；principal/session 只在受限事件中使用摘要，避免高基数指标。

每池都有独立有界内存 ring 与事件队列；共享 worker 按池公平 drain。建议默认最近 200 条、队列 512 条、采样 100%，仅作初始容量参数；压测决定最终值。账户选择仍用完整候选集，128 条等展示上限不能截断算法输入。

日志目录由服务端控制，前端不提供任意路径读取；按内部 UUID 组织文件。日志轮转和总磁盘配额同时有界，各池保留量不能无限累积。遥测满/不可写时丢弃并计数，推理继续；控制面审计失败则禁止宣告发布成功。没有磁盘历史时明确显示“本次进程以来”，不能把重启后的 0 当恢复成功。

决策记录不含 bearer/API Key、token、原始 session、提示词、响应正文或原始插件错误。以稳定匿名 credential ref 展示，运维可经授权跳转到对应账户详情。全局管理员总览单独标注“全部号池”，进入单池后所有指标重新查询，不复用全局卡片。

## 10. 能力范围与兼容性

| 场景 | 首个正式版本 |
| --- | --- |
| 现有支持的 HTTP/stream/count 协议 | 必须完整接入统一 pipeline |
| Kiro 等正常 credential executor | 支持池内调度；额度调度按 capability 决定 |
| 第三方 scheduler | 默认仍拒绝；后续只接收宿主过滤的候选、opaque scope、版本，返回后宿主再次验证 |
| Home | 不支持池调度；保持现有明确错误，需独立 Home 协议与跨仓库交付 |
| WebSocket/realtime、视频资源、continuation | 保持当前 fail-closed；先实现 owner ledger、跨连接 scope 与终止回收，再开放 |
| 单进程重启 | 配置/成员/策略历史持久；游标和 in-flight 是临时状态，黏性恢复能力须标注 |
| 多副本 CPA | 共享 storage 不等于共享 admission；独立节点不承诺集群总限额，发布需停流及全节点验证 |

同池独立调度第一版按单实例验收。未来分布式需单一权威协调者、跨节点租约/fencing token、策略提交 quorum 与全局 session ledger；这不是换成 Redis 就自动完成的能力。

原生插件仍是受信任扩展代码，池 scope 与返回校验不是恶意插件沙箱。只有遵守宿主执行契约的插件能力才列入支持矩阵。

## 11. 迁移与回滚

1. **预检**：导出配置和成员快照；识别全局设置、pool strategy、凭据 override、兼容组混池、未知身份、插件/Home、零权重和未分配账户。
2. **生成迁移计划**：为每池复制当时实际生效策略，包括策略、黏性 TTL/subagents/rebind、重试和账户优先级/权重，生成稳定 refs。原有 model mapping/payload/代理不做隐式改写。
3. **核对行为**：针对现有各模型执行零副作用 explain 和固定事件序列回放；结果差异必须解释。现有从全局继承的值冻结为该池显式配置。
4. **建立一致持久化点**：单实例短暂停止新的准入，确认源快照未变，原子提交策略；已在途继续携带旧 admission。不在迁移中移动账户。
5. **恢复并验证**：同池候选、重试、模式、模型列表保持一致；一个池配置修改只改变其版本与状态。新额度算法默认不作为在线策略启用。
6. **迁移入口**：旧 `#/routing` / `#/quota-shadow` 跳转新工作区或只读兼容页；有多个池时先选池，不默认修改第一个池。旧全局配置只影响未迁移范围，已迁移池不再动态继承。
7. **逐池实验**：可以只为 GPT 池启动影子，Kiro 池仍用原策略；逐池灰度，不联动发布。
8. **回滚**：优先发布本池历史策略为新版本。二进制降级前导出兼容旧 schema，确认新字段已转换并排空新特性流量；旧版本遇未知 schema 应拒绝启动，不能忽略后放开路由。

账户池隔离总开关继续保留现有“变更后重启”契约；普通池内策略发布设计为热更新。修改全局默认模板不改变已发布的池。

## 12. 开发拆分和验收

按依赖顺序交付，完成独立状态之前不开放额度实调度。

| 阶段 | 工作包 | 完成判据 |
| --- | --- | --- |
| P0 | PoolPolicy schema、compiler、稳定 refs、状态归属审计 | 任意 A 池变更不改变 B 池的行为/状态；保持现有协议隔离 |
| P1 | 池级 API、CAS 发布、恢复日志、统一 explain | 失败注入可恢复；不出现“保存成功、运行未更新”假成功 |
| P2 | 新池工作区、旧入口收敛、单池统计 | 不再出现全局数字伪装单池；后端 explain 替代前端估算 |
| P3 | 统一额度快照、插件 capability、独立影子 | 未知额度正确降级；影子开关不影响真实请求和其他池 |
| P4 | 可审查灰度、晋级、回滚、压测 | 通过单实例发布门槛后开放额度在线策略 |

目标改动位置：`internal/config`（schema/校验）、`sdk/cliproxy/pool`（可信 scope）、`sdk/cliproxy/auth`（runtime/selection/admission/实验）、`internal/pluginhost` 与 `sdk/pluginapi`（额度 capability）、`internal/api/handlers/management`（v8 控制面）、`web/management/overlay` 与新增小 patch（界面）。不在 executor 目录放通用调度 helper，不独立修改 translator。

### 必须测试的矩阵

| 类别 | 核心用例 |
| --- | --- |
| 交错独立性 | A 单独执行与 A/B 交错执行具有相同 A 选择序列；B 发布/关闭实验不重置 A |
| 模型与协议 | HTTP、stream、count、图片/音频及 aliases；不支持入口仍明确拒绝；`auto` 不越池 |
| 竞争与安全 | 选择与迁池/禁用/撤权/刷新并发；最终 admission 拒绝旧代数；同名同 session 跨池不共享绑定 |
| 热更新 | 名称/日志/影子改动保留在线状态；策略变更只重置对应池的必要子状态 |
| 额度 | 无数据、stale、reset 未确认、乱序、时钟偏移、model-specific、重复主体、Kiro 缺 capability |
| 影子纯度 | 开关/预览/丢样前后实际选择、cursor、绑定、lease、上游调用次数完全不变 |
| 流式语义 | 输出前后失败、cancel 后 executor 未结束、重试总预算和实际 attempt 计数 |
| 发布恢复 | CAS 冲突、写入失败、响应丢失、同 key 重放、写后崩溃、外部文件改动、storage 权威端失败 |
| 观测 | 服务端池筛选、分页、分母、重启 epoch、候选截断、版本切分、实际结果与影子不能混计 |
| 前端 | 连接 ABA 切换、未保存草稿、412/409/202/503、响应丢失与读回失败、慢响应、权限/能力降级、七语言、键盘和窄屏 |

并发测试用 channel、可控时钟和显式版本；不靠 sleep。全量 `go test ./...`、关键路径 `-race`、必需的 server build、管理端干净构建 `bun run verify`，加真实浏览器验收。

性能验收比较旧实现与新 pipeline：100/1,000/10,000 credential、1/10/100 活跃池、长流混合重试、一个池耗尽 shadow 队列。首轮目标为同负载调度 p99 增量不超过 10%、吞吐下降不超过 5%。[实现记录](pool-scheduling-implementation_CN.md)已包含选择与准入的本机微基准；单池 10,000 账户尚未达标，混合长流与故障压测尚未完成。完整验收需输出 CPU/内存/锁等待、数据覆盖和丢样，而非只报平均值。若达不到，优化池内增量索引和共享不可变快照后再开放。

### 发布前阻断项

零跨池执行；Kiro/plugin 成员刷新重启不丢；失效源写入不生效；完整回滚可演练；额度数据不足时不误停机；实际/影子统计口径准确；既有不支持的有状态协议仍无法绕过边界。任一失败，不以隐藏按钮或调整测试分母代替修复。

## 13. 本轮交付状态

本分支已实现独立 runtime、池级发布 API、影子/灰度/回滚和连接真实 API 的管理工作区；本次未部署生产。完整设计中插件额度 capability、多存储事务、全面观测及部分性能门槛尚待交付。具体能力、基准及复现步骤见[实现与验收记录](pool-scheduling-implementation_CN.md)。
