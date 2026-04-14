package leopard

import (
	"context"
	"fmt"
	"sync"
	"time"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/authzed-go/v1"
	"github.com/google/cel-go/cel"
	"google.golang.org/protobuf/types/known/structpb"
)

// =============================================================================
// Core Data Structures
// =============================================================================

// ObjectRef identifies a SpiceDB object (e.g., "document:quarterly-report").
type ObjectRef struct {
	Type string
	ID   string
}

func (o ObjectRef) String() string { return o.Type + ":" + o.ID }

// SubjectRef identifies a subject with optional caveat metadata.
type SubjectRef struct {
	Type     string
	ID       string
	Relation string // empty for direct users, e.g. "member" for team#member
}

func (s SubjectRef) String() string {
	if s.Relation != "" {
		return s.Type + ":" + s.ID + "#" + s.Relation
	}
	return s.Type + ":" + s.ID
}

// IndexEntry is a single row in the materialized index.
// It represents: subject S has permission P on object O,
// conditional on the attached caveats evaluating to true.
type IndexEntry struct {
	Object     ObjectRef
	Permission string
	Subject    SubjectRef
	Caveats    []CaveatRef     // empty = unconditional
	SetOp      SetOperation    // how this entry was derived
	Sources    []ObjectRef     // the intermediate objects that contributed
	ComputedAt time.Time
	Revision   string          // ZedToken at computation time
}

// CaveatRef captures which caveat guards an edge and its static context.
type CaveatRef struct {
	Name          string
	BoundContext  map[string]any // context bound at relationship-write time
	RequiredVars  []string       // variables the caller must supply at check time
}

// SetOperation records how a permission entry was derived, enabling
// the indexer to correctly handle intersections and exclusions.
type SetOperation int

const (
	SetUnion        SetOperation = iota // permission = A + B
	SetIntersection                     // permission = A & B
	SetExclusion                        // permission = A - B
)

// =============================================================================
// Group Index — Flattened transitive memberships (Leopard §3.1)
// =============================================================================

// GroupIndex maintains a fully expanded mapping from every group/team
// to its transitive members, including nested group resolution.
// This is the core of Leopard: instead of walking the graph at query time,
// we pre-compute and cache all memberships.
type GroupIndex struct {
	mu      sync.RWMutex
	// Forward map: group → set of transitive members
	members map[ObjectRef]map[SubjectRef][]CaveatRef
	// Reverse map: user → set of groups they belong to (for LookupSubjects)
	groups  map[SubjectRef]map[ObjectRef][]CaveatRef
}

func NewGroupIndex() *GroupIndex {
	return &GroupIndex{
		members: make(map[ObjectRef]map[SubjectRef][]CaveatRef),
		groups:  make(map[SubjectRef]map[ObjectRef][]CaveatRef),
	}
}

// Expand returns all transitive members of a group, with their caveat chains.
func (gi *GroupIndex) Expand(group ObjectRef) map[SubjectRef][]CaveatRef {
	gi.mu.RLock()
	defer gi.mu.RUnlock()
	result := make(map[SubjectRef][]CaveatRef)
	for subj, caveats := range gi.members[group] {
		result[subj] = caveats
	}
	return result
}

// GroupsFor returns all groups a subject belongs to (reverse lookup).
func (gi *GroupIndex) GroupsFor(subj SubjectRef) map[ObjectRef][]CaveatRef {
	gi.mu.RLock()
	defer gi.mu.RUnlock()
	result := make(map[ObjectRef][]CaveatRef)
	for group, caveats := range gi.groups[subj] {
		result[group] = caveats
	}
	return result
}

// Rebuild walks the SpiceDB relation graph via ReadRelationships and
// expands every group transitively. O(|edges| × max_depth).
func (gi *GroupIndex) Rebuild(
	ctx context.Context,
	client *authzed.Client,
	groupTypes []string, // e.g. ["team", "organization"]
	revision string,
) error {
	gi.mu.Lock()
	defer gi.mu.Unlock()

	gi.members = make(map[ObjectRef]map[SubjectRef][]CaveatRef)
	gi.groups = make(map[SubjectRef]map[ObjectRef][]CaveatRef)

	for _, gtype := range groupTypes {
		stream, err := client.ReadRelationships(ctx, &v1.ReadRelationshipsRequest{
			RelationshipFilter: &v1.RelationshipFilter{
				ResourceType: gtype,
			},
			Consistency: &v1.Consistency{
				Requirement: &v1.Consistency_AtLeastAsFresh{
					AtLeastAsFresh: &v1.ZedToken{Token: revision},
				},
			},
		})
		if err != nil {
			return fmt.Errorf("reading %s relationships: %w", gtype, err)
		}

		for {
			rel, err := stream.Recv()
			if err != nil {
				break
			}
			r := rel.GetRelationship()
			group := ObjectRef{Type: r.Resource.ObjectType, ID: r.Resource.ObjectId}
			subj := SubjectRef{
				Type:     r.Subject.Object.ObjectType,
				ID:       r.Subject.Object.ObjectId,
				Relation: r.Subject.OptionalRelation,
			}
			var caveats []CaveatRef
			if r.OptionalCaveat != nil {
				caveats = append(caveats, CaveatRef{
					Name:         r.OptionalCaveat.CaveatName,
					BoundContext: structToMap(r.OptionalCaveat.Context),
				})
			}
			gi.addMembership(group, subj, caveats)
		}
	}

	// Transitive closure: expand nested group references.
	gi.expandTransitive()
	return nil
}

func (gi *GroupIndex) addMembership(group ObjectRef, subj SubjectRef, caveats []CaveatRef) {
	if gi.members[group] == nil {
		gi.members[group] = make(map[SubjectRef][]CaveatRef)
	}
	gi.members[group][subj] = caveats

	if gi.groups[subj] == nil {
		gi.groups[subj] = make(map[ObjectRef][]CaveatRef)
	}
	gi.groups[subj][group] = caveats
}

func (gi *GroupIndex) expandTransitive() {
	changed := true
	for changed {
		changed = false
		for group, members := range gi.members {
			for subj, caveats := range members {
				// If the subject is itself a group reference (e.g., team:eng#member),
				// pull in all of that group's members transitively.
				if subj.Relation != "" {
					nestedGroup := ObjectRef{Type: subj.Type, ID: subj.ID}
					for nestedMember, nestedCaveats := range gi.members[nestedGroup] {
						if _, exists := gi.members[group][nestedMember]; !exists {
							// Compose caveat chains: both parent and child caveats apply
							composedCaveats := composeCaveats(caveats, nestedCaveats)
							gi.addMembership(group, nestedMember, composedCaveats)
							changed = true
						}
					}
				}
			}
		}
	}
}

// =============================================================================
// Permission Index — Pre-computed permissions with set operations (Leopard §3.2)
// =============================================================================

// PermissionIndex stores the materialized result of evaluating each permission
// definition, correctly handling union (+), intersection (&), and exclusion (-).
type PermissionIndex struct {
	mu      sync.RWMutex
	// object+permission → set of subjects with that permission
	entries map[string]map[SubjectRef]*IndexEntry
	// reverse: subject → set of object+permission (for LookupSubjects)
	reverse map[SubjectRef]map[string]*IndexEntry
}

func NewPermissionIndex() *PermissionIndex {
	return &PermissionIndex{
		entries: make(map[string]map[SubjectRef]*IndexEntry),
		reverse: make(map[SubjectRef]map[string]*IndexEntry),
	}
}

func permKey(obj ObjectRef, perm string) string {
	return obj.String() + "#" + perm
}

// Check performs an O(1) index lookup instead of a graph walk.
// Returns the IndexEntry if found, plus the list of caveats that
// must be evaluated with runtime context.
func (pi *PermissionIndex) Check(
	obj ObjectRef,
	permission string,
	subject SubjectRef,
) (*IndexEntry, bool) {
	pi.mu.RLock()
	defer pi.mu.RUnlock()
	key := permKey(obj, permission)
	if subjects, ok := pi.entries[key]; ok {
		if entry, ok := subjects[subject]; ok {
			return entry, true
		}
	}
	return nil, false
}

// LookupSubjects returns all subjects with a given permission on an object.
// This is the "reverse index" query critical for Leopard performance.
func (pi *PermissionIndex) LookupSubjects(
	obj ObjectRef,
	permission string,
) []IndexEntry {
	pi.mu.RLock()
	defer pi.mu.RUnlock()
	key := permKey(obj, permission)
	var results []IndexEntry
	for _, entry := range pi.entries[key] {
		results = append(results, *entry)
	}
	return results
}

// LookupResources returns all objects a subject has a permission on.
func (pi *PermissionIndex) LookupResources(
	subject SubjectRef,
	permission string,
) []IndexEntry {
	pi.mu.RLock()
	defer pi.mu.RUnlock()
	var results []IndexEntry
	for key, entry := range pi.reverse[subject] {
		// Filter to the requested permission
		if entry.Permission == permission {
			_ = key
			results = append(results, *entry)
		}
	}
	return results
}

// =============================================================================
// Permission Materializer — Evaluates schema definitions into index entries
// =============================================================================

// PermissionDef describes a single permission's set-algebra expression tree.
// The materializer walks these definitions to build the PermissionIndex.
type PermissionDef struct {
	Name     string
	Operands []PermissionOperand
}

type PermissionOperand struct {
	Source    string       // relation name or arrow (e.g. "folder->read")
	Op       SetOperation // how to combine with prior operands
	Caveats  []string     // caveat names attached at schema level
}

// Materializer builds the PermissionIndex by evaluating permission definitions
// against the GroupIndex and raw SpiceDB relationships.
type Materializer struct {
	client     *authzed.Client
	groupIndex *GroupIndex
	permIndex  *PermissionIndex
	permDefs   map[string][]PermissionDef // object_type → permission definitions
}

func NewMaterializer(
	client *authzed.Client,
	groupIndex *GroupIndex,
	permDefs map[string][]PermissionDef,
) *Materializer {
	return &Materializer{
		client:     client,
		groupIndex: groupIndex,
		permIndex:  NewPermissionIndex(),
		permDefs:   permDefs,
	}
}

// MaterializeObject computes all permissions for a single object.
// This is where intersection and exclusion logic lives.
func (m *Materializer) MaterializeObject(
	ctx context.Context,
	obj ObjectRef,
	revision string,
) error {
	defs, ok := m.permDefs[obj.Type]
	if !ok {
		return nil
	}

	for _, def := range defs {
		subjects, err := m.evaluatePermission(ctx, obj, def, revision)
		if err != nil {
			return fmt.Errorf("materializing %s#%s: %w", obj, def.Name, err)
		}

		m.permIndex.mu.Lock()
		key := permKey(obj, def.Name)
		m.permIndex.entries[key] = make(map[SubjectRef]*IndexEntry)

		for subj, entry := range subjects {
			entry.ComputedAt = time.Now()
			entry.Revision = revision
			m.permIndex.entries[key][subj] = entry

			if m.permIndex.reverse[subj] == nil {
				m.permIndex.reverse[subj] = make(map[string]*IndexEntry)
			}
			m.permIndex.reverse[subj][key] = entry
		}
		m.permIndex.mu.Unlock()
	}

	return nil
}

// evaluatePermission walks the operand tree, applying union/intersection/exclusion.
func (m *Materializer) evaluatePermission(
	ctx context.Context,
	obj ObjectRef,
	def PermissionDef,
	revision string,
) (map[SubjectRef]*IndexEntry, error) {
	var accumulated map[SubjectRef]*IndexEntry

	for i, operand := range def.Operands {
		// Resolve this operand to a set of subjects
		subjects, err := m.resolveOperand(ctx, obj, operand, revision)
		if err != nil {
			return nil, err
		}

		if i == 0 {
			// First operand initializes the set
			accumulated = subjects
			continue
		}

		switch operand.Op {
		case SetUnion:
			// A + B: merge subjects into accumulated
			for subj, entry := range subjects {
				if existing, ok := accumulated[subj]; ok {
					// Merge caveats — union means EITHER caveat chain suffices
					existing.Caveats = unionCaveats(existing.Caveats, entry.Caveats)
				} else {
					accumulated[subj] = entry
				}
			}

		case SetIntersection:
			// A & B: keep only subjects present in BOTH sets
			intersected := make(map[SubjectRef]*IndexEntry)
			for subj, entryA := range accumulated {
				if entryB, ok := subjects[subj]; ok {
					// Both caveats must hold — compose them
					intersected[subj] = &IndexEntry{
						Object:     obj,
						Permission: def.Name,
						Subject:    subj,
						Caveats:    composeCaveats(entryA.Caveats, entryB.Caveats),
						SetOp:      SetIntersection,
						Sources:    append(entryA.Sources, entryB.Sources...),
					}
				}
			}
			accumulated = intersected

		case SetExclusion:
			// A - B: remove subjects present in the exclusion set
			for subj := range subjects {
				delete(accumulated, subj)
			}
		}
	}

	return accumulated, nil
}

// resolveOperand fetches the subject set for a single operand.
// Handles direct relations, arrows (folder->read), and group expansion.
func (m *Materializer) resolveOperand(
	ctx context.Context,
	obj ObjectRef,
	operand PermissionOperand,
	revision string,
) (map[SubjectRef]*IndexEntry, error) {
	result := make(map[SubjectRef]*IndexEntry)

	// Read direct relationships for this relation on the object
	stream, err := m.client.ReadRelationships(ctx, &v1.ReadRelationshipsRequest{
		RelationshipFilter: &v1.RelationshipFilter{
			ResourceType:       obj.Type,
			OptionalResourceId: obj.ID,
			OptionalRelation:   operand.Source,
		},
		Consistency: &v1.Consistency{
			Requirement: &v1.Consistency_AtLeastAsFresh{
				AtLeastAsFresh: &v1.ZedToken{Token: revision},
			},
		},
	})
	if err != nil {
		return nil, err
	}

	for {
		rel, err := stream.Recv()
		if err != nil {
			break
		}
		r := rel.GetRelationship()
		subj := SubjectRef{
			Type:     r.Subject.Object.ObjectType,
			ID:       r.Subject.Object.ObjectId,
			Relation: r.Subject.OptionalRelation,
		}

		var caveats []CaveatRef
		if r.OptionalCaveat != nil {
			caveats = append(caveats, CaveatRef{
				Name:         r.OptionalCaveat.CaveatName,
				BoundContext: structToMap(r.OptionalCaveat.Context),
			})
		}

		// If the subject is a group reference, expand via GroupIndex
		if subj.Relation != "" {
			group := ObjectRef{Type: subj.Type, ID: subj.ID}
			for member, groupCaveats := range m.groupIndex.Expand(group) {
				composed := composeCaveats(caveats, groupCaveats)
				result[member] = &IndexEntry{
					Object:     obj,
					Permission: operand.Source,
					Subject:    member,
					Caveats:    composed,
					Sources:    []ObjectRef{group},
				}
			}
		} else {
			result[subj] = &IndexEntry{
				Object:     obj,
				Permission: operand.Source,
				Subject:    subj,
				Caveats:    caveats,
			}
		}
	}

	return result, nil
}

// =============================================================================
// Caveat Evaluator — Runtime CEL evaluation against index entries
// =============================================================================

// CaveatEvaluator runs CEL programs against the caveats attached to index entries.
// This is the bridge between pre-computed permissions and runtime context.
type CaveatEvaluator struct {
	mu       sync.RWMutex
	programs map[string]cel.Program // caveat_name → compiled CEL program
}

func NewCaveatEvaluator() *CaveatEvaluator {
	return &CaveatEvaluator{
		programs: make(map[string]cel.Program),
	}
}

// RegisterCaveat compiles a CEL expression and caches the program.
func (ce *CaveatEvaluator) RegisterCaveat(name string, expression string, vars map[string]*cel.Type) error {
	env, err := cel.NewEnv(cel.Variable("context", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		return err
	}
	ast, issues := env.Compile(expression)
	if issues != nil && issues.Err() != nil {
		return issues.Err()
	}
	prg, err := env.Program(ast)
	if err != nil {
		return err
	}
	ce.mu.Lock()
	ce.programs[name] = prg
	ce.mu.Unlock()
	return nil
}

// CheckResult represents the outcome of a permission check after caveat evaluation.
type CheckResult int

const (
	Allowed            CheckResult = iota
	Denied
	ConditionallyDenied // caveats couldn't be fully evaluated (missing context)
)

// Evaluate runs all caveats on an index entry against the provided runtime context.
// Returns Allowed only if ALL caveats pass.
func (ce *CaveatEvaluator) Evaluate(
	entry *IndexEntry,
	runtimeContext map[string]any,
) (CheckResult, error) {
	if len(entry.Caveats) == 0 {
		return Allowed, nil
	}

	ce.mu.RLock()
	defer ce.mu.RUnlock()

	for _, caveat := range entry.Caveats {
		prg, ok := ce.programs[caveat.Name]
		if !ok {
			return ConditionallyDenied, fmt.Errorf("unknown caveat: %s", caveat.Name)
		}

		// Merge bound context (from relationship) with runtime context (from caller)
		mergedCtx := make(map[string]any)
		for k, v := range caveat.BoundContext {
			mergedCtx[k] = v
		}
		for k, v := range runtimeContext {
			mergedCtx[k] = v
		}

		out, _, err := prg.Eval(map[string]any{"context": mergedCtx})
		if err != nil {
			return ConditionallyDenied, fmt.Errorf("evaluating caveat %s: %w", caveat.Name, err)
		}

		if result, ok := out.Value().(bool); !ok || !result {
			return Denied, nil
		}
	}

	return Allowed, nil
}

// =============================================================================
// Changelog Watcher — Incremental index updates (Leopard §4)
// =============================================================================

// ChangelogWatcher subscribes to SpiceDB's Watch API and triggers
// incremental index rebuilds for affected objects.
type ChangelogWatcher struct {
	client       *authzed.Client
	groupIndex   *GroupIndex
	materializer *Materializer
	lastRevision string
}

func NewChangelogWatcher(
	client *authzed.Client,
	groupIndex *GroupIndex,
	materializer *Materializer,
	startRevision string,
) *ChangelogWatcher {
	return &ChangelogWatcher{
		client:       client,
		groupIndex:   groupIndex,
		materializer: materializer,
		lastRevision: startRevision,
	}
}

// Watch starts the incremental update loop. It processes changelog entries
// and selectively re-materializes affected index entries.
func (cw *ChangelogWatcher) Watch(ctx context.Context) error {
	stream, err := cw.client.Watch(ctx, &v1.WatchRequest{
		OptionalStartCursor: &v1.ZedToken{Token: cw.lastRevision},
	})
	if err != nil {
		return fmt.Errorf("starting watch: %w", err)
	}

	for {
		resp, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("watch recv: %w", err)
		}

		revision := resp.ChangesThrough.Token
		affectedObjects := make(map[ObjectRef]bool)

		for _, update := range resp.Updates {
			rel := update.Relationship
			obj := ObjectRef{
				Type: rel.Resource.ObjectType,
				ID:   rel.Resource.ObjectId,
			}
			affectedObjects[obj] = true

			// If a group membership changed, rebuild the group index
			// for that group and all parents.
			if isGroupType(rel.Resource.ObjectType) {
				cw.rebuildGroupChain(ctx, obj, revision)
			}
		}

		// Re-materialize permissions for all affected objects
		for obj := range affectedObjects {
			if err := cw.materializer.MaterializeObject(ctx, obj, revision); err != nil {
				return fmt.Errorf("re-materializing %s: %w", obj, err)
			}
		}

		cw.lastRevision = revision
	}
}

// rebuildGroupChain incrementally rebuilds the group index for a group
// and any parent groups that include it via nested membership.
func (cw *ChangelogWatcher) rebuildGroupChain(
	ctx context.Context,
	group ObjectRef,
	revision string,
) {
	// Phase 1: Rebuild the direct group
	cw.groupIndex.Rebuild(ctx, cw.client, []string{group.Type}, revision)

	// Phase 2: Find parent groups that reference this group and rebuild them.
	// In Leopard, this is the "invalidation fan-out" — a change to team:eng
	// must invalidate all teams that include team:eng#member.
	// The GroupIndex.groups reverse map gives us the parents.
	parents := cw.groupIndex.GroupsFor(SubjectRef{
		Type:     group.Type,
		ID:       group.ID,
		Relation: "member",
	})
	for parent := range parents {
		cw.groupIndex.Rebuild(ctx, cw.client, []string{parent.Type}, revision)
	}
}

// =============================================================================
// Top-Level Service — Ties everything together
// =============================================================================

// LeopardService is the main entry point. It wraps SpiceDB with a
// materialized index layer and provides fast permission checks.
type LeopardService struct {
	client       *authzed.Client
	groupIndex   *GroupIndex
	permIndex    *PermissionIndex
	caveatEval   *CaveatEvaluator
	materializer *Materializer
	watcher      *ChangelogWatcher
}

type LeopardConfig struct {
	SpiceDBEndpoint string
	SpiceDBToken    string
	GroupTypes      []string              // types to index (e.g., ["team", "organization"])
	PermDefs        map[string][]PermissionDef // schema-derived permission definitions
}

func NewLeopardService(cfg LeopardConfig) (*LeopardService, error) {
	client, err := authzed.NewClient(
		cfg.SpiceDBEndpoint,
		// In production, use grpc.WithTransportCredentials(...)
	)
	if err != nil {
		return nil, err
	}

	groupIndex := NewGroupIndex()
	materializer := NewMaterializer(client, groupIndex, cfg.PermDefs)

	return &LeopardService{
		client:       client,
		groupIndex:   groupIndex,
		permIndex:    materializer.permIndex,
		caveatEval:   NewCaveatEvaluator(),
		materializer: materializer,
	}, nil
}

// CheckPermission performs an indexed permission check.
//
// Flow:
//   1. Look up (object, permission, subject) in the PermissionIndex — O(1).
//   2. If found, evaluate any attached caveats with the runtime context.
//   3. If not found in the index, fall back to SpiceDB's native Check RPC.
//
// This gives us Leopard's key property: most checks are a single hash lookup
// plus caveat evaluation, rather than a graph walk.
func (ls *LeopardService) CheckPermission(
	ctx context.Context,
	object ObjectRef,
	permission string,
	subject SubjectRef,
	caveatContext map[string]any,
) (CheckResult, error) {
	// Fast path: index lookup
	entry, found := ls.permIndex.Check(object, permission, subject)
	if found {
		return ls.caveatEval.Evaluate(entry, caveatContext)
	}

	// Slow path: fall back to SpiceDB native check
	resp, err := ls.client.CheckPermission(ctx, &v1.CheckPermissionRequest{
		Resource:   &v1.ObjectReference{ObjectType: object.Type, ObjectId: object.ID},
		Permission: permission,
		Subject: &v1.SubjectReference{
			Object: &v1.ObjectReference{ObjectType: subject.Type, ObjectId: subject.ID},
		},
		Context: mapToStruct(caveatContext),
	})
	if err != nil {
		return Denied, err
	}

	switch resp.Permissionship {
	case v1.CheckPermissionResponse_PERMISSIONSHIP_HAS_PERMISSION:
		return Allowed, nil
	case v1.CheckPermissionResponse_PERMISSIONSHIP_CONDITIONAL_PERMISSION:
		return ConditionallyDenied, nil
	default:
		return Denied, nil
	}
}

// LookupSubjects returns all subjects with a permission on an object,
// after evaluating caveats with the provided context.
func (ls *LeopardService) LookupSubjects(
	ctx context.Context,
	object ObjectRef,
	permission string,
	caveatContext map[string]any,
) ([]SubjectRef, error) {
	entries := ls.permIndex.LookupSubjects(object, permission)
	var results []SubjectRef

	for _, entry := range entries {
		result, err := ls.caveatEval.Evaluate(&entry, caveatContext)
		if err != nil {
			continue
		}
		if result == Allowed {
			results = append(results, entry.Subject)
		}
	}

	return results, nil
}

// Bootstrap performs the initial full index build.
func (ls *LeopardService) Bootstrap(ctx context.Context, cfg LeopardConfig) error {
	// Step 1: Get current revision
	resp, err := ls.client.CheckPermission(ctx, &v1.CheckPermissionRequest{
		Resource:   &v1.ObjectReference{ObjectType: "user", ObjectId: "__bootstrap__"},
		Permission: "nonexistent",
		Subject:    &v1.SubjectReference{Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "__bootstrap__"}},
		Consistency: &v1.Consistency{
			Requirement: &v1.Consistency_FullyConsistent{FullyConsistent: true},
		},
	})
	// Error is expected (no permission), but we get the revision token
	revision := ""
	if resp != nil {
		revision = resp.CheckedAt.Token
	}

	// Step 2: Build group index
	if err := ls.groupIndex.Rebuild(ctx, ls.client, cfg.GroupTypes, revision); err != nil {
		return fmt.Errorf("group index rebuild: %w", err)
	}

	// Step 3: Materialize all permissions (in production, parallelize this)
	// In a real system, you'd enumerate all objects from your application DB
	// and call MaterializeObject for each one.

	// Step 4: Start changelog watcher for incremental updates
	ls.watcher = NewChangelogWatcher(ls.client, ls.groupIndex, ls.materializer, revision)
	go func() {
		if err := ls.watcher.Watch(ctx); err != nil {
			// In production: log, metric, retry with backoff
			_ = err
		}
	}()

	return nil
}

// =============================================================================
// Helpers
// =============================================================================

func composeCaveats(a, b []CaveatRef) []CaveatRef {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	result := make([]CaveatRef, 0, len(a)+len(b))
	result = append(result, a...)
	result = append(result, b...)
	return result
}

func unionCaveats(a, b []CaveatRef) []CaveatRef {
	// For unions, if either path is unconditional, the result is unconditional
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	// Otherwise keep the shorter caveat chain (less restrictive path)
	if len(a) <= len(b) {
		return a
	}
	return b
}

func isGroupType(t string) bool {
	return t == "team" || t == "organization"
}

func structToMap(s *structpb.Struct) map[string]any {
	if s == nil {
		return nil
	}
	result := make(map[string]any)
	for k, v := range s.Fields {
		result[k] = v.AsInterface()
	}
	return result
}

func mapToStruct(m map[string]any) *structpb.Struct {
	if m == nil {
		return nil
	}
	s, _ := structpb.NewStruct(m)
	return s
}
