# The sync server is the authority; clients resolve conflicts

Status: proposed

The sync server orders every action, validates every push against its own
state, and never holds a conflict. A client always pulls successfully; any of
its unpushed actions that no longer apply, or that the server rejects, become
conflicts recorded in its own event store, as jj records conflicts in commits,
and they can't be pushed until the user resolves them. We chose this over
detecting conflicts on the server, or letting every client resolve after the
fact, because td must never lose a user's history or state without their
consent: a conflict is held and shown until the user decides, the only ways to
drop local work are an explicit take-theirs resolution of one conflict or an
explicit discard and resync, and one client's resolution can't diverge from
another's because only resolved actions reach the server.

Related: [design spec: event store](event-store-design.md), [lifecycle hooks and monitor actions](hooks-and-monitor-actions-design.md), [ADR: event store authority](event-store-authority-adr.md), [glossary](../../../CONTEXT.md).
