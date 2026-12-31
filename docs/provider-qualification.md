# Live Provider Qualification

The adapter mock-wire and saved-history tests have passed. No credentialed live
provider qualification has run in this checkout. These checks require a
credential entered locally; do not put it in a capability, command argument,
evidence export, repository file, or chat. The workbench stores credentials
only in memory.

Jarvis separates model usage into two explicit roles configured in
`.local/model-profile.json` (defaulting to `gemini` / `gemini-3.8-flash` for
both roles when no custom profile is present):

- **Planner (`planner`)**: Multimodal tool-calling models used for workflow
  discovery (`App.Discover`): `gemini`, `anthropic`, `bedrock`, `openai`, `xai`,
  `openrouter`, `openaicompat`, the servers on this computer (`local`,
  `ollama`, `lmstudio`, `vllm`), and the offline `fixture`.
- **Decider (`decider`)**: Bounded multiple-choice models or services used for
  assisted recovery (`App.Assist`) and bounded verification choices. Supports
  the same live providers as well as Vani `decide`-style HTTP (`jev`
  via `/v1/systemone` or `/v1beta/decisions`) and Unix-socket (`lappi`)
  backends, with ordered fallback and optional non-acting shadow evaluation.
  A backend's `kind` is `llm`, `jev` or `lappi`; an `openrouter` backend with no
  `kind` uses the decisions API (`jev`), so set `"kind": "llm"` for a chat model.

Every charge from both roles is reserved, before each HTTP attempt, in one
campaign ledger (`.local/gemini-campaign.json`, $25 in total). A backend with
`daily_cap_usd` also reserves in `.local/spend/<role>-<backend>.json`, so its cap
can only tighten the campaign limit. Known models use Manvi's price catalog, and
an unknown one is charged a high ceiling unless the profile gives
`input_usd_per_mtok` and `output_usd_per_mtok`. Servers on this computer are free
unless the profile gives them rates.

---

## Gate 1: Multimodal Planner Qualification (`App.Discover`)

Applies to any `planner` provider/model pair (default: `gemini-3.8-flash`,
with image input and function calling documented by
[Google's model reference](https://ai.google.dev/gemini-api/docs/models/gemini-3.8-flash)
and [Google pricing](https://ai.google.dev/gemini-api/docs/pricing)).

1. **Preflight & credentials**: Build the pinned sources and run
   `./build/jarvis doctor` from the same launch environment as discovery.
   Require working accessibility, selected-window capture, and a configured
   credential for every provider referenced by the active profile (e.g.
   `gemini_credential`, `anthropic_credential`, `xai_credential`,
   `bedrock_credential`, `openaicompat_credential`). A credential-presence flag
   does not prove provider access.
2. **Live multimodal discovery**: Run discovery against the synthetic bank
   (using the active profile's `planner`, or overriding it with `--provider`,
   `--model` and `--base-url`):

   ```text
   ./build/jarvis discover --live --tenant north --task 'Observe the bank, find the member using the member_id parameter reference, search, extract Balance as USD money, and publish bank.balance at revision 1.'
   ```

3. **Ordered observation/tool/result proof**: Inspect that run's desktop
   journal, masked frames, `discovery.json`, and public model session. Require:
   - `discovery.json` records exact `role: "planner"`, `provider`, `model`,
     and `price_revision`, with `live: true`. A run answered from the catalog
     has `catalog_routed: true` and provider `catalog`; no model took part, so it
     proves nothing about one.
   - In order: scoped screenshot; actual model tool decision; admitted and
     dispatched native execution; a fresh screenshot supplied as the tool
     result; and a subsequent actual model decision. An offered tool or a
     compiled artifact alone does not prove this sequence. Account changes
     additionally require the actual human approval checkpoint.
4. **Same-provider continuation & cross-provider fail-closed**: Continue using
   the private saved session for that exact run with the same provider:

   ```text
   ./build/jarvis discover --live --tenant north --resume-session .local/discovery/RUN_ID/session.json --task 'Continue from a fresh scoped observation. Look up the same member again and publish bank.balance_continued at revision 1 after extracting the balance.'
   ```

   Require a new live provider request after restoration and another native
   observation/tool/result cycle. Local deserialization success is insufficient.
   Verify that attempting `--resume-session` with a different provider when the
   saved session contains non-portable reasoning or provider replay blocks fails
   closed with an explicit error rather than silently dropping state. Private
   continuation files are never published artifacts.
5. **Independent zero-model replay**: Replay the resulting immutable catalog
   artifact against a fresh bank process, supplying
   `scenarios/balance-m1001.contract.json` independently. Confirm zero model
   requests and a passed evidence report; use the qualification harness's
   saved-state oracle to establish the real bank outcome.

---

## Gate 2: Bounded Decider Qualification (`App.Assist`)

Applies to any `decider` backend (`llm.Provider` adapter, `jev` HTTP endpoint,
or `lappi` Unix socket) before promoting it from shadow to primary.

1. **Endpoint & credential hygiene**:
   - Plain `http://` endpoints are restricted to literal loopback hosts
     (`localhost`, `127.0.0.0/8`, `::1`; never DNS-resolved); all remote
     endpoints must use `https://`.
   - Strict host-to-key binding: environment credentials (such as
     `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`, `XAI_API_KEY`,
     `OPENROUTER_API_KEY`) are only sent to their canonical provider hosts.
     Custom endpoints require an explicit `key_env`, or `jarvis.key.set` with
     that `endpoint`.
2. **Rule-7 allowlist containment**: Verify under seeded UI faults that the
   decider can only select from the caller's allowlisted safe recovery targets
   (`Back`, `Dismiss`, or explicit decline). Any out-of-set choice, malformed
   response, or raw desktop action is rejected and falls through or aborts
   safely; native dispatch remains exclusively in `App.assist`.
3. **Ordered fallback & per-backend daily caps**: Configure a primary and
   secondary backend in `decider.backends`. Verify that:
   - Transport/auth failures or daily spend cap exhaustion on the primary
     backend cleanly fail over to the secondary backend without mutating state.
   - Exhausting one backend's daily cap does not block another backend or
     zero-cost local models.
4. **Shadow evaluation before promotion**: Configure a candidate backend as
   `decider.shadow` alongside a qualified primary. Run assisted recovery and
   inspect `assistance.json` to confirm:
   - `assistance.json` records `role: "decider"`, primary `provider`, `model`,
     `price_revision`, and the shadow backend's `reading` / `disagreed` /
     `error` telemetry.
   - The shadow backend never dispatches desktop actions, never mutates run
     state, and is cancelled after `shadow_grace` so a slow or hung shadow
     never blocks the primary recovery deadline.
5. **Latency & refusal profile**: For local Unix-socket (`lappi`) or local
   HTTP (`jev` / `local`) deciders, verify single-deadline enforcement, clean
   handling of `noul` / `degraded` / `refused` status readings, and agreement
   rate against the primary before promoting the candidate to primary.

---

## Retention & Incomplete Qualification

Retain exact role, provider, model, prompt/price revision, sanitized public
events, request/usage and per-backend ledger outcomes, `discovery.json` /
`assistance.json` manifests, discovery artifact bytes, and the independent
replay bundle. Missing credentials, rate refusal, budget exhaustion, or a
failed stage remains an explicit incomplete qualification. Discovery's own
verification covers its evidence and, without a named contract, only a declared
success; publishing a proposal does not assert task acceptance.

The existing upstream `manvi probe <provider> --model <model>` checks a single
tool-call wire exchange. It is useful adapter diagnosis, but is separate from
Jarvis's budgeted campaign and does not replace these screenshot/native
execution/save-and-restore or bounded decider qualification sequences.
