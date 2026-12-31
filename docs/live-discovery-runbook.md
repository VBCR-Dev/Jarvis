# Live discovery runbook

One instrumented command per stage for the end-of-project live Gemini discovery
run. Fixture rehearsal (`--provider fixture`) is labelled `not live` and does
not satisfy this runbook. Do not put credentials in capabilities, command
arguments, repository files, or chat — use the workbench memory field or
`GEMINI_API_KEY` in the process environment.

Sanitized evidence destination for a completed live run:

```text
evidence/discovery/<RUN_ID>/
```

Copy only the public, scrubbed artifacts listed in stage 6. Private Gemini
continuation under `.local/discovery/` is never a published artifact.

## Stage 0 — Build and doctor

```sh
go run ./cmd/dev build --manvi /path/to/Manvi --devcouncil /path/to/DevCouncil
./build/jarvis doctor
```

Must prove: binaries exist under `build/`, accessibility and selected-window
capture are available in this launch environment. Credential presence alone is
not proof of provider access.

Every stage passes `--live`. Without it `jarvis discover` is a dry run: it
records a plan, sends no input and publishes nothing, which qualifies nothing.

## Stage 1 — Offline fixture rehearsal (optional, not live)

```sh
./build/jarvis discover --live --provider fixture --tenant north \
  --task 'Observe the bank, find the member using the member_id parameter reference, search, extract Balance as USD money, declare outcomes/outputs/ladder, and publish bank.balance at revision 1.'
```

Must prove: discovery path loads Manvi's recorded tool transcript without
`GEMINI_API_KEY`; `evidence/private/<RUN_ID>/discovery.json` carries
`"provider":"fixture"`, `"live":false`, `"evidence_class":"not live"`. This
stage never counts as live discovery qualification.

Default transcript: `internal/app/testdata/discovery/balance-tool-transcript.json`,
embedded in the binary (override with `--fixture PATH`). It is embedded rather than
located at runtime because the shipped binary is built with `-trimpath`, which made a
`runtime.Caller`-derived path resolve to a file that does not exist; `--provider
fixture` then worked under `go test` and failed everywhere else.

**Verified on macOS against the current source.** Stage 1 published
`discovered-capability.json` from a real scoped observation of the bank — the
transcript supplies only the model's decisions, the desktop work is genuine — and
`discovery.json` correctly recorded `"provider":"fixture"`, `"live":false`,
`"evidence_class":"not live"`. Replaying that discovered capability through Stage 4
completed with `balance = 125000` minor USD and the independent DevCouncil verifier
returned `passed` on all four contract criteria. The discovery → artifact → replay →
independent verification thread is therefore exercised end to end; only the live model
leg below still needs a credential.

## Stage 2 — Live Gemini discovery

This stage qualifies the default planner. For another one, pass its `--provider`
and `--model`, set its key variable, and expect those names in `discovery.json`.

```sh
./build/jarvis discover --live --provider gemini --tenant north \
  --task 'Observe the bank, find the member using the member_id parameter reference, search, extract Balance as USD money, declare outcomes outputs and ladder rationale, and publish bank.balance at revision 1.'
```

Must prove, in order:

1. Scoped screenshot via `desktop_observe`
2. Actual model tool decisions for `desktop_step`, or `step` lines (ladder rationale + stability)
3. Admitted and dispatched native execution
4. Fresh screenshot returned as the tool result
5. `capability_publish` with `outputs`, `outcomes`, targets that carry
   `strategies` / `rationale` / `stability`, and conclude routing
   (`schema_version` stays `1`)
6. `discovery.json` with `"provider":"gemini"`, `"live":true`,
   `"evidence_class":"live"`, model `gemini-3.8-flash`, prompt revision
   `jarvis-desktop-v3`

Note the printed `run <RUN_ID>`. Private journal:
`.local/discovery/<RUN_ID>/session.json`.

## Stage 3 — Optional live continuation

```sh
./build/jarvis discover --live --provider gemini --tenant north \
  --resume-session .local/discovery/<RUN_ID>/session.json \
  --task 'Continue from a fresh scoped observation. Look up the same member again and publish bank.balance_continued at revision 1 after extracting the balance.'
```

Must prove: a new live provider request after restoration and another native
observe → step → result cycle. Local deserialization alone is insufficient.

## Stage 4 — Register and independent replay

```sh
./build/jarvis compile --capability evidence/private/<RUN_ID>/discovered-capability.json --register
./build/jarvis replay --capability evidence/private/<RUN_ID>/discovered-capability.json \
  --tenant north \
  --inputs scenarios/m1001.inputs.json \
  --contract scenarios/balance-m1001.contract.json
```

Must prove: zero model requests during replay; independent contract evaluation
runs against the fresh bundle; saved-state oracle (qualification harness) still
matches when you run it separately.

Stage 1 and Stage 2 load a desktop profile (`kind: ""` — `kind: "inputs"` profiles are refused) and derive sensitive capability parameters from the profile's declared `parameters` list, binding published capabilities to `binding.Profile.Application`.

## Stage 5 — Verify the replay bundle

```sh
./build/jarvis verify \
  --contract scenarios/balance-m1001.contract.json \
  --bundle evidence/private/<REPLAY_RUN_ID>/bundle.json \
  --contract-sha256 <EXPECTED_CONTRACT_HASH> \
  --capability-sha256 <EXPECTED_CAPABILITY_HASH> \
  --run-id <REPLAY_RUN_ID> \
  --session-id <EXPECTED_SESSION_ID> \
  --epoch 1 \
  --verifier-sha256 <EXPECTED_VERIFIER_HASH> \
  [--policy-sha256 <EXPECTED_POLICY_HASH>] \
  [--artifacts-root <ARTIFACTS_DIR>]
```

Must prove: `verify` runs out-of-band without initializing the broker or bank, returning DevCouncil `dcverify evidence-check` verdict `passed` against independently supplied identities and enforces the `VerifyAgainstHeldOutLock` SHA-256 locks and verdict soundness (`--verifier-sha256` is required; `--policy-sha256` is optional). Missing prerequisites remain `incomplete`, never a silent pass.

`go run ./cmd/qualify --scenario gemini-live` runs stages 2 to 5 as one campaign
and records each stage in its report ([cmd/qualify](../cmd/qualify/README.md)).

## Stage 6 — Sanitize into `evidence/discovery/<RUN_ID>`

```sh
mkdir -p evidence/discovery/<RUN_ID>
cp evidence/private/<RUN_ID>/discovered-capability.json evidence/discovery/<RUN_ID>/capability.json
cp evidence/private/<RUN_ID>/discovery.json evidence/discovery/<RUN_ID>/discovery.json
cp evidence/private/<RUN_ID>/model-session.json evidence/discovery/<RUN_ID>/model-session.json
cp evidence/private/<RUN_ID>/bundle.json evidence/discovery/<RUN_ID>/bundle.json
# Also copy masked frames / journal excerpts only after confirming redaction.
```

Must prove: no raw member IDs, no API keys, no provider-private continuation or
thought signatures; `discovery.json` still says `"evidence_class":"live"`;
capability bytes still compile with outcomes, outputs, ladder targets, and
`schema_version: 1`.

Retain exact model/prompt revision, usage and ledger snapshot, capability
digest, and the independent replay verification report alongside the sanitized
tree.
