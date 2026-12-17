# Design Spec: Lifecycle Hooks and Monitor Actions

Status: proposed (design only, nothing implemented)
Created: 2026-12-17
Base: upstream `main` at `9570ff4` (v0.71.1); every code reference below is to that revision unless it names the fork
Discussion: [marcus/td#223](https://github.com/marcus/td/issues/223), points 1 and 2 (lifecycle event hooks and custom monitor actions)
Related:
- [`CONTEXT.md`](../../../CONTEXT.md): glossary. Terms in this spec follow it and Redux.
- [Design spec: event store](event-store-design.md)
- [ADR: the event store is the authority for td's state](event-store-authority-adr.md)
- [ADR: the sync server is the authority; clients resolve conflicts](sync-authority-adr.md)

## Problem

Remit is the user's orchestrator built on td. It runs one coding agent per td
task, each in its own jj workspace, and lands the task when its work is
approved. To land a task is to merge its jj bookmark.

Tools that orchestrate agents around td, such as Remit, need to act when an
issue changes: land a task's bookmark when its work is approved, start an
agent when a task is ready. They also need a way to start their own commands
from the monitor. td has neither. The only way to learn that an issue was
approved is to poll td's state and diff it against what was seen last. The
monitor has no way to run a user's command. Its only hand-off to an outside
tool is `W`, which emits `SendTaskToWorktreeMsg` (`pkg/monitor/types.go`) for
an embedder such as Sidecar to handle. In standalone `td monitor` nothing
handles it.

### What #223 asks

td's maintainer asked in #223 for a short design that answers three
questions:

1. **How does a hook know exactly which issues an operation changed?** A
   before-and-after scan picked up another session's close even though the
   original command failed. Remit uses hooks to land work, so hooks must come
   from the changes the operation actually committed, and must tell an
   approval, an ordinary close, a cascade and an incoming sync change apart.
2. **How do monitor actions fit the existing keymap and help system?** Current
   bindings stay, including Sidecar's `W`, unless the user explicitly
   overrides them.
3. **Where do users define commands?** In a read-only user config. Opening a
   repo must not by itself opt anyone into running commands from it.

### The fork's close hook shows the failure

The fork (`Buttars/td`, branch `nix`) runs `TD_CLOSE_HOOK` with each closed
issue's ID. It finds those issues by scanning:

- `withCloseHook` (`cmd/close_hook.go`) wraps the `RunE` of `approveCmd` and
  `closeCmd`. It lists every issue that is open, in progress, blocked or in
  review, runs the command, then lists which of those are now closed and runs
  the hook for each.
- The monitor does the same around `executeCloseWithReason`, `approveIssue`
  and `executeSelfReviewApprove` (`pkg/monitor/hooks.go`,
  `pkg/monitor/actions.go`).

That is the case #223 reproduces, and it has several defects:

- **A failed command still fires hooks.** The wrapper scans after `run`
  returns whatever its error, so a close made by another session or agent
  during the run is reported as this command's.
- **Nothing says why an issue closed.** An approval, a plain close and a
  parent closed by cascade look the same. Remit can't land only on a direct
  approval.
- **Incoming sync is invisible or misattributed.** A close pulled by another
  process during the run is reported as local. A close pulled at any other
  time fires nothing.
- **`td serve` never fires hooks.** `HandleApprove`, `HandleClose` and
  `handledCloseAfterReview` (`internal/serve/handlers_transitions.go`) write
  through the database layer and never reach the wrapped cobra commands, so
  an approval from the web UI never lands.
- **The command is an environment variable.** Whatever environment starts td
  decides what it runs.

Scanning can't be fixed from outside the write. The hook has to be told what
the write committed.

## Outcome

A hook runs for exactly the actions a request committed, after they commit,
on whichever surface ran the request: the CLI, the monitor or `td serve`.
Each action says what happened, what caused it and whether it came from this
machine or from sync, so a hook tells an approval from a close, a cascade or
a pulled change without querying td. `td events --since` gives the same
stream to tools that poll. Users define commands in a read-only user config
and bind them to monitor keys through the existing keymap and help system;
current bindings, Sidecar's `W` included, stay unless the user overrides
them. The fork's close hook retires. Option (b), hooks as the first slice of
the event store, delivers this for every lifecycle change made on this
machine and is recommended; option (a), hooks on the legacy action log,
delivers most of it, with the gaps set out below.

## Design shared by both implementations

This section is the contract a hook, `td events` consumer or monitor action
sees. It is the same whichever way td produces it; the two implementations,
and the case for building it as the first slice of the event store, follow in
the next section.

### What a hook receives

A hook receives actions: records of something that happened, named
`<entity kind>/<past-tense verb>`, such as `issues/approved`. Each describes
one change td committed, so a request that fails, or commits nothing,
delivers nothing. The actions that matter for lifecycle hooks:

| Action | When |
|---|---|
| `issues/created` | An issue is created |
| `issues/started` | `td start`, or the monitor's start |
| `issues/reviewRequested` | `td review` |
| `issues/approved` | `td approve`, including a close on a review recorded earlier with `--record-only` (`close_after_review`), and the approve routes in `td serve` and the monitor |
| `issues/approvalRecorded` | `td approve --record-only`: an approving review is recorded and the issue is not closed |
| `issues/changesRequested` | `td approve --record-only --decision changes_requested`: a changes-requested review is recorded and the issue stays in review |
| `issues/rejected` | `td reject` |
| `issues/closed` | `td close`, or a cascade |
| `issues/reopened` | `td reopen` |
| `issues/blocked` / `issues/unblocked` | `td block`, `td unblock`; `issues/unblocked` also when closing an issue's last open dependency unblocks it (`CascadeUnblockDependents`) |
| `conflicts/recorded` | td recorded a conflict. Its `kind` is `overwritten` when a pull already overwrote a local change, kept for `td sync conflicts`, or `held` when a local action is held for the user once sync moves to actions (see Sync conflicts) |

`issues/approvalRecorded` is distinct from `issues/approved` so a hook that
lands work on approval doesn't fire for a review that closes nothing. In the
legacy action log it is the row `approveCmd` (`cmd/review.go`) writes as
`review_approve` (`models.ActionReviewApprove`). With
`--decision changes_requested` it writes `review_changes_requested`
(`models.ActionReviewChangesRequested`), delivered as
`issues/changesRequested`. The later close on an approving review is
`issues/approved`.

### Telling approval, closure, cascade and sync apart

Every action carries enough to answer #223's first question without looking
at anything else:

- **Approval or ordinary close.** They are different action types:
  `issues/approved` and `issues/closed`. An approval that closes the issue
  delivers `issues/approved` only; the issue's new status is in the payload.
- **Cascade.** An action td dispatched because of another records that
  action as its cause, `caused_by`. Approving the last open child of an epic
  delivers `issues/approved` for the child and `issues/closed` for the epic,
  with the epic's `caused_by` set to the approval. A direct action has no
  cause.
- **Incoming sync.** Every action records its `origin`: `local` when this
  machine dispatched it, `pulled` when it arrived through sync. A pulled
  action also keeps the actor who made it.

So Remit's rule, "land on a direct approval made here", is a filter on
`type = issues/approved`, no `caused_by`, and `origin = local`.

### Payload

A hook runs once per action, with the action as JSON on stdin. Its type, issue
ID, origin and request ID are also in `TD_ACTION`, `TD_ISSUE_ID`, `TD_ORIGIN`
and `TD_REQUEST_ID`, so a shell hook can filter and group actions without
parsing JSON:

```json
{
  "schema_version": 1,
  "id": "01JFQ7Z3K8M2W5X9R4T6Y1B0CD",
  "position": 1842,
  "type": "issues/approved",
  "issue_id": "td-a1b2",
  "actor": "landon@example.com/claude-reviewer",
  "device_id": "4e2a9c1f7b3d…",
  "caused_by": null,
  "request_id": "01JFQ7Z3K5P8N1V4H6J2E9A7QW",
  "origin": "local",
  "dispatched_at": "2026-12-17T09:12:44Z",
  "payload": {"reason": "tests pass", "status": "closed"},
  "issue": {"id": "td-a1b2", "title": "…", "status": "closed", "type": "task", "parent_id": "td-e5f6", "labels": ["bookmark:oauth-flow"]}
}
```

The hook payload is the action plus delivery fields. `schema_version`,
`position`, `origin`, `issue_id` and `issue` are added for delivery; they are
not part of the stored action, and `origin` is derived on each machine. The
action's `type_version` and `preconditions` are left out. Under (a), `id` is
the `action_log` row ID (`al-` and 8 hex characters); under (b), it is the
action's ULID (Universally Unique Lexicographically Sortable Identifier).

`position` is the action's place in delivery order. `device_id` names the
machine that dispatched the action, so a hook reacting to pulled actions can
tell which machine they came from. `actor` says who; `origin` only says
whether it was this machine. `request_id` groups the actions one request
dispatched, so a hook can tell that the epic close and the child approval
came from the same `td approve`. `issue` is the issue as it stood after the
action committed, so a hook needs no follow-up query for the common fields.
It has the shape `td show --json` prints (`cmd/show.go`). How an actor is
written across machines is not settled yet; the field is a string either
way.

`schema_version` versions the payload as a whole, the same for a hook's stdin
and `td events`. Adding a field keeps the version, so consumers should ignore
fields they don't know. Removing a field or changing what one means bumps it.

### Sync conflicts

Today, when a pull overwrites a row that was also changed locally, td copies
both versions into `sync_conflicts` for `td sync conflicts`. `storeConflicts`
writes the row in the pull's transaction, in both pull paths (`cmd/sync.go`
and `pkg/tdsync/tdsync.go`). At that point td also emits
`conflicts/recorded` with `kind` `overwritten`, carrying the entity and both
versions: the local row that was overwritten and the remote row that
replaced it. A hook can then tell someone their change was overwritten,
instead of leaving it to be found in `td sync conflicts`.

Under (a), the action is written beside the `sync_conflicts` row, in the same
transaction. Under (b), the first slice does the same, until sync moves to
actions and replaces `sync_conflicts`. From then on a pull no longer
overwrites a local change. A local action whose precondition fails, that
changed the same field as a pulled action, or whose push the sync server
rejects is held for the user instead. td records it with the same
`conflicts/recorded` action, now with `kind` `held`, naming the held action,
the fields and the reason. When the user resolves it, td dispatches
`conflicts/resolved`. A hook on `conflicts/recorded` keeps working across the
change and can tell the two cases apart by `kind`.

### Delivery

Each hook is a subscription: a named consumer with a durable position in
`.todos/issues.db`, the position of the last action it handled.

- **After commit only.** Actions are delivered after the SQLite transaction
  that wrote them commits. A request whose transaction rolls back delivers
  nothing.
- **From every surface.** The process that committed the change delivers it:
  the CLI before it exits, and `td serve` and the monitor as they run. A
  pulled action is delivered by whichever process pulled it, on both pull
  paths: `td sync` (`cmd/sync.go`, which calls `ApplyRemoteEvents` itself),
  and the `tdsync.Syncer` that CLI autosync (`autoSyncOnce` in
  `cmd/autosync.go`) and the monitor's background sync both use, through
  `Syncer.Once`, `pull` and `applyPullBatch` in `pkg/tdsync/tdsync.go`.
  Approving from the web UI fires the same hook as `td approve`.
- **Off the UI's path.** A hook's `timeout` defaults to 10 seconds. In the
  monitor and `td serve`, hooks run in the background, so the UI and requests
  never wait on them. The CLI runs them before it exits.
- **In order, at least once.** Each hook receives actions in commit order. Its
  position advances only after the hook exits zero, so a crash or a killed
  process means the next td process to commit, or `td events deliver`,
  delivers again from the saved position. Hooks use `id` to ignore repeats.
- **One deliverer at a time.** A process takes the hook's delivery lock before
  delivering, so two td processes never run the same hook for the same action
  at once.
- **Repeated failure pauses one hook.** A hook that exits non-zero or times
  out on an action is retried. After repeated failures it pauses at that
  action and records the error. td never skips the action, and there is no
  dead-letter queue: once the cause is fixed, `td events deliver` resumes the
  hook from the same action. A failing hook never changes the exit status of
  the command that committed the change, and it doesn't hold up other hooks.
  `td events status` shows each hook's position and last error.
- **Only a user skips.** `td events skip <hook>` moves a paused hook past the
  action it is stuck on. Only a user runs it, and it records a
  `subscriptions/skipped` action naming the hook and the action skipped. td
  never skips on its own.
- **Output.** A hook's stdout and stderr go to td's stderr, as in the fork, so
  `--json` output stays parseable.

A new hook starts at the end, so adding one doesn't replay history into it.

### `td events`

Consumers that run their own process, such as a Remit daemon, read actions
directly instead of being run as a hook:

```
td events --since <position> [--type issues/approved,issues/closed] [--follow] [--json]
```

It prints actions after `position` as JSON lines with the same shape as a
hook's stdin, and `--follow` keeps printing as new ones commit. The consumer
stores the last position it handled; td keeps no state for it.

`--follow` notices new commits by polling SQLite's `PRAGMA data_version`,
which changes when another connection commits to the database. The monitor
already detects outside writes this way: `ChangeToken`
(`internal/db/change_token.go`), read by `captureSourceFingerprint`
(`pkg/monitor/refresh_fingerprint.go`). When the value changes, `td events`
reads the actions after the last one it printed.

### Fulfilled and rejected actions

Every request that runs a transition ends with one result action:
`<thunk>/fulfilled` when it succeeded, `<thunk>/rejected` with the reason when
it was refused. `td approve` that policy refuses delivers only
`issues/approve/rejected`. A hook can subscribe to it, so an orchestrator
learns that the approval it asked for didn't happen without parsing CLI
output. A rejected request still changes no state, and delivers no other
action.

### Monitor actions

A monitor action is a user-defined command the monitor runs on the selected
issue. #223 calls these custom monitor actions. A monitor action is not an
action: running one dispatches nothing by itself. This spec always writes
"monitor action" in full. Monitor actions join the existing keymap instead of
adding a parallel system.

- **Registered as keymap commands.** Each monitor action in the user config
  becomes a keymap command, `action:<name>`. `executeCommand`
  (`pkg/monitor/commands.go`) dispatches any `action:` command to the monitor
  action runner. Its label is added alongside `commandMetadata`
  (`pkg/monitor/keymap/export.go`). If it has a key, a `Binding` is added to
  `Registry` (`pkg/monitor/keymap/registry.go`) in each context it names
  (`main`, `modal`, `board`, `kanban`, `epic-tasks`). `Registry` holds only
  bindings and user overrides today; a command is a string constant matched
  by the `switch` in `executeCommand`.
- **No binding unless configured.** A monitor action gets a key only from its
  own `key` field, and only if no built-in binding uses that key in that
  context. If one does, td skips the key and prints the clash in the help
  screen. The only way to take an existing key, including `W`
  (`CmdSendToWorktree`, `pkg/monitor/keymap/bindings.go`), is an explicit
  override in `.todos/keymap.json`, such as
  `{"bindings": {"main:W": "action:remit-run"}}`.
  `pkg/monitor/keymap/config.go` already defines this format (`LoadConfig`,
  and `ApplyConfig`, which calls `SetUserOverride` in
  `pkg/monitor/keymap/registry.go`). Nothing calls it today: the monitor
  never reads `keymap.json`, so this design adds that call at monitor
  startup. Overrides are per context, and `W` is bound in `main`, `modal`,
  `epic-tasks` and `board`, so taking it everywhere needs one entry per
  context. Wherever `W` is not overridden it keeps emitting
  `SendTaskToWorktreeMsg`, and Sidecar's handling of it doesn't change.
- **In help.** `GenerateHelp` (`pkg/monitor/keymap/help.go`) gains a USER
  ACTIONS section listing each monitor action, its label and its key, if it
  has one.
- **In the `.` menu.** `taskActionOptions` (`pkg/monitor/task_actions.go`)
  appends monitor actions after the built-in transitions, filtered by the
  statuses each declares. A monitor action with no key is always reachable
  here.
- **In Sidecar.** `ExportCommands` and `ExportBindings`
  (`pkg/monitor/keymap/export.go`) include monitor actions and user
  overrides, so Sidecar's command palette and footer show them.
- **How it runs.** A monitor action receives the issue as JSON on stdin and
  its ID in `TD_ISSUE_ID`. td also sets `TD_MONITOR=1`, so the command can
  tell it was started from the monitor. Neither variable is set by td today.
  An `interactive` monitor action suspends the monitor and hands it the
  terminal until it exits; any other runs in the background and reports the
  last line of its stderr in the status bar.

A key in `.todos/keymap.json` only names a keymap command. The command a
monitor action runs comes from the user config, so a repo that ships a
`keymap.json` can bind a key but can't make td run anything.

### User config

Hooks and monitor actions are defined in one file,
`~/.config/td/commands.json`, under its `hooks` and `actions` keys. td
reads it and never writes it, so it can be a read-only symlink managed by
home-manager or a dotfiles repo. It is kept apart from
`~/.config/td/config.json`, which td rewrites (`SaveConfig`,
`internal/syncconfig/syncconfig.go`). Nothing is read from the project
directory, so opening a repo never opts anyone into running its commands.

Commands are argument lists run without a shell, and issue data reaches them
only through stdin and environment variables, so issue text can never become
part of a command line.

Default boards (#223 point 5) ship as a separate PR and are not part of this
design. Whether their config goes in `commands.json`, `config.json` or a
sibling file, such as the `~/.config/td/boards.json` that #223 describes, is
a point to settle.

A Remit setup, with illustrative Remit subcommands:

```json
{
  "hooks": [
    {
      "name": "remit-land",
      "on": ["issues/approved"],
      "origin": "local",
      "direct_only": true,
      "run": ["remit", "land"],
      "timeout": "2m"
    },
    {
      "name": "remit-notify-held",
      "on": ["issues/approve/rejected"],
      "run": ["remit", "notify", "--approval-refused"]
    }
  ],
  "actions": [
    {
      "name": "remit-run",
      "label": "Start agent on task",
      "key": "A",
      "contexts": ["main", "modal", "board"],
      "statuses": ["open"],
      "run": ["remit", "run"],
      "interactive": false
    },
    {
      "name": "remit-go",
      "label": "Jump to task's agent",
      "contexts": ["main", "modal"],
      "statuses": ["in_progress", "in_review"],
      "run": ["remit", "go"],
      "interactive": true
    }
  ]
}
```

`remit-land` fires only for an approval made on this machine, never for a
cascade or a pulled change, which answers the failure in the fork. `remit-go`
has no key, so it appears only in the `.` menu and the help screen.

| Field | Applies to | Meaning |
|---|---|---|
| `name` | both | Unique name; the keymap command is `action:<name>`, the subscription is `hook:<name>` |
| `on` | hooks | Action types to deliver |
| `origin` | hooks | `local`, `pulled` or `any`; default `local` |
| `direct_only` | hooks | Skip actions that have a `caused_by`; default `false` |
| `run` | both | Argument list, run without a shell |
| `timeout` | both | Kill the command after this long; default 10s. For a hook this counts as a failure |
| `label`, `key`, `contexts`, `statuses`, `interactive` | monitor actions | As described under Monitor actions |

An entry that fails validation is skipped and reported by `td events status`
and the monitor's help screen. It never stops td from starting.

### Non-goals

- **Review gates** (#223 point 3). Hooks run after a change commits and can't
  veto it. Requiring a verification record before approval stays out of td,
  as #223 asks; an orchestrator can set its own standard.
- **Session restrictions and command permissions** (#223 point 4). Those stay
  with the orchestrator. Defaulting commands to the worker's issue through
  `td focus` (`cmd/focus.go`) is a separate proposal.
- **Commands defined by a repo.** Only the user config defines commands.
- **Hooks that change the action.** A hook can dispatch new changes by
  running `td`, which commits and delivers them like any other, but it can't
  alter or delay the change it was told about.

## Two implementations

Both implementations deliver the contract above: the same actions, payload,
delivery rules, `td events` output and user config. They differ in where the
actions come from.

- **(a) Hooks on the legacy action log.** td keeps writing `action_log` as it
  does today, adds the fields the contract needs, and delivers hooks from its
  rows.
- **(b) Hooks as the first slice of the event store.** The issue lifecycle
  transitions become thunks that dispatch actions to a new event store table,
  and hooks are its first subscription. The rest of td, sync included, is
  unchanged.

Monitor actions don't depend on the choice. They run a command on the
selected issue and read nothing from either source.

### (a) Hooks on the legacy action log

Every logged write today inserts a row into the legacy action log,
`action_log` (`internal/db/schema.go`, with `synced_at` and `server_seq`
added by later migrations): an `id`, the writer's `session_id`, an
`action_type` from the 31 `models.ActionType` values
(`internal/models/models.go`) or `redact`, which `internal/db/redact.go`
writes as a literal, the entity, and whole-entity `previous_data`
and `new_data` snapshots. Sync, undo, `td history` and `GetChangeToken` all
read it. Option (a) builds the contract on those rows in five parts. All of
it is gated by a `td feature` flag, `lifecycle_hooks`; with the flag off, td
writes exactly as it does today.

#### Columns

`action_log` gains nullable columns that say what the row's snapshots don't:

| Column | Holds |
|---|---|
| `action` | The contract's action type, such as `issues/approved` |
| `caused_by` | The `id` of the row whose write led to this one |
| `request_id` | One ID per CLI invocation, `td serve` request or monitor key |
| `origin` | `local`, `pulled` or `backfill`; `backfill` rows are never delivered, so the payload's `origin` is only `local` or `pulled` |
| `actor` | The actor resolved from the session at write time |

The writer sets the new columns, because only the writer knows what it
meant. That means changing every one of the 36 hand-written
`INSERT INTO action_log` statements in 11 files under `internal/db/` and
`internal/sync/`, and every function between a command and its insert.
Today `updateIssueAndLog` (`internal/db/issues_logged.go`),
`CascadeUpParentStatus` and `CascadeUnblockDependents`
(`internal/db/issue_relations.go`) take only a session ID, so a cascade has
no way to name the approval that caused it until the cause and request ID
are threaded through them. Rows written before the
upgrade keep the columns empty.

A payload's `device_id` needs no column: a local row gets this machine's ID
from `syncconfig.GetDeviceID` (`internal/syncconfig/syncconfig.go`), and a
pulled row gets the device ID the sync event already carries.

The reject reason needs no column. `RejectIssue` (`internal/db/reject.go`)
writes it as a `logs` row, `Rejected: <reason>`, in the same transaction as
the `reject` row, so the reason always travels with the event. The payload's
`reason` is read from that log row. It is free text, and a hook should not
branch on it.

#### Outbox

A local table, `hook_outbox`, gives hooks their delivery order: an
autoincrement `position` and either the `id` of an `action_log` row or a
fulfilled or rejected action (below). An `AFTER INSERT ON action_log`
trigger adds the outbox row. A trigger runs inside the insert statement, so
the outbox entry commits with the `action_log` row even at the many sites
that insert it as an autocommit statement outside any transaction. Each
hook's position, error and delivery lock live in a second table,
`hook_cursors`; this spec says "cursor" only for that stored row. Neither
table syncs.

Fulfilled and rejected actions have no `action_log` row, because every
`action_log` row is pushed. The CLI writes them straight into `hook_outbox`
from the point in `cmd/root.go` where it calls `LogAgentError` today; the
`td serve` transition handlers and the monitor's action functions each add the
same write after their transition.

#### Logging pulled changes

`ApplyRemoteEvents` (`internal/sync/client.go`) writes no `action_log` row
for what it applies, so a pulled change can't reach a hook at all today.
Option (a) adds one row per applied event, in the pull's transaction:

- with `origin = pulled`, and with `synced_at` and `server_seq` already set,
  because `GetPendingEvents` pushes every row whose `synced_at` is null and
  would otherwise send the change back to the server;
- with the remote `session_id`, so `GetLastAction`
  (`internal/db/activity.go`), which picks the local session's latest row,
  never offers a pulled change to `td undo`;
- except for events this device pushed itself. A pull returns them (the
  self-replay comment in `ApplyRemoteEvents`), and logging them would deliver
  every local approval twice, once as `local` and once as `pulled`.

Events the pull skips get no row and fire no hooks: an orphaned create
(`orphaned_parent`) and an event that can never apply (`quarantined`) stay in
`sync_skipped_events` as today, shown by `td sync status`. A client that
bootstraps from a snapshot on its first `td sync` (`runBootstrap`,
`cmd/sync.go`) has no rows for the history the snapshot holds, so it has no
events for it and fires no hooks for it.

As a side effect `GetChangeToken` (`internal/db/stats.go`), which returns
`MAX(rowid)` of `action_log`, starts changing on pulls, so the `td serve` SSE
hub refreshes browsers when another machine's change arrives.

#### Additive sync payload

A pushed event carries only the normalized action type. `GetPendingEvents`
maps every type through `NormalizeActionType` (`internal/events/taxonomy.go`),
so approve, reject, start, review, block, close and reopen all leave the
client as `update`. Option (a) keeps the normalized type and adds keys to the
payload wrapper it builds, `{schema_version, new_data, previous_data}`:
`legacy_action_type` (the type before normalization), `action`, `caused_by`,
`request_id` and `actor`. `GetPendingEventsPreserveSession`, which builds the
same wrapper for td-watch, needs the same keys.

Older clients and servers ignore the new keys. The server stores the payload
with only local-only work-session fields removed, keeping any other key
(`InsertServerEventsAttached`, `internal/sync/engine.go`;
`scrubLocalOnlySyncPayload`, `internal/sync/local_only.go`), and
`ApplyRemoteEvents` unmarshals the wrapper with `json.Unmarshal` into a struct
with only `new_data` and `previous_data`, which drops unknown keys without an
error. The payload keeps `schema_version: 1`: the new keys are additive, and
nothing an older client reads changes. Three details need care:

- `caused_by` has to be qualified with the device ID across machines. Action
  IDs are `al-` and 8 hex characters (`generateActionID`,
  `internal/db/ids.go`), unique only within one database.
- Events from clients that predate (a), and rows td-watch writes on the
  server, have none of the keys. Their meaning has to be inferred, as below.
- Local redaction drops them. When `redact.Enforce` masks a value in a pulled
  event, `ApplyRemoteEvents` re-marshals the payload from that same
  two-field struct, keeping only `new_data` and `previous_data`. (a) must
  change this to keep every key it doesn't rewrite, as `RewriteJSON`
  (`internal/redact/sqlite.go`) already does, or a pulled event for a
  redacted entity loses its action, cause and actor.

#### Workarounds

Several writes don't say what happened, and (a) has to patch each one:

- **More than one legacy type means approval.** `approveCmd`
  (`cmd/review.go`) logs `approve` when the reviewer closes directly, and
  `close_after_review` when it closes on a review recorded earlier with
  `--record-only`. `td update --status closed` on an issue in review logs
  `update` and records `ActionSessionReviewed` (`cmd/update.go`). Each of
  these writers must set `action = issues/approved` itself.
- **Inferring an action from snapshots.** A row with no `action`, pulled from
  an older client, written by td-watch or written before the upgrade, gets
  one by diffing the `status` in its two snapshots. That separates a close
  from a reopen, but not an approval from a plain close, so a pulled approval
  from an older client is delivered as `issues/closed`. The diff must also
  unwrap both shapes of an issue's `new_data`, a bare issue or a
  `models.ReviewUndoPayload` (`unwrapIssuePayload`,
  `internal/sync/events.go`). An action inferred this way carries
  `inferred: true` in the hook payload, so a consumer can tell it from one
  the writer recorded.
- **A recorded approval is not a close.** `td approve --record-only` logs
  `review_approve` and leaves the issue in review. It must set
  `action = issues/approvalRecorded`, so a hook on `issues/approved` doesn't
  land work that hasn't closed. With `--decision changes_requested` it logs
  `review_changes_requested`, which must set
  `action = issues/changesRequested`.
- **The monitor's descendant cascade.** Approving an epic in the monitor
  closes each open, in-progress and in-review descendant and logs each one as
  `approve` with an `approved_by_parent_cascade` review
  (`executeApproveCloseAttributed`, `pkg/monitor/actions.go`). Unless that
  loop sets `caused_by`, every descendant arrives as a direct approval, and
  `remit-land` lands every descendant's bookmark.
- **Undo.** `undoIssueAction` (`cmd/undo.go`) writes the old snapshot back as
  `update`. It must set `action` to the inverse, such as
  `issues/approvalUndone`, and `caused_by` to the row it undid.
- **Backfill.** The synthetic rows `BackfillOrphanEntities` and
  `BackfillStaleIssues` insert (`internal/sync/backfill.go`) must be written
  with `origin = backfill` and never delivered.

### Drawbacks of (a)

Option (a) reports what td already writes. Each defect below exists today;
under (a) a hook would receive it as fact.

- **A transition is several commits, so a failed command can deliver
  actions.** The direct approve path in `approveCmd` commits the review and
  issue update (`CreateIssueReviewAndUpdateIssueLogged`), then
  `RecordSessionAction`, then `AddLog`, then `CascadeUpParentStatus`, then
  `CascadeUnblockDependents`, each on its own. The close-after-review path
  does the same with `UpdateIssueLoggedWithReviewMeta`. A crash or error
  after the first delivers `issues/approved` for an approval whose epic
  never closes, and no `issues/closed` ever follows.
  The contract's "a request that fails delivers nothing" holds only per
  statement.
- **Cascades can change state with no row.** Both cascades write through
  `updateIssueAndLog`, a table update and an `action_log` insert in two
  autocommit statements. If the insert fails, the epic is closed with no row,
  so no outbox entry, no hook and no sync. Cascade errors are also swallowed:
  `cascadeUpParentStatusLocked` returns early on a failed write and reports
  only counts, so the command succeeds and the hook never hears of the close
  it missed.
- **The same approval differs by surface.** Approving an epic in the monitor
  closes its descendants; `td approve` and `HandleApprove`
  (`internal/serve/handlers_transitions.go`) close only the epic, through
  `CascadeUpParentStatus`. Under (a) a hook receives different actions for the
  same decision depending on where the reviewer clicked. Making them agree
  means changing three copies of the transition, and (a) keeps three copies.
- **Labels are clobbered over sync.** `labels` is one comma-separated column
  (`normalizeFieldsForDB`, `internal/sync/events.go`), and a pulled update
  writes each changed column whole (`diffJSON`, `applyPartialUpdateEvent`). A
  local label change is applied as a delta and then logged as `update` with
  the full list (`MutateIssueLogged`, `internal/db/issues_mutation.go`). If
  one machine adds `bookmark:oauth-flow` while another adds `hold`, whichever
  push the server ordered last wins. Under (a) the first machine's hooks are
  told the bookmark label was added, and after the pull they're told it was
  removed by an actor who never removed it.
- **Undo reverts other people's changes.** `undoIssueAction` writes the old
  snapshot back with `UpdateIssueLoggedUnconditional`
  (`internal/db/issues_logged.go`), or for a review-aware row such as an
  approval with `UndoReviewAwareIssueActionLogged` (`internal/db/reviews.go`).
  Neither checks for staleness, so every field changed since is reverted,
  pulled changes included. After an approval that closed an epic,
  `GetLastAction` picks the session's newest row, the cascaded epic close or
  a dependent it unblocked, so `td undo` reverts that cascade and leaves the
  approval.
  (a) can label these rows correctly; the hook still receives a wrong undo.
- **Backfill invents creates.** Before a client's first pull,
  `BackfillOrphanEntities` writes `create` rows for every entity with no
  `action_log` record, and `BackfillStaleIssues` writes them for issues whose
  latest row doesn't reflect the current row (newer `updated_at`, a different
  status, or a delete after the last create), closed issues included. Miss
  the `backfill` origin at one insert, and enabling sync delivers
  `issues/created` for issues that were finished months ago.
- **Snapshot diffing guesses.** Besides the approval-versus-close ambiguity,
  `applyPartialUpdateEvent` falls back to `upsertEntityIfExists`, writing every
  column, when the snapshots show no difference or fail to parse. An
  inferred action for such a row has nothing reliable to infer from.
- **Redaction strips the additive keys.** `ApplyRemoteEvents` rebuilds a
  pulled payload from `new_data` and `previous_data` alone whenever a local
  redaction mask applies to it. Until that changes, a pulled change to a
  redacted entity reaches hooks with no action, cause or actor, and has to be
  inferred like a row from an older client.
- **Notification stays fragmented.** The outbox is a seventh mechanism beside
  `GetChangeToken`, `ChangeToken` (`internal/db/change_token.go`), the hosted
  `SSEHub` (`internal/api/sse_hub.go`), `sync_history`, `agent_errors.jsonl`
  and `sync_conflicts`. None of them moves onto it: the `td serve` SSE hub
  still polls a token and sends `refresh`, and the monitor still reloads when
  the database file changes.

### Integrations that stay impossible with (a)

- **Acting on an approval the server will keep.** The sync server checks a
  push's entity types and replays it through the same `ApplyRemoteEvents` as a
  client (`handleSyncPush`, `internal/api/sync.go`;
  `applyAcceptedEventsToProjectDB`, `internal/api/sync_apply.go`). If one
  machine rejects `td-a` while another, offline, approves it, the approval
  arrives as a status update and is applied over the rejection. Remit on the
  approving machine lands the bookmark, and nothing tells either side that a
  decision was overridden.
- **Mirroring labels** to another tracker, or driving work from labels such as
  `bookmark:` and `hold`. Deltas are lost at write time and concurrent changes
  are lost at sync.
- **Hooks on the sync server** that see every change with its meaning. The
  server only learns what upgraded clients put in the additive payload;
  td-watch and older clients send none of it.
- **Starting a new integration from history.** Rows from before the upgrade
  have no action or cause, and changes pulled before it were never logged. A
  new hook can only start at the end.
- **Viewing state at a past point** before the upgrade. Under (a), a consumer
  can rebuild the state at a past point only from the upgrade onward, by
  applying `action_log` rows in order, because changes pulled before the
  upgrade were never logged. Under (b), it is a replay of the event store up
  to a position, back to the oldest genesis action, the action that starts
  the event store and holds the state it begins from. In the first slice that
  genesis action is built when the flag is turned on. See also the event
  store spec's
  [State at a past point](event-store-design.md#state-at-a-past-point).
- **Trusting undo.** An integration that mirrors td's state receives undos
  that revert fields nobody asked to revert.

### (b) Hooks as the first slice of the event store

Option (b) builds the smallest part of the event store that hooks need and
moves only the issue lifecycle onto it. The terms come from Redux and are
defined in [`CONTEXT.md`](../../../CONTEXT.md).

- **Event store.** A new table in `.todos/issues.db` holding every action td
  accepts, in order. It sits beside the existing tables, under the same
  `journal_mode = TRUNCATE` (`internal/db/conn.go`) and the same
  `withWriteLock` (`internal/db/db.go`), so it adds no new connection
  pattern beside the embedded monitor.
- **Thunks for the lifecycle.** `issues/start`, `unstart`, `review`,
  `approve`, `reject`, `close`, `reopen`, `block` and `unblock` each become
  one Go
  function that checks the request against current state, including the
  existing `internal/reviewpolicy` checks, and returns the actions that
  result: `issues/approved` for the issue, `issues/closed` for an epic it
  completes, `issues/unblocked` for a dependent it frees. A cascaded action
  records the approval as its cause. `td update --status` runs the thunk for
  its transition.
- **One SQLite transaction per thunk run.** All of a run's actions, the table
  writes they cause, and its fulfilled or rejected action commit together, or
  none of them does. A reducer that fails rejects the run instead of being
  skipped.
- **Every surface calls the thunks.** `approveCmd`, `closeCmd` and
  `rejectCmd` (`cmd/review.go`), `HandleApprove`, `HandleClose` and
  `handledCloseAfterReview` (`internal/serve/handlers_transitions.go`), and
  `executeApproveCloseAttributed` and `executeCloseWithReason`
  (`pkg/monitor/actions.go`) each keep their own output and call the same
  thunk. The monitor-only descendant cascade is settled once, in the
  `issues/approve` thunk.
- **Outbound ACL.** In the same transaction, an anti-corruption layer writes
  exactly what the legacy code would have written: the same table rows and
  the same `action_log` rows, types and snapshots. Sync, `td undo`,
  `td history`, `GetChangeToken`, older clients and the sync server see what
  they see today.
- **Inbound ACL.** Changes that don't come from a thunk are recorded as
  `legacy/rowChanged` actions with the entity, the fields that changed and the
  legacy action type: writes from paths not yet moved (labels, comments,
  undo), and changes applied by a pull, with `origin = pulled`. Their actor
  is the legacy session ID, marked as such (`legacy_session:<id>`), since the
  row names no actor and sessions don't sync. Backfill rows record no change
  and produce no action.
- **Hooks are a subscription.** A hook's saved position is a position in the
  event store, and delivery follows the contract above.
- **Behind a flag.** All of it is gated by a `td feature` flag
  (`internal/features/features.go`), `event_store_lifecycle`. With the flag
  off, td writes exactly as it does today. The event store stays local to the
  machine in this slice; nothing about it syncs.

What a hook receives in this slice:

| Change | Delivered as |
|---|---|
| Lifecycle transition on this machine, from any surface | Its named action, with actor, `caused_by` and `request_id` |
| Cascade from it | Its named action, with `caused_by` set to the action that led to it |
| Refused or failed transition | `<thunk>/rejected` with the reason, and nothing else |
| Other local writes, including `td undo` | `legacy/rowChanged` |
| Any pulled change, including a pulled approval | `legacy/rowChanged` with `origin = pulled`; its actor is the remote legacy session ID, marked `legacy_session:<id>`, because sessions don't sync |

Pulled changes carry no more meaning in this slice than in (a) without its
additive payload: a pulled approval is a change to `status`. Named pulled
actions arrive when sync moves to actions, a later step of the event store.
If hooks need them sooner, the outbound ACL can write (a)'s additive payload
keys, and the inbound ACL can read them.

Later slices don't change what a hook subscribes to. As labels, undo and sync
move onto thunks, hooks start receiving `issues/labelAdded`,
`issues/approvalUndone` and named pulled actions where they received
`legacy/rowChanged`, from the same position and the same config.

#### Later steps

The event store moves the rest of td onto actions after this slice. Three of
its later steps close the gaps this slice leaves:

- **Labels and edits.** Labels move to delta actions, `issues/labelAdded` and
  `issues/labelRemoved`, merged as an add-wins set: concurrent adds of
  different labels both stand, and a concurrent add and remove of the same
  label keeps it. Field edits carry only the fields that changed.
- **Undo.** `td undo` dispatches inverse actions, such as
  `issues/approvalUndone` for `issues/approved`, over the whole thunk run.
  Each carries the values the original action set as preconditions, so undo
  refuses rather than revert a change someone made since.
- **Sync on actions.** Clients push actions instead of rows. The sync server
  checks each push against its own state and accepts or rejects it whole.
  A client rebases its unpushed actions onto what it pulls. A local action
  that no longer applies is held as a conflict on the client, recorded with
  `conflicts/recorded` (`kind` `held`), until the user resolves it.

See also the [event store spec](event-store-design.md), which sets out every
step.

### What (b) removes from (a)'s drawbacks

| Drawback of (a) | In (b)'s first slice |
|---|---|
| Transition in several commits | Removed: one transaction per thunk run |
| Cascade written without a row, errors swallowed | Removed: cascades are actions in the same run; a failure rejects it |
| Approval differs by surface | Removed: one `issues/approve` thunk |
| Cause threaded through 36 inserts | Not needed: the thunk sets `caused_by` and middleware stamps `request_id` |
| Approval inferred from legacy types | Not needed for local lifecycle: the thunk names the action |
| Backfill invents creates | Removed: backfill rows never become actions |
| Labels clobbered over sync | Unchanged until labels move to thunks |
| Undo reverts other people's changes | Unchanged until undo dispatches inverse actions |
| Pulled approvals look like closes | Unchanged until sync moves to actions |
| Server can't validate a push | Unchanged until sync moves to actions |
| Fragmented notification | Reduced: hooks and `td events` read one stream; the SSE hub and monitor refresh can move onto it as subscriptions |

The rows marked unchanged are the event store's later steps, set out under
Later steps above. Under (a) they have no later step.

### How pub/sub simplifies hooks and integrations

A subscription is a name, a saved position and a filter over one ordered
stream of actions. That changes what a hook or an integration has to do:

- **Producers don't know their consumers.** A thunk dispatches
  `issues/approved` once. Remit's landing hook, a chat notifier, a metrics
  exporter and the `td serve` SSE hub all read the same action. Adding a
  consumer touches no write path. Under (a), every fact a new consumer needs
  that the snapshots don't hold is another column set at every insert site.
- **Delivery is written once.** Ordering, at-least-once delivery, the
  delivery lock, and retry then pause on repeated failure live in the
  subscription runner, not in each consumer. Today each of the six mechanisms
  listed under "Notification stays fragmented" solves delivery its own way,
  or doesn't.
- **The action carries its context.** Cause, actor, request and result travel
  with the action, so a consumer needs no follow-up query and no diff to learn
  why something happened. Remit's rule is a filter, not a scan.
- **Integrations become small.** "Land on approval" is a hook. "Notify when
  an approval is refused" subscribes to `issues/approve/rejected`. Time in
  review is the gap between `issues/reviewRequested` and `issues/approved`
  for one issue. A daemon that mirrors td elsewhere is
  `td events --since <position> --follow`.
- **Replay is possible.** A consumer that falls behind, crashes or is added
  later reads from a position. Under (a) the outbox can do this from the
  upgrade onward, over rows whose meaning is partly inferred.

### Comparison

| | (a) On the legacy action log | (b) First event store slice |
|---|---|---|
| Hook contract | Delivered | Delivered |
| Failed request delivers nothing | Per statement only | Per thunk run |
| Cascade cause | Threaded by hand through cascades and the monitor loop | Stamped on every cascaded action |
| Same actions from CLI, `td serve`, monitor | No; three copies of each transition | Yes; one thunk |
| Refused transitions | Written to the outbox by each surface | `<thunk>/rejected` from every surface |
| Pulled changes | Named when the sender runs (a); inferred from `status` otherwise | `legacy/rowChanged` until sync moves to actions |
| Labels, undo, server validation | Stay broken | Fixed by later event store steps (see Later steps) |
| Sync protocol | Additive payload keys | Unchanged |
| Schema changes | Five nullable columns and an `AFTER INSERT` trigger on `action_log`, plus a new `hook_outbox` table | New tables only; existing tables, `action_log` included, are unchanged |
| Code it changes | 36 `action_log` inserts and their callers, `ApplyRemoteEvents`, both payload builders, the monitor cascade, undo, backfill | New event store core, lifecycle thunks, two ACLs, and the three surfaces' transition code |
| If the event store comes later | Columns, outbox, pulled-change logging and payload keys are removed with `action_log` | Kept; it is the event store's first step |
| Turned off by | `lifecycle_hooks` flag | `event_store_lifecycle` flag |

### Recommendation

Build (b). It delivers the same hooks, and it is the only option that keeps
the contract's promises for a lifecycle change on this machine: what a hook
receives is exactly what one thunk run committed, from whichever surface ran
it, with its cause. It also settles the approve-cascade disagreement, which
(a) leaves in three copies. The defects it leaves, labels, undo and pulled
meaning, are the event store's later steps, and closing them doesn't change a
hook's config. Everything (a) adds to `action_log` is removed again if the
event store is adopted.

Neither option retires the legacy action log. Under (b) the outbound ACL
keeps writing it; retiring it is the event store spec's goal, not this one's.

Option (a) is viable if the event store is declined. It serves Remit's main
rule, a direct approval made on this machine, once the workarounds are in
place, and it changes no write path's structure. It should ship with the
same contract, so that a later move to (b) changes nothing for hooks or
`commands.json`, and its known gaps (partial commits, cascades without a
row, per-surface differences, label and undo behaviour, inferred pulled
approvals) should be stated in its documentation rather than left for hook
authors to discover.

## Migration

- **Monitor actions** ship on their own. They add keymap commands, help
  entries and `.` menu items, and change no existing binding.
- **Hooks and `td events`** ship behind their implementation's flag:
  `lifecycle_hooks` for (a), `event_store_lifecycle` for (b). With the flag
  off, or with no `~/.config/td/commands.json`, td runs nothing.
- **A new hook starts at the end** of the stream, so enabling hooks on an
  existing project delivers nothing from before.
- **The fork's close hook retires.** `TD_CLOSE_HOOK` maps to a hook on
  `issues/approved` and `issues/closed`, and `withCloseHook`
  (`cmd/close_hook.go`, `Buttars/td` `nix`) is removed once upstream ships.

## Testing

- **Delivery.** A request that commits delivers each action once per hook,
  in commit order; a request that fails or is refused delivers no state
  change. A hook that exits non-zero is retried, then pauses at that action
  after repeated failures, doesn't hold up another hook, and resumes from the
  same action; td never moves it past on its own. `td events skip`, run by a
  user, moves it past and records `subscriptions/skipped` naming the hook and
  the action. Two td processes committing at once never run one hook for the
  same action concurrently.
- **Attribution.** Approving the last open child of an epic delivers
  `issues/approved` without a cause and `issues/closed` for the epic with
  `caused_by` set to it. A `direct_only` hook sees only the first. A pulled
  change carries `origin = pulled`; a self-replayed push is not delivered.
- **Surfaces.** The same approval from `td approve`, `td serve` and the
  monitor delivers the same action types and payload fields.
- **Config.** An entry that fails validation is reported and skipped;
  a `key` that clashes with a built-in binding is skipped and shown in help;
  `.todos/keymap.json` can bind `action:<name>` but can't define a command.
- **For (b).** Each lifecycle transition run through the thunk and through the
  legacy path leaves identical tables and `action_log` rows, which is the
  outbound ACL's contract. With the flag off, td's existing tests pass
  unchanged.
- **For (a).** Each legacy type that means approval maps to
  `issues/approved`; backfill rows deliver nothing; a pulled row is never
  pushed back or offered to undo; an older client ignores the new payload
  keys.

## Resolved decisions

1. **Hooks come from committed changes, never from scanning state.** Scanning
   can't tell this command's change from another session's (Problem).
2. **Approval, close, cascade and sync are told apart by action type,
   `caused_by` and `origin`,** so a hook filters instead of querying.
3. **A record-only review is `issues/approvalRecorded` or
   `issues/changesRequested`, not `issues/approved`.** Landing on approval
   must not fire for a review that closes nothing.
4. **The payload carries `schema_version`, and `issue` has the shape of
   `td show --json`.** Consumers get one documented shape, and additive
   changes never break them.
5. **Sync conflicts emit `conflicts/recorded`, with a `kind` field.** Under
   legacy sync, `kind` is `overwritten` and the action carries both versions;
   once sync moves to actions, `kind` is `held`. A hook can tell someone their
   change was overwritten or is waiting for them, under one action name.
6. **Delivery is after commit and at least once. A failing hook is retried,
   then paused after repeated failures.** It is never skipped automatically,
   and there is no dead-letter queue. A hook never changes the exit status of
   the command that led to it.
7. **Only a user skips a paused hook.** `td events skip` records
   `subscriptions/skipped`, naming the hook and the action, so a skip is never
   silent.
8. **Pulled changes are delivered from both pull paths,** `td sync` and the
   `tdsync.Syncer` that CLI autosync and the monitor's background sync use.
   Either one can apply a pull.
9. **Hook `timeout` defaults to 10s, and the monitor and `td serve` run hooks
   in the background.** A slow hook must never stall the UI or a request.
10. **`td events --follow` polls `PRAGMA data_version`,** as the monitor's
    `ChangeToken` does. It is cheap, needs no daemon, and changes on every
    commit from another process.
11. **Existing bindings stay** unless the user overrides them, including `W`.
12. **td sets `TD_MONITOR=1` for monitor actions.** A command can tell it was
    started from the monitor without parsing its arguments.
13. **Commands live only in a read-only user file.** Opening a repo never
    opts anyone into running its commands; a repo's `keymap.json` can only
    bind a key to a command the user defined.
14. **Default boards ship separately.** They are config, not hooks or monitor
    actions.
15. **Hooks can't veto.** Review gates and session restrictions stay with the
    orchestrator.
16. **The contract is the same for (a) and (b),** so the implementation can
    change without changing hooks.
17. **Under (a), the reject reason is read from the log row `RejectIssue`
    writes in the same transaction.** It needs no new column and can't be
    missing from a committed reject.
18. **Under (a), pulled events the pull skips, and history before a snapshot
    bootstrap, fire no hooks.** td never applied or recorded them.
19. **Under (a), redaction keeps payload keys it doesn't rewrite.** Otherwise
    a pulled change to a redacted entity loses its meaning.
20. **Under (a), the additive keys keep `schema_version: 1`.** Older clients
    already ignore unknown keys.
21. **Under (a), an inferred action carries `inferred: true`.** A consumer
    can tell a guess from what the writer recorded.

## Constraints

- One SQLite database per project, `.todos/issues.db`, with
  `journal_mode = TRUNCATE` and `withWriteLock`.
- Commands come only from `~/.config/td/commands.json` and run without a
  shell.
- Existing key bindings, `W` included, stay unless the user overrides them.
- `pkg/monitor` keeps its exported API for Sidecar.

## Points to settle

- **(a) or (b).** This spec recommends (b) (see Recommendation); the
  maintainer chooses.
- **A stricter backfill guard under (a).** `BackfillOrphanEntities` and
  `BackfillStaleIssues` (`internal/sync/backfill.go`) run only before a
  client's first pull, because after it an entity with no `action_log` row
  may have come from the server. Once (a) records pulled changes, an entity
  with no row was written locally without one, so the guard could become
  stricter. That needs review against the sync harness
  (`test/syncharness/`).
- **Whether the CLI runs hooks in the background,** as the monitor and
  `td serve` do, instead of before it exits.
- **Where default boards are configured** (#223 point 5, a separate PR):
  `~/.config/td/commands.json`, `config.json` or a sibling file.
- **Flag names:** `lifecycle_hooks` for (a) and `event_store_lifecycle` for
  (b).
