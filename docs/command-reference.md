# SelfMind Command Reference

[中文](command-reference.zh-CN.md)

This page is the complete user-facing command index. Run `selfmind --help`,
`selfmind <command> --help`, or `/help` for the help bundled with the installed
binary.

## Global and lifecycle commands

```text
selfmind [--config PATH] [--resume SESSION_ID] [--add-dir DIR]...
selfmind --version
selfmind setup [--non-interactive] [--skip-model] [--skip-gateway] [--check-model]
selfmind update [check] [--channel latest|next] [--force] [--no-restart]
selfmind uninstall --prepare [--purge-data --yes]
selfmind feedback [--out FILE|--send] [--repo OWNER/REPO] [--include-crash] <message>
```

- Running `selfmind` opens the TUI. On the first interactive launch, an
  incomplete installation opens the sole Model Manager when Model Readiness is
  missing, then resumes the runtime/first-use setup on a later launch. Linux and
  macOS use the same flow. Non-interactive
  launches never prompt and instead print the exact `setup` command to run. `--config`
  selects another configuration file and `--resume` restores a prior TUI
  session. Repeatable `--add-dir` grants that CLI invocation access to another
  local directory without modifying the registered workspace.
- `setup` creates missing configuration and owns only runtime/first-use state.
  If Model Readiness is absent, it directs the person to `selfmind model` rather
  than presenting a second picker or probe path. The Model Manager exposes the
  Main model for interactive work, the Background model for maintenance, and
  optional role overrides; each completed selection is validated automatically.
  Setup then confirms one project workspace,
  its trust boundary, the approval mode, and background operation. A failed
  runtime stage resumes without repeating or reconfirming model work. The
  installed daemon validates the selected routes from its own environment before
  Model Readiness is recorded. Shell-only API
  credentials accepted by the person are copied to SelfMind's private auth
  store, never to an operating-system service definition. The selected
  workspace cannot default silently to `/` or the user's home directory.
  launchd on macOS and per-user systemd on Linux are implementation details.
  Managed readiness requires the running service job and Gateway to report the
  same non-secret service generation, version, and configuration. A compatible
  Gateway with active work may remain available as Runtime Degraded while
  service repair is deferred. A first successful non-command TUI task completes
  the separate first-use receipt. The skip flags remain available for
  controlled automation.
- `gateway service status` distinguishes an absent, starting, managed healthy,
  managed unhealthy, conflicting/unowned, or Runtime Degraded background. A
  running job is healthy only when its service generation, version,
  configuration identity, and non-secret effective-route fingerprint agree
  with the responding Gateway and current installation.
- `update check` only checks for an update. `update` performs the full
  upgrade: it checks the selected npm channel, runs the package-manager
  install, verifies the new binary with `selfmind --version`, and restarts a
  running gateway daemon (drain-by-default) so it picks up the new version.
  An equal version is reinstalled so local package replacements are restored;
  a running build newer than the selected channel is left untouched unless
  `--force` is set. `--force` also continues when the check fails; `--no-restart`
  leaves the daemon on the old version until it is restarted manually. A
  stopped daemon is never started by `update`. The channel defaults to `auto`:
  a prerelease build follows `next`, a stable build follows `latest`, and an
  explicit `updates.channel: latest|next` in config pins one line. `--channel`
  affects only that invocation and never rewrites the config pin.
  A development binary launched from the npm package can be restored directly
  with `selfmind update`; an independent source build still requires
  `--force` before SelfMind overwrites it.
- `uninstall --prepare` stops and unregisters the daemon. Data is preserved
  unless `--purge-data --yes` is explicitly supplied.
- `feedback` writes a redacted diagnostic report locally by default. `--send`
  creates a GitHub issue through an authenticated `gh` CLI; `--repo` overrides
  the configured repository and `--include-crash` attaches the latest local
  crash report.

## Daily daemon client commands

All of these commands talk to the same gateway used by the TUI and IM channels.

```text
selfmind send [--async] [--mode MODE] [--add-dir DIR]... <message>
selfmind status
selfmind watchers [active|attention|recent|all [page]|<n|id>|cancel <n|id>]
selfmind resume [n|run_id]
selfmind search [query]
selfmind ws [<n|workspace_id>|default <n|id>|add|trust|untrust|grants|observe|effect|revoke] ...
selfmind approvals
selfmind approve [token]
selfmind reject [token]
selfmind stop [n|run_id]
selfmind id
selfmind new [title]
selfmind cron adopt <job_id> [--yes]
```

- `send` dispatches a message without opening the TUI. `--async` returns after
  acceptance. `MODE` is one of `on-request`, `read-only`, `auto-edit`,
  `full-auto`, or `smart`. When no preference has been saved, the default is
  `smart`; without a configured triage model it safely falls back to asking.
- `--add-dir` is repeatable and available only to your own CLI on the local
  gateway's control socket (see "How the CLI reaches the gateway" below). Relative paths resolve in the launching
  shell. Each path is canonicalized, bounded to eight entries, frozen into the
  queued run, and included in project-instruction discovery and filesystem
  conflict scheduling. It expands the run's filesystem scope but never grants
  workspace trust, bypasses approval/sandbox policy, or changes the durable
  workspace. A running turn cannot change its additional-root set; start a new
  run to use a different set. Use `--` before message text that literally
  contains `--add-dir`.
- `tasks` lists current Attention by default: running Runs, pending approvals
  and clarifications, live watchers, and unclaimed resumable Runs that are
  still the latest Run of their Thread (an `interrupted` Run appears only when
  it left work evidence). Same-channel items rank first. Settled, archived,
  all-history, and keyword views inspect Threads without reopening them.
- `watchers` lists durable external checks without invoking a model. The
  default view prioritizes active and attention-needed checks; a stable short
  watcher ID opens details or cancels only that check. Cancelling a watcher
  does not cancel the external operation.
- `task` accepts either the displayed list number or a stable Thread-compatible
  task ID. Numbers resolve the exact most recently displayed snapshot on that
  endpoint, even if background activity changes the live ranking afterward.
- `task ... complete` dismisses the exact Run's Attention without changing Run
  history. It refuses while that Run still has a pending approval, a pending
  clarification, or a live watcher: answer, reject, or cancel the object
  instead. `task ... archive` hides the Thread from ordinary presentation.
  Explicit `resume` can still continue a resumable Run and reopen an archived
  Thread.
- `resume` accepts the displayed list number, a stable Thread-compatible task
  id, or a full run id. A number resolves the exact Run from the snapshot the
  endpoint last displayed; a Thread id is accepted only when the Thread has
  exactly one unresolved Run.
- `ws` is the whole workspace surface. There is no `workspace`, `workspaces`,
  ws list, or ws use spelling: bare `ws` lists, and a bare number or id
  selects.

```text
selfmind ws
selfmind ws <n|workspace_id>
selfmind ws default <n|workspace_id>
selfmind ws add [path] [name...]
selfmind ws trust [workspace_id]
selfmind ws untrust [workspace_id]
selfmind ws grants [workspace_id]
selfmind ws observe <script> [--network] [--credentials] [--all-args | -- <argv-prefix...>] [--workspace <id>]
selfmind ws effect <script> --target <kind:id> [--target <kind:id>...] [--observe-command <exact-read-only-script-command>] [--cwd <dir>] [--env NAME=VALUE...] [--stdin <text> | --stdin-file <path>] [--network] [--credentials] [--workspace <id>] [-- <exact-script-args...>]
selfmind ws revoke <capability> [workspace_id]
```

- Selecting a workspace applies to the current session only. `ws default` sets
  the durable default that IM and scheduled work use, since those turns have no
  directory of their own. A local CLI or TUI turn started inside a directory
  keeps using that directory's workspace either way.

- Only your own CLI on the local control socket can change workspace trust. Omitting the
  workspace ID targets the current workspace. `untrust` also revokes active
  execution-capability grants for that workspace.
- `grants` lists temporary execution capabilities such as `network:shared`;
  `revoke` removes one immediately. These controls are also available only to
  your own CLI.
- `observe` registers one trusted workspace script as observation-only. The
  grant is bound to the workspace, resolved script path, content hash, argument
  shape, network choice, and credential choice; a `--network` registration
  matches a call that runs with network, as described under `effect`. Editing
  or replacing the script invalidates it automatically. Use `--all-args` only
  when every argument shape is read-only; otherwise put the allowed argument
  prefix after `--`.
- `effect` records the local owner's complete target assertion for one exact
  script invocation. In opt-in parallel mode, matching calls claim those
  targets instead of the person-wide unknown target. The script bytes,
  workspace, every argument, network mode, and credential mode must still
  match, and so must the rest of the invocation: the directory it runs from
  (`--cwd`, workspace-relative, default the workspace root), each
  `NAME=VALUE` assignment written before the script (`--env`), and its one
  standard input, a here-string (`--stdin`) or a workspace file redirected
  with `<` (`--stdin-file`, also bound to the file's content). The script path
  and the directory are matched as written as well as resolved, so a symlink
  alias of either is a different invocation. A `--network` profile matches a
  call that runs with network: a script whose name shows no remote service sets
  `network: true`, because a network grant or trust only permits network and
  does not network every command. Invoke the
  executable script directly (for example,
  `./scripts/deploy.sh`), so a different interpreter cannot change its behavior.
  This does not approve execution; normal approval still applies. Without
  `--observe-command`, a matching call that exits 0 releases its claim like
  any command. With it, the claim stays held until a `status_json.v1` watcher
  of that command, created after dispatch by the same Run or a later Run of
  its chain, releases it. Changed, ambiguous, or unregistered commands return
  to the unknown-target lane.
- `approve` and `reject` accept a pending approval token when more than one
  request is waiting.
- `stop` cancels the active run; with no active run it dismisses only the exact
  pinned Run and refuses while that Run still has a pending approval,
  clarification, or live watcher. `new` creates a fresh visible task.
- `cron adopt` shows a schedule stored by an older release that no one can be
  shown to have created — its prompt and when it runs — and, with `--yes`,
  records that it is yours, so it runs as you. Only your own CLI on the local
  control socket can adopt a schedule, and a schedule another person created
  cannot be adopted. `selfmind doctor` lists such schedules.

### How the CLI reaches the gateway

The daemon grants CLI identity only to your own terminal. `selfmind` and the TUI
reach a local gateway on its local control socket (`control.sock` in the
gateway's runtime directory, or a per-user directory under `/tmp` when that path
is too long for a socket address), which only your OS user can enter. The daemon
verifies each client from the operating system's record of who connected: the
process must run as you and must not be the gateway or a process the gateway
started, so a tool the agent runs can never act as your CLI.

- Everything that acts as you travels there with no fallback to TCP: sending
  messages, approvals (`approve`, `reject`), mode changes, workspace trust and
  grants, `--add-dir`, model changes, `cron adopt`, and the TUI's event stream.
  A request that claims the `cli` platform over TCP is refused, and a configured
  `gateway.token` never grants it.
- `selfmind gateway status` and `selfmind gateway stop` ask a gateway on this
  machine on the same socket, and a gateway that predates it over TCP. Without
  `gateway.token` a gateway refuses a stop over TCP, naming the socket, and
  describes itself over TCP only as running or draining, how many runs are
  active, and its build; the full status and `stop` need your own terminal or the
  token. A status read that way is marked `liveness only`, and says where the
  rest is.
- A CLI pointed at a remote gateway (`SELF_GATEWAY_URL` or `gateway.url` naming a
  non-loopback host) cannot act as you there; point it at the gateway on this
  machine. Integrations over TCP keep their own authentication and act as the
  non-CLI identity they name.
- A gateway that predates the socket answers health checks but cannot serve the
  CLI: commands say so and name `selfmind gateway restart`, which works against
  it. `selfmind gateway status` shows the socket, and `selfmind doctor` reports
  the channel and whether this terminal is accepted (`[CONTROL]` findings).
  Run `selfmind` from your own terminal: from inside a tool the gateway started,
  it is refused.

## Configuration, models, and channels

```text
selfmind config [doctor|upgrade]
selfmind env [show|refresh]
selfmind model
selfmind prompt [list|show|edit|diff|validate|test|reset|apply] ...
selfmind auth [login|status|logout] ...
selfmind doctor [--verbose] [--out FILE] [--probe-models]
selfmind usage
selfmind report daily [--since 24h]
selfmind docs [check|index]
selfmind selfcheck [--fast | --profile local-full|local-fast|ci] [--skip-go] [--skip-eval] [--eval-dir DIR]
selfmind gateway [run|start|status|stop|restart|service] ...
selfmind weixin [login|status] ...
```

Detailed forms:

```text
selfmind prompt [list|status]
selfmind prompt show <agent|role>
selfmind prompt edit <agent|role>
selfmind prompt diff [agent|role]
selfmind prompt validate
selfmind prompt test [agent|role]
selfmind prompt reset <agent|role|all>
selfmind prompt apply

selfmind auth login minimax-oauth [--region global|cn] [--no-browser]
selfmind auth status [provider]
selfmind auth logout minimax-oauth

selfmind gateway run [--replace] [--addr ADDR]
selfmind gateway start [--replace]
selfmind gateway status [--json]
selfmind gateway stop [--force]
selfmind gateway restart [--drain] [--force]
selfmind gateway service [install|status|uninstall]

selfmind weixin login [--timeout 8m] [--owner-person-id ID] [--no-bind] [--no-enable]
selfmind weixin status
```

- `docs check` validates the source documentation contract: UTF-8, complete
  manifest coverage, local links, language-pair source hashes, document size,
  and active-plan lifecycle. `docs index` regenerates `docs/README.md` from
  `docs/manifest.yaml`; it does not accept a stale translation automatically.
- `selfcheck` always runs the documentation contract. Combining `--skip-go`
  and `--skip-eval` is therefore a valid docs-only release check.

- `config doctor` reports missing or stale configuration without changing it;
  `config upgrade` adds supported defaults while preserving existing values.
- `selfmind model` is the only CLI model command. It opens the same Model
  Manager as bare `/model` in the TUI. Passing a subcommand is rejected instead
  of exposing a second mutation path.
- The manager shows Main, Background, optional overrides for
  `fast_classifier`, `memory_extract`, `background_review`, `skill_curator`,
  `semantic_recall`, and `summarizer`, plus change/recovery status. Unset role
  overrides visibly use Background. Main is the only route allowed to own a
  complete user-visible turn.
- One session may edit Main, Background, and several roles. Every completed
  selection is probed automatically in the daemon environment; there is no
  separate verify command. A failed probe keeps the draft editable and does
  not change YAML. Missing API-key credentials can be entered without terminal
  echo and are written to the private auth store only after a successful probe.
  The final review submits one non-secret atomic snapshot and schedules one
  safe restart.
- Existing reasoning, service-tier, context, and YAML-only transport fields are
  preserved when compatible. Unknown compatibility resets only the affected
  selectable option to `auto` with a notice. The first Main selection may
  initialize an empty Background slot; later Main changes never overwrite it.
- An accepted online change schedules a safe daemon restart. The current run
  retains its frozen route; new work received during the drain is queued for
  the next daemon. Startup probes the candidate again and commits it only after
  the Agent and `/health` are healthy. Deterministic model incompatibility
  restores the last running routes; infrastructure or unknown failure enters
  `recovery_required`. Retry/restore choices appear inside Change status; the
  bounded non-secret history and running/configured/pending views remain
  internal parts of the manager rather than separate commands. Providers with
  a multi-turn thinking/tool contract, such as DeepSeek V4, also replay one
  no-op tool result during automatic validation and verify the final answer;
  the probe therefore consumes a small amount of provider quota.
- `prompt` manages the operator-owned workspace next to the active config file
  (normally `~/.selfmind/prompts/`); no `config.yaml` keys are required.
  `list`/`status` compares the disk snapshot with the running daemon's loaded
  hash and build, so equal customization hashes cannot hide built-in prompt
  changes that still need a restart. `show` displays the static built-in role
  contract and local file without exposing runtime memory or project context.
  `edit` creates a marked-section
  template for `agent`, `memory_extract`, `background_review`, `skill_curator`,
  `summarizer`, or `semantic_recall`; Markdown headings inside a marked section
  are preserved as custom content. Editing an existing markerless file first
  converts it to the marked grammar and writes a timestamped `.legacy-*`
  backup. Exact marker examples inside Markdown code fences remain content.
- A prompt section containing `default` inherits the built-in behavior. Only
  explicitly replaceable foreground sections accept `off`; quality,
  verification, response-schema, governance, tool, and safety floors cannot be
  disabled. Unknown section markers (and unknown reserved headings in legacy
  markerless files), invalid UTF-8, symlinks or group/world-writable permissions
  on the prompt root, nested directories, or files, and over-limit content fail
  validation. At startup, an invalid active workspace
  produces a persistent degraded finding and the daemon uses the matching
  last-known-good snapshot, or built-in defaults when none exists, so agent
  endpoints remain available. Security checks are not bypassed on filesystems
  that report broad write permissions. `reset` creates a timestamped backup.
  `apply` validates before restarting a running daemon; an explicit
  `gateway restart` also validates before stopping the current process. There
  is no hot reload. `test` deterministically verifies the active section
  composition and makes no model call.
- `usage` is the model-free, person-scoped 24-hour execution and token report
  (the same data path as `/report daily --since 24h`). It includes provider
  input, cache read/miss, output and reasoning totals, native tool-schema share,
  tool/approval activity, and current maintenance/delivery health when those
  signals are available. It reports tokens, not estimated currency.
- `report daily` produces a model-free quality and cost summary for the current
  person. It combines run outcomes, tool and approval counts, provider usage,
  cache statistics, maintenance health, delivery status, and recall adoption
  signals for a bounded window (24 hours by default, up to 30 days). Event
  pages are scanned up to the documented diagnostic ceiling; if more rows
  exist, the report labels every affected aggregate as a lower bound instead
  of presenting a silently truncated total.
- `doctor` reports only current problems by default, together with a concrete
  recovery or inspection command. Findings carry stable category tags such as
  `[CONFIG]`, `[PROMPT]`, `[TRUST]`, `[CONTROL]`, `[DELIVERY]`, and `[SKILLS]`; every command
  is gathered into one numbered `Next actions` section. Interactive terminals use the TUI
  warning, error, info, success, text, and muted palette. Pipes, redirection,
  `NO_COLOR`, `CLICOLOR=0`, and `TERM=dumb` remain plain text. Healthy
  subsystems and historical runs, errors, events, activity, and logs stay
  hidden. `--verbose` prints the full redacted diagnostic bundle; `--out FILE`
  always writes that full bundle for support or offline inspection.
  `--probe-models` performs live provider probes and may consume provider quota.
- `selfcheck` is the local release gate. The default `local-full` profile runs
  all locally provable release cases; `--fast`/`local-fast` skips measured slow cases;
  `--profile ci` runs only cases explicitly assigned to CI for this platform.
  Provider responses replay offline, while tool calls still use the current
  host toolchain. A missing tool fails unless the case is explicitly CI-owned
  for this platform; then local output says `CI-DEFERRED` and release requires
  the matching Action job. Exit codes are `0` pass, `1` regression, and `2`
  invalid or unavailable environment.
- `gateway restart` drains to a safe turn boundary by default; `--force` is an
  explicit last resort.
- `gateway service install` creates a per-user launchd LaunchAgent on macOS or
  a per-user systemd unit on Linux. `gateway start`, `stop`, `status`, and
  `restart` then operate on that stable service; `restart --drain` lets the
  active turn reach a safe boundary before the service relaunches the daemon.
  Neither personal service needs administrator access. An active system-wide
  Linux `selfmind.service` is reported as a conflict instead of being stopped
  or replaced by personal setup. After handing startup to launchd/systemd,
  installation waits for that managed process and never starts a detached
  fallback that could mask a failed service job. The launchd label and systemd
  unit exist once per account, so a change made from a HOME that is not the
  account's own (a scratch or test HOME) is refused before anything is stopped,
  naming both paths; a HOME with no installed service is unaffected.
  `SELFMIND_SERVICE_HOME=<path>` names a deliberately non-default HOME that may
  change the service.
- If Weixin reports an expired iLink session, run `selfmind weixin login`
  again. The running gateway watches the account credential file and resumes
  polling after the refreshed credentials are saved; no daemon restart is
  required.
- `weixin login` binds the scanned WeChat user to the current CLI person by
  default, changes direct messages to `allowlist`, and records only that
  sender. `--owner-person-id` selects another existing person; `--no-bind`
  deliberately keeps identity-policy settings unchanged.

## Evaluation and maintenance

```text
selfmind eval [list|run|report|repair|scorecard|capture|clean]
selfmind maintenance [replay|migrate-memory|migrate-skills|cleanup-person-partitions|prune-skill-candidate-refs|migrate-task-references|memory-audit|memory-dedup|task-audit|reset-work-history|restore-control] ...
```

```text
selfmind eval list [path]
selfmind eval run [case-or-dir] [--suite NAME] [--provider ID] [--model ID] [--tenant ID] [--workspace PATH] [--output PATH] [--record-content] [--live]
selfmind eval report <jsonl-or-dir>
selfmind eval repair [case-or-dir] [--worktree]
selfmind eval scorecard [case-or-dir] [--provider ID] [--model ID] [--out PATH] [--live]
selfmind eval compare <before> <after>
selfmind eval canary init <new-private-directory>
selfmind eval capture [turn-id|latest] [--title "..."] [--suite NAME]
selfmind eval clean [--yes]

selfmind maintenance replay [--limit N] [--prompt-revision]
selfmind maintenance migrate-memory [--apply] [--data-dir DIR]
selfmind maintenance migrate-skills [--apply] [--root DIR] [--governance-grace 30d]
selfmind maintenance cleanup-person-partitions [--apply] [--root DIR --data-dir DIR]
selfmind maintenance prune-skill-candidate-refs [--apply] [--data-dir DIR]
selfmind maintenance migrate-task-references [--apply] [--limit N] [--data-dir DIR]
selfmind maintenance memory-audit [--archive-confirmed] [--partition P] [--data-dir DIR]
selfmind maintenance memory-dedup [--apply] [--partition P] [--data-dir DIR]
selfmind maintenance task-audit [--apply] [--limit N] [--data-dir DIR]
selfmind maintenance reset-work-history [--apply] [--data-dir DIR]
selfmind maintenance restore-control --backup PATH --yes [--data-dir DIR]
```

`maintenance replay` requeues retry-exhausted post-run jobs from each durable
key's latest analyzer generation. Work parked as `blocked_prompt_revision` is a
separate, operator-triggered scope: the command reports how much is parked, and
`--prompt-revision` requeues it. Restore the missing content-addressed prompt
revision first; replaying while it is still unavailable returns the job to the
same visible blocked state without a model call, and resets its attempt count
and recorded reason. Older generations remain immutable history; use a small
`--limit` as a canary before replaying a backlog.

`maintenance cleanup-person-partitions` compares direct `person_*` filesystem
partitions with every person in `control.db`. It is a dry-run by default. Apply
mode requires the gateway to be stopped and moves reviewed orphans into a
timestamped `.orphaned-person-partitions` quarantine under the same root; it
does not delete them. The default root and control database come from the same
loaded configuration. If `--root` selects a different asset tree, `--data-dir`
must explicitly identify the authoritative `control.db`; the command never
opens or creates a guessed empty database.

`maintenance prune-skill-candidate-refs` previews only refs whose owning work
unit is terminal or missing. `--apply` deletes exactly that transactional
selection, excludes live work units, then reruns the preview as verification.
Use the owner rows in the dry-run output together with
`selfmind doctor --verbose`; never delete candidate refs directly from SQLite.

- Eval commands are intended for reproducible agent-quality testing. `--live`
  permits provider calls; `--record-content` may persist sensitive content and
  should be used deliberately.
- Destructive maintenance commands are dry-run by default and require the
  explicit apply/archive flag shown above.
- `task-audit` is the read-only Thread/Run continuity audit: legacy resume
  edges the upgrade backfill could not convert, illegal parent edges, and
  ownerless pending approvals/clarifications. `--apply` is retained as a
  compatibility no-op; execution history is never rewritten by the audit.
- `migrate-task-references` is dry-run by default. It imports a historical
  `task_runs.work_key` only when the exact reference occurs in that run's
  original user input. Inferred titles and summaries are reported and skipped;
  `--apply` is idempotent and never changes workspace or execution authority.
- `reset-work-history` is dry-run by default and reports only aggregate counts.
  Apply mode requires the gateway to be stopped, refuses running Runs, live
  watchers, and started queue rows, creates a verified SQLite backup, then
  removes Thread/Run history and dependent control rows for the configured
  tenant. Published Skill packages are preserved, but in-flight Skill learning
  evidence is removed: workflow observations, workflow profiles, skill
  candidate refs, attributions, run skill activations, and task skill bindings;
  failure guards and candidate evidence snapshots keep their frozen content and
  lose only references to removed Runs and observations. Memory sessions keyed
  to removed Threads and run provenance on preferences are cleared in every
  on-disk memory partition, while the preferences themselves stay. Identity,
  accounts, workspaces, person settings, memory preferences, grants, and
  provider state are preserved.
- `restore-control` is the explicit recovery path for a migration or
  work-history-reset backup under
  the selected data directory's `backups/` folder. Stop the gateway first. It
  requires `--yes`, verifies the SQLite snapshot before replacement, and keeps
  the failed database beside the restored `control.db` for diagnosis.

## Gateway slash commands

Gateway commands work in the TUI and supported IM channels. They are handled
before normal agent dispatch.

```text
/help
/model
/id
/status [run_id]
/views [run_id] | /views archive|restore|prune <run_id>
/apply <run_id>
/queue [drop <n>|clear]
/watchers [active|attention|recent|all [page]|<n|id>|cancel <n|id>]
/effects [settle <claim_id> [reason] | resolve <claim_id> <watch_id>]
/diag [learning|memory|context|models|delivery|inbound|execution|tools]
/report daily [--since 24h]
/events
/approvals [grants|revoke <n>]
/approve <n|id|all> [run]
/reject <n|id|all>
/answer <clarify_id> <answer>
/mode [on-request|read-only|auto-edit|full-auto|smart]
/tools readonly [<server>/<tool> on|off]
/stop [n|run_id]
/cancel
/notify <on|off|auto|platform|desk-first|phone-first>
/new [title] | /new --run <request>
/resume [n|run_id]  (bare = view work)
/choose <choice_id> <number>
/remember <preference>
/forget <text|ref>
/ws [n|id | default <n|id> | trust|untrust|decline]  (bare = list)
/add-dir [path]  (bare = list this session's extra roots)
```

- Each terminal is its own session. It shows its own runs in full; another
  session's running task, approval, or question appears as one status line,
  and an approval panel opens only in the session whose run asks.
  Bare `/resume` opens a chooser of waiting, running and recent Runs. Use
  arrow keys and Enter to view an exact Run's status, Plan and pending human
  input. The page footer names its keys: `r` refreshes, Esc or `b` returns to
  the chooser on the row that was opened, `q` closes. Viewing does not execute or
  answer work. Where continuation is available, `c` selects that exact Run
  for this session's next message. `/attach [run_id]` remains a read-only
  compatibility entry. An active selection may stream here when this terminal
  has no executing foreground Run. Waiting remains waiting, and a lost
  observation does not imply completion.
  A new message typed in another session stays with that session; only an exact
  reply edge or explicit `/resume` selection targets another Run's execution.
  Viewing alone does not select an input parent.
- `/views` lists recent managed Git execution views, and `/views <run_id>`
  shows committed, uncommitted, untracked, ignored, and hidden work in one
  exact owned Run. While a Run may still write the view, it shows committed
  work only. `/apply <run_id>` delivers a clean committed view as a separate
  `selfmind/<view_id>` branch in its original repository. The source branch
  may have advanced and its worktree may contain another Run's changes; the
  original repository identity and admitted baseline object must still be
  intact. Delivery never changes the checked-out branch or discards view
  files, and it refuses while a Run may still write the view. It also waits,
  and names what it waits for, while the original checkout can still change:
  another of your Runs starting, running, or parked with write access to it, or
  a background process such a Run started. Uncommitted,
  untracked, or ignored work in the view stays there for review. A view whose
  Git metadata points elsewhere or whose configuration gained a key that can
  run a program is unavailable to every command; its files are kept.
  After a Run is done, `/views archive <run_id>` moves a delivered, clean view
  into daemon retention. It refuses views referenced by unfinished work, a
  queued request, or a Run that is starting, and refuses undelivered, ignored,
  or hidden work: skip-worktree or assume-unchanged index entries, linked
  worktrees, and submodule repositories. `/views restore <run_id>` moves the
  same bytes and Git metadata back for any owned Run bound to the view,
  including work that parked because its view was archived. Archiving
  preserves storage; it does not delete files or reclaim disk space.
  `/views prune <run_id>` explicitly reclaims an archived checkout only when
  the Run is done, no unfinished work refers to it, its content is clean and
  delivered, and no extra local Git work exists: no extra refs, and no object
  the view stores itself, loose or packed, that the delivered commit cannot
  reach. It first protects the delivered commit with a source-repository ref,
  then removes the checkout and its local Git metadata, and like `/apply` it
  waits while the original checkout can still change. The checkout cannot be
  restored after pruning; a failed safety check leaves the archive intact.
- Approval requests contain their authoritative choices. Ordinary requests show
  `once`, one optional `run`-local reuse choice, and `deny`; sensitive requests
  show only `once` and `deny`. New prompts never mint task/person-wide grants.
- `/notify <platform|auto>` selects the preferred IM destination, and
  `/notify <on|off>` turns detached notifications on or off.
  `/notify desk-first` keeps young CLI-origin approvals in the attached TUI and
  escalates after T1; `/notify phone-first` mirrors them to IM immediately.
- `/approvals grants` and `/approvals revoke <n>` remain available for viewing
  and removing historical remembered grants.
- `/mode` accepts `on-request`, `read-only`, `auto-edit`, `full-auto`, or
  `smart`. It applies to newly admitted Runs. Tightening applies to queued and
  parked work; loosening does not: work that waits (queued, or parked on the
  model provider, an approval or a question) runs under the narrower of the
  mode it was admitted with and your current mode, but only when you set the
  current mode after that work was first admitted, so an explicit per-run mode
  is not demoted by an older preference. A Run that is already running keeps
  its mode (use `/stop` to stop it). Pending approvals still need `/approve` or
  `/reject`; one you already approved still passes. In the terminal `/mode` is
  session-local: it sets the mode this session's later messages send and does
  not change your saved preference, so it does not narrow work that is already
  queued or parked. Set `/mode` from IM or HTTP, which saves it, or `/stop`
  that work and ask again. An explicit terminal session mode also travels with
  mid-run guidance that becomes separate deferred work; an unset session mode
  remains unset until that work is admitted.
- `/status` lists all active Runs when more than one is executing;
  `/status <run_id>` shows one active Run without selecting by recency.
- `/notify` chooses the bound IM destination for CLI-origin progress and final
  notifications.
- `/new [title]` keeps its existing task-label behavior. `/new --run <request>`
  is the deterministic escape hatch for sending unrelated work without a
  continuity model decision.
- A bare `/resume` views work in CLI; IM renders current Attention as its
  endpoint-local numbered list. `/resume <n|run_id>` selects one exact Run for
  the next user agent input in the selecting session, captured before queueing; a
  Thread id is still accepted when it has exactly one unresolved Run. An idle
  `/stop` dismisses that exact Run and refuses while it still has a pending
  approval, a pending clarification, or a live watcher. `/stop <n|run_id>`
  clears ONE listed item without running it — the exit a stale item otherwise
  lacked, since retention never archives anything with pending human input and
  pinning an item to dismiss it starts the work you were putting down. Naming
  an executing Run cancels that Run only. With multiple active Runs, bare
  `/stop` asks for an exact Run ID. The compatibility
  `Task.status` field on the wire carries the derived vocabulary `active`,
  `needs_attention`, `monitoring`, or `resumable` for Attention, `done` for
  settled listed work, and `archived` for archived Threads; the value is
  computed from Runs and pending control objects and never stored.
- `/search [query]` finds past working sessions on every endpoint, and a bare
  `/search` lists recent ones. In the terminal, `/search current` is the local
  full-fidelity view of the conversation in progress.
- `/ws` separates the session from the person's durable default. A local session
  belongs to the directory it was started in, and bare `/ws` creates that
  workspace if the directory had none yet, so the listing always includes where
  the session actually is. `/ws <n|id>` selects for THIS session only;
  `/ws default <n|id>` moves the default that turns without a directory of their
  own (IM, cron) use. They were one person-level value, so two terminals in
  different projects each showed the other's choice as current while their own
  work ran elsewhere.
- An untrusted workspace may not use workspace Skills or remembered approval
  observations. A session started in one asks about trust ONCE at startup:
  `/ws trust` enables those capabilities, `/ws decline` keeps it untrusted and
  stops asking. Ordinary file and command work is unaffected either way.
- `/choose <choice_id> <number>` answers a durable continuity question exactly,
  including from another bound endpoint or after daemon restart. A bare number
  answers only the one recent question shown in the same chat or CLI window on
  the same account; anywhere else it is ordinary input, and a native reply or
  other exact edge always goes to its own target.
- `/watchers` is the same person-scoped, model-free view in CLI and IM. It
  shows checker/operation/verification phases plus finalization and notification
  state, while hiding raw commands, environment fingerprints, and credentials.
  The default and `all` views are numbered: use `/watchers 1` to inspect the
  first watcher or `/watchers cancel 1` to stop monitoring it. Cancelling a
  watcher does not cancel the external operation.
- `/effects` lists unresolved external effects belonging to you: each claim's
  run, target, state (in flight, uncertain, or watched), redacted command
  summary, and how its call ended. When several work runs at once, a command
  or tool that may change an external system claims its target; a successful
  return releases the claim by itself, and only a failure, timeout,
  cancellation, or crash leaves it uncertain.
  `/effects settle <claim_id> [reason]` releases an uncertain effect whose
  result you know. Only you can settle your claims; the settlement records
  your account, this channel, and the reason, and work waiting on the effect
  then continues. A call that is still in flight cannot be settled yet.
  The run that made the effect can instead release it with a successful
  read-only check bound to the claim. `/effects resolve <claim_id> <watch_id>`
  relates a successful finalized watcher that nobody bound to the claim; the
  runtime checks ownership, Run identity, that the watcher came after the
  effect, and terminal evidence before releasing every target of that effect.
  A model's claim of success cannot release it.
  An effect profile can bind one exact observation script command to the same
  target set. Register that script as read-only with `ws observe` too. A
  `status_json.v1` watcher created after dispatch by the same Run, or a later
  Run of its chain, can then release its exact claim automatically after a
  durable successful verdict, provided both grants and the script hash remain
  valid.
- `/tools readonly` lists the MCP tools marked read-only: the operator's
  `mcp.servers[].read_only_tools` names and your own markings, with when and
  from where you made each. `/tools readonly <server>/<tool> on` marks one
  exact tool of a connected server read-only for you; `off` withdraws it. Only
  a command you type changes a marking; a scheduled prompt cannot. A marked
  tool's calls need no approval, claim no external target, and may run
  alongside other reads, so mark only tools that never change anything. The
  server's own annotations never count. A marking belongs to the server's
  configured command, arguments or URL; if that changes, the listing shows the
  marking as inactive until you mark the tool again.
- `/remember <preference>` saves an explicitly stated personal preference to
  long-term memory (person memory is preference-only); it applies across every
  endpoint. `/forget <text|ref>` forgets one — by its text, or by the ref
  `/memory` shows; several matches return a numbered ref list. Transient
  run/build state is refused with guidance.
- `/diag tools` reports the registration-time tool schema catalogue. Repaired
  and quarantined external tools are listed by name, issue class, and schema
  hash; raw schemas and values are never printed. Quarantined tools are not
  sent to models and cannot execute.
- `/diag inbound` lists only the current person's IM inputs that were saved
  but not confirmed as accepted, each with its recorded reason. A `pending`
  receipt has not started — for example it arrived while SelfMind was shutting
  down — and its source delivers it again; a redelivery whose content changed
  is rejected and recorded on it instead. A `dispatching` receipt may already
  have caused effects, so this command never retries it; inspect the related
  work before sending the request again.
- `/diag context` starts with the latest provider request estimate, including
  native tool schemas, and labels the separately assembled prompt subtotal as
  excluding native schemas. Fingerprint-capable providers show prefix coverage;
  unsupported or broken forwarding is explicit rather than an empty field.
- `/diag delivery recover stale-results` sends one bounded recap for old
  `pending_session` final results in the current IM peer. Confirmed delivery
  dismisses exactly the summarized rows. `/diag delivery dismiss stale-results`
  closes those old final results without sending. Neither command touches
  approvals, clarifications, `sent_unconfirmed`, or another channel.

## Local TUI slash commands

These commands depend on local TUI state and are not sent through IM channels.

```text
/skills [list|view|candidates|candidate|promote|reject|rollback|binding|bind|unbind|history|undo|search|install|audit|delete|archive|pin|unpin|stats|reload]
/bundles [list|view|create|delete]
/reload-skills
/memory [category|conflicts|search|show|correct|forget|pin|unpin|raw|history|undo]
/curator [status|run|restore]
/checkpoint [list|save|load|delete] [name]
/migrate
/clear
/exit
/compact
/paste-image
/capture [title]
/search [current|query]
/copy
```

For a local TUI, `Ctrl+V` attaches an image from the GUI clipboard and
`/paste-image` is the explicit fallback. On macOS, `Cmd+V` is owned by the
terminal application and should be treated as text paste, not as the image
shortcut. Native Linux needs `wl-paste` or `xclip`; SSH sessions have no local
GUI clipboard, so provide an image path or send the image through IM. Deleting
the complete `[Image #N · name]` token before submit detaches that image.

- `/memory` presents the human-oriented memory index; its subcommands inspect,
  correct, pin, forget, and audit canonical memories.
- `/skills bind <name>` assigns the current task one default logical Skill;
  `/skills unbind` releases it. `/skills candidates` lists inactive curator
  proposals, and `candidate`, `promote`, `reject`, and `rollback` manage an
  explicit version hash. Candidate and previous bodies are never added to an
  ordinary agent prompt.
- `/search` is the single look-back entry point: `/search current` opens this
  conversation with complete diffs, a query finds past working sessions, and
  bare `/search` lists recent ones. `/copy` copies the last assistant answer.
- `/capture` turns the last completed turn into an eval-case draft.

## Documentation policy

The executable command dispatch and
`internal/gateway/command/registry.go` are the behavioral sources of truth.
Tests require every registered command usage to appear in both this page and
the Chinese reference.
