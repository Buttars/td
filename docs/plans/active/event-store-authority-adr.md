# The event store is the authority for td's state

Status: proposed

Every change td makes is an action appended to the event store, and the event
store is the authority for td's state. The tables td reads from are
materialized views computed from it by pure reducers; nothing writes them
directly. We chose this over keeping the tables authoritative and recording
changes beside them because a record of end-state snapshots loses what
happened, and the edge cases that follow (labels clobbering over sync, undo
reverting other people's changes, meaning recovered by diffing) come from the
tables being the truth. It also means state can be rebuilt from the event
store.

Related: [design spec: event store](event-store-design.md), [lifecycle hooks and monitor actions](hooks-and-monitor-actions-design.md), [ADR: sync authority](sync-authority-adr.md), [glossary](../../../CONTEXT.md).
