# Agent CLI and Runtime Transports

Agents can drive Jarvis from a shell, through a unified `manvi serve` host
plane via dynamic Unix-socket proxying, or over a Bearer-authenticated loopback
HTTP/WebSocket MCP gateway:

- **`jarvis ops` and `jarvis call`** run one host-plane operation per process.
  They use the same `serve` server and handlers the workbench reaches over
  stdio, so no behaviour is implemented twice.
- **`jarvis replay --events` and `jarvis discover --events`** run a workflow
  unattended. They stream NDJSON and stop at the first human gate.
- **`jarvis serve --listen` + `manvi serve --module`** loads Jarvis dynamically
  at runtime behind a single `manvi serve` sidecar connection without compiling
  Jarvis into `manvi`. See [Dynamic Manvi proxy module](#dynamic-manvi-proxy-module).
- **`jarvis serve --mcp-listen` / `jarvis mcp`** exposes a concurrent
  loopback-only (`127.0.0.1`) HTTP and WebSocket MCP gateway with per-launch
  random Bearer tokens for multi-client and browser-adjacent consumers. See
  [Loopback HTTP/WebSocket MCP gateway](#loopback-httpwebsocket-mcp-gateway).
- **Yolo mode** (`--yolo`, or `JARVIS_AGENT_MODE=yolo` in the agent's
  environment) lets an agent operate Jarvis as a person would. It answers gates
  on stdin, acts, takes over, promotes, and stores inputs. Every run and
  promotion it makes is recorded as the agent's. See [Yolo mode](#yolo-mode).

Code: `cmd/jarvis/agent.go`, `cmd/jarvis/watch.go`, `cmd/jarvis/main.go`,
`internal/app/agent.go` (the classification table and `AdmitAgent` /
`AdmitAgentLive`), `internal/mcpserver/` (loopback HTTP/WebSocket MCP gateway),
and `internal/app/operator.go` (agent attribution).

## `jarvis ops`

```sh
jarvis ops [--root DIR]
```

This lists the operations this build serves, as reported by the server's
`hello`, with each one's class:

| Class | Meaning | Can `call` it? |
|---|---|---|
| `agent` | Reads, compiles or diagnoses from disk. Not strictly read-only: `inputs.list-keys` appends an audit line to `.local/inputs/serve.log`, and `capability.compile` with `"register":true` adds a draft catalog revision, as `jarvis compile --register` already does. | yes |
| `human-only` | Approves, acts, takes over, promotes, sets a credential, reads or writes a sensitive input, or exports an existing run (`jarvis.evidence.export`) | never: `E_AGENT_REFUSED` |
| `process-scoped` | Addresses a run or job held in the memory of the process that started it | no: `E_PROCESS_SCOPED`. Use `--events` |
| `refused` | A Manvi host-plane built-in (`policy.*`, `chat.*`, …) or an unclassified op | no: use the `manvi` CLI |

A `jarvis.*` op added without a classification is refused. It also fails
`TestEveryServedJarvisOpIsClassified`.

## `jarvis call`

```sh
jarvis call OP [--params JSON|@FILE|-] [--root DIR] [--timeout 35s]
jarvis call jarvis.capability.read --params '{"path":"examples/balance.json"}'
jarvis call jarvis.trace.replay --params @replay.json
jarvis call jarvis.doctor
```

stdout is exactly one JSON line, the host plane's response envelope:
`{"id":"call","ok":true,"result":…}` or
`{"id":"call","ok":false,"error":{"code":…,"message":…}}`.

- **Synchronous ops** write the server's own bytes unchanged.
- **Background ops** (`jarvis.doctor`) are polled with `jarvis.job.get` until
  they end. Their `result` is the operation's result, not the job record.
- **`--timeout`** bounds the whole call, polling included. It must be at most
  10 minutes.

The admit check enforces these limits:

- **`run.control`:** the `approve` and `resume` kinds are refused as
  human-only. They are checked before process scope, so a later transport that
  can reach live runs cannot let them through.
- **Path params** (`path`, `capability_path`), matched case-insensitively as
  `encoding/json` matches them:
  - They must resolve through symlinks to an existing file inside `--root`.
  - They must not resolve under `.local/`, which holds sensitive inputs,
    provider-private discovery sessions and promotion records.
- **`jarvis.trace.replay`** takes params only from `@FILE` or `-` (stdin), so
  input values stay out of argv and shell history.

## `--events` on replay and discover

```sh
jarvis replay --events --capability examples/balance.json --tenant north
```

stdout carries one JSON object per line. stderr keeps its human-readable lines.

| `event` | Fields |
|---|---|
| `started` | `run_id` |
| `phase` | `phase`, `epoch`, `controller`, `reason`, on every phase change |
| `needs_human` | `phase` (`awaiting_approval` or `paused`), `action_id`, `observation_id`, `epoch` |
| `timeout` | `phase`, `epoch`, `reason`, emitted before `finished` when `--timeout` expires |
| `cancelled` | `phase`, `epoch`, `reason`, emitted when the run is cancelled by an interrupt |
| `finished` | `phase` and `run`, the final run view (the shape `jarvis.run.get` returns) |
| `exported` | `path`, emitted when `--export FILE.zip` writes the finalized run's evidence |

In `--events` mode stdin is not read. At the first human gate the run is
cancelled at the gate's epoch, the run finishes, and the command exits 4. If
the cancelled run has not finished within 30 seconds, the command still exits
4. To approve, rerun at a terminal without `--events`, or use the workbench.
`--timeout` bounds the overall run (`replay` defaults to unbounded; `discover`
defaults to 15m). It is capped: `replay` accepts at most 24h and `discover` at
most 15m (the former fixed discovery limit), and a larger value is a usage error
(exit 2). `jarvis serve` clients' `timeout_ms` is held to the same ceilings and
is rejected with an error naming the maximum. On expiry the command exports evidence if `--export` was requested, and exits 5.
A first SIGINT cancels the run, waits up to 30 seconds for evidence
finalization, writes `--export` if requested, and exits non-zero; a second
SIGINT aborts immediately without waiting.

## Yolo mode

Yolo is the owner's choice to let agents drive Jarvis end to end. It is off by
default.

**Turning it on.** Pass `--yolo` to `call`, `ops`, `replay` or `discover`, or
set `JARVIS_AGENT_MODE=yolo` in the agent's environment.

- Any value other than `yolo`, `default` or empty is a usage error (exit 2).
- Only `cmd/jarvis` reads the mode. `jarvis serve` (the workbench host),
  `cmd/qualify` and every other command ignore it.

### Answering gates

```sh
jarvis replay --events --yolo --capability examples/create-subaccount.json \
  --inputs scenarios/subaccount.inputs.json --contract scenarios/subaccount.contract.json \
  --export evidence/out.zip
```

At each gate, the `needs_human` event carries `"answer":"stdin"` along with the
gate's `epoch`, `action_id` and `observation_id`. The agent answers by writing
one JSON object per line to stdin:

```
{"kind":"approve","epoch":3,"action_id":"…","observation_id":"…"}
{"kind":"deny","epoch":3,"action_id":"…","observation_id":"…"}
{"kind":"cancel|pause|resume|refresh|focus|takeover|handback","epoch":3}
{"kind":"act","epoch":3,"spec":"press Submit"}
{"kind":"assist"}
```

The rules:

- **Strict decoding.** Unknown, duplicate and case-variant member names are
  refused. Lines are capped at 64 KiB.
- **Exact match.** `approve` and `deny` must name the pending gate exactly.
  Every kind except `assist` must carry the current epoch, so an answer written
  for one gate cannot land on the next.
- **Acknowledgement.** Each line gets a `{"event":"control","kind":…,"sent":…}`
  reply. `sent` means the control reached the run, not that the run applied
  it. A refusal by the run arrives as a `control_refused` event.
- **No answer.** If stdin reaches EOF while a gate is waiting, or
  `--gate-timeout` (default 5m) passes, the run is cancelled and the command
  exits 4. EOF before any gate is fine: a read-only run finishes normally.
- **Export.** `--export FILE.zip` writes the evidence of the run this command
  just ran, in every mode, including after an exit-4 cancel. That differs from
  `jarvis.evidence.export` over `call`, which can export any run and stays
  human-only. The destination may be any path the user can write, outside the
  root included; an existing file is never overwritten.

Without `--events`, yolo does not answer gates. The interactive loop keeps its
terminal-only rule for `approve`, `act` and the rest.

### One-shot calls

`jarvis call --yolo` also admits `jarvis.catalog.promote` and
`jarvis.inputs.put`. `inputs.put` takes params only from `@FILE` or `-`.

These stay refused even in yolo:

- **Ops that need a live run or credential:** `run.*`, `key.set`, `export`,
  `frame` and `anchor` (`E_PROCESS_SCOPED`). Use `--events --yolo` instead,
  and `GEMINI_API_KEY` in the environment for discovery.
- **`jarvis.inputs.get`:** it prints a stored secret into the agent's
  transcript, and no run needs it.
- **Unclassified ops, Manvi built-ins, and private paths:** path params under
  `.local/` or outside the root are refused.

Promotion history and `inputs.put` are read-modify-write files guarded only by
an in-process lock. A yolo call that races a live workbench writing the same
file can lose one of the two updates: the last writer wins.

### Attribution

An agent-operated run never claims a human approval. These records attribute
the run to the agent:

- **`operator.json`** is written into the run's evidence directory before the
  run can accept a control:
  `{"schema_version":1,"operator":"agent","mode":"yolo","human_qualified":false}`.
- **The journal** (`events.jsonl`) and the run view record the agent in place
  of `"human"`. Manvi's runner writes "human" for acts and takeovers. It also
  journals approve and deny as `"automation"`, because a control carries no
  actor. Both become `"agent"`.
- **The run view** carries `"operator":"agent"`, and promotion history carries
  `"promoted_by":"agent"`.
- **Unattended replay** (`jarvis replay --unattended`) refuses a capability
  revision whose latest promotion an agent made, whoever starts the replay. The
  catalog status alone says only "approved"; a person promoting the same
  revision again is what admits it.
- **`cmd/qualify`** refuses to start when `JARVIS_AGENT_MODE` is set, and its
  interactive approver requires a terminal. It builds its own App with no
  operator, so the per-run refusal of an operator-marked run is defence in depth
  for a host that marks runs, not what keeps agents out.

Two places still say "human" and are known residue:

- **`bundle.json`** files agent acts under `human_actions`, because DevCouncil's
  Bundle has no actor field.
- **The run's `controller`** reads `human` after an agent takeover. This is
  Manvi's term for "not automation".

`operator.json` is the authority for both. The verifier reads neither actors
nor unlisted files. That conclusion comes from reading the `dc-evidence` and
`dc-verify` sources, not from a verified run.

## Dynamic Manvi proxy module

A host that already manages a `manvi serve` sidecar (such as WayLode) can reach
`jarvis.*` operations over the same NDJSON stream without compiling Jarvis into
`manvi`:

1. **Start Jarvis on a peer-UID-authenticated Unix socket** (or let Manvi spawn
   it from the declaration's `command`/`args`):

   ```sh
   jarvis serve --listen /abs/0700-dir/jarvis.sock --idle-exit 5m --root /path/to/Jarvis
   ```

   `jarvis serve --listen` reuses Manvi's `serve.ListenSocket` (`0700` directory,
   `0600` socket, `SO_PEERCRED`/`LOCAL_PEERCRED` same-UID verification) and
   registers `App.AgentModule(AgentModeDefault)`, gating every `jarvis.*` call
   through `AdmitAgentLive`. `OpHumanOnly` operations (including
   `jarvis.catalog.promote`, `jarvis.key.set`, `jarvis.run.takeover`, and
   `jarvis.inputs.get`) stay refused with `E_AGENT_REFUSED`, while live
   process-scoped operations (such as `jarvis.job.get` for polling async
   `jarvis.doctor` jobs) are admitted after human-only checks pass.

2. **Declare the external module** in a JSON file outside the repository:

   ```json
   {
     "name": "jarvis",
     "namespace": "jarvis",
     "socket": "/abs/0700-dir/jarvis.sock",
     "command": "/abs/path/to/jarvis",
     "args": ["serve", "--listen", "/abs/0700-dir/jarvis.sock", "--idle-exit", "5m"]
   }
   ```

   `command` and `args` are optional when `jarvis serve --listen` is already
   running.

3. **Authorize the declaration's SHA-256 fingerprint** in Manvi's MCP trust
   store (`~/.config/manvi/mcp-trust.json`, `MANVI_MCP_TRUST_FILE`, or
   `MANVI_MCP_TRUST`). Running `manvi serve --module /abs/jarvis-module.json`
   before authorization fails closed and prints the exact `sha256:...`
   fingerprint without spawning or dialing Jarvis.

4. **Start `manvi serve` with `--module`** (repeatable, or via
   `MANVI_SERVE_MODULES`):

   ```sh
   MANVI_MCP_TRUST="sha256:..." manvi serve --module /abs/jarvis-module.json
   ```

   At startup, `manvi serve` verifies trust, connects to the Unix socket,
   inspects `hello`, registers only `<namespace>.*` (`jarvis.*`) operations on
   `serve.Router`, and refuses reserved Manvi namespaces or operation name
   collisions. `Manvi/scripts/check-consumers.sh` exercises this full path at
   runtime.

## Loopback HTTP/WebSocket MCP gateway

For concurrent local MCP clients (Manvi agents, IDE MCP clients, or local
browser-extension bridges such as Vani), Jarvis provides a loopback-only HTTP
(`POST /mcp`) and WebSocket (`GET /mcp/ws` or `GET /mcp` with
`Upgrade: websocket`) MCP gateway:

```sh
# Run alongside the Unix-socket daemon (zero controller-slot contention):
jarvis serve --listen /abs/0700-dir/jarvis.sock --mcp-listen 127.0.0.1:8787

# Or run standalone (direct in-process, or multiplexed over an existing socket):
jarvis mcp --listen 127.0.0.1:8787 --socket /abs/0700-dir/jarvis.sock
```

Security and concurrency rules:

- **Loopback-only binding:** `--mcp-listen` / `--listen` accepts only
  `127.0.0.1:<port>` and refuses `0.0.0.0`, `::`, or non-loopback hosts.
- **Per-launch random Bearer token:** Generated with `crypto/rand` and written
  exclusively to a `0600` file in the user's private state directory (default
  `$XDG_STATE_HOME/jarvis/mcp.token` / `~/.local/state/jarvis/mcp.token`,
  overridable with `--mcp-token-file` / `--token-file`). The token is never
  printed to stdout, stderr, or durable logs, and is removed on shutdown.
- **Authentication and `Origin` guardrails:** Missing or invalid
  `Authorization: Bearer <token>` headers are rejected with HTTP `401`. Any
  cross-site `Origin` header (anything other than `http(s)://127.0.0.1` or
  `http(s)://localhost`) is rejected with HTTP `403`.
- **Concurrent MCP multiplexing:** Multiple clients can invoke `initialize`,
  `tools/list`, and `tools/call` concurrently over HTTP and WebSocket without
  controller-slot contention. Async operations such as `jarvis.doctor` are
  polled via `jarvis.job.get` automatically.
- **Agent gate:** Every `tools/call` request is gated through `AdmitAgentLive`,
  keeping `OpHumanOnly` operations and `jarvis.inputs.get` excluded from
  `tools/list` and refused with `E_AGENT_REFUSED` if invoked directly.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | ok, or help (`-h`, `--help`, `help`) |
| 1 | The operation ran and failed, the run failed, or verification did not pass |
| 2 | Usage error (unknown command, invalid flag, bad arguments), or `E_BAD_REQUEST` / `E_TOO_LARGE` |
| 3 | Refused by the agent gate (`E_AGENT_REFUSED`, `E_PROCESS_SCOPED`) or promotion approval verification (`E_APPROVAL_REFUSED`) |
| 4 | A run reached a human gate under `--events` that no one answered, and was cancelled |
| 5 | `--timeout` passed (`E_TIMEOUT`) |

All `jarvis` commands exit 0 on help (`-h`, `--help`, `help [command]`) and exit 2 on usage or flag errors, writing help and usage diagnostics to stderr. Non-agent commands exit 1 on runtime failures.

## Signed human promotion tokens

For headless CLI and CI/CD pipelines, `jarvis catalog` provides an offline
Ed25519 approval workflow so a human reviewer can authorize a specific
capability digest without giving the pipeline or any agent process a signing
key:

```sh
# 1. On a human workstation holding the private Ed25519 key (0600, outside .local/):
jarvis catalog sign --capability examples/balance.json \
  --key "$HOME/.keys/jarvis-approver.pem" \
  --key-id reviewer-1 \
  --ttl 24h \
  --out approval.json

# 2. In a headless CI/CD pipeline (no TTY required when --approval-token verifies):
jarvis catalog promote --id bank.balance --revision 1 --approval-token approval.json

# 3. Inspect promotion audit records (including approver_key_id and token_sha256):
jarvis catalog history --id bank.balance
```

### Trust store and verification rules

- **Trusted approver keys:** By default, `jarvis catalog promote` loads trusted
  Ed25519 public keys from `<root>/.local/approvers.json`, or from an explicit
  read-only path passed via `--approvers PATH` (recommended in CI/CD so same-user
  agent processes cannot write the trust store):

  ```json
  {
    "schema_version": 1,
    "keys": {
      "reviewer-1": "<base64-ed25519-public-key-or-PEM>"
    }
  }
  ```

- **Strict decoding and binding:** Approval tokens are decoded with
  `workflow.DecodeStrict` (rejecting unknown, duplicate, or case-variant fields)
  and bind `schema_version`, `capability_id`, `revision`, `sha256`, `issued_at`,
  `expires_at`, and `key_id` under a domain-separated Ed25519 signature.
- **Refusal behaviour:** Any missing token without a TTY, expired timestamp,
  untrusted `key_id`, invalid signature, or digest/revision mismatch exits `3`
  with a structured JSON error on stderr and leaves the catalog and
  `.local/promotions/<id>.json` untouched.
- **Interactive fallback:** When `--approval-token` is omitted at an interactive
  terminal, `jarvis catalog promote` prompts for confirmation before promoting.
  Piped/non-TTY stdin without `--approval-token` is refused with exit `3`.
- **Unattended replay:** Verified human-signed promotions leave `promoted_by`
  empty and record `approver_key_id` and `token_sha256` in
  `.local/promotions/<id>.json`, so `jarvis replay --unattended` admits them
  while continuing to refuse agent `--yolo` promotions (`promoted_by: "agent"`).
- **Private key storage rules:** Never pass private keys or raw secrets on the
  command line in argv. `jarvis catalog sign --key` reads keys only from a
  regular file with strict permissions (`0600` or stricter on Unix) and refuses
  any key path stored inside `<root>/.local/`.

## Security

**In yolo mode:**

- Any process running as the owner that sets one flag or environment variable
  can approve account-changing actions, type into the attached application,
  take over the desktop, promote capabilities for unattended replay, and
  overwrite stored sensitive inputs.
- Nothing technical separates an agent from a person here. The mode is intent
  plus audit, not a boundary.
- What it preserves is honesty: agent-operated runs are marked before the first
  control and never journal a human actor, and qualification refuses them.
- Credentials still never enter argv. `inputs.get` stays refused.

**Outside yolo mode,** the human approval gate is also enforced on the
interactive CLI:

- `jarvis replay` and `jarvis discover` accept `approve`, `resume`, `assist`,
  `takeover`, `handback` and `act …` only when stdin is a terminal.
- Piped stdin may still send `deny`, `cancel`, `pause`, `refresh` and `focus`,
  which can only stop or re-observe.
- Before this change, a process piping `approve` into `jarvis replay` could
  answer an account-changing approval.

These are same-user fences against accidental self-approval and transcript
leakage, not a security boundary:

- A pseudo-terminal passes the terminal check.
- A same-user process can still read `.local/` directly or pipe NDJSON into
  `jarvis serve`, which is unchanged for the workbench.
- The path check on `jarvis call` params resolves symlinks once, and the
  handler opens the path again, so a symlink swapped in between is followed. A
  hard link into `.local` is not seen as `.local` at all. The bound applies
  only to `jarvis call`; other subcommands' path flags are not bounded.

A real boundary needs an approval credential the agent cannot hold. That is a
change to Manvi's broker.

## When the tool MCP servers are down

These CLIs answer from the same stores as their MCP servers. Both binaries
were found on PATH on 2026-11-18.

| MCP tool | CLI fallback |
|---|---|
| `devmap_*` | `devmap`. Ran on 2026-11-18: `paths --json`, `status --json`, `impact FILE::SYMBOL --json`, `affected FILE --json`, `gap-record`. Listed in `AGENTS.md` but not run: `explore`, `search`, `ask --evidence`. |
| DevCouncil MCP | `devcouncil`, also installed as `dev` and `devc`. Taken from `devcouncil --help`, not run: `gate status --json`, `task show ID --json`, `verify TASK_ID --json`, `doctor --json`. |
| `waylode_*` | No query CLI was found; `waylode-hook` is the hook entry point. Report the gap rather than substituting another tool. |

If a devmap MCP entry points at a missing binary, the CLI on PATH still
answers. `devmap paths --json` reports the dead registration as
`missing_binary_warning` and names the config file that holds it. On
2026-11-18 that was a user-level Claude config, not a file in this repository.
