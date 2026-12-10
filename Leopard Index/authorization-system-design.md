# Centralized Authorization Platform: Design Document

| | |
|---|---|
| **Status** | Draft v2 (for review) |
| **Last updated** | 2026-12-10 |
| **Scope** | Phase 1 (Check), Phase 2 (List APIs), Phase 3 (deep hierarchy) |
| **Decision summary** | Leopard-style roaring-bitmap index in Redis, conditions in a CEL subset, evaluation embedded at the edge; no graph engine on the hot path |

---

## Table of contents

0. [Summary](#0-summary)
1. [Goals, non-goals and SLOs](#1-goals-non-goals-and-slos)
2. [Authorization model](#2-authorization-model)
3. [Architecture](#3-architecture)
4. [Data model](#4-data-model)
5. [Conditions: CEL subset compiled to bitmap algebra](#5-conditions-cel-subset-compiled-to-bitmap-algebra)
6. [APIs and algorithms](#6-apis-and-algorithms)
7. [Phase 3: document → folder → project → group → user](#7-phase-3-document--folder--project--group--user)
8. [Replication, consistency and revocation](#8-replication-consistency-and-revocation)
9. [Performance budget and capacity](#9-performance-budget-and-capacity)
10. [Availability and failure modes](#10-availability-and-failure-modes)
11. [Engine evaluation (with evidence)](#11-engine-evaluation-with-evidence)
12. [Decision and alternatives considered](#12-decision-and-alternatives-considered)
13. [Rollout plan](#13-rollout-plan)
14. [Open questions](#14-open-questions)
15. [References](#15-references)

---

## 0. Summary

- **Source of truth:** PostgreSQL in the central cluster. Every change is written with a transactional outbox, captured by CDC, and published to a durable, ordered log.
- **Read model:** a **Leopard-style precomputed index** [1] made of **roaring bitmaps** [2][3][4], stored in Redis. It is built centrally and fanned out to every edge Redis cluster by an edge applier that consumes the log. The existing group→member roaring bitmaps and the string↔uint32 dictionaries are **kept and extended**. They are the foundation of the Phase 2 list APIs.
- **Conditions** on every layer (document, folder, project, grant, group, user) are written in a **restricted subset of CEL** [11]. The subset is chosen so each condition can be:
  1. evaluated for one user in microseconds (Check), and
  2. compiled into bitmap set algebra over attribute bitmaps (ListUsers), with request-context terms (e.g. `in office`) left as a **residual**.
- **Evaluation is embedded** in a stateless Edge AuthZ Service (cel-go + CRoaring/roaring-go), next to the edge Redis. Check needs no WAN hop and no extra PDP hop.
- **Phase 3 needs no API change.** Only the projector changes: it flattens the folder/project hierarchy into per-group document bitmaps and per-condition "gate" bitmaps.
- **Graph engines** (OpenFGA, SpiceDB) and **general policy engines** (OPA, Cerbos, Cedar) were evaluated (§11). None of them serves list APIs over *our* replicated data plane at sub-10 ms without adopting its own datastore. The design borrows their best ideas instead: Zanzibar's Leopard index and consistency tokens [1], Uber's CEL conditions with locally evaluated policies [6], and Airbnb's and Carta's write-time denormalization [7][9][10].

---

## 1. Goals, non-goals and SLOs

### 1.1 Functional goals

| Phase | Capability |
|---|---|
| 1 | `Check(user, action, document, context)` over **document → group → user**, with conditions on each layer (e.g. *department = IT ∧ not in Redis team ∧ full-time ∧ in office*). |
| 2 | `ListDocuments(user, action, context)` and `ListUsers(document, action)`. Both are paginated, scalable, highly available and fast. |
| 3 | Deeper hierarchy: **document → folder (nested) → project → group → user**, with conditions on each layer and inheritance down the tree. |

### 1.2 Non-goals

- Authentication and identity proofing (IdP / SSO).
- Being the HR source of truth. Attributes are *ingested* from the HRIS/IdP.
- Full-text search. List APIs return permitted ID sets that a search tier can intersect with.

### 1.3 SLOs (proposed)

| Operation | p50 | p99 | Notes |
|---|---|---|---|
| Check | ≤ 2 ms | **≤ 10 ms** (target 4 ms) | measured at the edge AuthZ service |
| BatchCheck (≤ 100 docs) | ≤ 4 ms | ≤ 15 ms | |
| ListDocuments, first page of 100 | ≤ 8 ms | ≤ 25 ms | ≤ 10 ms p99 when the per-user result is cached |
| ListUsers, first page of 100 | ≤ 8 ms | ≤ 25 ms | |
| Revocation propagation (commit → all edges) | ≤ 500 ms | ≤ 2 s | negative conditions make this security-relevant (§8.4) |
| Edge availability | | 99.99% | edges keep serving read-only during a central outage, within staleness bounds |

As a reference point, Zanzibar reports p95 latency under 10 ms and availability above 99.999% at Google scale [1]. Carta reports sub-10 ms checks with a Zanzibar-derived design [10].

---

## 2. Authorization model

### 2.1 Entities and relations

```mermaid
graph LR
  U[user] -- member_of --> G[group]
  G -- granted action on --> D[document]
  G -. "phase 3: granted on" .-> P[project]
  G -. "phase 3: granted on" .-> F[folder]
  P -. contains .-> F
  F -. "contains (nested)" .-> F
  F -. contains .-> D
```

- **Phase 1–2:** grants link `group → document` (per action, optionally with a grant-edge condition).
- **Phase 3:** grants can attach at any container (project, folder) or at a document. Access is inherited down the tree.

### 2.2 Condition taxonomy (key design decision)

Conditions are split by **where their inputs come from**, because that decides whether they can be precomputed.

| Class | Examples | Source | Evaluated in Check | Usable in List APIs |
|---|---|---|---|---|
| **Static subject attributes** | department, teams, employment_type, clearance | HRIS/IdP → Postgres → Redis | CEL against the user's attribute hash | **Yes**, compiled to attribute bitmaps |
| **Static resource attributes** | classification, region | Postgres → Redis | CEL | **Yes**, compiled to resource bitmaps |
| **Request context** | in office, time of day, device posture, network | request, signed by the gateway | CEL against `ctx` | ListDocuments: yes (the single requesting user's context is known). ListUsers: **no**, returned as a residual |

**Rule:** a request-context attribute is **never cached or replicated**. Location must come from a trusted signal (a gateway-signed claim derived from office egress ranges, device posture or badge events with a short TTL), never from a client header.

### 2.3 Semantics

`allowed(u, a, d)` holds iff:

1. there is a **grant path** `d ⇐ container* ⇐ (grant g, edge condition c_e) ⇐ group ∋ u`;
2. **every gate condition** on every node of `d`'s ancestor chain (document, folders, project) holds;
3. the grant-edge condition `c_e` and the group or membership condition hold; and
4. **no deny rule** matches (deny overrides allow).

The running example, as a document-level gate:

```cel
P.department == "IT"
  && !("redis" in P.teams)
  && P.employment_type == "full_time"
  && ctx.location == "office"
```

---

## 3. Architecture

```mermaid
flowchart TB
  subgraph Central["Central cluster"]
    ADM[AuthZ Admin API] --> PG[(PostgreSQL<br/>source of truth + outbox)]
    HR[HRIS / IdP / SCIM] --> ADM
    PG -- CDC (Debezium outbox) --> LOG[[Durable ordered log<br/>Kafka / Redpanda / JetStream]]
    LOG --> PROJ[Central Projector<br/>computes bitmap deltas,<br/>flattened indexes]
    PROJ -- "index deltas topic" --> LOG
    PROJ --> CR[(Central Redis Cluster<br/>full index + dictionaries)]
    GIT[Policy repo: CEL conditions] -- CI: lint, test, compile --> BUN[(Policy bundles<br/>S3 / OCI)]
  end

  subgraph Edge["Each edge region"]
    APP[Apps / API gateway<br/>PEP] -- gRPC --> EAS[Edge AuthZ Service<br/>cel-go + roaring, L1 cache]
    EAS --> ER[(Edge Redis Cluster<br/>read-only index replica)]
    EAP[Edge Applier<br/>single writer per key] --> ER
  end

  LOG -- "index deltas (WAN)" --> EAP
  BUN -- pull + verify signature --> EAS
  EAS -. "fallback: lag too high / miss" .-> CR
```

**Components**

| Component | Responsibility |
|---|---|
| Admin API | Validated writes (grants, memberships, containers, attribute overrides). Writes rows and outbox events in the same transaction. |
| CDC + log | Turns the outbox into an ordered event stream, partitioned by entity key. Retained long enough for edge replay (e.g. 7 days) plus compacted snapshots. |
| Central Projector | Pure function from source events to **index deltas**: bitmap add/remove/replace, dictionary entries, flattened hierarchy bitmaps. Publishes deltas to a second topic, so edges never recompute. |
| Central Redis | Full index. Used for rebuilds, as a fallback read path, and by central services. |
| Edge Applier | Consumes index deltas and applies them idempotently by version. Exactly one writer per key (keyed partitions). |
| Edge AuthZ Service | Stateless. Serves Check, BatchCheck, ListDocuments and ListUsers. Embeds CEL and roaring. Holds an L1 cache of deserialized hot bitmaps. |
| Policy pipeline | Lints, tests and compiles CEL conditions; produces signed, versioned bundles. |

**Why log-based fan-out instead of Redis-to-Redis replication?** OSS Redis Cluster has no cross-cluster replication. A log gives ordering per key, replay after edge outages, a measurable lag watermark, and the same mechanism for N edges. The pattern is the same one Zanzibar (changelog-driven Leopard updates [1]) and Facebook TAO (asynchronously replicated, read-optimized regional caches [18]) rely on.

---

## 4. Data model

### 4.1 PostgreSQL (source of truth)

```sql
-- identities & attributes
CREATE TABLE principals (
  id           BIGSERIAL PRIMARY KEY,
  ext_id       TEXT UNIQUE NOT NULL,          -- e.g. employee id / email
  uid32        INTEGER UNIQUE NOT NULL,       -- dense id for bitmaps (never reused)
  department   TEXT, employment_type TEXT, status TEXT,
  version      BIGINT NOT NULL DEFAULT 1,
  deleted_at   TIMESTAMPTZ
);
CREATE TABLE principal_teams (principal_id BIGINT, team TEXT, PRIMARY KEY (principal_id, team));

-- groups
CREATE TABLE groups (id BIGSERIAL PRIMARY KEY, ext_id TEXT UNIQUE, gid32 INTEGER UNIQUE NOT NULL,
                     gate_condition TEXT NULL);              -- named condition id
CREATE TABLE group_members (group_id BIGINT, principal_id BIGINT,
                            valid_from TIMESTAMPTZ, valid_to TIMESTAMPTZ,
                            PRIMARY KEY (group_id, principal_id));

-- resource tree (phase 3; phase 1-2 use only kind='document')
CREATE TABLE nodes (
  id           BIGSERIAL PRIMARY KEY,
  ext_id       TEXT UNIQUE NOT NULL,
  kind         TEXT CHECK (kind IN ('project','folder','document')),
  parent_id    BIGINT NULL REFERENCES nodes(id),
  nid32        INTEGER UNIQUE NOT NULL,       -- documents: dense doc id space
  gate_condition TEXT NULL,                   -- inherited by all descendants
  version      BIGINT NOT NULL DEFAULT 1
);

-- grants: group -> node (any level), per action, optional edge condition
CREATE TABLE grants (
  node_id      BIGINT, group_id BIGINT, action TEXT,
  edge_condition TEXT NULL,
  effect       TEXT CHECK (effect IN ('allow','deny')) DEFAULT 'allow',
  PRIMARY KEY (node_id, group_id, action)
);

-- transactional outbox
CREATE TABLE outbox (id BIGSERIAL PRIMARY KEY, aggregate TEXT, aggregate_id TEXT,
                     type TEXT, payload JSONB, created_at TIMESTAMPTZ DEFAULT now());
```

Condition **expressions** live in the policy repo (Git). Rows reference them by **name** (`it_fulltime_office_v3`). This keeps policy reviewable and testable, and bounds the number of distinct conditions, which the list algorithms rely on (§6.3).

### 4.2 ID dictionaries (keep, with hardening)

Roaring bitmaps index `uint32` values, so the existing string↔uint32 dictionaries stay. Harden them:

| Rule | Why |
|---|---|
| Allocate IDs **centrally** (Postgres sequence / `uid32` column) and replicate the mapping as deltas | Every edge must agree on every ID |
| **Never reuse** an ID; tombstone it | A stale bitmap at a lagging edge would otherwise grant a deleted user's access to a new user |
| Store as **bucketed HASHes**: `dict:{type}:s2i:{crc16(s) % 1024}` and `dict:{type}:i2s:{id >> 12}` | A plain SET cannot hold a mapping. Bucketing avoids big keys and spreads load across slots |
| **Dense, sequential allocation**; for documents, allocate **ID blocks per project** (e.g. 65,536-ID blocks) | Dense IDs compress well. Subtree-local IDs turn hierarchy bitmaps into roaring **run containers** [3], which are tiny |
| Separate ID spaces per type (user, group, document, container) | Each type gets its own dense universe |
| Use 64-bit roaring (treemap) only if a type can exceed 2³² | Keeps the common path on 32-bit |

### 4.3 Redis keyspace

Bitmap values use the portable roaring serialization format [21], so every language binding reads the same bytes. `{…}` marks a cluster hash tag where co-location matters.

| Key | Type | Value | Phase |
|---|---|---|---|
| `u:{uid}:attr` | HASH | department, employment_type, teams (CSV), status, `ver` | 1 |
| `u:{uid}:g` | STRING (roaring) | groups of user (reverse of `g:*:m`) | 1 |
| `g:{gid}:m` | STRING (roaring) | members of group (**existing**) | 1 |
| `g:{gid}:meta` | HASH | gate condition, `ver` | 1 |
| `n:{nid}:gr:{action}` | HASH | `gid → edge_condition` (grants on node) | 1 |
| `n:{nid}:meta` | HASH | gate condition, parent, kind, `ver` | 1 |
| `g:{gid}:d:{action}:{cid}` | STRING (roaring) | documents granted to group under edge condition `cid` (`cid=_` for none). **Phase 3: flattened through the hierarchy** | 2 |
| `g:{gid}:dc:{action}` | SET | edge-condition IDs present for this group (index for the key above) | 2 |
| `gate:{action}:{cid}` | STRING (roaring) | documents whose ancestor chain carries gate condition `cid` | 2 |
| `gate:{action}:_list` | SET | all gate conditions in use for this action | 2 |
| `a:{attr}:{value}` | STRING (roaring) | users with attribute value (e.g. `a:dept:IT`, `a:team:redis`, `a:emp:full_time`) | 2 |
| `a:_all` / `a:_deleted` | STRING (roaring) | universe of active users / tombstoned IDs (a safety mask) | 2 |
| `n:{did}:anc` | STRING | ancestor node IDs, document → project (packed uint32s) | 3 |
| `n:{nid}:desc` | STRING (roaring) | all document IDs under a container (transitive) | 3 |
| `dict:*` | HASH | ID dictionaries (§4.2) | 1 |
| `sync:watermark` | HASH | `{offset, commit_ts, policy_version}` | 1 |

### 4.4 Large bitmaps

Roaring splits the 32-bit space into 2¹⁶ chunks. Each chunk is stored as a sorted 16-bit array (≤ 4,096 values), a 65,536-bit bitmap (8 KB), or run-length runs [2][3]. So:

- Typical groups (< 10k members) serialize to well under 20 KB.
- **Chunked keys:** when a bitmap serializes above about 64 KB, store it as `key:{hi16}` per chunk, plus a manifest. Edge read-modify-write then touches ≤ 8 KB, and large keys spread across slots.
- **L1 cache:** the Edge AuthZ Service keeps deserialized hot bitmaps in an in-process LRU, keyed by `(key, ver)` and invalidated by applier pub/sub messages. CRoaring and roaring-go can operate on the serialized buffer without full deserialization ("frozen" or buffer views) [4][21].

---

## 5. Conditions: CEL subset compiled to bitmap algebra

### 5.1 Why CEL

CEL is non-Turing-complete, side-effect-free and designed for linear-time evaluation [11]. It is already the condition language of Kubernetes admission policies [12], Google Cloud IAM Conditions [13], and Uber's Charter ABAC system, where policies are distributed to hosts and evaluated locally by a library [6]. cel-go supports **partial evaluation with unknowns**, which yields residual expressions [11]. That is the mechanism used for ListUsers.

### 5.2 The indexable subset

The policy CI rejects any condition attached to a list-enabled action that falls outside this grammar:

| Construct | Example | Bitmap compilation |
|---|---|---|
| Equality on an indexed scalar | `P.department == "IT"` | `a:dept:IT` |
| Membership in an indexed list attribute | `"redis" in P.teams` | `a:team:redis` |
| Set membership | `P.employment_type in ["full_time","intern"]` | `a:emp:full_time ∪ a:emp:intern` |
| Negation | `!(...)` | `a:_all \ (...)` |
| Conjunction / disjunction | `&&`, `\|\|` | `∩`, `∪` |
| Context terms | `ctx.location == "office"` | **unknown** → residual |
| Anything else (ranges, string functions, arithmetic) | `P.tenure_days > 365` | **rejected**. Precompute a derived attribute instead (`tenure_bucket = "gt1y"`) |

Range conditions are handled by **derived attributes** computed in the projector, so the condition language stays indexable.

### 5.3 Compilation example

```text
cond it_fulltime_office_v3:
  P.department == "IT" && !("redis" in P.teams) && P.employment_type == "full_time"
  && ctx.location == "office"

static part   →  a:dept:IT ∩ (a:_all \ a:team:redis) ∩ a:emp:full_time
residual      →  ctx.location == "office"
```

The compiler reuses cel-go's checked AST. Partial evaluation marks `ctx.*` as unknown, and the residual is serialized back to CEL text for the caller.

Partial evaluation for an OR containing an unknown (`A || ctx.x`): the definitely-permitted set is `bitmap(A)`; every other user is **conditionally** permitted with residual `ctx.x`. The ListUsers response carries both (§6.4).

### 5.4 Evaluation for a single user (Check, ListDocuments)

When the subject is known, every static attribute is known, so the condition is simply evaluated by cel-go against `u:{uid}:attr` and the request context. Compiled programs are cached per `(condition, policy_version)`. Evaluation takes microseconds.

---

## 6. APIs and algorithms

All APIs return `rev` (the edge watermark offset) and accept an optional `min_rev` for read-your-writes (§8.3).

### 6.1 Check

```text
Check(user, action, doc, ctx):
  uid, did   := dict lookups (L1-cached)
  pipeline (≤2 round trips, parallel across slots):
     attrs     := HGETALL u:{uid}:attr
     ugroups   := GET u:{uid}:g                     # roaring
     path      := [did] (+ GET n:{did}:anc in phase 3)
     grants    := HGETALL n:{x}:gr:{action}  for x in path
     gates     := HGET n:{x}:meta gate      for x in path
  if any deny grant ∩ ugroups ≠ ∅: DENY
  for every gate g on path:           if !cel(g, attrs, ctx): DENY
  for (gid, edgeCond) in grants where gid ∈ ugroups:
       if cel(edgeCond, attrs, ctx) && cel(groupGate(gid), attrs, ctx): ALLOW
  DENY                                  # fail closed on any missing key
```

Cost: 2 parallel Redis round trips (~0.5–1.5 ms in the same AZ) plus a handful of CEL evaluations (µs). Group gates are folded into the same pipeline.

### 6.2 BatchCheck

The same algorithm, with the user lookups shared and the per-document reads pipelined. For more than about 100 documents, compute `ListDocuments` once and test membership in the bitmap instead.

### 6.3 ListDocuments(user, action, ctx)

This is the key idea: **condition-partitioned bitmaps**. A user's permitted set is built from per-group bitmaps partitioned by edge condition, minus the gate bitmaps whose condition the user fails. Each *distinct condition* is evaluated **once per request**, never once per document.

```text
ListDocuments(user, action, ctx, cursor, limit):
  attrs   := HGETALL u:{uid}:attr
  groups  := GET u:{uid}:g
  allow   := ∅
  for gid in groups:                                   # pipelined
     if !cel(groupGate(gid), attrs, ctx): continue
     for cid in SMEMBERS g:{gid}:dc:{action}:
        if cid == "_" or cel(cid, attrs, ctx):
           allow |= GET g:{gid}:d:{action}:{cid}
  for cid in SMEMBERS gate:{action}:_list:             # bounded: named conditions
     if !cel(cid, attrs, ctx):
        allow -= GET gate:{action}:{cid}
  allow -= denyBitmap(user, action)
  page := allow.iterator().advanceIfNeeded(cursor).take(limit)
  return hydrate(page via dict i2s HMGET), nextCursor = last id + rev
```

- **Complexity:** O(|groups| × |conditions per group|) bitmap unions plus O(|gate conditions|) CEL evaluations and set differences. Roaring unions and differences over millions of IDs run in micro- to milliseconds [2][3][4].
- **Caching:** the final `allow` bitmap is cached at L1 per `(uid, action, ctx-hash, rev, policy_version)`. Pages 2..N are then O(limit).
- **Search integration:** pass the bitmap, or check the search engine's candidate IDs against it (post-filter). For very large results, push `allow` into the search tier as a filter. This is the same trade-off SpiceDB documents for list endpoints [17].

### 6.4 ListUsers(document, action)

```text
ListUsers(doc, action, cursor, limit):
  path := [did] (+ ancestors in phase 3)
  definite := ∅ ; conditional := []                    # (bitmap, residual)
  for x in path, (gid, cid) in HGETALL n:{x}:gr:{action}:
     (S, R) := compile(cid) ∧ compile(groupGate(gid))  # static bitmap, residual
     M := GET g:{gid}:m ∩ S
     if R == true: definite |= M else conditional += (M, R)
  for x in path with gate g:
     (S, R) := compile(g)
     definite ∩= S ; conditional = [(M ∩ S, R_i ∧ R) ...]
     if R != true: move definite into conditional with residual R
  apply deny grants ; subtract a:_deleted
  return page over definite ∪ conditional, each item tagged {residual|null}
```

For the running example, every result carries `residual: ctx.location == "office"`. The system truthfully reports *who would be permitted when in the office*. It does not pretend to know other users' current locations.

### 6.5 Pagination and stability

- Cursors are `(last_id, rev)`. Roaring iterators support seeking to an ID, so a page costs O(limit) after the bitmap is built.
- If `rev` advances between pages, the service either serves from the L1 snapshot it already built for that `rev` (preferred) or restarts with the new `rev` and a flag. This mirrors Zanzibar's snapshot reads at a consistency token [1].

---

## 7. Phase 3: document → folder → project → group → user

### 7.1 Approach: flatten at write time (Leopard-style)

Zanzibar's Leopard index flattens nested group structure into sets maintained incrementally from the changelog, so that deep checks become set intersections [1]. Carta describes the same structure as actor and object index sets (Zanzibar's Member2Group and Group2Group) for its sub-10 ms checks [10]. Airbnb's Himeji similarly shifts read fan-out to the write path [7].

This design flattens along **both axes**:

| Index | Definition | Maintained when |
|---|---|---|
| `n:{container}:desc` | all documents under a container (transitive) | document create/move, folder move |
| `n:{did}:anc` | ancestor chain of a document | document or folder move |
| `g:{gid}:d:{action}:{cid}` | ⋃ `desc(c)` over containers `c` granted to `gid` with edge condition `cid`, plus direct document grants | grant change, subtree change under a granted container |
| `gate:{action}:{cid}` | ⋃ `desc(n)` over nodes `n` whose gate is `cid` | gate change, subtree change |
| `g:{gid}:m` (nested groups, if added) | transitive members | membership change; same idea as Leopard's flattening [1] |

**The API algorithms in §6 do not change.** Phase 3 is a projector-only change.

### 7.2 Why not materialize user × document?

Per-user permitted-document sets explode on writes: adding one document to a project granted to a 50k-member group would update 50k keys. Keeping the index **per group and per condition** means:

| Write | Keys touched |
|---|---|
| User joins or leaves a group | `g:{gid}:m`, `u:{uid}:g` (2 keys) |
| User attribute changes | `u:{uid}:attr` + a few `a:*` bitmaps |
| Document created in a folder | `desc` of its ancestors + `g:*:d:*` of groups granted on those ancestors + affected `gate:*` |
| Folder moved | subtree `desc` difference applied to old and new ancestor chains and to the grant/gate bitmaps that cover them (rare; done in one projector transaction with a version bump) |
| Grant added on a project | one `g:{gid}:d:{action}:{cid}` ∪= `desc(project)` |

With **per-project document ID blocks** (§4.2), `desc(project)` is a few run containers, so these unions are nearly free [3].

### 7.3 Check in Phase 3

`n:{did}:anc` gives the path (depth is typically ≤ 10). Grants and gates on the path are fetched in **one pipelined batch**, so Check stays at 2 round trips. An optional alternative is a membership test against `g:{gid}:d:{action}:{cid}` for each of the user's groups, which is independent of depth.

---

## 8. Replication, consistency and revocation

### 8.1 Delta format

```json
{ "key": "g:812:m", "op": "add|remove|replace|hset|hdel",
  "ids": [10042, 10043], "chunk": 0, "ver": 99127, "rev": 55120331 }
```

- The projector computes deltas once. Edges only apply them, so they never recompute.
- **Single writer per key:** deltas are partitioned by key, and each edge applier partition owns its keys. Read-modify-write on a roaring value is guarded by a version CAS (a small Lua script compares `ver` before `SET`).
- **Idempotence:** a delta is skipped if `ver ≤ stored ver`.

### 8.2 Rebuild and reconciliation

- **Full rebuild:** write `gen:{N}:*` from a central snapshot, replay from the snapshot offset, then atomically flip `current_gen`.
- **Continuous reconciliation:** a background job compares `xxhash(serialized)` of each key between central and edge, and enqueues `replace` deltas on mismatch. Airbnb's co-hosting system uses the same detect-and-repair loop against the source of truth for eventual consistency [8].

### 8.3 Consistency tokens

Each response returns `rev`. Writers receive the commit `rev` from the Admin API, and a caller needing read-your-writes passes `min_rev`. If `edge.watermark < min_rev`, the edge waits up to 50 ms, then forwards the request to central. This is modeled on Zanzibar's zookies [1].

### 8.4 Revocation and negative conditions

"Not in the Redis team" means a delayed event **grants** access that should be revoked. Mitigations:

1. **Priority lane:** removals and negative-attribute changes go to a high-priority topic.
2. **Lag guard:** if `now − watermark.commit_ts > T` (e.g. 10 s), actions marked `sensitive` fail closed or forward to central. Others keep serving and report a metric.
3. **Safety masks:** `a:_deleted` and per-action deny bitmaps are applied last in every algorithm.
4. **Fail closed** on any missing key or dictionary entry.

---

## 9. Performance budget and capacity

### 9.1 Check latency budget (p99, same AZ)

| Step | Budget |
|---|---|
| PEP → Edge AuthZ Service (gRPC, same AZ / sidecar) | 0.5–1 ms |
| Redis: 2 pipelined round trips | 1–2 ms |
| CEL (pre-compiled, a few conditions) | < 0.1 ms |
| Roaring ops / deserialization (L1 hit ≈ 0) | < 0.3 ms |
| Overhead | ~0.5 ms |
| **Total** | **≈ 3–4 ms** (10 ms SLO leaves headroom) |

### 9.2 Size estimates (illustrative)

| Object | Assumption | Serialized size |
|---|---|---|
| Group, 1k members, dense IDs | array containers | ~2 KB |
| Group, 1M members | ≤ 16 bitmap containers | ≤ ~128 KB (chunked keys) |
| `a:dept:IT` in 200k employees | ≤ 4 chunks | ≤ 32 KB, usually far less |
| `desc(project)` with block-allocated doc IDs | run containers | tens of bytes per contiguous block |

Roaring's published results show roughly 2× better compression than RLE formats (WAH, Concise) and up to 900× faster intersections [2]. Run containers improve compression further on sorted data [3].

### 9.3 Load tests to run before GA

- Check at 3× peak QPS with a cold L1.
- ListDocuments for a "power user" in 500 groups, 200 gate conditions and 10M documents.
- Folder move of a 1M-document subtree: projector throughput and edge lag.
- Edge rebuild time from snapshot.

---

## 10. Availability and failure modes

| Failure | Behavior |
|---|---|
| Central Postgres / projector down | Edges keep serving from the last applied state. Writes are queued or rejected at the Admin API. The lag guard applies to `sensitive` actions. |
| WAN partition to an edge | Same as above, for that edge only. The applier resumes from its committed offset. |
| Edge Redis shard failover | Replica promotion. The AuthZ service retries once, then forwards to a neighbor edge or central (latency SLO violated, availability kept). `sensitive` actions fail closed. |
| Edge AuthZ Service instance loss | Stateless; the load balancer reroutes. L1 warms in seconds. |
| Bad policy bundle | Signed bundles roll out by canary percentage with automatic rollback on error-rate or decision-diff alerts. The previous bundle stays loaded. |
| Corrupted / divergent key | Reconciliation detects it and replaces the key (§8.2). |
| Dictionary miss | Deny, and emit a metric (never guess). |

---

## 11. Engine evaluation (with evidence)

### 11.1 Criteria

1. **Check latency** inside a 10 ms budget at the edge.
2. **Conditions on every layer**, including negation and request context.
3. **List APIs**: native, or via partial evaluation / query planning that we can compile to bitmaps.
4. **Fit with our data plane** (Postgres → Redis → edge Redis) instead of requiring its own store.
5. **Analyzability, tooling and governance.**

### 11.2 Matrix

| | CEL (cel-go) | Cerbos | OPA (Rego) | Cedar | OpenFGA | SpiceDB |
|---|---|---|---|---|---|---|
| Category | expression language | stateless PDP (YAML + CEL) | general policy engine | policy language + engine | Zanzibar-style ReBAC server | Zanzibar-style ReBAC server |
| Owns relationship data | no | no | optional (in memory) | no | **yes** | **yes** |
| Check latency | µs (in-process) | sub-ms + local hop | sub-ms to ms | µs to sub-ms | ms, graph/DB dependent | ms, graph/DB dependent |
| Condition expressiveness | high (in subset) | high (CEL) | very high | high, typed | CEL conditions | CEL caveats |
| Partial evaluation for list filtering | **yes** (unknowns → residual) | **yes** (`PlanResources` query plan) | **yes** (Compile API) | partial evaluation (newer, check status) | n/a (native list APIs) | n/a (native list APIs) |
| Native ListObjects / ListUsers | no | no | no | no | **yes** | **yes** (`LookupResources` / `LookupSubjects`) |
| Fits our Redis fan-out | **excellent** | excellent | fair | excellent | poor (second data plane) | poor (second data plane) |
| Formal analysis | none built in | policy tests | tests, linter | **verified (Lean, Dafny)** | model tests | schema validation |

### 11.3 Evidence per engine

**Google Zanzibar (design reference, not a product) [1]**
- A Spanner-backed global ACL system serving Calendar, Cloud, Drive, Maps, Photos and YouTube. Reports p95 under 10 ms and more than 99.999% availability.
- Contributes three ideas to this design: **consistency tokens (zookies)**, the **Leopard** flattened index for deep group structures, and changelog-driven incremental index maintenance.
- Industry adaptations validate it outside Google. Airbnb's Himeji centralizes authorization on the Zanzibar model and moves read fan-out to the write path [7]. Carta's AuthZ reaches sub-10 ms checks using Member2Group/Group2Group-style index sets [9][10]. Airbnb also exposes "allowed resources per user" and "allowed users per resource" patterns on top of its system [8].

**CEL [11][12][13][6]**
- Specified by Google and used for Kubernetes admission policies [12] and Google Cloud IAM Conditions [13].
- Uber's Charter writes ABAC conditions in CEL and distributes policies to hosts for local evaluation through a library (authfx) [6]. That is the exact Phase 1 pattern here.
- *Pros:* tiny, fast, safe; partial evaluation enables bitmap compilation.
- *Cons:* only a language. Policy packaging, testing, audit and rollout must be built (≈ the "policy pipeline" in §3).

**Cerbos [14]**
- An open-source, stateless PDP with YAML policies and CEL conditions. It is actively released; v0.54.0 (July 2026) brought faster evaluation and logs CEL runtime errors in audit entries.
- `PlanResources` returns a filter plan that can be translated to queries, which is useful for list APIs. The in-process WASM "embedded PDP" pulls bundles from Cerbos Hub, a commercial component.
- *Pros:* best authoring and testing experience among the policy engines; derived roles fit group-based grants.
- *Cons:* a second evaluator next to our bitmap compiler (the two must agree semantically); an extra local hop unless the commercial ePDP is used.

**OPA / Rego [15]**
- CNCF graduated; the widest ecosystem; partial evaluation via the Compile API.
- **Governance note:** in August 2025 OPA's creators and much of Styra's team joined Apple. The project stays CNCF-governed with unchanged maintainers and license, and Styra's commercial products were open-sourced [15].
- *Pros:* maximum expressiveness and ecosystem.
- *Cons:* Rego is the hardest of the options to review. Large relationship data in OPA memory scales poorly. Roadmap risk is higher than before 2025.

**Cedar [5]**
- AWS's policy language (OOPSLA 2024). Its design was formally modeled and its key properties proven in Lean; its Rust implementation is differentially tested against the models.
- It powers Amazon Verified Permissions and Verified Access.
- The paper's comparison against OpenFGA and Rego finds Cedar policies at least as readable (subjectively) and its performance much better (objectively) [5].
- Its `principal in Group` / `resource in Folder` hierarchy matches Phase 3 naturally.
- *Pros:* speed, safety, policy analysis (e.g. prove "no contractor can ever view a full-time-only folder").
- *Cons:* smaller ecosystem; the Go port trails Rust; you build distribution and the PDP service yourself.

**OpenFGA [16][19]**
- A Zanzibar-style ReBAC server with **native ListObjects and ListUsers** (ListUsers since v1.5.4) and CEL conditions.
- Auth0 (Feb 2026) describes ListObjects as a graph traversal it optimized into a streaming pipeline [19]; the managed service bounds ListUsers by a time budget [16]. That shows list cost scales with graph fan-out.
- *Pros:* list APIs out of the box; good modeling DSL.
- *Cons:* its own tuple store and datastore duplicate our Postgres → Redis plane; list latency depends on graph shape rather than a fixed bitmap cost.

**SpiceDB [17]**
- A Zanzibar implementation with caveats (CEL), ZedTokens and multi-region backends.
- AuthZed's own guidance: use `LookupResources` when a user can access fewer than about 10,000 resources; beyond that, use `CheckBulkPermissions` or **Materialize**, its Leopard-inspired precomputed permission sets (early access on the commercial Dedicated offering) [17].
- That guidance supports this design's choice: at scale, list APIs need a **precomputed index**.

### 11.4 Takeaways

1. Every large-scale reference system that serves list queries fast uses a **precomputed, denormalized index**: Leopard [1], Himeji [7], Carta [10], Materialize [17]. We already have the right primitive in Redis (roaring bitmaps).
2. **Conditions** are best expressed in a small, analyzable language with **partial evaluation**. CEL is the most widely deployed such language among tech giants [6][12][13].
3. Adopting a graph engine would add a second source of relationship truth and still require a Materialize-like layer for our list SLOs.

---

## 12. Decision and alternatives considered

### 12.1 Decision

| Concern | Choice |
|---|---|
| Condition language | **CEL indexable subset** (§5.2), named conditions in Git |
| Evaluator | **cel-go embedded** in the Edge AuthZ Service (single evaluator for Check and List) |
| Index | **Roaring bitmaps in Redis**, Leopard-style, per group × action × condition (keep existing bitmaps and dictionaries) |
| Fan-out | Outbox → CDC → log → central projector → index-delta topic → edge appliers |
| Consistency | `rev` tokens, `min_rev`, lag guard, fail closed |
| Phase 3 | Projector flattens hierarchy into the same keys; no API changes |

### 12.2 Alternatives

| Alternative | When it would win | Why not now |
|---|---|---|
| **Cerbos** for Check (+ `PlanResources` translated to bitmaps) | The team wants turnkey policy tooling and audit, and is willing to keep two evaluators in lockstep | Divergence risk between the Cerbos evaluator and our bitmap compiler; an extra hop |
| **Cedar** as the condition language | Formal policy analysis becomes a compliance requirement | Ecosystem and Go maturity; would need the same bitmap compiler over Cedar's AST |
| **OpenFGA / SpiceDB** as the system of record | Arbitrary user-to-object sharing graphs, unbounded depth, or a need for strict global causal consistency | Duplicates the data plane; list latency is graph-dependent; fast lists at scale still need a Materialize-type layer |
| **OPA** | Policies must also cover infrastructure (Kubernetes, Terraform, API gateway) under one language | Rego review cost; data scaling; governance shift |
| **Materialize user × document** | Extremely read-heavy with tiny groups | Write amplification on large groups (§7.2) |

**Triggers to revisit:** user-defined sharing between arbitrary objects; hierarchy depth > 20 or a DAG with heavy fan-in; more than 10⁴ distinct conditions per action; a regulatory need for proofs over policies.

---

## 13. Rollout plan

| Milestone | Deliverables | Exit criteria |
|---|---|---|
| M1: foundations | Postgres schema, outbox, CDC, log, ID dictionaries hardened (never reuse, bucketed), policy pipeline (CEL lint, tests, signed bundles) | Replays reproduce central Redis byte-for-byte |
| M2: Phase 1 Check | Edge appliers, Edge AuthZ Service, Check/BatchCheck, lag guard, audit stream | p99 ≤ 10 ms at 3× peak; shadow mode with 0 unexplained decision diffs vs. legacy |
| M3: Phase 2 Lists | Attribute bitmaps, condition-partitioned group→document bitmaps, gate bitmaps, CEL→bitmap compiler, ListDocuments/ListUsers, pagination | List p99 ≤ 25 ms; property tests: `ListUsers(d) ∋ u ⇔ Check(u,d)` on random data |
| M4: Phase 3 hierarchy | Node tree, `desc`/`anc` indexes, flattened grants and gates, per-project ID blocks | Folder move of a 1M-document subtree within the propagation SLO |
| M5: hardening | Reconciliation, chaos tests (edge isolation, shard failover), runbooks | Game days passed |

**Correctness guardrail:** a continuous **differential tester** samples `(user, doc)` pairs and asserts that Check, ListDocuments and ListUsers agree with a slow reference evaluator that runs directly on Postgres.

---

## 14. Open questions

1. What signal is authoritative for `ctx.location` (egress IP, device posture, badge)? What is its freshness TTL?
2. What revocation SLO does security require for `sensitive` actions: 2 s, or stricter?
3. Expected scale: number of documents (do we exceed 2³² per type?), groups per user (p99), gate conditions per action.
4. Are the existing string↔uint32 tables HASH-based? (A plain SET cannot store a mapping.) Do they ever reuse IDs?
5. Do we need deny grants in Phase 1, or only allow?
6. Should ListUsers include conditionally-permitted users by default, or only on request?

---

## 15. References

1. R. Pang et al., **"Zanzibar: Google's Consistent, Global Authorization System,"** USENIX ATC 2019. https://www.usenix.org/conference/atc19/presentation/pang
2. S. Chambi, D. Lemire, O. Kaser, R. Godin, **"Better bitmap performance with Roaring bitmaps,"** Software: Practice and Experience, 2016. arXiv:1402.6407. https://arxiv.org/abs/1402.6407
3. D. Lemire et al., **"Consistently faster and smaller compressed bitmaps with Roaring,"** Software: Practice and Experience, 2016. arXiv:1603.06549. https://arxiv.org/abs/1603.06549
4. D. Lemire et al., **"Roaring Bitmaps: Implementation of an Optimized Software Library,"** Software: Practice and Experience, 2018. arXiv:1709.07821. https://arxiv.org/abs/1709.07821
5. J. W. Cutler et al., **"Cedar: A New Language for Expressive, Fast, Safe, and Analyzable Authorization,"** Proc. ACM Program. Lang. (OOPSLA), 2024. https://doi.org/10.1145/3649835 · arXiv:2403.04651
6. Uber Engineering, **"Attribute-Based Access Control at Uber"** (Charter, authfx, CEL), 2023. https://www.uber.com/blog/attribute-based-access-control-at-uber/
7. Airbnb Engineering, **"Himeji: A Scalable Centralized System for Authorization at Airbnb,"** 2021. https://medium.com/airbnb-engineering/himeji-a-scalable-centralized-system-for-authorization-at-airbnb-341664924574
8. Airbnb Engineering, **"How Airbnb Supports Co-Hosting"** (resource↔user-group associations, reconciliation). https://medium.com/airbnb-engineering/how-airbnb-supports-co-hosting-edfb11d88575
9. Carta Engineering, **"AuthZ: Carta's highly scalable permissions system,"** 2021. https://medium.com/building-carta/authz-cartas-highly-scalable-permissions-system-782a7f2c840f
10. Carta Engineering, **"User authorization in less than 10 milliseconds,"** 2021. https://medium.com/building-carta/user-authorization-in-less-than-10-milliseconds-f20d277fec47
11. Google, **Common Expression Language specification** and **cel-go**. https://github.com/google/cel-spec · https://github.com/google/cel-go
12. Kubernetes documentation, **"Common Expression Language in Kubernetes."** https://kubernetes.io/docs/reference/using-api/cel/
13. Google Cloud, **"Overview of IAM Conditions."** https://cloud.google.com/iam/docs/conditions-overview
14. Cerbos documentation and release notes. https://docs.cerbos.dev/ · Embedded PDPs: https://docs.cerbos.dev/cerbos-hub/deployments-epdp-rules · v0.54.0: https://www.cerbos.dev/blog/cerbos-pdp-v0-54-0-faster-evaluations-lower-memory-usage-and-new-store-diagnostics
15. Open Policy Agent documentation and **"Note from Teemu, Tim, and Torin to the Open Policy Agent community,"** Aug 2025. https://www.openpolicyagent.org/docs/ · https://openpolicyagent.org/blog/note-from-teemu-tim-and-torin-to-the-open-policy-agent-community-2dbbfe494371
16. OpenFGA, **Relationship queries (Check, ListObjects, ListUsers)**, ListUsers RFC, and conditions. https://openfga.dev/docs/interacting/relationship-queries · https://github.com/openfga/rfcs/blob/main/20231214-listUsers-api.md · https://openfga.dev/docs/modeling/conditions
17. AuthZed, **"Protecting a List Endpoint"** and **"AuthZed Materialize."** https://authzed.com/docs/spicedb/modeling/protecting-a-list-endpoint · https://authzed.com/docs/authzed/concepts/authzed-materialize
18. N. Bronson et al., **"TAO: Facebook's Distributed Data Store for the Social Graph,"** USENIX ATC 2013. https://www.usenix.org/conference/atc13/technical-sessions/presentation/bronson
19. Auth0 Engineering, **"Inside OpenFGA's Improved ListObjects Algorithm: A Streaming Pipeline Traversal,"** Feb 2026. https://auth0.com/blog/openfga-improved-listobjects-algorithm/
20. Debezium, **Outbox Event Router.** https://debezium.io/documentation/reference/stable/transformations/outbox-event-router.html
21. RoaringBitmap project: **CRoaring**, **roaring (Go)**, **Roaring format specification.** https://github.com/RoaringBitmap/CRoaring · https://github.com/RoaringBitmap/roaring · https://github.com/RoaringBitmap/RoaringFormatSpec
22. Teleport, **"Security Benchmarking Authorization Policy Engines: Rego, Cedar, OpenFGA & Teleport ACD."** https://goteleport.com/blog/benchmarking-policy-languages/
