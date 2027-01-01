# External-App Integration Profile Contract (v1)

This contract defines how external desktop applications (such as WayLode, Manvi
hosts, or custom native apps) onboard onto Jarvis without copying synthetic
bank fixtures.

Every desktop tenant requires **two paired JSON documents** decoded strictly
(`workflow.DecodeStrict`, rejecting unknown, duplicate, or case-variant keys):

1. **Reviewed application policy:** `policies/<application>.json`
2. **Tenant desktop profile:** `profiles/<tenant>.json`

A tenant profile may only **narrow** its reviewed application policy; it can
never widen `window_matchers`, `read_only_targets`, or `script_policy`, and
`policy` must match `application`.

## 1. Reviewed Policy Schema (`policies/<application>.json`)

```json
{
  "schema_version": 1,
  "application": "<app-id>",
  "window_matchers": [
    {"title_prefix": "<Window Title Prefix>", "process_name": "<optional-binary-name>"}
  ],
  "editable_fields": [
    {"role": "text_field", "name": "Search"}
  ],
  "read_only_targets": [
    {"role": "button", "name": "Refresh"},
    {"role": "text_field", "name": "Search"}
  ],
  "permitted_step_kinds": [
    "press", "click", "set_value", "scroll", "extract", "assert", "wait", "conclude"
  ],
  "permitted_effects": ["read"],
  "sensitive_targets": [
    {"role": "text_field", "name": "API Token"}
  ],
  "unattended_change": false
}
```

### Policy Rules
- `schema_version` must be `1`.
- `application` must match the policy filename (`policies/<application>.json`)
  and must not be `jarvis-bank`.
- `window_matchers` (or `windows` for exact titles) defines the allowed window
  identity. Each matcher requires at least one of `title`, `title_prefix`, or
  `process_name` (`title` and `title_prefix` are mutually exclusive).
- `sensitive_targets` lists controls whose values are automatically redacted by
  `jarvis.ax.observe`, `jarvis.ax.query`, and run observations.
- Keep `unattended_change: false` unless a reviewed human approval policy
  explicitly authorizes unattended mutations.

## 2. Tenant Profile Schema (`profiles/<tenant>.json`)

```json
{
  "schema_version": 1,
  "tenant": "<tenant-id>",
  "application": "<app-id>",
  "policy": "<app-id>",
  "platforms": ["darwin", "windows", "linux"],
  "window_matcher": {
    "title_prefix": "<Window Title Prefix>"
  },
  "read_only_targets": [
    {"role": "button", "name": "Refresh"},
    {"role": "text_field", "name": "Search"}
  ]
}
```

### Profile Rules
- `schema_version` must be `1`.
- `tenant` must match the profile filename (`profiles/<tenant>.json`) and match
  `^[A-Za-z][A-Za-z0-9_.-]{0,95}$`.
- `policy` must equal `application` (or be omitted, in which case it defaults to
  `application`).
- `kind` must be omitted for desktop profiles (`"inputs"` is reserved for
  sensitive-input catalogs and refused by the desktop loader).
- Specify either `window_title` or `window_matcher` (never both), and the
  matcher must stay within `policies/<application>.json`.
- `platforms` must include the current host OS (`darwin`, `windows`, or `linux`).
- **Explicit PID requirement:** For every non-bank application, callers must
  pass an explicit `pid` (`> 0`) to `jarvis.ax.observe`, `jarvis.ax.query`,
  `jarvis.run.start`, `jarvis.discovery.start`, `jarvis.task.run`, and
  `jarvis.session.open`.

## 3. Reference Implementation

See `profiles/waylode.json` and `policies/waylode.json` for a validated
reference configuration, and `docs/agent-cli.md` for loopback authentication,
SSE/WebSocket subscriptions, non-locking AX inspection, and approval flows.
