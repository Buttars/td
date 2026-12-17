# td events

How td records, stores and shares every change to its data, and how other
tools learn about those changes. Vocabulary follows Redux. This glossary
supports the event store proposal and may be removed later.

Related:
- [Design spec: event store](docs/plans/active/event-store-design.md)
- [Design spec: lifecycle hooks and monitor actions](docs/plans/active/hooks-and-monitor-actions-design.md)
- [ADR: the event store is the authority for td's state](docs/plans/active/event-store-authority-adr.md)
- [ADR: the sync server is the authority; clients resolve conflicts](docs/plans/active/sync-authority-adr.md)

## Language

### Recording changes

**Event store**:
The ordered record of every action td has accepted. It is the authority for
td's state.
_Avoid_: action log, event log, history table

**Action**:
A record describing something that happened, named in the past tense
(`issues/approved`), never as a setter.
_Avoid_: command, event, change

**Entity kind**:
The kind of entity an action or thunk belongs to (`issues`, `dependencies`,
`boards`), used as the first part of its name.
_Avoid_: slice, domain, module

**Actor**:
The person or agent on whose behalf an action was dispatched. Every action
records its actor.
_Avoid_: author, user

**Cause**:
The action that led td to dispatch another, such as the approval that closes a
parent issue. Every action that follows from another records its cause.
_Avoid_: trigger, parent action

**Follow-up action**:
An action a thunk dispatches because of another action in the same thunk run,
recording that action as its cause. A cascade, such as the parent close that
follows an approval, is one kind.
_Avoid_: side effect

**Inverse action**:
An action that reverses one earlier action, recording it as its cause. Undo
and a take-theirs resolution dispatch inverse actions.
_Avoid_: revert, snapshot restore

**Tombstone action**:
An action recording that an entity was removed, such as
`dependencies/removed`. It stays in the event store; only the materialized
views drop the entity.
_Avoid_: hard delete

**Request**:
One CLI invocation, `td serve` call or monitor key press that runs a thunk.
Its request ID identifies the thunk run.

**Thunk**:
Logic that checks a request against current state and dispatches the actions
that result. It can fail without dispatching anything.
_Avoid_: command handler, command

**Thunk run**:
One execution of a thunk, identified by its request ID, together with every
action it dispatched and its result.
_Avoid_: operation, transaction, batch

**Fulfilled action** / **Rejected action**:
The action that records a thunk run's result: `<thunk>/fulfilled` when it
succeeded, `<thunk>/rejected` with the reason when it failed.
_Avoid_: result event, completion event

**Dispatch**:
Handing an action to td so it is appended to the event store and applied by
reducers.

**Reducer**:
A pure function that computes new state from the current state and an action.

**Middleware**:
Logic that runs around every dispatch and can refuse an action, which rejects
the thunk run. It can't dispatch actions of its own.

### Reading state

**Materialized view**:
A read table computed from the event store. Never written directly, and never
the authority.
_Avoid_: projection, source table

**Typed view**:
A read-only, typed view of current state that a thunk checks a request
against. The values a thunk reads through it become the preconditions of the
actions it dispatches.
_Avoid_: query, repository

**Checkpoint**:
Saved materialized view state at a position in the event store, local to one
machine and disposable, from which a rebuild starts instead of replaying
every action. Never synced, and replaces nothing.
_Avoid_: snapshot (and checkpoint for the SQLite journal reset)

**Subscription**:
A named consumer of the event store with its own durable position, which
receives actions after they commit. A subscription that keeps failing on an
action pauses there; td never skips an action on its own, only when a user
explicitly tells it to.
_Avoid_: listener, hook (a hook is one kind of subscription)

**Position**:
A place in the event store's order, such as the last action a subscription
has handled or the point a checkpoint was taken at.
_Avoid_: cursor (except as the name of the stored row), offset

### Hooks and monitor actions

**Hook**:
A user-configured command that td runs, after they commit, for each action of
the types it names. A hook is one kind of subscription.
_Avoid_: trigger, callback

**Origin**:
Whether an action was dispatched on this client (`local`) or arrived through
sync (`pulled`). The client adds it when it delivers an action to a
subscription; the action itself doesn't carry it.
_Avoid_: source

**Monitor action**:
A user-defined command, bound to a monitor key or menu entry, that the
monitor runs on the selected issue. Not an action: running one dispatches
nothing by itself.
_Avoid_: action (unqualified), custom action

### Sync and conflicts

**Sync server**:
The server that orders every action and validates every push against its own
state. It is the authority for a synced project and never holds a conflict.
_Avoid_: peer, remote

**Client**:
One machine's copy of a project, with its own event store, that pushes to and
pulls from the sync server. The CLI, `td serve` and the monitor on that
machine share it.
_Avoid_: peer, replica

**Confirmed part** / **Local part**:
The two parts of a client's event store: its copy of the sync server's event
store, then the actions dispatched on the client that the server has not
accepted yet.
_Avoid_: synced/unsynced actions, outbox

**Rebase**:
Reapplying the local part on top of newly pulled actions, checking each
thunk run again. A run that no longer applies is held as a conflict.
_Avoid_: replay, merge

**Precondition**:
The field values a thunk relied on when it dispatched an action, recorded on
the action.
_Avoid_: guard, expectation, entity version

**Field overlap**:
A local action and a pulled action that changed the same field. Rebase treats
it as a conflict unless the field's merge rule combines the two values.
_Avoid_: collision

**Hash chain**:
The sequence of action hashes in an event store, each covering its action and
the hash before it.
_Avoid_: checksum

**Head hash**:
The hash of the latest action in an event store, covering every action before
it. Two stores agree on their entire history when their head hashes match.
_Avoid_: checksum, version

**Conflict**:
A local action held for the user because its precondition no longer holds
after a pull, it changed the same field as a pulled action, or the sync
server rejected its push. Conflicts exist only on clients, and are held until
the user resolves them.
_Avoid_: collision, merge error

**Resolution**:
The decision that ends a conflict: keep mine, take theirs, or a merged value.
td records a merged value itself when it can merge long text.

**Discard and resync**:
Dropping every action in the local part and rebuilding the materialized views
from the server's event store.
_Avoid_: reset, force sync

### Redaction

**Redactable field**:
A free-text field whose value can be redacted: log messages, comments,
handoffs, issue descriptions, acceptance criteria and titles. A redactable
field is never a precondition.
_Avoid_: sensitive field, secret field

**Convergent redaction**:
Replacing a field's value with a redaction marker (a placeholder that
records when and why the value was redacted) in every stored copy, and dispatching an action so the
sync server and every other client do the same. The structure of each action
is kept.
_Avoid_: scrub, delete

**Redaction digest**:
A stand-in for a redactable field's value that the head hash covers instead
of the value itself, so redacting the value leaves every head hash unchanged.
_Avoid_: encrypted copy, checksum

**History purge**:
Rewriting stored payloads on the sync server so a redacted value can't be
replayed from it. Runs on the server host only.
_Avoid_: scrub

### Compaction

**Compaction**:
Replacing every action up to a point with a single genesis action that holds
the state at that point, to save space. History before it can no longer be
replayed.
_Avoid_: pruning, archiving

**Genesis action**:
The action that starts an event store, holding the full state it begins from
and the head hash of the history it replaced.
_Avoid_: snapshot, checkpoint (a checkpoint speeds up rebuilds and replaces
nothing)

**Reconciliation**:
A client adopting the server's genesis action: confirming it continues the
client's own history, then dropping the actions it replaced once every
subscription has caught up.
_Avoid_: resync (discard and resync drops unpushed work; reconciliation never
does)

### Versions

**Major version**:
A release whose event store format clients and servers on other major versions
can't sync with, unless an anti-corruption layer (ACL, below) provides a
compatibility window.

**Minor version**:
A release that only adds fields, action types or action versions; clients on
different minor versions sync with each other.

**Compatibility window**:
The number of earlier major versions an ACL lets a client or server sync with,
when backward compatibility is needed. Zero unless stated.

**Upcaster**:
A pure translation of a stored action from one version to the next, used to
bring older data up to date.

### Migration

**Slice**:
A group of write paths moved to the event store together, behind one feature
flag, such as the hooks slice or the work-sessions slice.
_Avoid_: slice for an action's entity kind, phase

**Legacy action log**:
td's existing `action_log` table of row snapshots, superseded by the event
store.
_Avoid_: action log (unqualified)

**Legacy history**:
Legacy action log rows imported into the event store for display only. Replay
never uses them; the event store's state starts from its genesis action.
_Avoid_: imported actions

**ACL**:
The anti-corruption layer that translates between the event store and the
legacy action log or the legacy sync format while both exist.

**Outbound ACL** / **Inbound ACL**:
The two directions of the ACL. The outbound ACL writes what the legacy code
would have written for each action a migrated write path dispatches. The
inbound ACL turns changes that didn't come from a thunk, such as writes from
paths not yet migrated and changes pulled through legacy sync, into actions.
