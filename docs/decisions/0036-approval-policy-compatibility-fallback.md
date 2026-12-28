# ADR 0036: Approval Policy Compatibility Fallback

- Status: Accepted
- Date: 2026-12-28

## Context

The approval policy schema from ADR 0035 is present in new project templates,
but compiled snapshots from existing projects may not contain an `approval`
section, and a project may have no compiled policy row during bootstrap. Merge
enforcement will consume approval requirements later; it needs a deterministic,
read-only compatibility resolution that never treats missing or corrupt data as
zero approvals.

## Decision

- `policy.ResolveEffectiveApprovalPolicy` resolves an effective policy without
  mutating state:
  - an explicit `approval` section is authoritative, including `needed: 0`;
  - when `approval` is absent or no compiled policy exists, use fallback:
    `needed: 1`, `ask_again: true`, `defaulted: true`, reason
    `approval_policy_defaulted`;
  - fallback reviewers are project owners plus the `managers` team when that
    team exists in compiled RBAC; without a `managers` team only project owners
    are eligible (represented by an empty resolved team);
  - malformed or unreadable compiled policy data returns an error instead of
    resolving to zero approvals.
- The service exposes a read-only resolver (`Service.EffectiveApprovalPolicy`)
  that reads `compiled_policies` and never modifies compiled rows, `.parametron`
  repositories, refs, or audit state. A missing compiled policy row returns the
  compatibility fallback; corrupt JSON or malformed approval fields return
  `storage_failed`.
- Existing compiled policies and `.parametron` repositories are not rewritten.
  Config-PR migration for existing projects is tracked separately.

## Consequences

- Merge enforcement can consume one deterministic resolver for new and legacy
  projects without coupling compatibility logic to release behavior.
- Missing approval configuration cannot silently disable approval requirements.
- A project with no `managers` team or no compiled snapshot requires owner
  approval only until it configures an explicit approval team.
