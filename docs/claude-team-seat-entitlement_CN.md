# Claude Team 席位识别与 Fable 路由

问题出在 CPA 本地选账号的阶段。旧版 OAuth 只保存 `plan_type=team`，没有区分成员席位；Fable 在没有管理员覆盖时又只接受 Max。因而同池即使有高级席位，`claude-fable-5-2` 仍可能返回 `503 pool_model_not_supported`，一次上游请求都没有发出。修复保留 Team 套餐，单独记录席位，不把高级成员伪装成个人 Max。

## 席位数据契约

[OAuth 登录和刷新](../internal/auth/claude/anthropic_auth.go)读取 `organization.seat_tier`；只有 Team profile 本身同时提供账号和组织 UUID 时，才记录该成员的席位。凭据仅新增 `claude_seat_tier`，不保存完整 profile。两端空白会被移除，只接受 1–64 个小写 ASCII 字母、数字或下划线。[后端分类器](../internal/auth/claude/seat/seat.go)按完整枚举匹配，管理面板不重复推断。

| 上游席位值 | v8 `claude_team_seat` | 默认 Fable 候选 |
| --- | --- | --- |
| `team_tier_1`、`team_bendep_nonprofit_premium`、`team_labs_premium` | `premium` | 是 |
| `team_standard`、`team_bendep_nonprofit_standard`、`team_labs_standard` | `standard` | 否 |
| 未知枚举、缺失、`null`、格式错误，或凭据缺少账号/组织标识 | `unknown` | 否 |

格式有效的未知枚举可随凭据保留，但不能授予资格。组织名称、成员个人的 Pro/Max 标记、`rate_limit_tier`（即便含 `max_5x`）及配额余额都不是 Team 高级席位的证据。

## 路由与持久化

- [同一资格判定](../sdk/cliproxy/auth/claude_model_entitlement.go)检查凭据实际要访问的上游模型，包括别名、前缀和 thinking 后缀。对 Fable 订阅先排除已知 Pro/Free，再检查已有布尔型 `claude_fable_enabled`，最后默认允许 Max、明确的 Ultra 和 Team Premium。`false` 仍可停用高级席位。不会自动写入覆盖值、开启 credits 或默认放行 Enterprise。
- 池成员、模型注册、绑定和冷却仍然生效。全池只有不具资格的候选时，本地返回 `503 pool_model_not_supported`；不借用另一池的账号。合资格账号收到的上游拒绝或限额不是这个本地错误。普通 API key、其他提供方及非 Fable 模型沿用原规则。
- 成功取得 profile 时用本次观察替换旧席位：降级、席位缺失、返回非法值或离开 Team 都撤销旧 Premium。正常 token 轮换未取回 profile、且没有身份变更证据时，保留上一份已绑定的席位。明确换账号或组织时，不继承旧席位或本地覆盖；轮换得到的新 token 仍保存。[重登与并发合并](../sdk/cliproxy/auth/metadata_merge.go)阻止旧结果恢复已撤销的权限。
- CLI/SDK 和管理端登录从同一份 token storage 取元数据；[执行器](../internal/runtime/executor/claude_executor_auth.go)在既有刷新、身份准备路径上更新。准备过程中生成的本地账号标识不能证明席位。路由、模型列表不会为了补席位新增网络请求。本次针对本地凭据管理，不改变 Home 模式的能力。

## 升级与验收

1. 部署配套后端及管理面板。在只包含 Team 的测试池中，先选一个已知高级席位和一个普通席位；两者都不需要手动写覆盖或改套餐。
2. 旧文件没有席位时显示“席位未知”。等待 OAuth 正常刷新，或对单个文件调用 `POST /v8/management/credentials/refresh`，请求体为 `{"name":"<凭据文件名>"}`；也可重新登录。即使 token 成功轮换，profile 也可能未取到。重新读取 `GET /v8/management/credentials`，确认两条记录分别是 `premium`、`standard`。无法读取 profile 的 setup token 不会自动获得席位。
3. 在 Fable 已注册且账号可用时，同池高级席位承接 Fable，普通席位仍可承接 Sonnet。高级席位降级且无其他合资格成员时，池内模型列表不再列出 Fable。出现上游 403/429 时，应检查组织模型开关或配额，不要把它当成识别故障。[Anthropic 套餐说明](https://support.claude.com/en/articles/15424964-claude-fable-models-on-your-plan)区分套餐内使用和按量 credits；本地识别不能保证上游授权或零额外费用。
4. 回滚可换回旧版服务和面板，无需批量修改凭据；旧版忽略席位，Team-only 池会恢复旧的 Fable 筛选行为。

离线回归使用合成 profile 和记录调用的执行器：[OAuth 与落盘](../internal/auth/claude/team_seat_test.go)、[文件重载与重登](../sdk/auth/claude_team_seat_test.go)、[Team-only 池与三种派发入口](../sdk/cliproxy/auth/claude_team_seat_test.go)、[已绑定请求派发前降级](../sdk/cliproxy/auth/claude_model_entitlement_test.go)、[池内模型列表](../sdk/api/handlers/claude_team_seat_test.go)及 [v8 只读字段](../internal/api/handlers/management/claude_team_seat_test.go)。[面板构建说明](../web/management/README.md)给出固定版本源码的测试和产物生成步骤。
