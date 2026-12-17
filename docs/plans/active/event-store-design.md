# Design Spec: Event Store

Status: proposed (design only, nothing implemented)
Created: 2026-12-17
Base: upstream `main` at `9570ff4` (v0.71.1); every code reference below is to that revision
Related:
- [`CONTEXT.md`](../../../CONTEXT.md): glossary. Terms in this spec follow it and Redux.
- [ADR: the event store is the authority for td's state](event-store-authority-adr.md)
- [ADR: the sync server is the authority; clients resolve conflicts](sync-authority-adr.md)
- [`docs/plans/implemented/redaction.md`](../implemented/redaction.md)
- [`docs/plans/implemented/live-task-updates.md`](../implemented/live-task-updates.md):
  the prior design for server-sent events (SSE) and monitor refresh, which
  subscriptions replace

## Problem

td stores its state in tables (`issues`, `issue_dependencies`, `issue_reviews`,
…) and records each change beside them in the legacy action log
(`action_log`, `internal/db/schema.go`). Most write paths update a table, then
insert a row holding a full snapshot of the entity before and after
(`previous_data`, `new_data`; one is empty for creates and deletes). The
tables are the authority; the legacy action log is a side record
that sync, undo, history and change detection all read.

That record holds end states, not what happened. Sync collapses the little
meaning it has, so a receiving client or the sync server can't tell an approval
from an edit and must recover intent by diffing snapshots. Writes reach the
legacy action log through dozens of hand-written statements, some outside a
transaction, so a table can change without a record and never sync. The same
transition is written three times, once per surface, and the copies disagree.
Each consumer that needs to know what changed has built its own mechanism, and
none of them carries the change itself.

The gaps below are each a defect today. The design that follows removes them by
making the event store the authority and the tables materialized views of it.

### 1. The legacy action log records end state, not intent

- `models.ActionType` (`internal/models/models.go`) has 31 action types, but
  each row's payload is a whole-entity snapshot (`marshalIssue` in
  `internal/db/issues_logged.go`). A label added with `td update --add-label`
  is applied as a `models.LabelChange` delta in `MutateIssueLogged`
  (`internal/db/issues_mutation.go`) and then logged as `ActionUpdate` with the
  full label list: the delta is gone.
- Nothing records why a change happened. `cascadeUpParentStatusLocked` and
  `cascadeUnblockDependentsLocked` (`internal/db/issue_relations.go`) log the
  parent's close as `ActionClose` and the dependent's unblock as
  `ActionUnblock` under the approver's session. The only trace of why is a
  free-text progress log on each affected issue: "Auto-cascaded to closed (all
  children complete)" on the parent and "Auto-unblocked (dependency <id>
  closed)" on the dependent. Neither names the approval.
- The actor is a session ID. The `sessions` table that ties it to a branch and
  agent is not in `syncableTables` (`internal/sync/backfill.go`), so on any
  other machine the ID names nobody.
- Meaning has to be recomputed from snapshots. `reviewInvalidatingDiff`
  (`internal/db/issues_logged.go`) compares field by field to decide whether a
  write invalidates an approval. Dependency, file-link and work-session tag
  writes call `supersedeApprovalIfLinked` after their write commits, outside
  it.

### 2. Meaning is lost over sync

- `GetPendingEvents` (`internal/sync/client.go`) maps every action type through
  `NormalizeActionType` (`internal/events/taxonomy.go`), which reduces them to
  `create`, `update`, `delete`, `soft_delete`, `restore` and `redact`. Approve,
  reject, start, review, block, close and reopen all leave the client as
  `update`.
- The same function stamps every pushed row with the session running the sync,
  not the session that made the change. `internal/api/action_log_promotion.go`
  works around this for td-watch with `GetPendingEventsPreserveSession`. Every
  other push does not: `td sync` (`cmd/sync.go`), autosync and the monitor
  (`pkg/tdsync/tdsync.go`), and `td serve` auto-sync (`serveAutoSyncPush`,
  `internal/serve/sse.go`).
- A pulled update is applied by diffing its two snapshots: `diffJSON` and
  `applyPartialUpdateEvent` (`internal/sync/events.go`) write each changed
  column. `labels` is one column holding the whole set, so two clients adding
  different labels to the same issue converge on whichever push the server
  ordered last. The other client's label is lost, and nothing records it.
- The sync server can't validate a push against its own state. `handleSyncPush`
  (`internal/api/sync.go`) checks entity types (`isValidEntityType`) and
  replays accepted rows through the same `ApplyRemoteEvents` as a client
  (`applyAcceptedEventsToProjectDB`, `internal/api/sync_apply.go`). An approval
  of an issue another client has already reopened arrives as a status update and
  is applied.
- Overwrites are recorded after the loss, and only some of them. When a pulled
  event replaces a whole row, `ApplyRemoteEvents` (`internal/sync/client.go`)
  checks with `localModifiedSinceSync`, which guesses from timestamps, whether
  the row was edited locally. If so, it copies the overwritten data into
  `sync_conflicts` (`storeConflicts` in `cmd/sync.go` and
  `pkg/tdsync/tdsync.go`). A pulled update applied as a partial column diff
  records no conflict at all. The user sees recorded ones with `td sync
  conflicts` (`cmd/sync_conflicts.go`), but the local change is already gone
  from the tables, and nothing offers to restore it.
- Pulled changes write no legacy action log row, so on the receiving client
  they are invisible to undo and `GetChangeToken`. `td history` shows a pulled
  status or field change on an issue nowhere; pulled logs, handoffs and
  comments still appear because it reads those tables directly.
- `issue_session_history` is not in `syncableTables`
  (`internal/sync/backfill.go`). The involvement record review policy reads
  (`WasSessionInvolved`, `WasSessionImplementationInvolved` in
  `internal/db/issue_relations.go`) exists only on the machine that wrote it.

### 3. Snapshots have edge cases

- Undo restores a whole snapshot. `undoIssueAction` (`cmd/undo.go`) writes the
  action's `previous_data` back with `UpdateIssueLoggedUnconditional`
  (`internal/db/issues_logged.go`), or `UndoReviewAwareIssueActionLogged` for
  review actions; both skip the staleness guard on purpose.
  Every field anyone changed since, including changes pulled from another
  client, is reverted. The restore is logged as `ActionUpdate`, so the undo
  itself syncs as an ordinary edit.
- Undo picks the wrong row after a cascade. `GetLastAction`
  (`internal/db/activity.go`) takes the session's latest row, and cascades log
  under the approver's session after the approval. `td undo` after an approval
  that cascaded undoes the last cascaded write (the parent epic's close, or a
  dependent's unblock if one followed it) and leaves the approval in place.
- A snapshot with no change becomes a full overwrite. When `diffJSON` finds no
  difference, `applyPartialUpdateEvent` falls back to `upsertEntityIfExists`,
  writing every column from the snapshot; it does the same when the partial
  update fails or parsing either snapshot fails.
- `new_data` has two shapes for issues: a bare issue, or a
  `models.ReviewUndoPayload` wrapping it under `issue`. Readers unwrap it
  (`unwrapIssuePayload`, `internal/sync/events.go`) or try both (`cmd/undo.go`).
- Rows missing from the legacy action log are guessed back.
  `BackfillOrphanEntities` (`internal/sync/backfill.go`) synthesizes `create`
  rows for entities with no record. `BackfillStaleIssues` synthesizes a
  `create` row for any issue whose history looks out of date, judged from
  timestamps and from `anyEventSetsStatus`, which pre-filters stored JSON with
  `LIKE '%"status":"…"%'`. Both run only while
  `last_pulled_server_seq` is 0; after a client's first pull, an entity written
  without a record exists on that client and nowhere else.

### 4. Writes are unlogged or not atomic

- Many logged writes run as two autocommit statements on `db.conn`, a table
  write then the legacy action log insert, under td's cross-process write lock
  (`withWriteLock`, a file lock on `.todos/db.lock`) but in no transaction. If
  the second fails, the table has changed with no record,
  and the change never syncs. Examples: `updateIssueAndLog` (used by both
  cascades), `AddDependencyLogged`, `RemoveDependencyLogged`, `LinkFileLogged`
  and `UnlinkFileLogged` (`internal/db/relations_logged.go`), `CreateBoardLogged`, `UpdateBoardLogged` and `RemoveIssuePositionLogged`
  (`internal/db/boards_logged.go`), and `CreateWorkSession` and
  `UpdateWorkSession` (`internal/db/work_sessions.go`).
- A transition is several writes, each committed on its own. The CLI approve
  path in `approveCmd` (`cmd/review.go`) commits the approval and issue update
  (`CreateIssueReviewAndUpdateIssueLogged`), then `RecordSessionAction`, then
  `AddLog`, then `CascadeUpParentStatus`, then `CascadeUnblockDependents`. A
  crash between them leaves an approved issue with no involvement record or an
  epic whose children are all closed but which is still open.
- Cascade failures are swallowed. `CascadeUpParentStatus` and
  `CascadeUnblockDependents` return a count and the IDs they changed, never an
  error; a failed write inside is skipped (`continue` or an early return) and
  the caller reports success.
- Unlogged variants remain exported and callable from anywhere: `AddDependency`
  and `RemoveDependency` (`internal/db/issue_relations.go`) write without a
  record. Their comment says they exist for the sync receiver, but nothing
  outside tests calls them now. `RecordSessionAction` writes
  `issue_session_history` without one.
- `td undo` restores the entity, then marks the original row undone with
  `MarkActionUndone` in a separate statement (`cmd/undo.go`), except on the
  review-aware path, which does both in one transaction.

### 5. Write logic is scattered

- 37 statements in 12 files under `internal/db/` and `internal/sync/`
  insert into `action_log` by hand (`grep -rn "INSERT INTO action_log"`). Each
  chooses its own entity type spelling, which is why `syncableTables` lists
  aliases such as `issue`/`issues` and `dependency`/`issue_dependencies`.
- 33 functions in `internal/db/` carry `Logged` in their name
  (`UpdateIssueLogged`, `MutateIssueLogged`, `AddDependencyLogged`, …). Outside
  `internal/db` and tests they are called from 95 places: 50 in `cmd`, 16 in
  `internal/serve` and 29 in `pkg`. Each call site picks which variant to use,
  and so which guard and which record it gets.
- The same transitions are written once per surface: `cmd/review.go`
  (`approveCmd`, `closeCmd`, `rejectCmd`), `internal/serve/handlers_transitions.go`
  (`HandleApprove`, `handledCloseAfterReview`, `HandleClose`) and
  `pkg/monitor/actions.go` (`executeApproveCloseAttributed`,
  `executeCloseWithReason`). They share the eligibility decision in
  `internal/reviewpolicy` but not the writes that follow, and the copies
  disagree. Approving an epic in the monitor closes every open, in-progress
  and in-review descendant with an `approved_by_parent_cascade` review
  (`reviewpolicy.DecisionApprovedByParentCascade`); `td approve` and the
  `td serve` approve route close only the epic.
- Invariants are kept by convention. `insertLogRowWithSyncEvent`
  (`internal/db/issues_logged.go`) records in its comment that the pairing of a
  `logs` row with its legacy action log row "has now been fixed twice at two
  different producers"; the helper exists to stop a third.

### 6. Notification is fragmented

Each consumer that needs to know about changes has its own mechanism. None of
them says what happened; most say only that something did.

| Mechanism | Where | What it carries | Gaps |
|---|---|---|---|
| `GetChangeToken` | `internal/db/stats.go`; polled every 2s by the `td serve` SSE hub (`internal/serve/sse.go`), returned by read handlers (`internal/serve/handlers_read.go`) | `MAX(rowid)` of `action_log` | Misses every write with no legacy action log row, including every pulled change; sends `refresh` with no detail |
| `ChangeToken` | `internal/db/change_token.go`; `captureSourceFingerprint` in `pkg/monitor/refresh_fingerprint.go` | SQLite `data_version`, `total_changes()`, database file size and mtime | Says only that the file changed; the monitor reloads everything |
| Hosted SSE hub | `SSEHub` in `internal/api/sse_hub.go`; `wrapIssueUpsert` and `broadcastProjectRefresh` in `internal/api/broadcast.go` | `issue.upserted` or `issue.deleted` with one issue ID, or `refresh` | Only the issue in the request path; issues changed by a cascade are not named; create sends no ID; slow subscribers get `refresh` or nothing; not durable |
| `sync_history` | `internal/db/sync_history.go`; `td sync tail` (`cmd/sync_tail.go`) polls it every second | Direction, normalized action type, entity, server sequence | Collapsed action types; pruned to the newest 500 rows only after an autosync or monitor push (`PruneSyncHistory`, called from `pkg/tdsync/tdsync.go`), never by `td sync` |
| `agent_errors.jsonl` | `LogAgentError` in `internal/db/agent_errors.go`, written from `cmd/root.go`; read by `td errors` (`cmd/errors.go`) | Failed command arguments and error text | A separate file outside the database; it holds failed CLI commands only, and skips the refused approvals, rejections and closes that exit through `errSilentExit`. Nothing records refusals from `td serve` or the monitor |
| `sync_conflicts` | `storeConflicts` in `cmd/sync.go` and `pkg/tdsync/tdsync.go`; `td sync conflicts` (`cmd/sync_conflicts.go`) | Overwritten local and remote row snapshots | Written after the local change is lost; no resolution |

A hook, an integration or another td surface that wants to react to "issue
approved" has no durable, ordered source that says so. It must poll one of
these, reload state, and diff it against what it saw last.

## Outcome

The event store is the authority for td's state
([ADR](event-store-authority-adr.md)). Every change td makes is an action
appended to it, and nothing else is written directly.

- The tables td reads today (`issues`, `issue_dependencies`, `issue_reviews`,
  `logs`, `boards`, `issue_session_history`, …) become materialized views
  computed from the event store by reducers. They keep their names and
  schemas, so td's read paths, the monitor, Sidecar through `pkg/`, and anyone
  reading `issues.db` with `sqlite3` keep working.
- Each action says what happened (`issues/approved`, not a status update), who
  it happened for (its actor), and which action caused it, if any. That meaning
  survives sync unchanged.
- A transition is written once, as a thunk, and every surface runs the same
  thunk.
- An action and the materialized view writes it causes commit in one SQLite
  transaction, or neither does.
- Consumers that need to know what happened read actions from a subscription
  instead of polling a change token and diffing.
- The legacy action log retires. Nothing reads or writes `action_log` once
  migration is complete; the other tables it leaves behind are covered under
  Migration.

## Design

### Model

```
request ──> thunk ──reads──> typed views (over materialized views)
              │
              └─dispatch──> middleware ──> event store ──> reducers ──> materialized views
                                               │            (one SQLite transaction)
                                               │
                                               └── after commit ──> subscriptions
```

A request (a CLI invocation, a `td serve` route, a monitor key, a pushed action
on the sync server) runs a thunk. The thunk checks the request against current
state through typed views and dispatches the actions that result. Each
dispatch runs through middleware, appends the action to the event store and
applies it with reducers, all inside one SQLite transaction per thunk run.
Subscriptions receive the actions after that transaction commits.

### Actions

An action records something that happened. It is named
`<entity kind>/<past-tense verb>`, where the entity kind names what the
action is about: `issues/created`, `issues/approved`, `issues/reopened`,
`issues/labelAdded`, `dependencies/added`, `boards/issueMoved`. There are no
setter actions such as `issues/statusSet`: an action names the transition,
and the reducer decides which fields it touches.

Every action carries:

| Field | Meaning |
|---|---|
| `id` | Action ID, unique across machines, assigned at dispatch |
| `type` | `issues/approved` |
| `type_version` | Version of this action type's payload, starting at 1 |
| `payload` | The facts of the action, as a delta: `issues/labelAdded` holds the one label, not the full set |
| `actor` | The person or agent the action was dispatched for, stored in the action itself so it names the same actor on every machine |
| `device_id` | The machine that dispatched the action. It sits beside `actor`: `actor` says who, `device_id` says where |
| `caused_by` | The ID of the action that led td to dispatch this one, or empty for an action dispatched directly from a request |
| `request_id` | The thunk run that dispatched it |
| `preconditions` | The field values the thunk relied on, read through typed views |
| `dispatched_at` | Client time of dispatch |

The actor replaces today's bare session ID, which names nobody once the action
leaves the machine (Problem §1). The cause replaces the free-text "Auto-cascaded"
progress log as the link between an approval and the parent close it led to.
Ordering, hashing and sync fields are described under Sync.

An action carries no `origin`. Whether an action was dispatched on this
client (`local`) or arrived through sync (`pulled`) is a delivery field. Each
client derives it from whether the action is in its local part (see Sync)
and adds it when it delivers the action to a subscription, such as a hook.

#### Action IDs

An action ID is a ULID (Universally Unique Lexicographically Sortable
Identifier): it sorts by creation time and is generated offline,
with no coordination, so it is unique across every machine. Today's legacy
action log IDs are `al-` and 8 hex characters (`generateActionID`,
`internal/db/ids.go`), unique only within one database. Sync relies on the
action ID being unique everywhere: it is how the server recognizes a retried
push (see Sync), and how `caused_by` names an action on any machine.

#### One intent, one action

One user intent is one action. A `td update` that changes the title and the
priority dispatches one `issues/edited` action, and its payload carries only
the fields that changed. Fields it doesn't change are not in the payload and
are never written. Preconditions and merge rules apply per field, as set out
under Conflicts.

#### Local-only fields

Some fields describe one machine and must never sync. Today the only ones are
a work session's `worktree_id`, `worktree_root` and `repo_root`
(`syncLocalOnlyFields`, `internal/sync/local_only.go`). They sit in the
`work_sessions` row beside the fields that do sync, so any snapshot of the row
can carry them. Sync strips them on every path instead:
`scrubLocalOnlySyncPayload` runs on push (`GetPendingEvents` and
`GetPendingEventsPreserveSession`, `internal/sync/client.go`), on pull
(`ApplyRemoteEvents`, `internal/sync/client.go`, and
`applyEventWithPrevious`, `internal/sync/events.go`), on the sync server when
it stores and serves events (`InsertServerEventsAttached` and
`GetEventsSince`, `internal/sync/engine.go`),
and on the conflict copies `ApplyRemoteEvents` records, and backfill strips
them from synthesized rows (`scrubLocalOnlySyncFields` in `backfillTable`,
`internal/sync/backfill.go`).

In the event store, an action that is pushed never carries machine-local data.
How work sessions keep these three fields locally is left to the
work-sessions slice of migration step 2, under the same rule as every other
slice: the existing `work_sessions` table and its columns don't change. Until
that slice lands, work sessions stay on the legacy path and
`scrubLocalOnlySyncPayload` keeps stripping the fields as it does today.

#### Delete and restore

Deleting and restoring are actions like any other. `td delete` is a soft
delete today: `DeleteIssueLogged` (`internal/db/issues_logged.go`) sets
`deleted_at` and keeps the row, and `td restore` clears it
(`RestoreIssueLogged`). They become `issues/deleted` and `issues/restored`,
whose reducers set and clear `deleted_at` in the `issues` view.

td has no hard delete for issues. Some other entities are removed outright
today: the legacy types `remove_dependency`, `unlink_file`, `board_delete`,
`work_session_untag` and `review_delete` normalize to `delete`
(`NormalizeActionType`, `internal/events/taxonomy.go`), which `deleteEntity`
(`internal/sync/events.go`) applies by deleting the row. Each of these becomes
a tombstone action, such as `dependencies/removed`. The action stays in the
event store, and its reducer removes the row from the materialized views.

### Thunks and typed views

A thunk is the one place a transition's logic lives. It is a Go function named
`<entity kind>/<imperative verb>` (`issues/approve`), taking a typed
request and a set of typed views, and returning the actions to dispatch or a
reason it refused.

Typed views are generated from the materialized view schemas. They give a
thunk read-only, typed access to current state (`views.Issues.Get(id)`,
`views.Issues.Children(id)`), and they record every field the thunk reads.
Those reads become the preconditions of the actions the thunk dispatches: a
thunk that read `td-a.status = in_review` before approving dispatches
`issues/approved` with that precondition. Nobody writes preconditions by hand,
so they can't drift from what the thunk actually checked. A thunk has no other
way to read state, and no way to write it except by returning actions.

The review policy in `internal/reviewpolicy` stays as it is. Thunks call
`EvaluateReviewerEligibility` and `EvaluateCloseEligibility` with inputs read
through typed views, as the three surfaces do today, and then share the
writes that follow, which they do not today (Problem §5).

### Thunk runs

A thunk run is one execution of a thunk, identified by its request ID. It
ends with exactly one result action:

- `issues/approve/fulfilled` after the thunk's actions are dispatched;
- `issues/approve/rejected` with the reason when the thunk refused, a
  precondition failed or a reducer returned an error. A rejected thunk run
  dispatches nothing else, and the SQLite transaction holding any actions it
  had dispatched is rolled back before the rejected action is appended.

The result action makes every request visible in the event store, including
refusals that today reach only `agent_errors.jsonl` (Problem §6). It also
gives undo and subscriptions a unit to work with: a thunk run and all the
actions it dispatched, cascades included.

#### Commands with several IDs

A command that names several issues, such as `td approve a b c`, runs one
thunk run per ID, in the order given. Each run ends with its own fulfilled or
rejected action, commits on its own, and is undone on its own. The CLI reports
each run's result. Exit codes stay as they are today.

This keeps today's per-item commits. `approveCmd` (`cmd/review.go`) loops over
the named IDs and commits each approval separately
(`CreateIssueReviewAndUpdateIssueLogged`), so an approval already committed
stays when a later one is refused. Today `td approve` exits non-zero only
when none of the named issues was approved and at least one was refused
(`errApproveAllSkipped`, `cmd/review.go`). Idempotent no-ops don't count, and
`--all` is exempt. `td reject` and `td close` follow the same rule
(`errRejectAllFailed`, `errCloseAllFailed`). The migration keeps
that, so scripts and agents that rely on it see no change. In `td approve`, a
failed approval write also returns from the loop and leaves the remaining IDs
unattempted, and that stays too.

A flag that makes a multi-ID command exit non-zero when any ID fails would
help scripts and agents, but it changes the CLI's contract rather than its
internals, so it belongs in its own proposal and works on today's code.

### Dispatch, reducers and middleware

Dispatch takes an action, runs it through middleware, appends it to the event
store and applies it with reducers. A thunk run dispatches all of its actions
inside one SQLite transaction, opened under the existing `withWriteLock`
(`internal/db/db.go`), so either every action and every materialized view
write in the run commits, or none does. This removes the two-statement writes
and the multi-step transitions in Problem §4.

Reducers are pure: given the current rows an action touches and the action,
they return the new rows. They do no I/O of their own; dispatch writes their
output to the materialized views. The same reducers run on every client and
on the sync server, and a materialized view can be rebuilt by replaying the
event store through them.

`MutateIssueLogged` (`internal/db/issues_mutation.go`) already has this shape.
It loads the current issue inside the transaction and applies a mutate
function to it, then applies a label delta and commits the edit, its comment
and their records together. Its comment requires that "mutate must be
state-free and must not call database methods". A reducer is that function,
made the only way to change a materialized view.

Reducers apply facts and hold no business rules. Business rules live in
thunks: when a parent cascades to closed, whether a review is eligible, which
dependents unblock. Changing a rule changes the actions thunks dispatch from
then on, and never what replay produces from actions already stored. That is
the test for where new logic goes: if it decides what should happen, it
belongs in a thunk; if it only records what an action says happened, it
belongs in a reducer.

#### Follow-up actions

Today several changes happen as side effects of a write:

- the parent close and dependent unblocks of `CascadeUpParentStatus` and
  `CascadeUnblockDependents` (`internal/db/issue_relations.go`);
- claim release: `releaseClaimOnOpen` (`internal/db/claim_release_on_open.go`)
  clears `implementer_session` on any logged issue write that lands on
  `open`, inside the shared write paths `updateIssueAndLogFromPreviousStore`
  and `updateIssueAndLogFromPreviousWithReviewMetaStore`
  (`internal/db/issues_logged.go`);
- review invalidation: `reviewInvalidatingDiff`
  (`internal/db/issues_logged.go`) decides whether an issue write supersedes
  an approval, and dependency, file-link and work-session tag writes call
  `supersedeApprovalIfLinked` (`internal/db/reviews.go`) after they commit.

Each becomes a follow-up action that the thunk dispatches in the same thunk
run, with `caused_by` naming the action it follows from: a reopen that
releases a claim dispatches the release as its own action, caused by the
reopen, and a dependency added to an approved issue dispatches the
superseded approval, caused by the dependency. A follow-up is then visible to
subscriptions, undone with its cause, and held with it in a conflict, like a
cascade.

Middleware runs around every dispatch, inside the same SQLite transaction. It
holds the concerns that today are repeated at each write site:

- stamping `id`, `actor`, `device_id`, `request_id` and `dispatched_at`;
  `caused_by` is set by the thunk that dispatches a follow-up action, and
  middleware checks that it names an action already in the event store or
  earlier in the same thunk run;
- checking the payload against its action type's schema;
- checking preconditions against current state, so an action whose thunk read
  stale state is rejected instead of applied;
- the hash chain and redaction digests, described under Sync and Redaction.

Middleware can refuse an action, which rejects the thunk run. It can't
dispatch actions of its own: anything that follows from an action is
dispatched by a thunk, with a cause.

Preconditions replace today's snapshot staleness guard. `UpdateIssueLogged`
(`internal/db/issues_logged.go`) rejects a write with `StaleIssueUpdateError`
when the caller's loaded `updated_at` no longer matches the stored row, and
`RejectIssue` (`internal/db/reject.go`) does the same. The guard is needed
because the write stores a whole row, so a stale row would silently revert
whatever changed in between. It compares one timestamp, so any intervening
write to the issue refuses the update, even one to a field the caller never
read. An action carries only the fields it changes, and its preconditions
name only the fields its thunk read, so it fails only when one of those moved.
The guard, and the `UpdateIssueLoggedUnconditional` variant that undo uses to
skip it, are removed at cut-over.

### One set of thunks for every surface

The CLI, `td serve`, the monitor and the sync server call the same thunks.
`approveCmd` (`cmd/review.go`), `HandleApprove`
(`internal/serve/handlers_transitions.go`) and `executeApproveCloseAttributed`
(`pkg/monitor/actions.go`) each become a call to `issues/approve` plus their
own presentation. The disagreement in Problem §5, where only the monitor
closes an approved epic's descendants, has to be settled once, in the thunk,
and then holds everywhere.

The sync server runs the same thunks' checks when it accepts a push: it
evaluates each pushed action's preconditions against its own state with the
same middleware and applies it with the same reducers. How a push is
validated as a whole is described under Sync.

### Storage

The event store is a table in `.todos/issues.db`, beside the materialized
views it computes. Keeping both in one database is what lets an action and
its view writes share a SQLite transaction, and it keeps td a single file per
project.

The database keeps `journal_mode = TRUNCATE` (`internal/db/conn.go`). The
event store adds no new connection pattern: writes still go through
`withWriteLock` in short-lived CLI processes and the long-lived embedded
monitor, which is the pattern the TRUNCATE decision was made for. Nothing in
this design needs write-ahead logging (WAL).

The sync server already keeps a separate database per project
(`{dataDir}/{projectID}/events.db`, `internal/api/dbpool.go`); its event store
lives there.

#### Rebuilds and checkpoints

`td rebuild` is the single rebuild path. Every rebuild goes through it:
recovery, `td doctor`'s replay check (see Migration, step 3) and the rebuilds
an upgrade needs (see Versioning). A new `checkpoints` table holds the
materialized views' state at a position in the event store. By default
`td rebuild` starts from the latest local checkpoint and replays only the
actions after it. Its `--from-genesis` option ignores checkpoints and
replays every action from the genesis action through the same path.
`td doctor` uses `--from-genesis`, so a checkpoint can never hide a reducer
bug.

Checkpoints are derived from the event store, local to one machine and
disposable: they are never synced, and deleting them costs only rebuild
time. With retention off (see Compaction), the event store grows without
bound, but rebuild cost is bounded by how recent the latest checkpoint is,
not by the distance from the genesis action.

### State at a past point

Because the materialized views are computed from actions, replaying the
event store up to a position gives td's state at that point. Any position
back to the oldest genesis action can be shown, so compaction sets the limit:
history before a genesis action is gone. A value redacted since shows its
redaction marker, as it does everywhere else.

### Undo

Undo dispatches inverse actions instead of restoring snapshots. `td undo`
finds the actor's latest fulfilled thunk run dispatched on this client that
has not been undone and runs the `runs/undo` thunk on it. The thunk
dispatches, in reverse order, one inverse action for each action the run
dispatched: `issues/approvalUndone` for `issues/approved`, `issues/reopened`
for a cascaded `issues/closed`, `issues/labelRemoved` for `issues/labelAdded`.
Each inverse action's cause is the action it reverses. Runs pulled from
another machine, and runs held in a conflict, are never picked. Like any thunk
run, the undo ends with `runs/undo/fulfilled` or `runs/undo/rejected`.

Each inverse action's preconditions are the values the original action set.
If anyone has changed one of those fields since, locally or through sync, the
precondition fails instead of reverting that change. At dispatch, the undo is
rejected with the field that moved. If the change arrives by a pull before
the undo is pushed, the undo becomes a conflict during rebase, like any other
local action. Fields the original action did not touch are never written.

This fixes the three undo defects in Problem §3. Undo reverts only what the
undone actions changed. Undo works on the whole thunk run, so undoing an
approval also reopens the epic it closed, instead of reopening the epic and
leaving the approval. And undo syncs as the inverse actions it dispatched,
which say what happened, instead of as an ordinary edit.

### Subscriptions

A subscription is a named consumer of the event store with a durable
position: the position of the last action it has processed, stored in
`issues.db`. The stored row is the subscription's cursor; this spec says
"cursor" only for that row and "position" everywhere else.

- Delivery is at least once. A subscription receives actions in event store
  order after they commit, and saves its position only after it has handled
  them, so a crash replays from the last saved position. Consumers use the
  action ID to ignore repeats.
- A subscription that fails on an action retries it. After repeated
  failures it pauses at that action and records the error. It never skips
  the action, and there is no dead-letter queue: it resumes from the same
  action once the cause is fixed. A paused subscription does not hold up
  dispatch or any other subscription.
- A new subscription can start from the beginning of the event store or from
  its current end.

td's own consumers become subscriptions: the `td serve` SSE hub, the monitor's
refresh, the sync client's push, the hosted SSE hub, and hooks. Each receives
the actions themselves, so it can say which issues changed and how, instead of
sending `refresh` and leaving the client to reload (Problem §6).

The sync client's push is a subscription that runs in whichever process
dispatched: the CLI, `td serve` or the monitor. Today each surface starts a
push its own way. The CLI's post-run step (`PersistentPostRun` in
`cmd/root.go`) calls `runGatedSyncMutationHook` (`cmd/feature_gate.go`), which
runs `autoSyncAfterMutation` only for commands listed in `mutatingCommands`
(`cmd/autosync.go`). A `td serve` request never reaches that step, so
`td serve` keeps its own copy, `autoSyncDebounced`, called from `NotifyChange`
(`internal/serve/sse.go`), and the monitor runs its own background sync
(`pkg/monitor/sync_runtime.go`). As a subscription, push follows from the
commit itself, so every surface pushes the same way and no command can be
left off a list.

### One approval, end to end

Epic `td-e` has two children: `td-x`, closed, and `td-a`, in review. `td-b`
is blocked on `td-a`. A reviewer runs `td approve td-a`.

1. The CLI builds a request (`issues/approve`, `td-a`, reason, actor) with a
   new request ID, `r1`, and runs the `issues/approve` thunk.
2. The thunk reads `td-a` through typed views, checks that it is
   `in_review`, and calls `EvaluateReviewerEligibility`. It dispatches
   `issues/approved` for `td-a`, with preconditions `td-a.status = in_review`
   and the review fields policy relied on.
3. The thunk reads `td-a`'s parent and siblings. All of `td-e`'s children are
   now closed, so it dispatches `issues/closed` for `td-e`, caused by the
   approval, with preconditions on `td-e.status` and `td-x.status`.
4. The thunk reads `td-a`'s dependents. `td-b` is `blocked` and every other
   dependency it has is closed, so it dispatches `issues/unblocked` for
   `td-b`, caused by the approval.
5. Each dispatch runs through middleware, which stamps the actor and `r1` and
   checks the preconditions, and through reducers, which write `issues`,
   `issue_reviews`, `issue_session_history` and `logs`.
6. The thunk returns, and dispatch appends `issues/approve/fulfilled` for
   `r1`. The SQLite transaction commits: four actions and every view write,
   or none of them.
7. After commit, each subscription reads from its position. The sync client
   pushes the four actions. The `td serve` SSE hub tells browsers that `td-a`,
   `td-e` and `td-b` changed. The monitor refreshes those three rows. A hook
   on `issues/approved` and `issues/closed` fires for `td-a` and `td-e`, and
   can tell from `caused_by` that `td-e` closed because `td-a` was approved.

Had another client reopened `td-a` first and that reopen been pulled, step 2
would read `td-a.status = open`, the thunk's status check would refuse
before policy runs, and the run would append only `issues/approve/rejected`
with the reason. No subscription would see `issues/closed`.

### What gets more stable

| Area | Today | With the event store |
|---|---|---|
| What a record says | A whole-entity snapshot; intent recovered by diffing | A named past-tense action with a delta payload |
| Who did it | A session ID that names nobody off the machine | An actor stored in the action |
| Why it happened | A free-text progress log | `caused_by` on every cascaded action |
| Atomicity | Table write and record in separate statements; transitions in several commits | One SQLite transaction per thunk run |
| Where a transition lives | Once per surface, and the copies disagree | One thunk, called by every surface |
| Undo | Restores a snapshot over later changes; picks the wrong row after a cascade | Inverse actions with preconditions, over the whole thunk run |
| Refused requests | `agent_errors.jsonl` only | A rejected action in the event store |
| Notification | Change tokens, `refresh`, polling | Subscriptions that receive the actions, in order, at least once |
| Table contents | The authority; a write lost or applied wrongly can't be recomputed | Materialized views, rebuildable by replaying the event store |

### Why a hand-written core

The core is small: an append-only table, a dispatch function that runs
middleware and reducers inside a SQLite transaction, generated typed views,
and subscription cursors. td writes it rather than adopting an event-sourcing
library or a message broker because the constraints that shape it are td's
own:

- Actions and materialized views must commit in one SQLite transaction in
  `issues.db`, on `modernc.org/sqlite` with `journal_mode = TRUNCATE` and
  `withWriteLock`. A library that brings its own store, schema or connection
  handling would have to be bent around that, or would break the TRUNCATE
  decision.
- Preconditions recorded from typed view reads, the hash chain, redaction
  digests and client-side conflicts are specific to how td syncs. They would
  sit beside any library rather than in it.
- The same reducers and middleware run in the CLI, the embedded monitor and
  the sync server, with no extra service to deploy. td stays a single binary
  and a single file per project.

The vocabulary comes from Redux because it names these parts precisely; td
uses no Redux code.

Two Go libraries were evaluated and rejected for the reasons above: Watermill
(its SQL pub/sub) and hallgren/eventsourcing. Neither joins td's SQLite
transaction and `withWriteLock`, so actions and materialized views could not
commit together.

### Sync

The sync server is the authority, and conflicts exist only on clients
([ADR](sync-authority-adr.md)). The server orders every action, validates every
push against its own state, and never holds a conflict. A client always pulls
successfully. Any of its unpushed actions that no longer apply become
conflicts in its own event store, and they can't be pushed until the user
resolves them.

#### Two parts of a client's event store

A client's event store has two parts:

- The **confirmed part** is a copy of the server's event store: every action
  the server has accepted, in server order, each with its `server_seq` and
  hash.
- The **local part** follows it: actions dispatched on this client that the
  server has not accepted yet, plus the client's own `conflicts/recorded` and
  `conflicts/resolved` actions, which are never pushed. The actions a
  resolution dispatches are pushed like any other.

The materialized views on a client show the confirmed part with the local part
applied on top, minus any local action held in a conflict. Actions in the
local part carry no `server_seq` or hash until the server accepts them.

The fields described under Actions gain three that are assigned by the server
and copied to every client:

| Field | Meaning |
|---|---|
| `server_seq` | Position in the server's event store, assigned when a push is accepted |
| `hash` | Hash of this action and every action before it; the hash of the latest action is the head hash |
| `pushed_by` | The authenticated user whose push carried the action. It sits beside `actor` and never replaces it |

#### Hash chain and head hashes

Each confirmed action's hash is `SHA-256(previous hash ‖ canonical encoding of
the action)`. The canonical encoding covers every field except `hash` itself,
and replaces each redactable value with its redaction digest (see Redaction),
so redacting a value never changes a hash. The first action in an event store
is its genesis action (see Compaction).

The server computes the hash when it accepts an action. A client computes the
same hash for every action it pulls, starting from its own head hash, and
compares the result with the hash the server sent. Two stores with the same
head hash agree on their entire history, so a client and the server can
confirm they agree by comparing one value. `GET
/v1/projects/{id}/sync/status` (`handleSyncStatus`, `internal/api/sync.go`),
which today returns the event count, last `server_seq` and last event time,
gains the head hash.

Actions and pushes are not signed. The hash chain detects divergence and
tampering in transit, but not a malicious server; signatures are deferred to
a later proposal.

A mismatch is not a conflict. It means the client's confirmed part is not a
copy of the server's history, through corruption, a bug or tampering. The
client stops syncing, reports the first action that disagrees, and offers
discard and resync. It drops nothing on its own.

#### Push: validated as a whole

A push carries the client's head hash, which is the base it was built on, and
every thunk run in the local part that is not held in a conflict, in order,
as complete thunk runs. Runs held in a conflict, and runs rebased onto them,
stay local; unrelated runs push as usual.

The server handles one push per project at a time and checks it as a whole:

1. If the push's base is not the server's head hash, the server refuses it as
   `behind` without looking further. The client pulls, rebases its local part
   and pushes again.
2. Otherwise, in one SQLite transaction over the project's `events.db` and
   `project.db`, attached to one connection (as `td-sync admin redact` does
   today, `RedactServerHistory`, `internal/api/redact.go`), the server runs
   each action through the same middleware and reducers a client uses:
   schema and action version checks, precondition checks against the
   server's own materialized views in `project.db`, then the reducers.
3. If every action applies, the server assigns `server_seq` and hashes,
   commits, and returns them with the new head hash. If any action fails, the
   server rolls back the whole push and returns the first failing action and
   the reason. Nothing from that push is stored.

Today the server stores each pushed row on its own merit and rejects only
malformed ones and duplicates (`InsertServerEventsAttached`,
`internal/sync/engine.go`), then replays accepted rows into `project.db` in a
second step (`applyAcceptedEventsToProjectDB`, `internal/api/sync_apply.go`).
Whole-push validation replaces both steps, so a partly accepted push, and an
approval of an issue the server has seen reopened, can't happen.

Because a push's base must equal the server's head, the server never merges:
every action it validates was checked by the client against the same state.
A failure at step 2 therefore means the client and server disagree about what
an action means (a bug, or a version mismatch, covered under Versioning). A
push the server rejects is the third kind of conflict, beside a failed
precondition and a field overlap. The client records the failing action as a
conflict with the server's reason, so the local work is kept and shown, not
dropped.

Retries are safe. Action IDs are unique, so a push whose response was lost is
recognized on retry by its action IDs and answered with the `server_seq` and
hashes already assigned, as duplicates are today. Today the server matches a
duplicate on device, session and client action ID
(`UNIQUE(device_id, session_id, client_action_id)`, `internal/sync/engine.go`),
and the client action ID is the legacy action log's rowid
(`GetPendingEvents`, `internal/sync/client.go`). The action ID replaces all
three.

#### Pull: rebase the local part

A pull returns every confirmed action after the client's last `server_seq`.
The client verifies each hash, appends the actions to its confirmed part, and
then rebases its local part on top, as jj rebases descendants of a rewritten
commit:

1. It rolls the materialized views back to the confirmed part by rebuilding
   the rows the local part touched from the confirmed part alone.
2. It applies the pulled actions.
3. It reapplies each local thunk run in order. For each action it checks the
   action's preconditions against the new state, and whether a pulled action
   changed a field the local action also changes (field overlap). An action
   that passes both checks applies. One that fails either becomes a conflict,
   unless a merge rule below settles it.

A thunk run committed atomically, so it rebases atomically. When one action
in a run becomes a conflict, the rest of the run is held with it and not
applied: a cascaded close never lands without the approval that caused it,
and an approval never lands without its cascade. Later runs are rebased
against the state without the held run, so a run that depended on it
conflicts too, instead of applying on top of state that no longer exists.

Pulled changes go through the same reducers as local ones and are recorded as
the actions themselves, so undo, history and every subscription see them,
which they do not today (Problem §2).

### Conflicts

#### Merge rules

Merge rules decide which concurrent changes need the user and which don't.
They apply during rebase, on the client.

| Change | Rule |
|---|---|
| Sets: labels, dependencies, file links, board positions | Never a conflict. Set actions are deltas (`issues/labelAdded`), and preconditions on a set record membership of the one element the thunk read, not the whole set. Both sides' deltas apply in server order, and a concurrent add and remove of the same element keep it (the add wins): during rebase, a local remove is dropped as a no-op when a pulled action since its base added that element. Adding an element that is already present, or removing one that is absent, is a no-op. |
| Append-only entities: logs, comments, handoffs | Never a conflict. Each has its own ID. |
| Long text: description, acceptance criteria | A three-way line merge of the base value the local action carries, the server's value and the local value. A clean merge is resolved for the user (below). Overlapping hunks keep both sides, with the local and the server text one after the other, and are recorded as a `merged` resolution the user can edit. |
| Scalar fields: title, status, priority, type, parent, points, assignee | Concurrent changes to different values are a conflict. Changes to the same value merge as one. |
| Transitions: approve, reject, close, reopen, start | A failed precondition is a conflict. Two reviewers approving the same issue concurrently conflict on the second approval's `status = in_review` precondition. |
| An entity deleted on the server | Any local change to it is a conflict. |
| Redaction actions | Never a conflict (see Redaction). |

A long text merge is resolved for the user, without a prompt, because nothing
is lost: the merged value holds both sides, and where hunks overlap it holds
both versions of them in full. The user can edit the merged value afterwards
like any other field. td records it like any other resolution
(`conflicts/recorded`, then `conflicts/resolved` with `merged`), so it is
visible in `td sync conflicts --resolved` and to subscriptions.

This replaces `localModifiedSinceSync`'s timestamp guess, and the labels
column that clobbers concurrent adds (Problem §2).

`td serve` already fixes the labels clobber locally. Its issue update route
accepts `labels_add` and `labels_remove` (`IssueUpdateBody`,
`internal/serve/response.go`), and `HandleUpdateIssue`
(`internal/serve/handlers_write.go`) passes them to `MutateIssueLogged` as a
`models.LabelChange`, which applies the delta to the row read
inside the transaction, so two local writers don't overwrite each other's
labels. The fix ends at the machine: the legacy action log records the full
label list, and a pull still writes the whole column. The add-wins set rule,
with `issues/labelAdded` and `issues/labelRemoved`, replaces it across sync.

Merge rules and field overlap are checked per field, over the fields an
action carries. A `td update` that changed the title and the priority is one
`issues/edited` action with two fields. If a pulled action changed only the
priority, to a different value, the priority conflicts and the title does
not: the conflict record names the priority alone, and the title is never
treated as overlapping. The run is still held as a whole, as rebase holds any
run with a conflicted action, so the title change waits with it. Fields the
edit didn't change are not in its payload and can't overlap at all.

#### Recording a conflict

A conflict is recorded by a local-only action, `conflicts/recorded`, caused
by the conflicted action. Its `kind` field is `held`: a local action is held
for the user. (The hooks spec's legacy sync uses the same action name with
`kind` `overwritten`, for a local change a pull already overwrote; under the
event store that never happens.) It names the action, the entity, the
fields, and the reason: a failed precondition (with the value expected and
the value found), a field overlap (with the pulled action that changed the
field), or a push the sync server rejected (with the server's reason).

Its reducer writes two materialized views:

- The existing columns (`issues.status`, `issues.description`, …) show the
  server's value. Everything else on the client, from `td list` to Sidecar
  through `pkg/`, keeps reading the server's state and never sees a half-local
  row.
- A new `conflicts` table holds the local side: the conflicted action, the
  base value, the local value and the server value for each field, and the
  reason.

The conflicted action stays in the local part, unchanged. Nothing is deleted
by recording a conflict, and push skips conflicted actions and the runs that
depend on them.

#### Resolutions

A resolution is recorded by running a thunk, `conflicts/resolve`, with the
user's choice. It dispatches `conflicts/resolved` and whatever actions the
choice requires. The conflicted action itself is never pushed; it stays in the
local part, marked superseded by the resolution.

| Resolution | Dispatches |
|---|---|
| Keep mine | The local change again, as new actions with preconditions on the server's current values. For a transition, td reruns the original request through its thunk against current state, so the run may come out different (an approval without its cascade) or be rejected. |
| Take theirs | `conflicts/resolved`, plus one inverse action for each conflicted local action, each caused by the action it reverses, so the local part records that the change was withdrawn. The server's value stands. |
| Merged value | One action setting the value the user supplied, with preconditions on the server's current value. |

A redactable field never carries a precondition (see Redaction). A
resolution that sets one is checked by field overlap during rebase instead.

Resolving one conflict rebases the rest of the local part again, which can
clear held runs or raise new conflicts.

Discard and resync (`td sync discard`) is the escape hatch for a client that
can't or won't resolve: it drops every action in the local part and rebuilds
the materialized views from the server's event store. It lists what it will
drop and requires `--confirm`. It is the only way td drops local work in bulk,
and it never runs on its own, including after a hash mismatch.

Taken together, td never loses a user's history or state without their
consent. A conflicted action is held and shown until the user chooses, and
the choices that set it aside (take theirs, discard and resync) are explicit.

#### Surfacing

A conflict is shown wherever the user would otherwise act on stale state:

- Every CLI command prints a one-line warning to stderr while any conflict
  is open, naming the count and `td sync conflicts`.
- `td sync` and autosync print the number of new conflicts and the command to
  list them, and push reports how many local actions are held in conflicts.
- `td status` and `td sync status` show the open conflict count and the
  actions held.
- `td sync conflicts` (`cmd/sync_conflicts.go`, today reading
  `sync_conflicts`) lists conflicts from the `conflicts` table, showing each
  field's base, local and server values. `td sync resolve <conflict>
  --mine|--theirs|--value <v>` resolves one.
- `td show` shows a conflict section on an issue with an open conflict. The
  monitor shows a conflict indicator in its status bar, marks the row and
  shows both sides in the issue modal.
- `td serve` exposes the `conflicts` table, so the web UI can do the same.
- `conflicts/recorded` and `conflicts/resolved` reach subscriptions like any
  action, so a hook can notify someone when their change is held. A
  subscription that already saw a local action learns from these that it was
  held or superseded.

### Concurrent approve and reopen, end to end

Using the epic from the approval example: `td-e` has children `td-x`, closed,
and `td-a`, in review, and `td-b` is blocked on `td-a`. Clients A and B are
both at server head `h40`.

1. Offline, A runs `td approve td-a`. The thunk run `rA` dispatches
   `issues/approved` for `td-a` (precondition `td-a.status = in_review`),
   `issues/closed` for `td-e`, caused by the approval (preconditions
   `td-e.status = open`, `td-x.status = closed`), and `issues/unblocked` for
   `td-b`, caused by the approval, then appends `issues/approve/fulfilled`.
2. B runs `td reopen td-x` and pushes. The base is `h40`, the server's head,
   so the server validates `issues/reopened` for `td-x` against its own state,
   accepts it as `server_seq` 41 and returns head `h41`.
3. A pushes with base `h40`. The server refuses it as `behind`; nothing is
   stored.
4. A pulls `issues/reopened` (41), verifies `h41`, and rebases `rA`. The
   approval's precondition still holds. The cascaded close's precondition
   `td-x.status = closed` now fails, so A records `conflicts/recorded` on it,
   and the whole run `rA` is held. A's `td-a` shows `in_review`, `td-e`
   shows `open` and `td-b` shows `blocked`, the server's values; the
   `conflicts` table holds all four of A's actions.
5. A's `td sync` reports one conflict holding four actions. The reviewer runs
   `td sync resolve <conflict> --mine`. The resolution reruns
   `issues/approve` for `td-a` against current state: the approval is still
   eligible, but `td-x` is open, so the new run dispatches `issues/approved`
   and `issues/unblocked` and appends `issues/approve/fulfilled`, with no
   `issues/closed`. `rA` is marked superseded.
6. A pushes the resolution's run with base `h41`. The server validates the
   approval against `td-a.status = in_review` and accepts the run as 42 to
   44.

The epic stays open, which is right with `td-x` reopened. Today A's push
would land as `update`s, leaving `td-e` closed with `td-x` open, and no record
that either client saw the other's change.

### Redaction

Redaction keeps the two operations of
[`redaction.md`](../implemented/redaction.md), with the same commands, the
same authorization boundary and the same order: convergent redaction first, so
every client and the server converge, then history purge, so nothing can be
replayed. What changes is where the copies live. The legacy action log's
`previous_data` and `new_data` copies, the masks in `redaction_fields` that
stop a replayed create from restoring a value (`Enforce`,
`internal/redact/sqlite.go`), and the `redact` sync event become one
mechanism: redaction digests in the hash chain and a `redaction/applied`
action.

#### Redactable fields

An action type's schema marks a field `Redactable`. The list is the one
`td redact` supports today (`DefaultFields`, `internal/redact/sqlite.go`),
plus issue titles and acceptance criteria, which the event store adds:

| Entity kind | Redactable fields |
|---|---|
| `logs` | `message` |
| `comments` | `text` |
| `handoffs` | `done`, `remaining`, `decisions`, `uncertain` |
| `issues` | `title`, `description`, `acceptance` |

Adding a field to the list adds an action version, a minor version change.

A `Redactable` field obeys rules that keep replay valid once its value is
replaced:

- It holds free text, or a list of free text. No ID, status or other field a
  reducer branches on may be redactable.
- Reducers only copy it into a materialized view. No reducer reads its
  content, so replaying an action with the redaction marker in place of the
  value produces the same rows, with the marker.
- It never appears in a precondition, so no thunk can branch on it. The
  base of a three-way text merge on a redactable field (see Merge rules) is
  held in the local action's payload, as a redactable value, and redaction
  rewrites it with the marker like any other copy.
- A test over every action type's schema enforces these rules, so a schema
  that breaks them fails the build.

#### Redaction digests

At dispatch, middleware stores each redactable value with a random per-value
salt and its redaction digest, `SHA-256(salt ‖ value)`. The hash chain covers
the digest and not the value (see Sync).

Redacting a value removes the value and its salt together and leaves the
digest. The hash chain is unchanged, so no client or server sees a mismatch
and nothing needs to sync again. With the salt gone, the digest can't be used
to test guesses at the value, even a short password.

Values are stored and synced in plain text; td does not encrypt them.
Redaction removes a value; it does not hide one.

#### Convergent redaction

`td redact <entity-id> [--field <name>] --reason <text>` runs the
`redaction/apply` thunk, which dispatches one `redaction/applied` action per
entity, with the entity, the fields, the marker and the reason. Like today's
`redact` event, it never carries the original value, and the reason is
scrubbed (`RedactRequest`, `internal/db/redact.go`).

In the same SQLite transaction, applying the action:

1. writes the marker into the materialized view;
2. rewrites every earlier action in the event store, confirmed or local and
   including the genesis action, that holds a value for that field,
   replacing the value with the marker and dropping the salt;
3. rewrites the local side of any `conflicts` row for that field;
4. deletes every rebuild checkpoint (see Storage), since each holds the
   materialized views as they were, value included;
5. replays the entity's actions through the reducers, and checks that the
   result equals the materialized view, with the marker in the redacted
   fields, and that the head hash is unchanged. If either check fails, the
   transaction rolls back and `td redact` reports which, without the value.

The local audit record, sidecar file sweep, SQLite journal reset and `VACUUM`,
and the no-print rule of today's `td redact` stay as they are. The audit
record stays local and is never synced (`redaction.md`, Resolved decisions
§3).

The `redaction/applied` action is pushed and pulled like any other. A client
applying it runs the same five steps on its own store. It never conflicts: it
changes only redactable fields, its rebase step is the same rewrite, and a
conflict record holding the value would bring back what it removes. Because
pulls are in server order and the hash chain proves nothing is missing, a
client always holds the original action before the redaction that follows it.
A redaction therefore never arrives before the action it redacts, so the late
arrival case in [`redaction.md`](../implemented/redaction.md), where a client
pulled a redaction before the original create, can't occur. A client
bootstrapping from a genesis action receives the marker and never the value.

On the server, accepting the `redaction/applied` action rewrites the server's
materialized views, and from then on the server replaces the value with the
marker in every pull it serves. The stored payload in the server's event
store is left as it is, as today, because rewriting stored history on the
server is history purge, which needs host access.

#### History purge

`td-sync admin redact` keeps its place on the server host and its
`--confirm` rule. It rewrites the value and salt out of the server's event
store payloads, leaving the digest, rewrites the server's cached bootstrap
snapshot (today served by `handleSyncSnapshot`, `internal/api/sync.go`) and
any compacted history the server retains, writes its host-only audit record,
then resets the SQLite journal and vacuums. Because the digest stays, every
head hash is unchanged and no client is affected.

Exposure reporting gets more precise. The server's `sync_cursors` (today read
by `RedactionExposure`, `internal/serverdb/redact.go`) say which clients have
pulled past the action that introduced the value, and the
`redaction/applied` action's own `server_seq` says which have converged.

#### What redaction guarantees

Once a client has applied the `redaction/applied` action and the host has run
history purge, the value is not in any td-managed store on the server, or on
any client that has pulled past the `redaction/applied` action, and nothing td
can replay restores it: not undo, not a rebuild of the materialized views, not
a pull, not a resolution. Every head hash is unchanged. td never prints the
value at any point.

It does not reach copies outside td, such as backups and terminal
scrollback, and it is not remediation. A client that has not pulled since the
redaction still holds the value until its next pull. Rotate first, redact
second.

### Leaked token, end to end

An agent runs `td log td-a --allow-secrets "$(env)"` on client A, which
skips the ingress scrub. The text includes `GITHUB_TOKEN=ghp_…`.

1. `logs/added` (log `lg-1`) is dispatched. Middleware stores `message`
   with a salt and its digest `d1`. A pushes; the server accepts it as 50,
   with a hash covering `d1`, and returns head `h50`. Client B pulls 50.
2. On A, the user rotates the token, then runs `td redact lg-1 --reason
   "env dump"`. `redaction/applied` is dispatched. In one transaction it writes
   the marker into `logs.message`, rewrites the value and salt out of action
   50 in A's event store, keeping `d1`, replays `lg-1`, and confirms the row
   and `h50` are unchanged apart from the marker. Then the sidecar files are
   swept and the database vacuumed. A pushes; the server accepts the
   redaction as 51 and serves the marker from then on.
3. B pulls 51. Its hash for 50 still matches, since it covers `d1`. Applying
   the redaction rewrites B's copy of action 50 the same way.
4. On the host, an operator runs `td-sync admin redact --project … --entity
   lg-1 --reason "env dump" --confirm`. The value and salt leave the server's
   stored action 50, the cached bootstrap snapshot is rewritten, and the
   database is vacuumed. Head hashes on the server, A and B still match.

No client needs to sync again, and undo on any of them restores at most the marker.

### Compaction

Compaction replaces every action up to a point with a single genesis action
that holds the state at that point. It saves space, at the cost that history
before it can no longer be replayed. Only the sync server compacts; clients
reconcile.

#### Compacting on the server

`td-sync admin compact --project <id> --through <server_seq> --confirm` runs on
the server host, like history purge. It:

1. moves the point back, if needed, to the end of a complete thunk run, so no
   run is split;
2. builds the state at that point by replaying the server's event store up
   to it, with redaction markers in place of redacted values;
3. writes a genesis action holding that state, and the head hash of the
   history it replaces. The genesis action's own hash is the replaced head
   hash, so every action after it keeps its hash and every head hash is
   unchanged;
4. keeps the `server_seq` and hash of each replaced action, without payloads,
   so a client can later prove where its history meets the server's;
5. deletes the replaced actions, rebuilds the cached bootstrap snapshot from
   the genesis action, and vacuums.

A new client bootstraps from the genesis action and the actions after it,
which replaces today's separate snapshot (`handleSyncSnapshot`,
`internal/api/sync.go`).

#### Reconciliation

A client learns of a genesis action on its next pull. What it does depends on
how far it had synced.

- **A client at or past the genesis point** replays its own confirmed actions
  up to the point, and checks that the state matches the genesis action and
  its head hash there matches the replaced head hash. It then drops its
  confirmed actions up to the point, once every subscription's position is past
  it, and adopts the genesis action. Its local part is untouched.
- **A client behind the genesis point** (offline across the compaction)
  checks that its own head hash equals the hash the server kept for its last
  `server_seq`. That proves its history is a prefix of the history the
  genesis action replaced. It rebuilds its confirmed part from the genesis
  action and the actions after it, then rebases its local part exactly as on
  any pull, so its unpushed work is kept and checked against current state
  like any other.
- **Either check failing** is a hash mismatch: the client stops, reports it,
  and offers discard and resync. It drops nothing on its own.

A subscription behind the genesis point can't receive the actions it
replaced. It receives the genesis action instead and starts over from its
state: `td serve`'s SSE hub sends `refresh`, the hosted SSE hub sends the
genesis action (plus the legacy `refresh` during the compatibility window),
the monitor reloads, and a hook gets a single genesis delivery rather than the
actions it missed. Each reset is
reported: td prints which subscriptions were reset and to which genesis
action, and records it in the subscription's status. On a client at or past
the genesis point, a paused subscription holds back dropping the replaced
actions, which costs space, not correctness. Reconciliation never blocks
sync: pulls and pushes continue while replaced actions wait for slow
subscriptions.

Undo can't reach a thunk run before the genesis point.

#### Retention

Compaction never runs unless an operator runs it, or sets a retention
policy in the server's config, such as compacting actions older than a given
age while keeping a minimum number. The policy is off by default: by default
the server keeps every action, and clients keep everything they have pulled.

### Offline across compaction, end to end

Client C last synced at `server_seq` 120, head `h120`, and goes offline with
one local run: `issues/labelAdded` (`needs-design`) and an edit to `td-a`'s
description.

1. The server reaches 900. An operator compacts through 800. The genesis
   action holds the state at 800 and the replaced head hash `h800`, and is
   its own hash; actions 801 to 900 keep their hashes. The server keeps the
   `server_seq` and hash of 1 to 800.
2. C reconnects and pulls. The server returns the genesis action, actions 801
   to 900, and its kept hash for 120. C's head is `h120` and matches, so C's
   history is a prefix of the compacted history.
3. C rebuilds its confirmed part from the genesis action and 801 to 900, and
   verifies `h900`. Its subscriptions are behind 800: each receives the
   genesis action and starts over from its state.
4. C rebases its local run. The label merges, since sets never conflict.
   Someone else edited a different paragraph of `td-a`'s description after
   120, so the three-way merge is clean and td resolves it as merged. C
   pushes with base `h900`, and the server accepts it.

Had C's history diverged from the server's before 120, step 2's hash check
would fail and C would stop with its local run intact.

### Versioning

Clients and servers upgrade at different times, so the event store format is
versioned, separately from each action type's `type_version`. Every push,
pull and status response carries the sender's event store format version,
and the server advertises the newest action versions it accepts.

#### Major versions

A major version changes something an older client or server can't read or
validate: the canonical encoding, the hash chain, or what an existing action
does to state.
Clients and servers on different major versions don't sync. The server
refuses a push or pull from another major with a message naming the version
to install, and the client keeps working locally, holding its unpushed
actions, until it upgrades.

The exception is an anti-corruption layer (ACL, see Migration) that gives a
compatibility window. When a release needs older clients and servers to keep
syncing (the cut-over from the legacy sync format is the first case), the
server translates between formats for the number of earlier major versions
the window names. The
window is zero unless a release states otherwise.

#### Minor versions

A minor version only adds: new fields, new action types or new action
versions. Clients on different minor versions sync with each other.

- **An older client keeps what it can't read.** An action of an unknown type
  or version, or an unknown field on a known one, is stored unread in its
  event store, byte for byte, so the hash chain still verifies. Reducers apply
  what they understand and skip the rest. When the client upgrades, it
  replays its unread actions through the new reducers and rebuilds the rows
  they touch.
- **The server is never older than what it validates.** A client dispatches
  only the action versions the server advertises. A feature that needs a newer
  action type is unavailable on that project until the server upgrades, so
  servers upgrade first.
- **The server protects state an older client can't see.** An older client's
  thunks can't read fields it doesn't know, but the server validates its
  pushes against the server's full state. An action that would undo a change
  the client can't see fails its precondition there and becomes a conflict
  on the client, instead of landing.

#### Upcasters

An upcaster translates a stored action from one version of its type to the
next. Upcasters are pure, run when an action is read for replay, and chain
(v1 → v2 → v3). They only go forward; nothing translates an action down to an
older version. The stored bytes and their hash never change, so upcasting is
invisible to the hash chain. Each action version keeps its upcaster for as
long as some event store can still hold that version. After a compaction
replaces every action of an old version with a genesis action, that
version's upcaster can be removed.

An upcaster maps one stored action to exactly one action: it renames, reshapes
or adds defaults. Splitting one action into several, or merging several into
one, is not an upcaster's job. An action's ID, the `caused_by` of the actions
that follow from it, its preconditions, the conflicts that name it and its
place in the hash chain all belong to one stored action, and a split or merge
done at read time would leave them pointing at actions that are not stored. A
split or merge needs a major-version migration on the server, which writes
the new actions with new IDs (see Major upgrades, below).

#### Major upgrades: the server migrates itself, clients reconcile

On first start after a major upgrade, the sync server migrates each project's
event store itself. It rewrites each stored action into the new format
through its upcasters, keeping every action, and recomputes the hash chain.
It keeps the old head hash so clients can confirm their history. A migration
never compacts: no history is replaced by a genesis action. From then on the
server serves the new format.

Clients confirm their old head hash against the one the server kept, then
fetch the rewritten history, rebuild their confirmed part, upcast their local
part and rebase it. No client migrates the shared history on its own, so no
two clients can migrate it differently.

## Migration

The event store replaces the legacy action log gradually, by the strangler
fig pattern: the new system grows around the old one and takes over its
work piece by piece until the old one can be removed. One write path at a
time moves to thunks, behind a `td feature` flag
(`internal/features/features.go`), while an ACL keeps the legacy action log,
legacy sync and every reader working. No step needs the next to be useful, and
each can be turned off by its flag until cut-over.

### The ACLs

- **Outbound ACL.** For every action dispatched by a migrated path, in the
  same SQLite transaction, it writes what the legacy code would have written:
  the same `action_log` rows, with the same `action_type`, `previous_data` and
  `new_data`, and the same table writes. Legacy sync, `td undo`, `td history`,
  `GetChangeToken`, older clients and an older sync server see exactly what
  they see today.
- **Inbound ACL.** It turns changes that didn't come from a thunk into actions,
  so the event store and its subscriptions see every change during the
  transition: `action_log` rows written by paths not yet migrated, and
  changes pulled through legacy sync. Each becomes `legacy/rowChanged`, with
  the entity, the fields that changed and the legacy action type. It carries
  no more meaning than the row did: a pulled approval arrives as
  `legacy/rowChanged` with `status`, as it arrives as `update` today. A
  `legacy/rowChanged` action's actor is the legacy session ID, marked as
  such (`legacy_session:<id>`), since the row names no actor. Rows
  synthesized by `BackfillOrphanEntities` and `BackfillStaleIssues` record
  no change and produce no action. Inbound ACL actions are never pushed;
  the legacy sync already carries them.

### Steps

1. **Hooks slice.** Behind `event_store_lifecycle`: the event store table,
   dispatch, middleware, reducers and subscriptions, and thunks for the issue
   lifecycle (`issues/start`, `unstart`, `review`, `approve`, `reject`,
   `close`, `reopen`, `block`, `unblock`, with their cascades). The CLI,
   `td serve` and the monitor call those thunks; the outbound ACL writes the
   tables and the legacy action log as today; the inbound ACL records
   everything else. Hooks are the first subscription. This is the slice the
   [hooks and monitor actions spec](hooks-and-monitor-actions-design.md)
   proposes as option (b). It settles the approve-cascade disagreement in
   Problem §5, because there is now one approve thunk. The event store is
   local in this step and is not synced.
2. **Remaining write paths.** One flag per slice: issue create, delete and
   restore, dependencies and file links, labels and field edits, logs,
   comments and handoffs, boards, work sessions, notes. Each slice's writes
   that bypass the legacy action log are removed once nothing calls them.
   These include the unlogged variants, such as `AddDependency` and
   `RemoveDependency` (`internal/db/issue_relations.go`) with the dependencies
   slice; 16 functions in `internal/db` have both an unlogged and a `…Logged`
   form. `RecordSessionAction`, which writes `issue_session_history` with no
   `action_log` row, goes once the lifecycle thunks of step 1 record session
   history through actions. When every slice an undo can cover dispatches
   actions, `td undo` switches to inverse actions.
3. **Local authority.** Once every write path dispatches, the materialized
   views are written only by reducers, and the outbound ACL writes only the
   legacy action log, for sync. A check rebuilds the materialized views from
   the event store and compares them with the tables, in tests and on demand
   through `td doctor` (`cmd/doctor.go`). The local readers of the legacy
   action log move to the event store in this step, since it now holds every
   change: history (`getIssueActions`, `internal/db/history.go`), activity
   (`GetRecentActions`, `GetRecentActionsAll`, `GetActionLogByID` and
   `GetRejectedInProgressIssueIDs`, `internal/db/activity.go`), undo
   (`GetLastAction`), stale-claim detection (`LatestIssueActivity`,
   `internal/db/claims.go`), the change token (`GetChangeToken`,
   `internal/db/stats.go`) and redaction scanning (`ScanRedactions`,
   `internal/db/redact.go`).
4. **Sync on actions.** The sync server gains an event store, in each
   project's `events.db`, and the sync protocol described under Sync, behind
   its flag. The server keeps serving legacy sync beside it, translating
   through its own ACLs, so clients that have not upgraded keep syncing.
   td-watch, which writes through `action_log` on the server's `project.db`
   and promotes the rows into `events.db` (`promoteActionLog`,
   `internal/api/action_log_promotion.go`), moves to the same thunks in this
   step. The sync readers of the legacy action log move with it: the client
   push queue (`GetPendingEvents`, `internal/sync/client.go`), the server's
   promotion queue (`GetPendingEventsPreserveSession`, same file, called from
   `promoteActionLog`), the pending and synced counts (`CountPendingEvents`,
   `CountSyncedEvents`, `internal/db/sync_state.go`) and the server's
   `GetRejectedInProgressIssueIDs` (`internal/api/snapshot_query_source.go`).
5. **Cut-over.** This is the major version bump. The flags default on, then
   are removed. The legacy action log and the client's ACLs are removed with
   them. The server serves legacy sync through its ACLs only for the
   compatibility window, then removes them too. The workarounds the event
   store makes unnecessary go at cut-over as well: the `StaleIssueUpdateError`
   guard and `UpdateIssueLoggedUnconditional`, `scrubLocalOnlySyncPayload`
   (once the work-sessions slice no longer needs it), and the two backfills,
   `BackfillOrphanEntities` and `BackfillStaleIssues`
   (`internal/sync/backfill.go`). The timestamp parsers in the same file
   (`parseAnyTime`, `extractEntityTimestamp`) stay for as long as the
   legacy-history import needs them.

### Genesis from today's state

Each event store starts from a genesis action built from the current tables:

- **A project with no sync** builds its genesis action locally, from the
  client's tables, when step 1 is enabled.
- **A synced project** gets its genesis action from the sync server in step 4,
  built from the server's `project.db`. Before adopting it, a client pushes
  everything pending through legacy sync, so the server's state includes its
  work. It then reconciles: it compares the genesis state with its own tables,
  reports any difference, and rebuilds its tables from the genesis action.
  Its step 1 genesis action and the local actions it dispatched since are
  kept for display only, beside legacy history, and are never replayed or
  pushed.

The legacy action log is imported beside the genesis action as legacy
history: `td history` (`cmd/history.go`) displays it, and replay never uses
it. Its snapshots carry the meaning they always had, no more.

The import has to read rows that past migrations rewrote. Migration 20,
"Normalize legacy action_log entries for composite-key entities"
(`migrateLegacyActionLogCompositeIDs`, `internal/db/migrations.go`), rewrote
the entity type, entity ID and `new_data` of unsynced board-position,
dependency and file-link rows. It marked the ones it couldn't rewrite,
including out-of-repo file links, as synced. Migration 26
(`migrateActionLogNotNullID`) filled in NULL and empty IDs and recreated the
table with `id` NOT NULL. Migration 36 (`migrateNormalizeTimestamps`)
rewrote Go-format timestamps in every datetime column. Timestamps inside
snapshots still come in several layouts, which today's readers handle with
lenient parsers: `parseTimestamp` (`internal/sync/engine.go`), used through
`parseAnyTime` in `internal/sync/backfill.go`. The import reuses
`parseTimestamp` and `parseAnyTime`, which report failure, rather than
`extractEntityTimestamp`, which falls back to the current time. It tolerates
rewritten rows: a row it can't parse is shown as unreadable, never dropped
and never a reason to stop the import.

### Tables and files at cut-over

| Table or file | At cut-over | Why |
|---|---|---|
| `action_log` | Dropped | The event store holds every change; its rows live on as legacy history |
| `sync_history` | Dropped | The confirmed part of the event store records every action pushed and pulled, with its server sequence |
| `sync_conflicts` | Dropped | Replaced by conflicts in the event store and the `conflicts` view |
| `agent_errors.jsonl` | Kept | It records failed CLI commands, including ones that fail before reaching a thunk, such as unknown flags and argument errors, which produce no rejected action |

### The hosted server at cut-over

The hosted sync server moves to the event store at cut-over. It upgrades
before any client turns sync on actions on by default, migrates each
project's event store on start and serves both protocols for the
compatibility window. At cut-over the hosted SSE hub becomes a subscription
and sends the actions themselves to its clients. The legacy
`issue.upserted`, `issue.deleted` and `refresh` events are sent alongside
only for the compatibility window. When the window closes, legacy
sync requests get a message naming the version to install. Projects on
self-hosted servers follow the same order.

### `pkg/` compatibility for Sidecar

Sidecar embeds td through `pkg/monitor`, `pkg/tdsync` and `pkg/notes`. Their
exported APIs keep their signatures through every step: monitor actions call
thunks internally, and `pkg/tdsync`'s `Push`, `Pull` and `ApplyPullBatch`
keep working on both protocols. The materialized views keep their names and
schemas, so Sidecar's reads don't change. The embedded monitor's long-lived
connection beside short-lived `td` processes is the pattern
`journal_mode = TRUNCATE` was chosen for, and the event store adds no new
connection pattern.

## Testing

The design is only as good as its replay and its sync, so the tests that
matter most are the ones that compare replayed state with live state and run
more than one client.

- **Replay equals state.** A property test runs random sequences of thunks and
  asserts that rebuilding every materialized view from the event store equals
  the live tables.
- **Views are written only by dispatch.** A test fails the build when Go code
  outside reducers and dispatch runs `INSERT`, `UPDATE` or `DELETE` against a
  materialized view table. It scans the source for SQL naming a view table,
  and the list of view tables comes from the same schemas typed views are
  generated from, so a new view is covered without editing the test.
  Local-only tables, checkpoints and subscription cursors are exempt, since
  they are not computed from the event store.
- **Atomicity.** Fault injection between dispatches and between middleware
  steps asserts that a thunk run commits all its actions and view writes or
  none, and that a rejected run leaves only its rejected action.
- **One thunk per transition.** Each lifecycle thunk is exercised through the
  CLI, `td serve` and the monitor, asserting the same actions, including the
  approve cascade.
- **Undo.** Undo reverts only what the undone run changed, refuses when a
  field has moved, and undoes an approval with its cascade.
- **Subscriptions.** Delivery resumes from the saved position after a crash,
  repeats are recognizable by action ID, and a failing subscription retries,
  then pauses at the same action without skipping it or holding up dispatch
  or other subscriptions.
- **Multi-client sync.** A harness with a sync server and several clients
  runs the four end-to-end examples in this spec (one approval, concurrent
  approve and reopen, leaked token, offline across compaction) as tests,
  plus one conflict scenario per merge rule.
- **Whole push.** A push with one failing action stores nothing; a push behind
  the head is refused; a retried push returns the same sequences and hashes.
- **Hash chain.** Golden vectors pin the canonical encoding. A tampered
  action is reported as a mismatch, never as a conflict, and nothing is
  dropped.
- **Redaction.** The tests from [`redaction.md`](../implemented/redaction.md)
  carry over (round trip, undo, SQLite JSONB columns, convergence, late
  arrival, lock behaviour, no-leak),
  plus: head hashes are unchanged, the salt is gone, a failed replay check
  rolls back, and no conflict ever holds a redacted value.
- **Compaction.** The genesis action's hash equals the replaced head hash,
  online and offline clients reconcile, a diverged client stops with its
  local part intact, and a subscription behind the genesis point starts over.
- **Versioning.** An older minor stores unknown actions unread and the hash
  chain still verifies; every action version has golden upcaster fixtures;
  mixed majors are refused outside a compatibility window.
- **Migration.** For every migrated command, the outbound ACL writes the same
  `action_log` rows and table writes as the legacy code did, checked against
  golden output from `9570ff4`. A mixed harness syncs migrated and unmigrated
  clients through one server. A genesis action built from the tables
  rebuilds the same tables.
- **Processes.** A soak test runs Sidecar's embedded monitor (through
  `pkg/monitor` and `pkg/tdsync`) on a long-lived connection beside bursts
  of short-lived `td` processes dispatching thunks, on
  `journal_mode = TRUNCATE`.

## Resolved decisions

1. **The event store is the authority, and the tables become materialized
   views that keep their schemas** ([ADR](event-store-authority-adr.md)).
   Snapshots of end state lose what happened, and the edge cases in Problem
   §§2–3 follow from the tables being the truth. Keeping the schemas keeps
   every reader working, from td's own reads to Sidecar and `sqlite3`.
2. **Retiring the legacy action log is a goal, not a side effect.** As long as
   `action_log` is written, it is a second record that can disagree with the
   first.
3. **Actions are named in the past tense and carry delta payloads; there are
   no setter actions.** An action that names the transition keeps its meaning
   over sync; a delta lets concurrent set changes merge.
4. **Every action records its actor and, when it follows from another, its
   cause.** A session ID names nobody off its machine, and a free-text
   progress log is not a link.
5. **Action IDs are ULIDs.** They sort by time and are generated offline, yet
   are unique across machines, which sync and `caused_by` rely on.
6. **One intent is one action, carrying only the changed fields, and conflicts
   are checked per field.** An edit to two fields conflicts only on the field
   someone else changed.
7. **A pushed action never carries machine-local data, and how work sessions
   keep their local-only fields is decided with the work-sessions slice.** The
   rule is needed before any action syncs; the design only matters to one late
   slice, and must not change the existing `work_sessions` table.
8. **Delete and restore are actions, and a removal is a tombstone action.**
   Every change, including the ones that remove a row, stays in the event
   store and replays.
9. **Thunks read through generated typed views, and preconditions are recorded
   from those reads.** Hand-written preconditions would drift from what the
   thunk checked.
10. **Every thunk run ends with one fulfilled or rejected action, and a
    rejected run commits nothing else.** Refusals become visible in the event
    store, and undo and rebase get a unit to work with.
11. **A command that names several IDs runs one thunk run per ID, each with
    its own fulfilled or rejected action and its own undo, and keeps today's
    exit codes.** One ID's failed precondition must not block the others, and
    the migration should not change what scripts see.
12. **Reducers apply facts and hold no business rules; rules live in thunks.**
    Changing a rule then changes future actions, never what replay produces.
13. **Cascades are dispatched by the thunk that causes them, and middleware
    can refuse but never dispatch.** That keeps a cascade in the same SQLite
    transaction as its cause, and keeps every action's cause explicit.
14. **Claim release and review invalidation are follow-up actions dispatched
    by thunks with `caused_by`, like cascades.** A side effect hidden in a
    shared write path can't be seen by subscriptions, undone with its cause,
    or held with it in a conflict.
15. **Preconditions replace the `StaleIssueUpdateError` staleness guard, which
    is removed at cut-over.** A guard on one timestamp refuses writes that
    touch none of the fields the caller read.
16. **One set of thunks for every surface, and the sync server reuses the same
    middleware and reducers.** Three copies of a transition already disagree.
17. **The event store lives in `issues.db` and keeps `journal_mode =
    TRUNCATE`.** One file per project on a client, one transaction for an
    action and its views, and no return to WAL.
18. **`td rebuild` is the single rebuild path; it starts from the latest local
    checkpoint by default, `--from-genesis` replays everything, and
    checkpoints are never synced.** Recovery, the replay check and upgrades
    share one path, rebuild cost stays bounded without retention, and the full
    replay check still runs.
19. **State at a past point is a replay to a position, back to the oldest
    genesis action.** The views are computed from actions, so no separate
    history store is needed.
20. **Undo dispatches inverse actions over the whole thunk run, with
    preconditions.** Restoring snapshots reverts other people's changes.
21. **`td undo` picks only runs dispatched on this client and not held in a
    conflict.** Undoing another machine's work, or work not yet accepted, is
    never what the user meant by undoing their last change.
22. **Subscriptions have durable positions, deliver at least once, pause on
    repeated failure, and never skip an action; there is no dead-letter
    queue.** A consumer must never miss an action, and one failing consumer
    must not stop the others or dispatch.
23. **Sync push is a subscription that runs in whichever process dispatched.**
    Every surface then pushes the same way, with no per-surface copy and no
    list of mutating commands.
24. **Redux vocabulary, hand-written core.** The terms name the parts
    precisely. A library would bring its own storage and connection handling,
    which conflicts with one SQLite transaction in `issues.db` under
    `journal_mode = TRUNCATE`.
25. **The sync server is the authority and conflicts exist only on clients**
    ([ADR](sync-authority-adr.md)). Only resolved actions reach the server, so
    resolutions can't diverge between clients.
26. **The hash chain covers every action; a mismatch is not a conflict, and
    nothing is dropped automatically.** Agreement is one comparison, and
    corruption must stop sync rather than be merged.
27. **Actions and pushes are not signed; the server computes the hash chain
    and clients verify it.** The hash chain detects divergence and tampering
    in transit; protection against a malicious server is deferred to a later
    proposal.
28. **A push is validated as a whole against the server's head, and the server
    never merges.** A partly accepted push splits a thunk run, and a server
    that merges would hold conflicts.
29. **Rebase holds a whole thunk run when any of its actions conflicts.** A
    cascade must never land without its cause, or a cause without its cascade.
30. **Sets are add-wins, long text merges three-way and keeps both sides on
    overlap, scalars (title included) and transitions conflict, and a long
    text merge is resolved for the user and recorded as `merged`.** Users are
    asked only when both sides changed the same field, or a local action's
    precondition no longer holds.
31. **A concurrent add and remove of the same set element keep the element:
    the add wins.** A lost addition goes unnoticed, while an extra label is
    visible and easy to remove.
32. **A conflict shows the server's value in the existing columns and the
    local side in a `conflicts` table.** Every reader keeps seeing a real row,
    never a half-local one.
33. **Resolutions dispatch new actions, and take theirs dispatches inverse
    actions for the conflicted local actions; the conflicted action is never
    pushed; discard and resync is explicit and needs `--confirm`.** td never
    loses a user's history or state without their consent.
34. **Redaction keeps convergent redaction and history purge as separate
    operations, in that order, with the same authorization boundary**
    ([`redaction.md`](../implemented/redaction.md)). Rewriting the server's
    stored history stays behind host access.
35. **Redactable values are covered by salted redaction digests, and the salt
    is removed with the value.** Redaction leaves every head hash unchanged,
    and the remaining digest can't be used to test guesses.
36. **Redactable fields follow fixed rules; the list is log messages,
    comments, handoffs, issue descriptions, acceptance criteria and titles.**
    Replay stays valid with the marker in place. Titles and acceptance
    criteria are added to today's `DefaultFields` because a secret can land in
    them as easily as in a description.
37. **Redaction runs a replay check in the same transaction as the
    `redaction/applied` action, and rolls back if it fails.** A redaction that
    would change anything but the redacted fields, or a head hash, rolls back.
38. **Only the sync server compacts, the genesis action's hash is the replaced
    head hash, and the server keeps the replaced hashes.** Clients can't
    diverge by compacting differently, later hashes don't change, and an
    offline client can prove its history without the payloads.
39. **Retention is optional and off by default.** History is kept unless an
    operator chooses otherwise.
40. **No mixed majors without an ACL compatibility window, which is zero
    unless stated.** A client or server that can't validate an action must not
    sync it.
41. **Minors are additive and older clients store what they can't read;
    servers upgrade first.** Mixed minors keep syncing without losing data.
42. **Upcasters only go forward, and reading through them never changes
    stored bytes.** The hash chain stays valid through any number of minor
    versions; only a major upgrade (decision 44) rewrites stored actions.
43. **An upcaster maps one stored action to exactly one action; splits and
    merges need a major-version migration.** IDs, causes, preconditions,
    conflicts and the hash chain each refer to one stored action.
44. **On a major upgrade the server rewrites its stored actions through
    upcasters and recomputes the hash chain, keeping the old head hash, and
    never compacts; clients reconcile.** Shared history is migrated once, in
    one place, and no history is lost to an upgrade.
45. **Migration is a strangler fig behind `td feature` flags, with an outbound
    and an inbound ACL, and step 1 is the hooks slice.** Each step is useful
    and reversible on its own, and the first one delivers hooks.
46. **Each event store starts from a genesis action built from current state,
    with the legacy action log as display-only legacy history.** Snapshots
    can't be replayed into actions, so history before cut-over is shown, not
    rebuilt.
47. **The legacy history import reuses today's lenient timestamp parsers and
    shows a row it can't read as unreadable instead of dropping it.** Past
    migrations rewrote the log, and display-only history must not fail on it.
48. **Cut-over drops `action_log`, `sync_history` and `sync_conflicts`, and
    keeps `agent_errors.jsonl`.** The first three are replaced by the event
    store; the file also records failures that never reach a thunk.
49. **`pkg/` APIs and table schemas stay compatible throughout.** Sidecar
    embeds td through them.
50. **A test fails the build when code writes a materialized view outside
    dispatch.** The event store is the authority only while nothing else
    writes the views.

## Constraints

- On clients, one SQLite database per project (`issues.db`), on
  `modernc.org/sqlite`, with `journal_mode = TRUNCATE` and the existing
  `withWriteLock`. No WAL. The sync server keeps its per-project
  `project.db` and `events.db`.
- One binary for the CLI, `td serve` and the embedded monitor; the sync server
  remains `td-sync`. No new service to deploy.
- Materialized views keep the names and schemas of today's tables. The event
  store only adds tables (the event store, subscriptions, checkpoints,
  conflicts); it never alters an existing one, `action_log` included, until
  cut-over drops it.
- `pkg/monitor`, `pkg/tdsync` and `pkg/notes` keep their exported APIs.
- Offline work always continues: no local command needs the sync server.
- td never prints a redacted value, and never drops local work without the
  user's consent.

## Points to settle

- Whether approving an epic closes its open descendants. Today only the
  monitor does (Problem §5); step 1 has to pick one behaviour for the approve
  thunk.
- How an actor is identified across machines: the authenticated user, the
  agent, and how they combine, given that `sessions` doesn't sync today.
- The full list of action types and slices for step 2.
- How the work-sessions slice keeps `worktree_id`, `worktree_root` and
  `repo_root` on one machine without changing the `work_sessions` table. One
  option is a local-only action that is never pushed, like conflict records,
  whose reducer writes the columns.
- The compatibility window for the cut-over from legacy sync.
- Whether `redaction_fields` is dropped at cut-over, once redaction digests
  and pull masking replace the masks it holds.
- Command names this spec proposes: `td sync resolve`, `td sync conflicts
  --resolved`, `td sync discard`, `td-sync admin compact`, `td rebuild
  --from-genesis`, and the flag name `event_store_lifecycle`.
- The shape of the retention policy's configuration.
- Which legacy hosted SSE event (`issue.upserted`, `issue.deleted` or
  `refresh`, `internal/api/sse_hub.go`) the hub sends beside each action
  during the compatibility window, so existing hosted SSE clients such as
  td-watch keep working. One option: every action that changes an issue
  sends `issue.upserted` for each issue it names, cascades included,
  `issues/deleted` sends `issue.deleted`, and a genesis action sends
  `refresh`.
