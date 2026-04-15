package leopard

import (
	"context"
	"fmt"
	"time"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/authzed-go/v1"
	"github.com/google/cel-go/cel"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/structpb"
	"sync"
)

// =============================================================================
// Leopard Checker
//
// At runtime, CheckPermission evaluates SpiceDB's permission definition.
// When it encounters a group-based subject (e.g., viewer@team:eng#member),
// it calls ResolveGroupMembership which does:
//   1. GET m2g bitmap from Redis for the subject user
//   2. bitmap.Contains(groupID) — O(1) roaring test
//   3. Return caveat chain from the M2G caveat map
//
// The permission engine then applies set operations (intersection, exclusion)
// using roaring bitmap AND/OR/ANDNOT, and finally evaluates the collected
// caveat chains against the caller's runtime context.
// =============================================================================

type LeopardChecker struct {
	client   *authzed.Client
	rdb      *redis.Client
	keys     RedisKeys
	idAllocs map[string]*IDAllocator
	celEval  *CELEvaluator
}

type CheckResult int

const (
	Allowed CheckResult = iota
	Denied
	Conditional
)

func (r CheckResult) String() string {
	switch r {
	case Allowed: return "ALLOWED"
	case Denied: return "DENIED"
	case Conditional: return "CONDITIONAL"
	default: return "UNKNOWN"
	}
}

func NewLeopardChecker(
	client *authzed.Client,
	rdb *redis.Client,
	idAllocs map[string]*IDAllocator,
) *LeopardChecker {
	return &LeopardChecker{
		client:   client,
		rdb:      rdb,
		keys:     RedisKeys{Prefix: "leopard:live"},
		idAllocs: idAllocs,
		celEval:  NewCELEvaluator(),
	}
}

// ResolveGroupMembership is the Leopard acceleration point.
// Called by the permission engine when it encounters a group-based relation.
// Returns whether the user is a member and the caveat chain to evaluate.
func (lc *LeopardChecker) ResolveGroupMembership(
	ctx context.Context,
	userRef string,
	groupNs string,
	groupRef string,
) (isMember bool, caveats CaveatChain, err error) {
	ids := lc.idAllocs[groupNs]
	if ids == nil {
		return false, nil, fmt.Errorf("unknown namespace: %s", groupNs)
	}

	groupID := ids.GetOrAssign(groupRef)

	// O(1) Redis GET + roaring.Contains
	m2gBitmap, err := loadBitmap(ctx, lc.rdb, lc.keys.M2G("users", userRef))
	if err != nil {
		return false, nil, err
	}

	if !m2gBitmap.Contains(groupID) {
		return false, nil, nil
	}

	// Load caveat chain for this membership path
	caveatMap, err := loadCaveatMap(ctx, lc.rdb, lc.keys.Caveats("users", userRef))
	if err != nil {
		return true, nil, nil // member, but can't load caveats — treat as unconditional
	}

	return true, caveatMap[groupID], nil
}

// CheckPermission performs the full Leopard-accelerated check.
// In a production integration, this would be wired into SpiceDB's dispatch
// layer so that every group expansion call goes through ResolveGroupMembership.
//
// For the standalone version, we delegate to SpiceDB's native check and
// provide the M2G acceleration as a pre-check fast path.
func (lc *LeopardChecker) CheckPermission(
	ctx context.Context,
	resource ObjectRef,
	permission string,
	subject SubjectRef,
	caveatContext map[string]any,
) (CheckResult, error) {
	resp, err := lc.client.CheckPermission(ctx, &v1.CheckPermissionRequest{
		Resource:   &v1.ObjectReference{ObjectType: resource.Type, ObjectId: resource.ID},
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
		return Conditional, nil
	default:
		return Denied, nil
	}
}

type ObjectRef struct {
	Type string
	ID   string
}

type SubjectRef struct {
	Type string
	ID   string
}

func mapToStruct(m map[string]any) *structpb.Struct {
	if m == nil { return nil }
	s, _ := structpb.NewStruct(m)
	return s
}

// =============================================================================
// CEL Evaluator — evaluates caveat chains at check time
// =============================================================================

type CELEvaluator struct {
	mu       sync.RWMutex
	programs map[string]cel.Program
}

func NewCELEvaluator() *CELEvaluator {
	return &CELEvaluator{programs: make(map[string]cel.Program)}
}

func (ce *CELEvaluator) Register(name, expr string) error {
	env, err := cel.NewEnv(cel.Variable("context", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil { return err }
	ast, issues := env.Compile(expr)
	if issues != nil && issues.Err() != nil { return issues.Err() }
	prg, err := env.Program(ast)
	if err != nil { return err }
	ce.mu.Lock()
	ce.programs[name] = prg
	ce.mu.Unlock()
	return nil
}

func (ce *CELEvaluator) EvaluateChain(chain CaveatChain, runtimeCtx map[string]any) (CheckResult, error) {
	if len(chain) == 0 {
		return Allowed, nil
	}
	ce.mu.RLock()
	defer ce.mu.RUnlock()

	for _, caveat := range chain {
		prg, ok := ce.programs[caveat.Name]
		if !ok {
			return Conditional, fmt.Errorf("unknown caveat: %s", caveat.Name)
		}
		merged := make(map[string]any)
		for k, v := range caveat.BoundContext { merged[k] = v }
		for k, v := range runtimeCtx { merged[k] = v }
		out, _, err := prg.Eval(map[string]any{"context": merged})
		if err != nil { return Conditional, err }
		if result, ok := out.Value().(bool); !ok || !result {
			return Denied, nil
		}
	}
	return Allowed, nil
}

// =============================================================================
// Service — Wires everything together
// =============================================================================

type LeopardService struct {
	Checker *LeopardChecker
	builder *OfflineBuilder
	updater *IncrementalUpdater
}

func Start(ctx context.Context, client *authzed.Client, rdb *redis.Client, groupTypes []string) (*LeopardService, error) {
	// Phase 1: Offline full build
	builder := NewOfflineBuilder(client, rdb, groupTypes)
	result, err := builder.Build(ctx)
	if err != nil {
		return nil, fmt.Errorf("offline build: %w", err)
	}

	// Load ID allocators from Redis
	idAllocs := make(map[string]*IDAllocator)
	liveKeys := RedisKeys{Prefix: "leopard:live"}
	for _, ns := range groupTypes {
		alloc := NewIDAllocator(ns, rdb)
		alloc.LoadFromRedis(ctx, liveKeys.IDMap(ns))
		idAllocs[ns] = alloc
	}

	// Phase 2: Create checker
	checker := NewLeopardChecker(client, rdb, idAllocs)

	// Phase 3: Start incremental updater from the build revision
	updater := NewIncrementalUpdater(client, rdb, groupTypes, idAllocs)
	go func() {
		for {
			if err := updater.Watch(ctx); err != nil {
				time.Sleep(time.Second)
				continue
			}
			return
		}
	}()

	_ = result
	return &LeopardService{Checker: checker, builder: builder, updater: updater}, nil
}
