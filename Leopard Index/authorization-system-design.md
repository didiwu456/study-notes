# Centralized Authorization Platform: Design Document

| | |
|---|---|
| **Status** | Draft v4 (for review) |
| **Last updated** | 2026-12-10 |
| **Scope** | Phase 1 (Check), Phase 2 (List APIs), Phase 3 (deep hierarchy) |
| **Language** | ASD-STE100 Simplified Technical English |
| **Decision summary** | A Leopard-style index of roaring bitmaps in Redis. Conditions in a subset of CEL. Evaluation in a service at each edge. No graph engine in the request path. |

---

## Table of contents

0. [Summary](#0-summary)
1. [Goals, non-goals and SLOs](#1-goals-non-goals-and-slos)
2. [Authorization model](#2-authorization-model)
3. [Architecture](#3-architecture)
4. [Data model](#4-data-model)
5. [Conditions: a CEL subset that compiles to bitmap operations](#5-conditions-a-cel-subset-that-compiles-to-bitmap-operations)
6. [APIs and algorithms](#6-apis-and-algorithms)
7. [Phase 3: document → folder → project → group → user](#7-phase-3-document--folder--project--group--user)
8. [Replication, consistency and revocation](#8-replication-consistency-and-revocation)
9. [Performance budget and capacity](#9-performance-budget-and-capacity)
10. [Availability and failure modes](#10-availability-and-failure-modes)
11. [Engine evaluation (with evidence)](#11-engine-evaluation-with-evidence)
12. [Decision and alternatives](#12-decision-and-alternatives)
13. [Rollout plan](#13-rollout-plan)
14. [Open questions](#14-open-questions)
15. [References](#15-references)

---

## 0. Summary

- **Source of truth.** PostgreSQL in the central cluster keeps all permission data. Each operation writes its rows and one outbox event in the same transaction. One event records one operation, not one row. A CDC tool reads only the outbox and writes the events to a durable, ordered log.
- **Read model.** A central projector reads the log. It builds a precomputed index of roaring bitmaps [2][3][4] in Redis. This index follows the Leopard design from Zanzibar [1]. An applier at each edge reads the same log and writes the index to the edge Redis cluster.
- **Large updates.** The log sends one small message for each operation. The message contains the changed IDs as a compressed bitmap. When the bitmap is large, the message contains only a reference, and the edge downloads the bitmap from an object store. Each edge calculates the per-user keys (for example, the user→group reverse index) locally. Thus, a change to a group of 100,000 users makes one message, not 100,000 messages (§8.5).
- **ID dictionaries.** Roaring bitmaps contain uint32 values. A string↔uint32 dictionary gives each external ID one uint32 value.
- **Conditions.** Each layer can have a condition: document, folder, project, grant, group and user. All conditions use a subset of CEL [11]. The subset lets the system do two things with each condition:
  1. Evaluate it for one user in microseconds (Check).
  2. Change it into bitmap operations on attribute bitmaps (ListUsers). Request-context terms (for example, "in the office") stay as a residual expression.
- **Evaluation at the edge.** A stateless Edge AuthZ Service evaluates all requests. It contains cel-go and a roaring library. It reads only the Redis cluster in the same region. Thus, Check does not cross a wide-area network.
- **Phase 3 does not change the APIs.** Only the projector changes. It adds the folder and project levels to the per-group document bitmaps and to the per-condition "gate" bitmaps.
- **Engines.** We evaluated graph engines (OpenFGA, SpiceDB) and policy engines (OPA, Cerbos, Cedar) in §11. No engine gives list APIs on our replicated data in less than 10 ms, unless we also use its own datastore. Thus, this design uses ideas from these systems, but not the systems:
  - Zanzibar: the Leopard index and consistency tokens [1].
  - Uber: CEL conditions and local policy evaluation [6].
  - Airbnb and Carta: denormalized data that the system calculates at write time [7][9][10].

---

## 1. Goals, non-goals and SLOs

### 1.1 Functional goals

| Phase | Capability |
|---|---|
| 1 | `Check(user, action, document, context)` for **document → group → user**. Each layer can have a condition. Example: *department = IT, not in the Redis team, full-time, and in the office*. |
| 2 | `ListDocuments(user, action, context)` and `ListUsers(document, action)`. Both APIs use pages. Both APIs must be scalable, available and fast. |
| 3 | A deeper hierarchy: **document → folder (nested) → project → group → user**. Each layer can have a condition. A condition on a container applies to all items in that container. |

### 1.2 Non-goals

- Authentication and identity proofing. The IdP and SSO do this work.
- HR data ownership. The system gets attributes from the HRIS or the IdP. It does not own them.
- Full-text search. The list APIs give sets of permitted IDs. A search system can compare its results with these sets.

### 1.3 SLOs (proposed)

| Operation | p50 | p99 | Notes |
|---|---|---|---|
| Check | ≤ 2 ms | **≤ 10 ms** (target: 4 ms) | Measured at the Edge AuthZ Service |
| BatchCheck (≤ 100 documents) | ≤ 4 ms | ≤ 15 ms | |
| ListDocuments, first page of 100 | ≤ 8 ms | ≤ 25 ms | ≤ 10 ms p99 when the cache has the user's result |
| ListUsers, first page of 100 | ≤ 8 ms | ≤ 25 ms | |
| Revocation time (commit to all edges) | ≤ 500 ms | ≤ 2 s | Negative conditions make this a security item (§8.4) |
| Edge availability | | 99.99% | An edge continues to answer requests when the central cluster stops, within the staleness limits |

For comparison: Zanzibar reports p95 latency of less than 10 ms and availability of more than 99.999% [1]. Carta reports checks in less than 10 ms with a design that comes from Zanzibar [10].

---

## 2. Authorization model

### 2.1 Entities and relations

```mermaid
graph LR
  U[user] -- member of --> G[group]
  G -- has action on --> D[document]
  G -. "phase 3: has action on" .-> P[project]
  G -. "phase 3: has action on" .-> F[folder]
  P -. contains .-> F
  F -. "contains (nested)" .-> F
  F -. contains .-> D
```

- **Phases 1 and 2.** A grant connects a group to a document for one action. A grant can have an edge condition.
- **Phase 3.** A grant can connect a group to a project, a folder or a document. Documents get the grants of all their containers.

### 2.2 Condition types (key design decision)

We put conditions into three types. The type depends on the source of the condition inputs. The source tells if the system can calculate the result before the request.

| Type | Examples | Source | Use in Check | Use in list APIs |
|---|---|---|---|---|
| **Static user attributes** | department, teams, employment_type, clearance | HRIS or IdP → Postgres → Redis | CEL evaluates the user's attribute hash | **Yes.** The compiler changes them into attribute bitmaps. |
| **Static resource attributes** | classification, region | Postgres → Redis | CEL | **Yes.** The compiler changes them into resource bitmaps. |
| **Request context** | in the office, time of day, device posture, network | The request. The gateway signs these values. | CEL evaluates `ctx` | ListDocuments: yes, because the system knows the context of the one requesting user. ListUsers: **no**. The API gives these terms back as a residual expression. |

**Rule.** The system **never** caches or replicates request-context attributes. Location must come from a trusted signal: a claim that the gateway signs, office egress IP ranges, device posture, or badge events with a short TTL. Location must never come from a header that the client sets.

### 2.3 Semantics

`allowed(u, a, d)` is true only when all of these statements are true:

1. A **grant path** exists: `d ⇐ container* ⇐ (grant g, edge condition c_e) ⇐ group ∋ u`.
2. **Each gate condition** on each node of the ancestor chain of `d` is true. The chain contains the document, its folders and its project.
3. The edge condition `c_e` is true. The group condition is true.
4. **No deny rule** matches. A deny rule always has priority over an allow rule.

This is the example condition, as a gate on a document:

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
    PG -- CDC reads outbox --> LOG[[Durable ordered log<br/>Kafka / Redpanda / JetStream]]
    LOG --> PROJ[Central Projector<br/>calculates bitmap deltas<br/>and hierarchy indexes]
    PROJ -- writes index deltas --> LOG
    PROJ --> CR[(Central Redis Cluster<br/>full index + dictionaries)]
    PROJ -- deltas larger than 256 KB --> OBJ[(Object store<br/>large delta blobs)]
    GIT[Policy repo: CEL conditions] -- CI: lint, test, compile --> BUN[(Policy bundles<br/>S3 / OCI)]
  end

  subgraph Edge["Each edge region"]
    APP[Apps / API gateway<br/>PEP] -- gRPC --> EAS[Edge AuthZ Service<br/>cel-go + roaring, L1 cache]
    EAS --> ER[(Edge Redis Cluster<br/>read-only copy of the index)]
    EAP[Edge Applier<br/>one writer for each key] --> ER
  end

  LOG -- index deltas over WAN --> EAP
  OBJ -- download + verify SHA-256 --> EAP
  BUN -- download + verify signature --> EAS
  EAS -. "fallback: high lag or missing key" .-> CR
```

**Components**

| Component | Function |
|---|---|
| Admin API | Validates and writes grants, memberships, containers and attribute overrides. Writes the rows and one outbox event for each operation in one transaction. A bulk operation, for example an HR sync that changes 100,000 memberships, makes one outbox event. |
| CDC and log | Reads only the outbox table. It does not read the membership tables row by row. Writes an ordered event stream. Partitions the stream by entity key. Keeps events long enough for an edge to replay them (for example, 7 days). Also keeps compacted snapshots. |
| Central Projector | Changes source events into **index deltas**: bitmap add, remove and replace operations, dictionary entries, and hierarchy bitmaps. Writes the deltas to a second topic. Thus, the edges do not calculate the index again. Combines all events for the same key in a short window (for example, 200 ms) into one delta. Writes deltas larger than 256 KB to the object store. |
| Object store | Keeps large delta blobs for a limited time (for example, 7 days). The log message contains the blob URI and its SHA-256 hash. |
| Central Redis | Keeps the full index. The system uses it to rebuild edges, as a fallback for reads, and for central services. |
| Edge Applier | Reads the index deltas. Applies each delta one time only, in version sequence. Only one applier writes to each key (keyed partitions). Calculates the per-user keys locally from group and attribute deltas (§8.5). |
| Edge AuthZ Service | A stateless service. Answers Check, BatchCheck, ListDocuments and ListUsers. Contains CEL and roaring. Keeps frequently used bitmaps in an in-process L1 cache. |
| Policy pipeline | Lints, tests and compiles CEL conditions. Makes signed, versioned bundles. |

**Why a log and not Redis-to-Redis replication?** OSS Redis Cluster cannot replicate from one cluster to a different cluster. A log gives these properties:

- Order for each key.
- Replay after an edge outage.
- A lag watermark that the system can measure.
- One method for all edges.

Zanzibar updates its Leopard index from a changelog [1]. Facebook TAO also replicates read-optimized regional caches asynchronously [18].

---

## 4. Data model

### 4.1 PostgreSQL (source of truth)

```sql
-- identities and attributes
CREATE TABLE principals (
  id           BIGSERIAL PRIMARY KEY,
  ext_id       TEXT UNIQUE NOT NULL,          -- for example, employee ID or email
  uid32        INTEGER UNIQUE NOT NULL,       -- dense ID for bitmaps (never used again)
  department   TEXT, employment_type TEXT, status TEXT,
  version      BIGINT NOT NULL DEFAULT 1,
  deleted_at   TIMESTAMPTZ
);
CREATE TABLE principal_teams (principal_id BIGINT, team TEXT, PRIMARY KEY (principal_id, team));

-- groups
CREATE TABLE groups (id BIGSERIAL PRIMARY KEY, ext_id TEXT UNIQUE, gid32 INTEGER UNIQUE NOT NULL,
                     gate_condition TEXT NULL);              -- name of a condition
CREATE TABLE group_members (group_id BIGINT, principal_id BIGINT,
                            valid_from TIMESTAMPTZ, valid_to TIMESTAMPTZ,
                            PRIMARY KEY (group_id, principal_id));

-- resource tree (phase 3; phases 1 and 2 use only kind='document')
CREATE TABLE nodes (
  id           BIGSERIAL PRIMARY KEY,
  ext_id       TEXT UNIQUE NOT NULL,
  kind         TEXT CHECK (kind IN ('project','folder','document')),
  parent_id    BIGINT NULL REFERENCES nodes(id),
  nid32        INTEGER UNIQUE NOT NULL,       -- documents: dense document ID space
  gate_condition TEXT NULL,                   -- applies to all descendants
  version      BIGINT NOT NULL DEFAULT 1
);

-- grants: group -> node (any level), one row for each action, optional edge condition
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

The policy repo (Git) keeps the condition **expressions**. Database rows refer to each condition by its **name** (for example, `it_fulltime_office_v3`). This method has two advantages:

- Engineers can review and test all policy changes.
- The number of different conditions stays small. The list algorithms need this (§6.3).

### 4.2 ID dictionaries

Roaring bitmaps contain uint32 values. Thus, each external string ID must have one dense uint32 value. A string↔uint32 dictionary keeps this mapping. Obey these rules:

| Rule | Reason |
|---|---|
| The central cluster gives all IDs (Postgres sequence or `uid32` column). The log sends the mapping to the edges as deltas. | All edges must use the same ID for each item. |
| **Never use an ID again.** Mark a deleted ID as a tombstone. | If an edge has old data, it can give the permissions of a deleted user to a new user with the same ID. |
| Keep the dictionaries in **HASH buckets**: `dict:{type}:s2i:{crc16(s) % 1024}` and `dict:{type}:i2s:{id >> 12}`. | A SET cannot keep a mapping. Buckets prevent very large keys and divide the load across slots. |
| Give IDs in a **dense sequence**. For documents, give each project its own **blocks of IDs** (for example, 65,536 IDs in each block). | Dense IDs compress well. When the documents of one subtree have adjacent IDs, the hierarchy bitmaps use roaring **run containers** [3], which are very small. |
| Use a different ID space for each type (user, group, document, container). | Each type gets its own dense range of values. |
| Use 64-bit roaring (treemap) only when a type can have more than 2³² items. | Most operations then use the faster 32-bit format. |

### 4.3 Redis keyspace

All bitmap values use the portable roaring serialization format [21]. Thus, all language libraries can read the same bytes. `{…}` shows a cluster hash tag. Use a hash tag when two keys must be in the same slot.

| Key | Type | Value | Phase |
|---|---|---|---|
| `u:{uid}:attr` | HASH | department, employment_type, teams (CSV), status, `ver` | 1 |
| `u:{uid}:g` | SET | the groups of the user (reverse of `g:*:m`). **The edge applier calculates this key locally. The log does not send it.** SADD and SREM make each change atomic. | 1 |
| `g:_pending` | SET | the groups with a reverse-index update that is not complete (§8.5) | 2 |
| `g:{gid}:m` | STRING (roaring) | the members of the group. Large groups use chunked keys `g:{gid}:m:{uid >> 16}` (§4.4). | 1 |
| `g:{gid}:meta` | HASH | gate condition, `ver` | 1 |
| `n:{nid}:gr:{action}` | HASH | `gid → edge_condition` (the grants on the node) | 1 |
| `n:{nid}:meta` | HASH | gate condition, parent, kind, `ver` | 1 |
| `g:{gid}:d:{action}:{cid}` | STRING (roaring) | the documents that the group can access with edge condition `cid` (`cid=_` when there is no condition). **In Phase 3, this set includes the documents in granted containers.** | 2 |
| `g:{gid}:dc:{action}` | SET | the edge-condition IDs of this group (an index for the key above) | 2 |
| `gate:{action}:{cid}` | STRING (roaring) | the documents that have gate condition `cid` on their ancestor chain | 2 |
| `gate:{action}:_list` | SET | all gate conditions that this action uses | 2 |
| `a:{attr}:{value}` | STRING (roaring) | the users with this attribute value (for example, `a:dept:IT`, `a:team:redis`, `a:emp:full_time`) | 2 |
| `a:_all` / `a:_deleted` | STRING (roaring) | all active users / all tombstoned IDs (a safety mask) | 2 |
| `n:{did}:anc` | STRING | the ancestor node IDs, from document to project (packed uint32 values) | 3 |
| `n:{nid}:desc` | STRING (roaring) | all document IDs in a container, at all levels | 3 |
| `dict:*` | HASH | ID dictionaries (§4.2) | 1 |
| `sync:watermark` | HASH | `{offset, commit_ts, policy_version}` | 1 |

### 4.4 Large bitmaps

Roaring divides the 32-bit space into 2¹⁶ chunks. Each chunk uses one of three formats [2][3]:

- A sorted array of 16-bit values (4,096 values or fewer).
- A bitmap of 65,536 bits (8 KB).
- A list of runs.

Thus:

- A typical group (fewer than 10,000 members) uses much less than 20 KB.
- **Chunked keys.** When a serialized bitmap is larger than approximately 64 KB, keep each chunk in its own key, `key:{hi16}`, and add a manifest key. Thus, an edge update reads and writes 8 KB or less. Large bitmaps also use many slots, not one slot.
- **L1 cache.** The Edge AuthZ Service keeps frequently used bitmaps in an in-process LRU cache. The cache key is `(key, ver)`. The applier sends a pub/sub message when a key changes, and the service then removes the old entry. CRoaring and roaring-go can do operations on a serialized buffer without full deserialization ("frozen" views or buffer views) [4][21].

---

## 5. Conditions: a CEL subset that compiles to bitmap operations

### 5.1 Why CEL

CEL is not Turing-complete. It has no side effects. Its evaluation time increases linearly with the size of the expression [11]. These systems use CEL for conditions:

- Kubernetes admission policies [12].
- Google Cloud IAM Conditions [13].
- Uber Charter. Uber sends its policies to each host, and a library evaluates them locally [6].

cel-go can do **partial evaluation with unknown values**. This gives a residual expression [11]. ListUsers uses this function.

### 5.2 The indexable subset

The policy CI rejects a condition if two statements are true: a list API uses its action, and the condition is not in this subset.

| Construct | Example | Bitmap operation |
|---|---|---|
| Equality on an indexed scalar | `P.department == "IT"` | `a:dept:IT` |
| Membership in an indexed list attribute | `"redis" in P.teams` | `a:team:redis` |
| Set membership | `P.employment_type in ["full_time","intern"]` | `a:emp:full_time ∪ a:emp:intern` |
| Negation | `!(...)` | `a:_all \ (...)` |
| AND / OR | `&&`, `\|\|` | `∩`, `∪` |
| Context terms | `ctx.location == "office"` | **unknown** → residual |
| All other constructs (ranges, string functions, arithmetic) | `P.tenure_days > 365` | **rejected**. Use a derived attribute (`tenure_bucket = "gt1y"`). |

The projector calculates **derived attributes** for range conditions. Thus, all conditions stay in the indexable subset.

### 5.3 Compilation example

```text
cond it_fulltime_office_v3:
  P.department == "IT" && !("redis" in P.teams) && P.employment_type == "full_time"
  && ctx.location == "office"

static part   →  a:dept:IT ∩ (a:_all \ a:team:redis) ∩ a:emp:full_time
residual      →  ctx.location == "office"
```

The compiler uses the checked AST from cel-go. Partial evaluation sets all `ctx.*` terms to "unknown". The compiler then writes the residual as CEL text for the caller.

An OR with an unknown term is a special case. For `A || ctx.x`, the result has two parts:

- Definitely permitted users: `bitmap(A)`.
- Conditionally permitted users: all other users, with the residual `ctx.x`.

The ListUsers response gives both parts (§6.4).

### 5.4 Evaluation for one user (Check, ListDocuments)

When the system knows the user, it knows all static attributes. Thus, cel-go evaluates the condition directly with `u:{uid}:attr` and the request context. The service caches each compiled program by `(condition, policy_version)`. One evaluation takes microseconds.

---

## 6. APIs and algorithms

All APIs give back `rev`, which is the offset of the edge watermark. All APIs accept an optional `min_rev` for read-your-writes consistency (§8.3).

### 6.1 Check

```text
Check(user, action, doc, ctx):
  uid, did   := dictionary lookups (L1 cache)
  pipeline (3 round trips or fewer, parallel across slots):
     attrs     := HGETALL u:{uid}:attr
     path      := [did] (+ GET n:{did}:anc in phase 3)
     grants    := HGETALL n:{x}:gr:{action}  for x in path
     gates     := HGET n:{x}:meta gate      for x in path
     member(g) := uid ∈ GET g:{gid}:m:{uid >> 16}  for each gid in grants   # one chunk, ≤ 8 KB
  if any deny grant gid has member(gid): DENY
  for each gate g on path:            if !cel(g, attrs, ctx): DENY
  for (gid, edgeCond) in grants where member(gid):
       if cel(edgeCond, attrs, ctx) && cel(groupGate(gid), attrs, ctx): ALLOW
  DENY                                  # deny when any key is missing
```

Cost: two or three parallel Redis round trips (approximately 0.5 to 2 ms in the same availability zone), plus some CEL evaluations (microseconds). The same pipeline reads the group gates.

Check uses only the forward index `g:{gid}:m`. It does not use the reverse index `u:{uid}:g`. Thus, a group change has effect at once when the applier writes the group bitmap. Check reads only the one chunk that contains the user ID. Thus, a large group does not make Check slower.

### 6.2 BatchCheck

BatchCheck uses the same algorithm. It reads the user data one time and pipelines the reads for each document. For more than approximately 100 documents, use one `ListDocuments` call. Then, find each document in the result bitmap.

### 6.3 ListDocuments(user, action, ctx)

The key method is **condition-partitioned bitmaps**. Each group has one document bitmap for each edge condition. The algorithm makes a union of the bitmaps that the user can access. Then, it removes the gate bitmaps of all conditions that are false for the user. The algorithm evaluates each **different condition one time for each request**. It does not evaluate a condition for each document.

```text
ListDocuments(user, action, ctx, cursor, limit):
  attrs   := HGETALL u:{uid}:attr
  cands   := SMEMBERS u:{uid}:g ∪ SMEMBERS g:_pending
  groups  := { gid in cands : uid ∈ GET g:{gid}:m:{uid >> 16} }   # forward index decides
  allow   := ∅
  for gid in groups:                                   # pipelined
     if !cel(groupGate(gid), attrs, ctx): continue
     for cid in SMEMBERS g:{gid}:dc:{action}:
        if cid == "_" or cel(cid, attrs, ctx):
           allow |= GET g:{gid}:d:{action}:{cid}
  for cid in SMEMBERS gate:{action}:_list:             # small set of named conditions
     if !cel(cid, attrs, ctx):
        allow -= GET gate:{action}:{cid}
  allow -= denyBitmap(user, action)
  page := allow.iterator().advanceIfNeeded(cursor).take(limit)
  return hydrate(page with dictionary i2s HMGET), nextCursor = last id + rev
```

- **Reverse-index safety.** The reverse index `u:{uid}:g` only gives candidate groups. The forward index decides each membership. A removal that the applier did not apply yet cannot give access. An addition that the applier did not apply yet is in `g:_pending`. Thus, the result is correct during a large update (§8.5).
- **Complexity.** The cost is O(|groups| × |conditions for each group|) bitmap unions, plus O(|gate conditions|) CEL evaluations and set differences. A roaring union or difference on millions of IDs takes microseconds to milliseconds [2][3][4].
- **Cache.** The L1 cache keeps the final `allow` bitmap. The cache key is `(uid, action, ctx-hash, rev, policy_version)`. Thus, pages 2 to N cost only O(limit).
- **Search.** A search system can use the result in two ways. It can find its candidate IDs in the bitmap (post-filter). For very large results, it can use the bitmap as a filter before the search. SpiceDB describes the same choice for list endpoints [17].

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
  return page over definite ∪ conditional, each item has {residual | null}
```

In the example, each result has `residual: ctx.location == "office"`. The system shows the users who have permission *when they are in the office*. The system does not know the current location of other users, and it does not claim to know it.

### 6.5 Pages and stability

- A cursor is `(last_id, rev)`. A roaring iterator can go directly to an ID. Thus, after the service builds the bitmap, each page costs O(limit).
- The `rev` value can increase between two pages. Then the service does one of two things:
  - It uses the L1 snapshot that it built for the old `rev` (preferred).
  - It starts again with the new `rev` and sets a flag in the response.

  Zanzibar reads snapshots at a consistency token in the same way [1].

---

## 7. Phase 3: document → folder → project → group → user

### 7.1 Method: flatten the hierarchy at write time (Leopard style)

The Zanzibar Leopard index flattens nested groups into sets. It updates these sets from the changelog. Thus, a deep check becomes a set intersection [1]. Carta uses the same structure for checks in less than 10 ms. Carta calls the sets the actor index set and the object index set (Member2Group and Group2Group in Zanzibar) [10]. Airbnb Himeji also does more work at write time to do less work at read time [7].

This design flattens the data on **two axes**:

| Index | Definition | Update event |
|---|---|---|
| `n:{container}:desc` | All documents in a container, at all levels | A document is created or moved. A folder is moved. |
| `n:{did}:anc` | The ancestor chain of a document | A document or folder is moved. |
| `g:{gid}:d:{action}:{cid}` | The union of `desc(c)` for each container `c` that the group can access with edge condition `cid`, plus direct document grants | A grant changes. A subtree changes under a granted container. |
| `gate:{action}:{cid}` | The union of `desc(n)` for each node `n` with gate `cid` | A gate changes. A subtree changes. |
| `g:{gid}:m` (if nested groups are added) | All members, at all levels | A membership changes. This is the same method as the Leopard index [1]. |

**The API algorithms in §6 do not change.** Phase 3 changes only the projector.

### 7.2 Why not keep one document set for each user?

A document set for each user causes too many writes. For example, one new document in a project with a 50,000-member group causes 50,000 key updates. This design keeps the index **for each group and each condition**. This table shows the cost of each write:

| Write | Keys that change |
|---|---|
| A user joins or leaves a group | `g:{gid}:m` in the log. Each edge updates `u:{uid}:g` locally. |
| An HR sync adds 100,000 users to one group | One outbox event. One `g:{gid}:m` delta in the log (a compressed bitmap). Each edge updates 100,000 `u:{uid}:g` keys locally (§8.5). |
| A user attribute changes | `a:*` bitmap deltas in the log. Each edge updates `u:{uid}:attr` locally. |
| A reorganization changes the department of 50,000 users | One outbox event. Two `a:dept:*` deltas in the log (remove from the old value, add to the new value). Each edge updates 50,000 `u:{uid}:attr` keys locally. |
| A user creates a document in a folder | `desc` of each ancestor, plus `g:*:d:*` of each group with a grant on these ancestors, plus the related `gate:*` keys |
| A user moves a folder | The projector removes the subtree from the old ancestor chain and adds it to the new chain. It also updates the grant and gate bitmaps for these chains. This event is rare. The projector does it in one transaction and increases the version. |
| An admin adds a grant on a project | One `g:{gid}:d:{action}:{cid}` ∪= `desc(project)` |

**Per-project document ID blocks** (§4.2) make `desc(project)` a small number of run containers. Thus, these unions cost almost nothing [3].

### 7.3 Check in Phase 3

`n:{did}:anc` gives the path. A typical path has 10 levels or fewer. The service reads the grants and gates of the full path in **one pipelined batch**. Thus, Check stays at three round trips or fewer.

An alternative method: find the document in `g:{gid}:d:{action}:{cid}` for each group of the user. The cost of this method does not depend on the path depth.

---

## 8. Replication, consistency and revocation

### 8.1 Delta format

```json
{ "key": "g:812:m", "op": "patch|replace|hset|hdel",
  "add": "<base64 roaring>", "remove": "<base64 roaring>",
  "blob": null, "ver": 99127, "rev": 55120331 }
```

A large delta uses a blob reference in place of inline bitmaps:

```json
{ "key": "g:812:m", "op": "patch",
  "blob": { "uri": "s3://authz-deltas/55120331/g-812-m.roaring",
            "sha256": "9f2c…", "bytes": 1843200 },
  "ver": 99127, "rev": 55120331 }
```

- A delta contains the changed IDs as compressed roaring bitmaps, not as a list of IDs.
- The projector calculates each delta one time. The edges only apply deltas. They do not calculate them.
- **One writer for each key.** The log partitions deltas by key. One applier partition at each edge owns each key. A version check protects each read-modify-write operation on a roaring value. A small Lua script compares `ver` before it does the `SET`.
- **Idempotence.** The applier ignores a delta when `ver ≤ stored ver`.

### 8.2 Rebuild and reconciliation

- **Full rebuild.** Write `gen:{N}:*` from a central snapshot. Replay the log from the snapshot offset. Then change `current_gen` in one atomic operation.
- **Continuous reconciliation.** A background job compares `xxhash(serialized)` of each key at the central cluster and at the edge. When the values are different, the job writes a `replace` delta. Airbnb uses a similar method: it compares its associations with the source of truth and repairs differences [8].

### 8.3 Consistency tokens

Each response gives `rev`. The Admin API gives the commit `rev` to the writer. When a caller must read its own writes, it sends `min_rev`. If `edge.watermark < min_rev`, the edge waits up to 50 ms. Then it sends the request to the central cluster. This method comes from Zanzibar zookies [1].

### 8.4 Revocation and negative conditions

The condition "not in the Redis team" is negative. If its update is late, a user keeps access that the system must remove. Use these controls:

1. **Priority topic.** The log sends removals and negative attribute changes on a high-priority topic.
2. **Lag limit.** If `now − watermark.commit_ts > T` (for example, 10 s), the edge denies `sensitive` actions or sends them to the central cluster. Other actions continue, and the edge records a metric.
3. **Safety masks.** All algorithms apply `a:_deleted` and the deny bitmaps of each action last.
4. **Deny on missing data.** When a key or a dictionary entry is missing, the service denies the request.

### 8.5 Large updates

**Problem.** One operation can change many items. For example, an HR sync adds 100,000 users to one group. If the system sends one message for each changed row or each changed key, this operation sends 100,000 messages at the same time. The log and the edge appliers cannot accept this load.

**Rule.** The number of log messages must depend on the number of operations. It must not depend on the number of changed users or documents.

The design uses these methods:

| Method | Description | Result |
|---|---|---|
| 1. Operation-level events | The Admin API writes one outbox event for each operation. The CDC tool reads only the outbox. It does not read the membership tables. | An HR sync of 100,000 memberships makes one event. |
| 2. Notify, then read | The event contains only the entity and its version, for example `{group: 812, ver: 99127}`. The projector reads the current membership from Postgres and calculates one bitmap delta. | The event is small. When many events for one group occur in one window, the projector makes one delta. |
| 3. Bitmap payloads | The delta contains the added IDs and the removed IDs as compressed roaring bitmaps. | 100,000 IDs use approximately 16 KB (dense IDs) to 200 KB (scattered IDs), not a list of 100,000 values. |
| 4. Claim check | When a delta is larger than 256 KB, the projector writes it to the object store. The log message contains only the URI and the SHA-256 hash. The edge downloads the blob, verifies the hash and applies the delta. | Each log message stays small and below the log's maximum message size. |
| 5. Edge-local derivation | The log does not send per-user keys (`u:{uid}:g`, `u:{uid}:attr`). Each edge applier calculates them from the group or attribute delta. It writes them in pipelined batches (for example, 1,000 keys in each batch) with a rate limit. | The 100,000 writes stay in the edge region. They do not use the log or the WAN. |
| 6. Pending marker | Before the applier starts a reverse-index update, it adds the group to `g:_pending`. After the update is complete, it removes the group. Check uses only the forward index. ListDocuments adds the pending groups to its candidates and checks each candidate in the forward index (§6.3). | Results are correct during the update. |
| 7. Priority | Removals go on the high-priority topic (§8.4). For a removal, the applier writes the forward index first. | Access stops when the edge writes one key. |

**Message count for each operation**

| Operation | Messages, one message for each key | Messages, this design |
|---|---|---|
| An HR sync adds 100,000 users to one group | approximately 100,001 (1 group key + 100,000 user keys) | **1** |
| A reorganization changes the department of 50,000 users | approximately 50,002 | **1 to 3** (attribute-value deltas) |
| A group with 100,000 members gets access to a project with 1,000,000 documents | 1 or more, by key | **1** (one `g:{gid}:d` delta; run containers make it small) |

**Edge write cost.** The applier writes 100,000 small SADD or HSET operations to the edge Redis cluster. The cluster divides these writes across its shards. We estimate approximately 1 s or less. The load test in §9.3 must measure this value.

---

## 9. Performance budget and capacity

### 9.1 Check latency budget (p99, same availability zone)

| Step | Budget |
|---|---|
| PEP → Edge AuthZ Service (gRPC, same zone or sidecar) | 0.5–1 ms |
| Redis: 2–3 pipelined round trips | 1–2.5 ms |
| CEL (compiled, some conditions) | < 0.1 ms |
| Roaring operations and deserialization (an L1 hit costs almost 0) | < 0.3 ms |
| Overhead | approximately 0.5 ms |
| **Total** | **approximately 3–4 ms** (the 10 ms SLO gives a large margin) |

### 9.2 Size estimates (examples)

| Object | Assumption | Serialized size |
|---|---|---|
| Group with 1,000 members, dense IDs | array containers | approximately 2 KB |
| Group with 1,000,000 members | 16 bitmap containers or fewer | approximately 128 KB or less (use chunked keys) |
| `a:dept:IT` in 200,000 employees | 4 chunks or fewer | 32 KB or less, usually much less |
| `desc(project)` with document ID blocks | run containers | tens of bytes for each block of adjacent IDs |

Roaring compresses approximately 2 times better than RLE formats (WAH, Concise). Its intersections are up to 900 times faster [2]. Run containers give better compression on sorted data [3].

### 9.3 Load tests before general availability

- Check at 3 times the peak QPS, with an empty L1 cache.
- ListDocuments for a user in 500 groups, with 200 gate conditions and 10,000,000 documents.
- A move of a folder with 1,000,000 documents: measure projector throughput and edge lag.
- The time to rebuild an edge from a snapshot.
- An HR sync that adds 100,000 users to one group. Measure the number and size of log messages, the edge reverse-index update time, and the list API results during the update.

---

## 10. Availability and failure modes

| Failure | System response |
|---|---|
| Central Postgres or projector stops | The edges continue to answer requests with the last applied data. The Admin API queues or rejects writes. The lag limit applies to `sensitive` actions. |
| The WAN connection to an edge stops | The same response as above, for that edge only. When the connection starts again, the applier continues from its committed offset. |
| An edge Redis shard fails | A replica becomes the primary. The AuthZ service tries again one time. Then it sends the request to a near edge or to the central cluster. Latency is higher than the SLO, but the system stays available. The service denies `sensitive` actions. |
| An Edge AuthZ Service instance stops | The service is stateless. The load balancer sends requests to other instances. The L1 cache fills again in seconds. |
| A policy bundle has an error | Bundles are signed. The system releases each bundle to a small percentage of instances first. If the error rate or the decision differences increase, the system goes back to the previous bundle automatically. The previous bundle stays loaded. |
| A key is corrupted or different from central | Reconciliation finds the key and replaces it (§8.2). |
| A dictionary entry is missing | The service denies the request and records a metric. It never guesses. |
| An edge applier stops during a reverse-index update | `g:_pending` keeps the group. When the applier starts again, it does the update again from the start. SADD and SREM are idempotent. Thus, a repeated update is safe. |
| The object store is not available | The applier stops at the blob delta and tries again. It does not apply later deltas for the same key. The lag limit (§8.4) applies. |

---

## 11. Engine evaluation (with evidence)

### 11.1 Criteria

1. **Check latency** in a 10 ms budget at the edge.
2. **Conditions on each layer**, with negation and request context.
3. **List APIs**: native, or through partial evaluation or query planning that we can change into bitmap operations.
4. **Fit with our data plane** (Postgres → Redis → edge Redis). An engine that needs its own datastore does not fit.
5. **Analysis, tools and governance.**

### 11.2 Matrix

| | CEL (cel-go) | Cerbos | OPA (Rego) | Cedar | OpenFGA | SpiceDB |
|---|---|---|---|---|---|---|
| Type | expression language | stateless PDP (YAML + CEL) | general policy engine | policy language and engine | Zanzibar-style ReBAC server | Zanzibar-style ReBAC server |
| Owns relationship data | no | no | optional (in memory) | no | **yes** | **yes** |
| Check latency | microseconds (in-process) | less than 1 ms, plus a local network call | less than 1 ms to some ms | microseconds to less than 1 ms | some ms; depends on the graph and the database | some ms; depends on the graph and the database |
| Condition expressiveness | high (in the subset) | high (CEL) | very high | high, typed | CEL conditions | CEL caveats |
| Partial evaluation for list filters | **yes** (unknowns → residual) | **yes** (`PlanResources` query plan) | **yes** (Compile API) | partial evaluation (newer; check the status) | not applicable (native list APIs) | not applicable (native list APIs) |
| Native ListObjects / ListUsers | no | no | no | no | **yes** | **yes** (`LookupResources` / `LookupSubjects`) |
| Fit with our Redis replication | **very good** | very good | fair | very good | poor (a second data plane) | poor (a second data plane) |
| Formal analysis | none | policy tests | tests, linter | **verified (Lean, Dafny)** | model tests | schema validation |

### 11.3 Evidence for each engine

**Google Zanzibar (a design reference, not a product) [1]**
- A global ACL system on Spanner. It serves Calendar, Cloud, Drive, Maps, Photos and YouTube. It reports p95 latency of less than 10 ms and availability of more than 99.999%.
- This design uses three Zanzibar ideas: **consistency tokens (zookies)**, the **Leopard** index for deep group structures, and index updates from a changelog.
- Other companies show that the model works outside Google. Airbnb Himeji puts all authorization in one Zanzibar-style system and does more work at write time [7]. Carta AuthZ does checks in less than 10 ms with Member2Group and Group2Group index sets [9][10]. Airbnb also gives "allowed resources for each user" and "allowed users for each resource" patterns [8].

**CEL [11][12][13][6]**
- Google specifies CEL. Kubernetes admission policies [12] and Google Cloud IAM Conditions [13] use it.
- Uber Charter writes ABAC conditions in CEL. Uber sends policies to each host, and a library (authfx) evaluates them locally [6]. Phase 1 of this design uses the same pattern.
- *Advantages:* small, fast and safe. Partial evaluation makes bitmap compilation possible.
- *Disadvantages:* CEL is only a language. We must build policy packages, tests, audit and releases (the "policy pipeline" in §3).

**Cerbos [14]**
- An open-source, stateless PDP with YAML policies and CEL conditions. The Cerbos team releases new versions frequently. Version 0.54.0 (July 2026) made evaluation faster and added CEL runtime errors to audit entries.
- `PlanResources` gives a filter plan. A caller can change this plan into queries. This helps with list APIs. The in-process WASM "embedded PDP" downloads bundles from Cerbos Hub, which is a commercial product.
- *Advantages:* the best policy authoring and test tools of the policy engines. Derived roles fit group grants.
- *Disadvantages:* a second evaluator next to our bitmap compiler. The two evaluators must give the same results. A local network call is necessary unless we use the commercial embedded PDP.

**OPA / Rego [15]**
- A CNCF graduated project with the largest ecosystem. It does partial evaluation through the Compile API.
- **Governance:** in August 2025, the creators of OPA and many Styra engineers joined Apple. The CNCF still governs the project. The maintainers and the license did not change. Styra made its commercial products open source [15].
- *Advantages:* the most expressive language and the largest ecosystem.
- *Disadvantages:* Rego is the most difficult language to review. Large relationship data in OPA memory does not scale well. The roadmap risk is higher than before 2025.

**Cedar [5]**
- The AWS policy language (OOPSLA 2024). AWS made a formal model of its design and proved its key properties in Lean. AWS tests the Rust implementation against these models.
- Amazon Verified Permissions and Verified Access use Cedar.
- The Cedar paper compares Cedar with OpenFGA and Rego. The authors find that Cedar policies are equally or more readable (a subjective result) and that Cedar is much faster (an objective result) [5].
- The `principal in Group` and `resource in Folder` hierarchy fits Phase 3.
- *Advantages:* speed, safety and policy analysis. For example, an analysis can prove that no contractor can view a folder for full-time employees only.
- *Disadvantages:* a smaller ecosystem. The Go port is behind the Rust version. We must build the distribution and the PDP service.

**OpenFGA [16][19]**
- A Zanzibar-style ReBAC server with **native ListObjects and ListUsers** (ListUsers since v1.5.4) and CEL conditions.
- In February 2026, Auth0 described ListObjects as a graph traversal and showed how it made it faster with a streaming pipeline [19]. The managed service puts a time limit on ListUsers [16]. This shows that the cost of a list call increases with the graph fan-out.
- *Advantages:* list APIs are available at once. Good modeling DSL.
- *Disadvantages:* it has its own tuple store and datastore, which duplicate our Postgres → Redis data. List latency depends on the graph shape. It is not a fixed bitmap cost.

**SpiceDB [17]**
- A Zanzibar implementation with caveats (CEL), ZedTokens and multi-region backends.
- AuthZed recommends `LookupResources` only when a user can access fewer than approximately 10,000 resources. For more resources, AuthZed recommends `CheckBulkPermissions` or **Materialize**. Materialize gives precomputed permission sets, similar to Leopard. It is an early-access feature of the commercial Dedicated product [17].
- This recommendation agrees with this design: list APIs at scale need a **precomputed index**.

### 11.4 Conclusions

1. All large reference systems with fast list queries use a **precomputed, denormalized index**: Leopard [1], Himeji [7], Carta [10] and Materialize [17]. Roaring bitmaps in Redis give this design the same function.
2. A small language with **partial evaluation** is the best method for conditions. Of these languages, large technology companies use CEL the most [6][12][13].
3. A graph engine adds a second source of relationship data. It also needs a layer similar to Materialize to meet our list SLOs.

---

## 12. Decision and alternatives

### 12.1 Decision

| Item | Choice |
|---|---|
| Condition language | **The indexable CEL subset** (§5.2). Named conditions in Git. |
| Evaluator | **cel-go in the Edge AuthZ Service.** One evaluator for Check and for the list APIs. |
| Index | **Roaring bitmaps in Redis**, Leopard style, one bitmap for each group, action and condition, plus string↔uint32 ID dictionaries |
| Replication | Outbox → CDC → log → central projector → index-delta topic → edge appliers. One event for each operation. Bitmap deltas. Claim check for large deltas. Per-user keys calculated at the edge. |
| Consistency | `rev` tokens, `min_rev`, lag limit, deny on missing data |
| Phase 3 | The projector adds the hierarchy to the same keys. The APIs do not change. |

### 12.2 Alternatives

| Alternative | Use it when | Why we do not use it now |
|---|---|---|
| **Cerbos** for Check (+ `PlanResources` changed into bitmap operations) | The team wants complete policy tools and audit, and accepts two evaluators that must give the same results | The Cerbos evaluator and our bitmap compiler can give different results. It adds a network call. |
| **Cedar** as the condition language | Formal policy analysis becomes a compliance requirement | Ecosystem and Go maturity. We must also build the same bitmap compiler for the Cedar AST. |
| **OpenFGA / SpiceDB** as the system of record | Users share arbitrary objects with other users, the graph depth has no limit, or the system needs strict global causal consistency | It duplicates the data plane. List latency depends on the graph. Fast lists at scale still need a layer similar to Materialize. |
| **OPA** | One language must control policies for infrastructure too (Kubernetes, Terraform, API gateway) | Rego review cost, data scale, and the governance change |
| **One document set for each user** | The system is very read-heavy and all groups are very small | Too many writes for large groups (§7.2) |

**Do this evaluation again when one of these events occurs:**
- Users can share arbitrary objects with other users.
- The hierarchy has more than 20 levels, or it becomes a DAG with many parents for each node.
- An action has more than 10⁴ different conditions.
- A regulation requires proofs about policies.

---

## 13. Rollout plan

| Milestone | Deliverables | Exit criteria |
|---|---|---|
| M1: Foundation | Postgres schema, outbox (one event for each operation), CDC, log, object store for large deltas, ID dictionaries (no ID reuse, HASH buckets), policy pipeline (CEL lint, tests, signed bundles) | A replay makes a Redis copy that is identical, byte for byte, to central Redis |
| M2: Phase 1 Check | Edge appliers, Edge AuthZ Service, Check and BatchCheck, lag limit, audit stream | p99 ≤ 10 ms at 3 times the peak load. In shadow mode, no unexplained decision differences from the legacy system. |
| M3: Phase 2 list APIs | Edge-local reverse index with the pending marker, attribute bitmaps, condition-partitioned group→document bitmaps, gate bitmaps, CEL→bitmap compiler, ListDocuments and ListUsers, pages | List p99 ≤ 25 ms. Property tests on random data: `ListUsers(d) ∋ u ⇔ Check(u,d)`. |
| M4: Phase 3 hierarchy | Node tree, `desc` and `anc` indexes, flattened grants and gates, document ID blocks for each project | A move of a folder with 1,000,000 documents completes in the revocation SLO |
| M5: Hardening | Reconciliation, chaos tests (edge isolation, shard failover), runbooks | All game days pass |

**Correctness control.** A **differential tester** runs continuously. It selects random `(user, doc)` pairs. It makes sure that Check, ListDocuments and ListUsers agree with a slow reference evaluator. The reference evaluator reads Postgres directly.

---

## 14. Open questions

1. Which signal is the source of truth for `ctx.location`: egress IP, device posture or badge? How long is its TTL?
2. Which revocation SLO does the security team require for `sensitive` actions: 2 s or less?
3. What is the expected scale? How many documents (more than 2³² for one type)? How many groups for each user (p99)? How many gate conditions for each action?
4. Which ID policy for documents: ID blocks for each project (§4.2) or one global sequence?
5. Does Phase 1 need deny grants, or only allow grants?
6. Must ListUsers show conditionally permitted users by default, or only when the caller asks for them?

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
15. Open Policy Agent documentation and **"Note from Teemu, Tim, and Torin to the Open Policy Agent community,"** August 2025. https://www.openpolicyagent.org/docs/ · https://openpolicyagent.org/blog/note-from-teemu-tim-and-torin-to-the-open-policy-agent-community-2dbbfe494371
16. OpenFGA, **Relationship queries (Check, ListObjects, ListUsers)**, ListUsers RFC, and conditions. https://openfga.dev/docs/interacting/relationship-queries · https://github.com/openfga/rfcs/blob/main/20231214-listUsers-api.md · https://openfga.dev/docs/modeling/conditions
17. AuthZed, **"Protecting a List Endpoint"** and **"AuthZed Materialize."** https://authzed.com/docs/spicedb/modeling/protecting-a-list-endpoint · https://authzed.com/docs/authzed/concepts/authzed-materialize
18. N. Bronson et al., **"TAO: Facebook's Distributed Data Store for the Social Graph,"** USENIX ATC 2013. https://www.usenix.org/conference/atc13/technical-sessions/presentation/bronson
19. Auth0 Engineering, **"Inside OpenFGA's Improved ListObjects Algorithm: A Streaming Pipeline Traversal,"** February 2026. https://auth0.com/blog/openfga-improved-listobjects-algorithm/
20. Debezium, **Outbox Event Router.** https://debezium.io/documentation/reference/stable/transformations/outbox-event-router.html
21. RoaringBitmap project: **CRoaring**, **roaring (Go)**, **Roaring format specification.** https://github.com/RoaringBitmap/CRoaring · https://github.com/RoaringBitmap/roaring · https://github.com/RoaringBitmap/RoaringFormatSpec
22. Teleport, **"Security Benchmarking Authorization Policy Engines: Rego, Cedar, OpenFGA & Teleport ACD."** https://goteleport.com/blog/benchmarking-policy-languages/
