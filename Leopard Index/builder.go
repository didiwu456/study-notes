package leopard

import (
	"context"
	"fmt"
	"sync"

	"github.com/RoaringBitmap/roaring"
	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/authzed-go/v1"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/structpb"
)

// =============================================================================
// Shard Builder — Processes one namespace shard
// =============================================================================

type shardResult struct {
	Namespace  string
	IDs        *IDAllocator
	G2GFwd     map[uint32]*roaring.Bitmap // groupID → bitmap of contained groupIDs
	G2GRev     map[uint32]*roaring.Bitmap // groupID → bitmap of ancestor groupIDs
	G2GCaveats map[uint32]CaveatMap       // groupID → {childID → chain}
	M2GEdges   []m2gEdge                  // raw user→group edges (joined with G2G later)
}

type m2gEdge struct {
	UserRef string
	GroupID uint32
	Caveats CaveatChain
}

func buildShard(
	ctx context.Context,
	client *authzed.Client,
	ns string,
	revision string,
	groupTypes map[string]bool,
	ids *IDAllocator,
) (*shardResult, error) {
	result := &shardResult{
		Namespace:  ns,
		IDs:        ids,
		G2GFwd:     make(map[uint32]*roaring.Bitmap),
		G2GRev:     make(map[uint32]*roaring.Bitmap),
		G2GCaveats: make(map[uint32]CaveatMap),
	}

	// Stream all tuples for this namespace at the snapshot revision.
	stream, err := client.ReadRelationships(ctx, &v1.ReadRelationshipsRequest{
		RelationshipFilter: &v1.RelationshipFilter{ResourceType: ns},
		Consistency: &v1.Consistency{
			Requirement: &v1.Consistency_AtLeastAsFresh{
				AtLeastAsFresh: &v1.ZedToken{Token: revision},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", ns, err)
	}

	for {
		resp, err := stream.Recv()
		if err != nil {
			break
		}
		rel := resp.GetRelationship()
		parentRef := rel.Resource.ObjectType + ":" + rel.Resource.ObjectId
		parentID := ids.GetOrAssign(parentRef)

		var chain CaveatChain
		if rel.OptionalCaveat != nil {
			chain = CaveatChain{{
				Name:         rel.OptionalCaveat.CaveatName,
				BoundContext: structToMap(rel.OptionalCaveat.Context),
			}}
		}

		subjType := rel.Subject.Object.ObjectType
		subjID := rel.Subject.Object.ObjectId
		subjRel := rel.Subject.OptionalRelation

		if subjRel != "" && groupTypes[subjType] {
			// Group→Group edge
			childRef := subjType + ":" + subjID
			childID := ids.GetOrAssign(childRef)
			ensureBitmap(result.G2GFwd, parentID).Add(childID)
			ensureBitmap(result.G2GRev, childID).Add(parentID)

			if result.G2GCaveats[parentID] == nil {
				result.G2GCaveats[parentID] = make(CaveatMap)
			}
			result.G2GCaveats[parentID][childID] = chain
		} else if subjRel == "" {
			// User→Group edge
			userRef := subjType + ":" + subjID
			result.M2GEdges = append(result.M2GEdges, m2gEdge{
				UserRef: userRef,
				GroupID: parentID,
				Caveats: chain,
			})
		}
	}

	// Compute transitive closure on G2G using roaring.Or
	computeG2GClosure(result)

	return result, nil
}

// computeG2GClosure runs fixed-point iteration:
//   for each parent P with children {C₁, C₂, ...}:
//     for each Cᵢ:
//       P.fwd.Or(Cᵢ.fwd)    ← add grandchildren
//     if P.fwd changed: mark changed
//   repeat until stable
func computeG2GClosure(r *shardResult) {
	changed := true
	for changed {
		changed = false
		for parentID, fwdBitmap := range r.G2GFwd {
			iter := fwdBitmap.Clone().Iterator()
			for iter.HasNext() {
				childID := iter.Next()
				if childFwd, ok := r.G2GFwd[childID]; ok {
					before := fwdBitmap.GetCardinality()
					fwdBitmap.Or(childFwd)
					if fwdBitmap.GetCardinality() != before {
						changed = true
						// Update reverse index for newly discovered descendants
						newIter := childFwd.Iterator()
						for newIter.HasNext() {
							descID := newIter.Next()
							ensureBitmap(r.G2GRev, descID).Add(parentID)
						}
					}
				}
				// Compose caveat chains for transitive paths
				if r.G2GCaveats[parentID] == nil {
					r.G2GCaveats[parentID] = make(CaveatMap)
				}
				parentToChildChain := r.G2GCaveats[parentID][childID]
				if childCaveats, ok := r.G2GCaveats[childID]; ok {
					for grandchildID, childToGrandchildChain := range childCaveats {
						if _, exists := r.G2GCaveats[parentID][grandchildID]; !exists {
							r.G2GCaveats[parentID][grandchildID] = composeCaveats(parentToChildChain, childToGrandchildChain)
						}
					}
				}
			}
		}
	}
}

func ensureBitmap(m map[uint32]*roaring.Bitmap, key uint32) *roaring.Bitmap {
	if m[key] == nil {
		m[key] = roaring.New()
	}
	return m[key]
}

// =============================================================================
// Changelog Buffer — Accumulates events during offline build
// =============================================================================

type ChangelogBuffer struct {
	mu     sync.Mutex
	events []*v1.RelationshipUpdate
	final  string // final ZedToken after draining
}

func NewChangelogBuffer() *ChangelogBuffer {
	return &ChangelogBuffer{}
}

func (cb *ChangelogBuffer) Run(ctx context.Context, client *authzed.Client, startRevision string) error {
	stream, err := client.Watch(ctx, &v1.WatchRequest{
		OptionalStartCursor: &v1.ZedToken{Token: startRevision},
	})
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		resp, err := stream.Recv()
		if err != nil {
			return err
		}
		cb.mu.Lock()
		cb.events = append(cb.events, resp.Updates...)
		cb.final = resp.ChangesThrough.Token
		cb.mu.Unlock()
	}
}

func (cb *ChangelogBuffer) Drain() ([]*v1.RelationshipUpdate, string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	events := cb.events
	cb.events = nil
	return events, cb.final
}

// =============================================================================
// Offline Index Builder — Orchestrates the full pipeline
// =============================================================================

type OfflineBuilder struct {
	client     *authzed.Client
	rdb        *redis.Client
	groupTypes []string
}

func NewOfflineBuilder(client *authzed.Client, rdb *redis.Client, groupTypes []string) *OfflineBuilder {
	return &OfflineBuilder{client: client, rdb: rdb, groupTypes: groupTypes}
}

type OfflineBuildResult struct {
	Revision string
}

func (ob *OfflineBuilder) Build(ctx context.Context) (*OfflineBuildResult, error) {
	buildID := uuid.New().String()[:8]
	shadowKeys := RedisKeys{Prefix: fmt.Sprintf("leopard:shadow:%s", buildID)}
	liveKeys := RedisKeys{Prefix: "leopard:live"}

	groupSet := make(map[string]bool)
	for _, gt := range ob.groupTypes {
		groupSet[gt] = true
	}

	// ---------------------------------------------------------------
	// Step 1: Snapshot + start changelog buffer
	// ---------------------------------------------------------------
	snapshotRevision, err := getCurrentRevision(ctx, ob.client)
	if err != nil {
		return nil, fmt.Errorf("snapshot revision: %w", err)
	}

	bufferCtx, bufferCancel := context.WithCancel(ctx)
	defer bufferCancel()
	changelogBuf := NewChangelogBuffer()
	go changelogBuf.Run(bufferCtx, ob.client, snapshotRevision)

	// ---------------------------------------------------------------
	// Step 2: Build each namespace shard in parallel
	// ---------------------------------------------------------------
	shardResults := make(map[string]*shardResult)
	var shardMu sync.Mutex
	var wg sync.WaitGroup
	var buildErr error

	for _, ns := range ob.groupTypes {
		wg.Add(1)
		go func(ns string) {
			defer wg.Done()
			ids := NewIDAllocator(ns, ob.rdb)
			_ = ids.LoadFromRedis(ctx, liveKeys.IDMap(ns)) // load existing IDs for stability

			result, err := buildShard(ctx, ob.client, ns, snapshotRevision, groupSet, ids)
			if err != nil {
				buildErr = err
				return
			}
			shardMu.Lock()
			shardResults[ns] = result
			shardMu.Unlock()
		}(ns)
	}
	wg.Wait()
	if buildErr != nil {
		return nil, fmt.Errorf("shard build: %w", buildErr)
	}

	// ---------------------------------------------------------------
	// Step 3: Merge G2G across shards, then derive M2G
	// ---------------------------------------------------------------
	// M2G derivation: for each user→group edge, the user inherits membership
	// in the direct group plus all ancestors of that group (from G2G rev).
	m2gBitmaps := make(map[string]*roaring.Bitmap)    // userRef → groups bitmap
	m2gCaveats := make(map[string]CaveatMap)           // userRef → {groupID → chain}

	for _, shard := range shardResults {
		for _, edge := range shard.M2GEdges {
			bm := m2gBitmaps[edge.UserRef]
			if bm == nil {
				bm = roaring.New()
				m2gBitmaps[edge.UserRef] = bm
			}
			if m2gCaveats[edge.UserRef] == nil {
				m2gCaveats[edge.UserRef] = make(CaveatMap)
			}

			// Direct membership
			bm.Add(edge.GroupID)
			m2gCaveats[edge.UserRef][edge.GroupID] = edge.Caveats

			// Transitive: inherit all ancestors from G2G rev
			if revBitmap, ok := shard.G2GRev[edge.GroupID]; ok {
				bm.Or(revBitmap)
				// Compose caveat chains through ancestors
				iter := revBitmap.Iterator()
				for iter.HasNext() {
					ancestorID := iter.Next()
					var ancestorToGroupChain CaveatChain
					if cavMap, ok := shard.G2GCaveats[ancestorID]; ok {
						ancestorToGroupChain = cavMap[edge.GroupID]
					}
					m2gCaveats[edge.UserRef][ancestorID] = composeCaveats(ancestorToGroupChain, edge.Caveats)
				}
			}
		}
	}

	// ---------------------------------------------------------------
	// Step 4: Apply changelog delta
	// ---------------------------------------------------------------
	bufferCancel()
	deltaEvents, finalRevision := changelogBuf.Drain()
	if finalRevision == "" {
		finalRevision = snapshotRevision
	}

	for _, update := range deltaEvents {
		applyDeltaEvent(update, shardResults, m2gBitmaps, m2gCaveats, groupSet)
	}

	// ---------------------------------------------------------------
	// Step 5: Write to shadow keys in Redis
	// ---------------------------------------------------------------
	pipe := ob.rdb.Pipeline()

	for ns, shard := range shardResults {
		// G2G forward bitmaps
		for groupID, bm := range shard.G2GFwd {
			saveBitmap(ctx, pipe, shadowKeys.G2GFwd(ns, groupID), bm)
		}
		// G2G reverse bitmaps
		for groupID, bm := range shard.G2GRev {
			saveBitmap(ctx, pipe, shadowKeys.G2GRev(ns, groupID), bm)
		}
		// G2G caveat maps
		for groupID, cm := range shard.G2GCaveats {
			ref, _ := shard.IDs.Lookup(groupID)
			saveCaveatMap(ctx, pipe, shadowKeys.Caveats(ns, ref), cm)
		}
		// ID map
		idBytes, _ := shard.IDs.Serialize()
		pipe.Set(ctx, shadowKeys.IDMap(ns), idBytes, 0)
	}

	// M2G bitmaps and caveat maps
	for userRef, bm := range m2gBitmaps {
		// Determine namespace from user ref or use a universal namespace
		saveBitmap(ctx, pipe, shadowKeys.M2G("users", userRef), bm)
	}
	for userRef, cm := range m2gCaveats {
		saveCaveatMap(ctx, pipe, shadowKeys.Caveats("users", userRef), cm)
	}

	pipe.Set(ctx, shadowKeys.Revision(), finalRevision, 0)

	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("writing shadow keys: %w", err)
	}

	// ---------------------------------------------------------------
	// Step 6: Atomic swap — RENAME shadow keys to live keys
	// ---------------------------------------------------------------
	if err := ob.atomicSwap(ctx, shadowKeys, liveKeys); err != nil {
		return nil, fmt.Errorf("atomic swap: %w", err)
	}

	return &OfflineBuildResult{Revision: finalRevision}, nil
}

// atomicSwap scans all shadow keys and renames them to live keys in a MULTI/EXEC.
func (ob *OfflineBuilder) atomicSwap(ctx context.Context, shadow, live RedisKeys) error {
	// Collect all shadow keys
	var shadowKeyList []string
	iter := ob.rdb.Scan(ctx, 0, shadow.Prefix+":*", 0).Iterator()
	for iter.Next(ctx) {
		shadowKeyList = append(shadowKeyList, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return err
	}

	// Build RENAME pipeline
	pipe := ob.rdb.TxPipeline()
	for _, skey := range shadowKeyList {
		// Replace shadow prefix with live prefix
		liveKey := live.Prefix + skey[len(shadow.Prefix):]
		pipe.Rename(ctx, skey, liveKey)
	}

	_, err := pipe.Exec(ctx)
	return err
}

// applyDeltaEvent applies a single changelog event to the in-memory indices.
func applyDeltaEvent(
	update *v1.RelationshipUpdate,
	shards map[string]*shardResult,
	m2gBitmaps map[string]*roaring.Bitmap,
	m2gCaveats map[string]CaveatMap,
	groupTypes map[string]bool,
) {
	rel := update.Relationship
	parentNs := rel.Resource.ObjectType
	shard, ok := shards[parentNs]
	if !ok {
		return
	}

	parentRef := parentNs + ":" + rel.Resource.ObjectId
	parentID := shard.IDs.GetOrAssign(parentRef)

	var chain CaveatChain
	if rel.OptionalCaveat != nil {
		chain = CaveatChain{{
			Name:         rel.OptionalCaveat.CaveatName,
			BoundContext: structToMap(rel.OptionalCaveat.Context),
		}}
	}

	subjType := rel.Subject.Object.ObjectType
	subjID := rel.Subject.Object.ObjectId
	subjRel := rel.Subject.OptionalRelation

	isDelete := update.Operation == v1.RelationshipUpdate_OPERATION_DELETE

	if subjRel != "" && groupTypes[subjType] {
		// G2G delta
		childRef := subjType + ":" + subjID
		childID := shard.IDs.GetOrAssign(childRef)

		if isDelete {
			if bm, ok := shard.G2GFwd[parentID]; ok {
				bm.Remove(childID)
			}
			if bm, ok := shard.G2GRev[childID]; ok {
				bm.Remove(parentID)
			}
		} else {
			ensureBitmap(shard.G2GFwd, parentID).Add(childID)
			ensureBitmap(shard.G2GRev, childID).Add(parentID)
		}
		// Re-run closure for this shard (simplified; production would be surgical)
		computeG2GClosure(shard)

		// Fan out to M2G
		for userRef, bm := range m2gBitmaps {
			if bm.Contains(childID) {
				if isDelete {
					bm.Remove(parentID)
				} else {
					bm.Add(parentID)
					if revBm, ok := shard.G2GRev[parentID]; ok {
						bm.Or(revBm)
					}
				}
			}
		}
	} else if subjRel == "" {
		// M2G delta
		userRef := subjType + ":" + subjID
		bm := m2gBitmaps[userRef]
		if bm == nil {
			bm = roaring.New()
			m2gBitmaps[userRef] = bm
		}
		if m2gCaveats[userRef] == nil {
			m2gCaveats[userRef] = make(CaveatMap)
		}

		if isDelete {
			bm.Remove(parentID)
			delete(m2gCaveats[userRef], parentID)
			// Remove ancestors
			if revBm, ok := shard.G2GRev[parentID]; ok {
				iter := revBm.Iterator()
				for iter.HasNext() {
					bm.Remove(iter.Next())
				}
			}
		} else {
			bm.Add(parentID)
			m2gCaveats[userRef][parentID] = chain
			if revBm, ok := shard.G2GRev[parentID]; ok {
				bm.Or(revBm)
				iter := revBm.Iterator()
				for iter.HasNext() {
					ancestorID := iter.Next()
					var ancestorChain CaveatChain
					if cm, ok := shard.G2GCaveats[ancestorID]; ok {
						ancestorChain = cm[parentID]
					}
					m2gCaveats[userRef][ancestorID] = composeCaveats(ancestorChain, chain)
				}
			}
		}
	}
}

// =============================================================================
// Helpers
// =============================================================================

func getCurrentRevision(ctx context.Context, client *authzed.Client) (string, error) {
	resp, err := client.CheckPermission(ctx, &v1.CheckPermissionRequest{
		Resource:   &v1.ObjectReference{ObjectType: "user", ObjectId: "__rev__"},
		Permission: "__none__",
		Subject:    &v1.SubjectReference{Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "__rev__"}},
		Consistency: &v1.Consistency{
			Requirement: &v1.Consistency_FullyConsistent{FullyConsistent: true},
		},
	})
	if resp != nil && resp.CheckedAt != nil {
		return resp.CheckedAt.Token, nil
	}
	return "", err
}

func structToMap(s *structpb.Struct) map[string]any {
	if s == nil { return nil }
	r := make(map[string]any)
	for k, v := range s.Fields { r[k] = v.AsInterface() }
	return r
}
