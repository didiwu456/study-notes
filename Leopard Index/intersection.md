# Leopard Indexing for SpiceDB

A Google Zanzibar–style Leopard indexing layer over [SpiceDB](https://github.com/authzed/spicedb), supporting nested caveats, intersections, and self-referential userset patterns. Memberships are encoded as [Roaring Bitmaps](https://roaringbitmap.org/) for O(1) check evaluation and low-overhead set algebra.

## Table of Contents

- [Overview](#overview)
- [Schema](#schema)
- [Index Architecture](#index-architecture)
  - [M2G — Member-to-Group](#m2g--member-to-group)
  - [G2G — Group-to-Group](#g2g--group-to-group)
  - [Intersection Index](#intersection-index)
  - [Caveat Sidecars](#caveat-sidecars)
- [Schema-to-Graph Translation](#schema-to-graph-translation)
- [Offline Index Builder](#offline-index-builder)
- [Live Incremental Updater](#live-incremental-updater)
- [Query Path](#query-path)
- [Design Properties](#design-properties)

---

## Overview

This system maintains a precomputed materialized view of SpiceDB's relation graph that answers two questions in sub-millisecond time:

- **Check**: Is user `U` a member of `object#permission`?
- **Lookup**: Which users are members of `object#permission`?

The core index follows Google's Leopard design from the [Zanzibar paper](https://research.google/pubs/pub48190/):

- **M2G** maps each user to the leaf groups directly containing them.
- **G2G** maps each group to the set of groups whose memberships transitively flow into it.

A check resolves to a single bitmap intersection: `M2G[user] ∩ (G2G_descendants[group] ∪ {group})`.

Two extensions are layered on top of vanilla Leopard:

1. **Caveat-aware edges**: G2G edges carry caveat annotations; query results return the conjunction of caveats along the cheapest hit path, leaving final evaluation to the request-time checker.
2. **Pre-computed intersection bitmaps**: Intersection nodes (which Leopard cannot represent natively in G2G) are materialized as separate per-group user bitmaps, so the query path remains a single bitmap operation rather than a recursive descent.

---

## Schema

```python
definition group {
  relation internal_org_member: organization#member
  relation internal_role_member: role#can_access

  permission structural_member = internal_org_member & internal_role_member

  relation checked_org_member:  group#internal_org_member with check_user_attributes
  relation checked_role_member: group#internal_role_member with check_user_attributes
  relation checked_member:      group#structural_member   with check_user_attributes

  permission member = checked_org_member + checked_role_member + checked_member
}
```

### Design Notes

**Self-referential caveat pattern.** Relations like `checked_user: role#org_member with check_user_attributes` store a single tuple per object (e.g., `role:eng#checked_user @ role:eng#org_member [check_user_attributes]`) rather than fanning out per-user. Caveat context changes require zero relationship rewrites.

**Three checked gates on `group`.** `checked_org_member`, `checked_role_member`, and `checked_member` enable four distinct grant patterns from a single permission:

| Pattern | Tuples written | Resolves via |
|---|---|---|
| Org only | `internal_org_member @ organization:Y#member` | `checked_org_member` |
| Role only | `internal_role_member @ role:Z#can_access` | `checked_role_member` |
| Intersection | both of the above | `checked_member` |

**Caveat-free intersection.** `structural_member` is a pure permission with no caveat — it is precomputable and cacheable independently of caveat context.

---

## Index Architecture

### Group ID Space

Every `(object, relation)` pair that can have members is assigned a stable `uint32` group ID:

```
org:{id}#member
role:{id}#member#uncaveated
role:{id}#member#expiration
role:{id}#org_member
role:{id}#checked_user
role:{id}#can_access
group:{id}#internal_org_member
group:{id}#internal_role_member
group:{id}#structural_member        ← intersection node
group:{id}#checked_org_member
group:{id}#checked_role_member
group:{id}#checked_member
group:{id}#member
document:{id}#viewer
document:{id}#can_view
```

Each group is classified as:
- **leaf** — populated directly from M2G
- **union** — descendants resolved via G2G transitive closure
- **intersection** — resolved via pre-computed intersection bitmap

### M2G — Member-to-Group

```
m2g:{user_uid} → RoaringBitmap32 over group_id space
```

Records the leaf groups directly containing a user. Leaf inclusions in this schema come from:

- `organization#direct_member` → `organization:{o}#direct_member`
- `role#member` (uncaveated) → `role:{r}#member#uncaveated`
- `role#member` (expiration) → `role:{r}#member#expiration`

M2G is **per-user, small, and cheap to update** — adding a user to an organization is one bit set.

### G2G — Group-to-Group

```
g2g_descendants:{group_uid} → RoaringBitmap32 over group_id space
g2g_ancestors:{group_uid}   → RoaringBitmap32 over group_id space
```

`g2g_descendants[G]` contains every group whose memberships flow into `G` through the union-edge subgraph. `g2g_ancestors[G]` is the inverse — used by the incremental updater to bound invalidation.

Edges into intersection nodes are **excluded** from G2G transitive closure; they are resolved by the intersection index instead.

### Intersection Index

For each intersection group:

```
intersection_members:{group_uid}      → RoaringBitmap32 over user_uid space
intersection_caveat_paths:{group_uid} → Map<user_uid, Set<string>>
```

`intersection_members` directly stores the materialized member set, computed as the bitmap intersection of all input groups' member sets. The query path becomes a single `bitmap.contains(uid)` check at the intersection node.

### Caveat Sidecars

```
g2g_caveat_paths:{group_uid} → Map<descendant_uid, Set<string>>
```

For each `(target_group, descendant_group)` pair, records the minimum caveat set encountered along any path from descendant to target. At query time, the checker evaluates these caveats against request context to produce the final allow/deny.

Auxiliary metadata:

```
expiration_meta:{user_uid, group_uid} → ISO8601   (per-user expiration timestamp)
intersection_group_mask               → RoaringBitmap32   (all intersection group IDs)
intersection_dependencies:{group_uid} → Set<intersection_group_uid>
```

---

## Schema-to-Graph Translation

Each stored relationship maps to one or more G2G edges (or M2G entries for leaf inclusions):

```
# ── M2G entries (leaf inclusions) ────────────────────────────────
organization#direct_member  →  M2G[user] += organization:{o}#direct_member
role#member  (uncaveated)   →  M2G[user] += role:{r}#member#uncaveated
role#member  (expiration)   →  M2G[user] += role:{r}#member#expiration

# ── G2G edges ────────────────────────────────────────────────────
organization:{o}#direct_member   →  organization:{o}#member             []
organization:{c}#member          →  organization:{p}#member             []   (per child→parent edge)
organization:{o}#member          →  role:{r}#org_member                 []
role:{r}#org_member              →  role:{r}#checked_user               [check_user_attributes]
role:{r}#member#uncaveated       →  role:{r}#can_access                 []
role:{r}#member#expiration       →  role:{r}#can_access                 [expiration]
role:{r}#checked_user            →  role:{r}#can_access                 []
organization:{o}#member          →  group:{g}#internal_org_member       []
role:{r}#can_access              →  group:{g}#internal_role_member      []
group:{g}#internal_org_member    →  group:{g}#checked_org_member        [check_user_attributes]
group:{g}#internal_role_member   →  group:{g}#checked_role_member       [check_user_attributes]
group:{g}#structural_member      →  group:{g}#checked_member            [check_user_attributes]
group:{g}#checked_org_member     →  group:{g}#member                    []
group:{g}#checked_role_member    →  group:{g}#member                    []
group:{g}#checked_member         →  group:{g}#member                    []
group:{g}#member                 →  document:{d}#viewer                 [time_within_range]
document:{d}#viewer              →  document:{d}#can_view               []

# ── Intersection inputs (NOT G2G edges — resolved via intersection index) ──
group:{g}#structural_member  intersects:
  group:{g}#internal_org_member
  group:{g}#internal_role_member
```

### Optimization: `role#can_access` Intersection Collapse

The schema's `(org_member & checked_user)` is structurally redundant — `checked_user ⊆ org_member` always holds because `checked_user` is typed as `role#org_member`. The builder collapses this intersection into a pure union node with three inputs: `member#uncaveated`, `member#expiration`, and `checked_user`. This leaves `group#structural_member` as the only true intersection node in the graph.

---

## Offline Index Builder

Builds the index from a SpiceDB snapshot in dependency order. Each phase consumes the output of the previous phase.

```typescript
class LeopardOfflineBuilder {
  async build(): Promise<void> {
    await this.buildRegistries();           // Step 1
    await this.buildGroupNodes();           // Step 2
    await this.buildEdgesAndCaveats();      // Step 3
    await this.computeG2GTransitive();      // Step 4
    await this.buildM2G();                  // Step 5
    await this.buildIntersectionIndex();    // Step 6
  }
}
```

### Step 1 — Registries

Stream all users and all `(object_type, object_id, relation)` triples from SpiceDB; assign sequential `uint32` IDs and persist bidirectional encode/decode maps.

### Step 2 — Group Node Classification

For each group, determine whether it is a leaf, union, or intersection node based on schema-derived patterns:

```typescript
type GroupNode = {
  id: number;
  type: "union" | "intersection" | "leaf";
  inputs: number[];   // explicit inputs (intersection inputs, or union permission inputs)
  caveats: string[];  // caveats applied at the node itself (rare — usually on edges)
};
```

In this schema, the only `intersection` node per group instance is `group:{g}#structural_member`.

### Step 3 — Edges and Caveats

Iterate every relationship in SpiceDB and emit G2G edges per the [translation table](#schema-to-graph-translation). Skip edges into intersection nodes — those are recorded as `inputs` on the intersection's `GroupNode`.

### Step 4 — G2G Transitive Closure

Topologically sort the union-edge subgraph (intersection nodes excluded). In reverse topo order, compute each group's `g2g_descendants` bitmap as the union of its incoming edges' source descendants plus the source groups themselves. Record the minimum caveat set per `(target, descendant)` pair in `g2g_caveat_paths`.

In forward topo order, compute `g2g_ancestors` analogously.

### Step 5 — M2G

For each leaf inclusion (`organization#direct_member`, `role#member`), set the corresponding bit in `m2g:{user_uid}`. Record `expiration_meta` for caveated `role#member` tuples.

### Step 6 — Intersection Index

For each intersection group, materialize `intersection_members` by intersecting the member bitmaps of its inputs. Member bitmaps are computed via reverse-M2G lookup: for each leaf group in `g2g_descendants[input] ∪ {input}`, find users whose M2G contains it. Record per-user caveat unions in `intersection_caveat_paths`.

A `reverse_m2g:{group_uid}` index is maintained for leaf groups feeding intersection inputs to make this efficient. For this schema, that's `org:{o}#direct_member`, `role:{r}#member#uncaveated`, and `role:{r}#member#expiration`.

---

## Live Incremental Updater

Consumes SpiceDB's [Watch API](https://authzed.com/docs/spicedb/concepts/watch-api) and applies relationship deltas to the index. Every change falls into exactly one of three categories:

| Category | Trigger | Cost |
|---|---|---|
| **M2G change** | leaf inclusion add/remove (`org#direct_member`, `role#member`) | O(1) — single bit flip |
| **G2G edge change** | non-leaf relationship add/remove | O(\|affected ancestors\|) — bounded recompute |
| **Intersection update** | propagated from M2G or G2G changes touching intersection inputs | O(\|delta users\| × \|other inputs\|) |

```typescript
class LeopardIncrementalUpdater {
  async start(fromToken: ZedToken): Promise<void> {
    for await (const event of this.spicedb.watch({ startingAt: fromToken })) {
      await this.handleEvent(event);
      await this.store.saveCheckpoint(event.changesThrough);
    }
  }

  private async handleEvent(event: RelationshipUpdate): Promise<void> {
    const key = `${event.resourceType}#${event.relation}`;
    switch (key) {
      // M2G updates — fast path
      case "organization#direct_member":
        await this.updateM2G(event.subject.id,
          `organization:${event.resourceId}#direct_member`, event.operation);
        await this.propagateToIntersections(/* affected leaf */);
        break;

      case "role#member":
        await this.updateRoleMember(event);
        await this.propagateToIntersections(/* affected leaf */);
        break;

      // G2G edge updates — bounded recompute
      case "organization#child":
      case "role#org_member":
      case "role#checked_user":
      case "group#internal_org_member":
      case "group#internal_role_member":
      case "group#checked_org_member":
      case "group#checked_role_member":
      case "group#checked_member":
      case "document#viewer":
        await this.updateG2GEdge(event);
        await this.propagateToIntersections(/* affected groups */);
        break;
    }
  }
}
```

### M2G Update

```
1. Encode user, encode leaf group ID
2. Set or clear the bit in m2g:{user_uid}
3. For each intersection group whose inputs transitively contain this leaf:
     re-evaluate membership for the affected user (see Intersection Update)
```

The G2G graph is unchanged — this is the core efficiency property of Leopard.

### G2G Edge Update

```
1. Add or remove the edge from the persisted edge set
2. Recompute g2g_descendants for dst and all groups in g2g_ancestors[dst]
3. Recompute g2g_ancestors for src and all groups in g2g_descendants[src]
4. For each intersection group whose inputs include any affected group,
   recompute the intersection (see Intersection Update)
```

Recomputation is performed in topological order over the affected slice only.

### Intersection Update

```typescript
async function onIntersectionInputChange(
  intersectionGid: number,
  changedInputGid: number,
  affectedUsers: RoaringBitmap32,
  op: "add" | "remove"
): Promise<void> {
  const node = await store.getGroupNode(intersectionGid);
  const otherInputs = node.inputs.filter(i => i !== changedInputGid);
  const members = await store.getBitmap(`intersection_members:${intersectionGid}`)
                  ?? new RoaringBitmap32();

  for (const uid of affectedUsers) {
    const inAllOthers = await Promise.all(
      otherInputs.map(g => resolve(uid, g))
    ).then(rs => rs.every(r => r.kind === "hit"));

    if (op === "add" && inAllOthers) members.add(uid);
    else if (op === "remove")        members.remove(uid);
  }

  await store.saveBitmap(`intersection_members:${intersectionGid}`, members);
  // Update intersection_caveat_paths analogously
}
```

The `intersection_dependencies` reverse index identifies which intersection groups must be revisited per upstream change.

### Checkpointing

Every applied event records the SpiceDB `ZedToken` that produced it. On restart, the updater resumes from the last persisted token — no gaps, no double-application.

---

## Query Path

```typescript
async function check(userId: string, objectKey: string): Promise<CheckResult> {
  const uid = users.encode.get(userId);
  const gid = groups.encode.get(objectKey);  // e.g., "document:readme#can_view"
  return resolveTopLevel(uid, gid);
}

async function resolveTopLevel(uid: number, gid: number): Promise<CheckResult> {
  const m2g  = await store.getBitmap(`m2g:${uid}`);
  const desc = await store.getBitmap(`g2g_descendants:${gid}`) ?? new RoaringBitmap32();
  desc.add(gid);

  // Standard path: M2G ∩ G2G descendants
  const directHits = RoaringBitmap32.and(m2g, desc);

  // Intersection path: any intersection groups in descendants that contain user
  const intersectionGroupsInDesc = RoaringBitmap32.and(
    desc, await store.getIntersectionGroupMask()
  );
  const intersectionHits: number[] = [];
  for (const intGid of intersectionGroupsInDesc) {
    const members = await store.getBitmap(`intersection_members:${intGid}`);
    if (members?.contains(uid)) intersectionHits.push(intGid);
  }

  if (directHits.isEmpty() && intersectionHits.length === 0) {
    return { kind: "miss" };
  }

  // Collect caveat paths from both kinds of hits, pick the minimum (cheapest valid)
  const caveatPaths = await store.getCaveatPaths(gid);
  const allPaths: Set<string>[] = [];

  for (const hit of directHits) {
    allPaths.push(caveatPaths?.get(hit) ?? new Set());
  }
  for (const intGid of intersectionHits) {
    const intCaveats = await store.getCaveatPaths(`intersection_caveat_paths:${intGid}`);
    const pathToInt = caveatPaths?.get(intGid) ?? new Set();
    allPaths.push(new Set([...(intCaveats?.get(uid) ?? []), ...pathToInt]));
  }

  const best = allPaths.reduce((a, b) => a.size <= b.size ? a : b);
  return { kind: "hit", caveats: best };
}
```

The checker then evaluates the returned caveats against request context (current time, user attributes, etc.) to produce the final allow/deny decision.

---

## Design Properties

| Property | How it's achieved |
|---|---|
| Sub-millisecond checks | Single roaring bitmap AND for the standard path; single bitmap `contains` for the intersection path |
| Caveat-free intersection precomputation | `structural_member` is structurally caveat-free; caveat layer applied above via `checked_*` edges |
| Single caveat dedup across three checked gates | All three `checked_*` edges into `group#member` carry the same `check_user_attributes`; minimum-caveat-path selection collapses to one |
| O(1) M2G updates | User membership changes never touch G2G or intersection bitmaps directly — only the user's M2G and downstream intersection deltas |
| Bounded G2G updates | `g2g_ancestors` limits recompute to the affected ancestor slice; topo order ensures one pass per change |
| Self-referential caveat tuples | Self-edges in G2G with caveats (e.g., `role:{r}#org_member → role:{r}#checked_user [check_user_attributes]`) are first-class |
| `role#can_access` intersection elimination | Schema-time analysis detects `checked_user ⊆ org_member` and rewrites the intersection as a union, leaving only one true intersection node |
| Incremental safety on restart | `ZedToken` checkpoints persist with every applied event |

### Storage Footprint

| Index | Size | Per |
|---|---|---|
| `m2g` | ~ \|leaf groups containing user\| × bitmap overhead | user |
| `g2g_descendants` | ~ \|reachable groups\| × bitmap overhead | group |
| `g2g_ancestors` | ~ \|reverse-reachable groups\| × bitmap overhead | group |
| `intersection_members` | ~ \|intersection member count\| × bitmap overhead | intersection group |
| `g2g_caveat_paths` | ~ \|caveated descendants\| | group |

Roaring bitmaps compress sparse and dense membership patterns efficiently; expected per-bitmap overhead is well under one byte per set bit at scale.

### Trade-offs

- **Pre-computed intersection** trades write amplification for query simplicity. For this schema (one intersection node per group, read-heavy authz workload), this is the right call. Schemas with many intersection nodes or write-heavy workloads should evaluate lazy resolution instead.
- **Caveat path minimization** picks the cheapest valid path among multiple union branches. This is sound for `OR` semantics — any successful path satisfies — but the checker must still evaluate the returned caveats with the actual request context.
- **Reverse M2G** is maintained only for leaf groups feeding intersection inputs. For schemas without intersections, this index is unnecessary.

---

## References

- [Zanzibar: Google's Consistent, Global Authorization System](https://research.google/pubs/pub48190/) — original Leopard description (§3.2.5)
- [SpiceDB Documentation](https://authzed.com/docs)
- [Roaring Bitmaps](https://roaringbitmap.org/)
