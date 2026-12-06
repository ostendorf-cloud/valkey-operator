# 0001 Status is display only and a split primary is refused

- Status: accepted
- Date: 2026-11-29

## Context

- A Valkey topology has no single owner. A failover can move the primary without the operator.
- The operator writes a status each pass, and that status can lag the members.
- A restarted primary can come back holding data next to the replica that was promoted.
- Re-attaching a member to another primary discards what is on it.
- The standalone topology has no sentinel to arbitrate.

## Decision

The operator treats the members as the only source of truth and the status as display only.

- Every pass asks the members for their role. A status field is never read to choose an action.
- Two members that claim the primary role and both hold data are a split.
- A split is reported under the `SplitPrimary` reason.
- The pass removes the primary role label from every pod, so the client Service selects none.
- The pass publishes no primary and promotes, demotes and re-attaches no member.
- The error requeues the pass, so it sees one primary again once a person has resolved the split.
- Members that hold nothing and serve no replica are not a split. They are attached to the primary.

## Consequences

- Positive: the operator cannot discard writes on the word of a field no member confirmed.
- Positive: the status can be wrong or missing and the next pass still acts correctly.
- Negative: a standalone instance stays split until a person resolves it.
- Negative: a primary that restarts after a promotion needs manual action instead of self healing.
- Negative: a member that is loading or silent blocks the bootstrap of a new set.
- Negative: the previous operator resolved this case from the status, so behaviour changes for it.

## Alternatives

- Trust the status to pick the survivor. Rejected: it is what the operator wrote, not what members confirmed.
- Pick the highest replication offset. Rejected: it does not tell which side took acknowledged writes.
- Demote the returning member automatically. Rejected: it discards its data without a person deciding.
- Require a sentinel for standalone. Rejected: it changes the topology the kind promises.

## Related

- `AGENTS.md`, constraints: "The members are the source of truth."
