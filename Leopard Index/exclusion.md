# SpiceDB Schema Design: Comparing Three Approaches for Configurable Group Membership

## Problem Statement

Manage group memberships that can be flexibly configured by selecting organizations, occupations, and user attributes, and by excluding certain organizations or occupations.

- Organizations and occupations are **usersets** in SpiceDB.
- User attributes are handled by **caveats**.
- A user is permitted when **all** of the following hold:
  - Belongs to the selected orgs **and** selected occupations.
  - Does **not** belong to any excluded org or occupation.
  - Matches the selected attributes.
- A user is also permitted if directly added as a member.

Conceptually:

```
permission membership =
    direct_member
  + ((selected_org & selected_occupation & attribute_check)
     - excluded_org
     - excluded_occupation)
```

The interesting question is what to do when an admin leaves one of the intersected dimensions unconfigured — because an empty side of an intersection produces an empty result.

---

## Approach 1: Wildcard

When a filter dimension isn't configured, write `group:G#selected_org@user:*` so the intersection passes through.

### Pros

- Minimal write volume — one tuple per unconfigured dimension regardless of population size.
- No background sync; configuration is the source of truth.
- Schema stays purely declarative.

### Cons

- Wildcards interact awkwardly with intersection and exclusion. SpiceDB has to reason about `user:*` as an "any-subject" set, and LookupResources / LookupSubjects have special handling paths for wildcards that are slower and historically more bug-prone than non-wildcard paths.
- Caveats compose poorly with wildcard intersection — when `selected_org` is `user:*` and `attribute_check` is caveated, the engine must propagate the caveat over the wildcard, which is supported but adds dispatch overhead and partial-result handling.
- Excluding a non-trivial set out of a wildcard (`user:* - excluded_org`) is the well-known "everyone except" problem; LookupResources cannot enumerate the positive side without enumerating users separately, so reachability becomes expensive or undefined depending on the call shape.
- If anyone ever writes a stray broad exclusion, the wildcard collapses silently.

### Performance

- **CheckPermission**: acceptable. Each dispatch is cheap; the wildcard short-circuits one branch of the intersection. Add caveat evaluation cost per check.
- **LookupResources**: this is the weak point. With a wildcard on one side of an intersection plus an exclusion plus a caveat, the reachability planner has to walk the non-wildcard side and re-check each candidate, often degrading to near-O(users-in-the-other-set). For LookupSubjects it's worse.

---

## Approach 2: Duplication

Same idea, but instead of `user:*` you write the configured userset into both relations. For example, when only occupation is set:

```
group:G#selected_org         @ occupation:O#member
group:G#selected_occupation  @ occupation:O#member
```

The intersection becomes `X & X = X`.

### Pros

- Same tuple economy as wildcards (one tuple per unconfigured dimension), but no wildcard semantics anywhere.
- Reachability is normal userset traversal — the planner uses its fast paths.
- Caveat composition is well-behaved because no side of the intersection is a wildcard.
- Exclusions work cleanly (subtracting from a concrete userset, not from "everyone").

### Cons

- Duplicated tuples are easy to get out of sync with admin edits. Going from "occupation only" → "occupation + org" requires removing the duplicate as part of the same write, otherwise the old userset stays ANDed in.
- The schema's intent is a little obscured — readers see the same userset bound twice and have to know the convention.
- Doesn't solve any caveat-evaluation cost; attribute checks still run per-request.

### Performance

- **CheckPermission**: about as fast as you can do with a computed schema. Two userset hops, one intersection, normal caveat dispatch. Typically a couple ms warm.
- **LookupResources**: significantly better than the wildcard approach because the planner just walks `occupation:O#member` once and intersects against itself — there's no "expand the universe" step. Scales with the size of the smaller userset, not with all users.

---

## Approach 3: Pre-computed Direct Memberships

An external service subscribes to relevant changes (Watch API on org/occupation membership and on the group config), computes who qualifies, and writes `group:G#direct_member@user:U` tuples. Caveats can either be evaluated at precompute time (snapshotting attributes) or kept as caveated direct relations.

### Pros

- Permission check becomes a single direct-tuple lookup — the fastest path in SpiceDB.
- LookupResources is essentially a reverse index scan over direct members; extremely fast and easy to paginate.
- The schema collapses to almost nothing; no intersection/exclusion logic at query time.
- You sidestep every wildcard-vs-caveat-vs-exclusion edge case.

### Cons

- Materialization cost: `|orgs ∩ occupations| × |groups using them|`. With wide groups this is your storage and write hotspot. A single occupation membership change can fan out to many groups.
- Eventual consistency. SpiceDB has Zookies, but your service introduces its own lag — you need a strategy (read-your-writes against the service, or accept a window).
- Caveats are the awkward case. If user attributes are dynamic (e.g., depend on request context like time-of-day or tenant), you cannot precompute them away — you end up writing caveated direct tuples, which keeps query-time evaluation but loses some of the simplicity argument. If attributes are stable, you can fully materialize and caveats disappear.
- New failure modes: stuck Watch streams, replay logic, reconciliation jobs, drift between the service's view and SpiceDB's truth.
- Exclusions can produce non-obvious churn — adding a user to an excluded org must trigger removals from every group with that exclusion.

### Performance

- **CheckPermission**: best of the three by a comfortable margin, often sub-ms warm. Just a direct relationship lookup.
- **LookupResources**: best of the three. Direct reverse-index reads, naturally paginable and cursorable.

---

## Summary

| Aspect                     | Wildcard            | Duplication         | Pre-computed Service     |
| -------------------------- | ------------------- | ------------------- | ------------------------ |
| Tuple write volume         | Minimal             | Minimal             | High (materialized)      |
| Schema simplicity          | Simple              | Simple, slight quirk| Trivial schema           |
| CheckPermission latency    | Good                | Good                | **Best**                 |
| LookupResources latency    | Poor (worst case)   | Good                | **Best**                 |
| Caveat composition         | Risky               | Clean               | Clean if stable          |
| Exclusion semantics        | Problematic         | Clean               | Clean, but churny writes |
| Consistency model          | Strong (SpiceDB)    | Strong (SpiceDB)    | Eventual                 |
| Operational complexity     | Low                 | Low                 | High (separate service)  |
| Admin-edit maintenance     | Easy                | Must remove dupes   | Requires recompute       |

### Recommendation

If admin edits are infrequent and groups are small-to-moderate, **Approach 2 (duplication)** is usually the sweet spot — keeps SpiceDB authoritative, avoids wildcard pitfalls, and gets you native query-time evaluation including caveats. The only real cost is a tiny bit of write-time discipline when filters change.

If you have hot groups with many members and you care about LookupResources latency at p99 (e.g., listing all groups a user belongs to for a UI), **Approach 3** wins — provided your caveats are either absent or stable enough to materialize. The operational tax is real but bounded.

**Approach 1 (wildcards)** is worth avoiding unless your access patterns are exclusively CheckPermission with no exclusions and no caveats in the intersected branches. The combination of wildcard + intersection + exclusion + caveat is exactly the corner where SpiceDB's planner is least happy, and it's hard to predict which future feature will trip over it.

### A Worthwhile Hybrid

Use **Approach 2** as the source of truth, and add **Approach 3** selectively for groups flagged "high-traffic" — same schema, just an additional `direct_member` materialization populated by a service for the few groups that need it. You get correctness from the computed path and latency from the materialized path, with the service responsible for a small set rather than the whole graph.
