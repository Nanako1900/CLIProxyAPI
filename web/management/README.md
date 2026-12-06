# Native management panel extension

This directory builds the official MIT-licensed management frontend from pinned
commit `953fb2444350c6c36052dda46cac0abce6b23ea6` of
[Cli-Proxy-API-Management-Center](https://github.com/router-for-me/Cli-Proxy-API-Management-Center).
The source archive SHA-256 is checked before any build steps run.

`claude-team-seat.patch` displays the v8 credential's Team seat class on Claude
quota cards. Older servers show an unknown seat rather than assuming Standard.

`native-settings.patch` adds the picker to Advanced → Default headers and updates
all seven locales. It also corrects an upstream HTML-escaping assertion and tests
it in English and Chinese, keeping Linux test order from breaking the build.
`oauth-socks.patch` adds mandatory account SOCKS setup before creating built-in OAuth
logins, keeps it optional for plugins, sends it in a POST body, and explains the separate browser proxy setting.
`kiro-json-import.patch` adds a credential import option for the Kiro multi-method
plugin, using its existing authenticated refresh-token login API.
`account-pools.patch` adds the Account pools navigation and route, with localized
pool definitions, client grants, account assignment and protocol base URLs.
`account-pools-polish.patch` updates all seven locales for the tabbed pool
workspace, modal editors, source-aware account list and guarded deletion. The
overlay verifies assignment readback before reporting success.
`quota-shadow.patch` adds the legacy Quota shadow route and seven locales.
`pool-scheduling.patch` consolidates pool scheduling, routing and experiments into
one workspace, preserves same-route query navigation in the upstream transition
component, and translates the new controls in all seven locales. The overlay
uses per-pool ETags and idempotent publication/readback, keeps live and candidate
drafts separate, and exposes backend explanations and rollback.
See [implementation and local verification](../../docs/pool-scheduling-implementation_CN.md)
for supported storage, rollout constraints and remaining design work.
See [Quota shadow](quota-shadow.md) for configuration, runtime statistics,
the review fixes, and verification steps.
`user-agents.patch` moves identity editing into a dedicated **UA control panel**
sidebar page with seven locales. It leaves searchable links in the Advanced header
section. The page combines provider defaults, automatic release lookup history,
credential overrides, searchable samples, editable identity policies and a header
construction reference. Saved runtime state is separate from the draft; saves
patch only changed leaves with ETag and connection-revision guards.
`auth-file-spending.patch` normalizes v8 `usage_accounting` totals on credentials and renders durable lifetime spending (`¥` / `$`), token counts, and `added_at` dates directly on every `AuthFileCard` across all seven locales. `auth-file-rpm.patch` normalizes v8 `runtime_metrics` (`rpm_used`, `rpm_limit`, `rpm_reset_seconds`, `in_flight`), renders live GPT/Codex RPM and in-flight counts directly below lifetime spending on `AuthFileCard`, and adds a 2-second silent auto-refresh toggle to `AuthFilesPage`. The Gemini
tab controls User-Agent for native Gemini, Interactions, native Vertex AI and
Gemini CLI OAuth inference through the optional plugin. The Gemini sample picker
sends and displays only User-Agent.
`overlay/` contains the new React component, API adapter,
configuration mapping, styles, and regression tests. It uses the existing v8
management client, connection guards, controls, and configuration save flow. It
does not inject scripts into a downloaded release or edit generated HTML.

## Build and verify

Required: Node.js 24, Bun 1.4.3, bash, curl, git, and tar.

```sh
bash web/management/build.sh /tmp/cpa-management-source /tmp/cpa-panel/management.html
```

Use an empty source directory. The script installs frozen dependencies and runs
`bun run verify` (tests, lint, TypeScript, and the single-file Vite build). The
output directory receives `management.html` and the upstream `management-LICENSE.txt`.
The Dockerfile runs this same build and pins the panel with
`MANAGEMENT_BUNDLED_PATH`. The management-ui PR workflow also runs this script.

For an upstream refresh, update the revision and archive checksum in `build.sh`,
reapply/rebase the small patch, read the upstream repository guidance, and run the
script again. Keep generated HTML and node_modules out of this repository.

## Manual verification

Run a local CPA with temporary configuration, dummy keys, and a mock upstream.
Send versioned Claude Code and Codex request headers through the inference routes.
Verify collection, import preview, selection, the ordinary save confirmation,
upstream UA after save, restart persistence, and deletion. Verify that secrets and
bodies are absent from catalog responses and its YAML file. Also inspect the
layout at a narrow viewport and that changing connections clears old samples.

See [the user guide](../../docs/user-agent-settings.md) for usage and scope.
For the UA panel, also verify provider switching, sample search/source filtering,
the old Advanced links, review of changes across providers, conflict draft retention,
and narrow-screen layout. On the Gemini tab, verify the channel default, an exact
fixed User-Agent, Auto with the resolved upstream model and CPA platform, and a
credential override. Runtime reports exclude credential secrets and describe
defaults rather than a captured outbound request. The status API is read-only and
never triggers npm lookups.
See [OAuth account proxies](../../docs/oauth-account-proxies.md) for login routing
and the separate browser, OAuth, and inference User-Agent behavior.
See [Account pools](../../docs/account-pools.md#web-management-panel) for the pool
setup sequence, restart requirement, live membership verification and limitations.

For account-pool UI verification, use an isolated CPA with dummy keys and a
temporary auth directory. Create a pool, save grants, move both an OAuth account
and a configured API key, and verify persisted and live membership. Change the
configuration concurrently to confirm a stale save is rejected and its draft
retained. Verify that saved pool IDs stay locked after another pool is removed.
Attempt to delete an enabled or occupied pool, then disable/save and empty it;
confirm deletion removes named grants but preserves wildcard grants and account
files. Check same-label plugin accounts by file ID, readback failures, connection
changes, a narrow viewport, and explicit unassignment. The backend regression
uses a token-only Kiro parser to cover watcher reload, token refresh and restart.
The tests cover source preservation, omitted grants, wildcard validation, ETags,
connection revisions (including ABA switches), missing ETags, and localized
disabled controls. Drafts and raw errors containing credentials are never stored
in browser persistence or rendered in error messages.

## Kiro credential JSON import

With the enabled [Kiro multi-method plugin](https://github.com/nguyenha935/kiro-cpa-plugin)
(`kiro-ha`), open **OAuth login → Other login methods → Kiro JSON import**.
Paste a single account object or an array of objects, preview the accounts, and
start the import. Each account gets its own OAuth session and result. The panel
only reports success after CPA confirms that the credential was saved.

```json
[
  {
    "accessToken": "optional-unused-example",
    "refreshToken": "example-refresh-token",
    "clientId": "example-client-id",
    "clientSecret": "example-client-secret"
  }
]
```

CamelCase and snake_case field names are supported. `accessToken` is not sent:
the plugin refreshes the account before CPA saves it. An entry can override
`region`, `authMethod`/`auth_method` (`builder-id` or `idc`), and
`startUrl`/`start_url`. Otherwise the selected account type and AWS region apply;
the initial defaults are AWS Builder ID and `us-east-1`. Use the account's actual
region. IAM Identity Center also requires its Start URL. Both client fields may
be omitted for supported Kiro desktop refresh tokens only.

Imports are limited to 50 accounts, 1 MiB of input, and 60 KiB per normalized
account. Duplicate refresh tokens and invalid entries are rejected during the
local preview. Failed accounts do not stop the rest of the batch. A lost save
response is shown as unconfirmed; inspect authentication files before retrying
that account. The importer never automatically retries a credential refresh.

This is separate from the plugin's Microsoft External IDP JSON format. No SOCKS
field is required, and plugin/global networking applies. Secrets are sent in
POST bodies, remain out of URLs, are never added to browser storage, and are
cleared from the form after preview and from the batch after completion/close.
The adapter pins calls and session cleanup to the original server and key.
Switching connections or leaving the page stops subsequent entries and cancels
the pending CPA session; already saved accounts remain saved.

The only non-v8 requests are to the plugin's existing, declared custom extension
routes `/v0/management/plugins/kiro/status` and `/v0/management/plugins/kiro/connect`.
No deprecated CPA management endpoint is changed or used as a fallback. Login
start, status/save, and cancellation use the v8 OAuth API.
