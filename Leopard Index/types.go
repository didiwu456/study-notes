package leopard

import (
	"context"
	"fmt"
	"sync"

	"github.com/RoaringBitmap/roaring"
	"github.com/redis/go-redis/v9"
	"github.com/vmihailenco/msgpack/v5"
)

// =============================================================================
// ID Allocator — Maps ObjectRefs to stable integer IDs for bitmap positions
// =============================================================================

type IDAllocator struct {
	mu      sync.RWMutex
	toID    map[string]uint32 // "team:engineering" → 1
	fromID  map[uint32]string // 1 → "team:engineering"
	nextID  uint32
	ns      string
	rdb     *redis.Client
}

func NewIDAllocator(ns string, rdb *redis.Client) *IDAllocator {
	return &IDAllocator{
		toID: make(map[string]uint32),
		fromID: make(map[uint32]string),
		nextID: 1,
		ns: ns,
		rdb: rdb,
	}
}

func (a *IDAllocator) GetOrAssign(ref string) uint32 {
	a.mu.RLock()
	if id, ok := a.toID[ref]; ok {
		a.mu.RUnlock()
		return id
	}
	a.mu.RUnlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	if id, ok := a.toID[ref]; ok {
		return id
	}
	id := a.nextID
	a.nextID++
	a.toID[ref] = id
	a.fromID[id] = ref
	return id
}

func (a *IDAllocator) Lookup(id uint32) (string, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	ref, ok := a.fromID[id]
	return ref, ok
}

func (a *IDAllocator) LoadFromRedis(ctx context.Context, key string) error {
	data, err := a.rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return nil
	}
	if err != nil {
		return err
	}
	m := make(map[string]uint32)
	if err := msgpack.Unmarshal(data, &m); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for ref, id := range m {
		a.toID[ref] = id
		a.fromID[id] = ref
		if id >= a.nextID {
			a.nextID = id + 1
		}
	}
	return nil
}

func (a *IDAllocator) Serialize() ([]byte, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return msgpack.Marshal(a.toID)
}

// =============================================================================
// Caveat types
// =============================================================================

type CaveatRef struct {
	Name         string         `msgpack:"n"`
	BoundContext map[string]any `msgpack:"c"`
}

type CaveatChain []CaveatRef

// CaveatMap stores caveat chains keyed by the target group ID.
// For M2G: m2g_caveats[userID][groupID] = chain
// For G2G: g2g_caveats[parentID][childID] = chain
type CaveatMap map[uint32]CaveatChain

func composeCaveats(a, b CaveatChain) CaveatChain {
	if len(a) == 0 { return b }
	if len(b) == 0 { return a }
	r := make(CaveatChain, 0, len(a)+len(b))
	return append(append(r, a...), b...)
}

// =============================================================================
// Redis Key Layout
// =============================================================================

type RedisKeys struct {
	Prefix string // "leopard:live" or "leopard:shadow:{buildID}"
}

func (k RedisKeys) G2GFwd(ns string, groupID uint32) string {
	return fmt.Sprintf("%s:g2g:fwd:%s:%d", k.Prefix, ns, groupID)
}

func (k RedisKeys) G2GRev(ns string, groupID uint32) string {
	return fmt.Sprintf("%s:g2g:rev:%s:%d", k.Prefix, ns, groupID)
}

func (k RedisKeys) M2G(ns string, userRef string) string {
	return fmt.Sprintf("%s:m2g:%s:%s", k.Prefix, ns, userRef)
}

func (k RedisKeys) Caveats(ns string, entityRef string) string {
	return fmt.Sprintf("%s:caveats:%s:%s", k.Prefix, ns, entityRef)
}

func (k RedisKeys) IDMap(ns string) string {
	return fmt.Sprintf("%s:id_map:%s", k.Prefix, ns)
}

func (k RedisKeys) Revision() string {
	return fmt.Sprintf("%s:revision", k.Prefix)
}

func (k RedisKeys) M2GPattern(ns string) string {
	return fmt.Sprintf("%s:m2g:%s:*", k.Prefix, ns)
}

// =============================================================================
// Bitmap Redis Helpers
// =============================================================================

func loadBitmap(ctx context.Context, rdb *redis.Client, key string) (*roaring.Bitmap, error) {
	data, err := rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return roaring.New(), nil
	}
	if err != nil {
		return nil, err
	}
	bm := roaring.New()
	if _, err := bm.FromBuffer(data); err != nil {
		return nil, err
	}
	return bm, nil
}

func saveBitmap(ctx context.Context, pipe redis.Pipeliner, key string, bm *roaring.Bitmap) {
	data, _ := bm.ToBytes()
	pipe.Set(ctx, key, data, 0)
}

func loadCaveatMap(ctx context.Context, rdb *redis.Client, key string) (CaveatMap, error) {
	data, err := rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return make(CaveatMap), nil
	}
	if err != nil {
		return nil, err
	}
	cm := make(CaveatMap)
	if err := msgpack.Unmarshal(data, &cm); err != nil {
		return nil, err
	}
	return cm, nil
}

func saveCaveatMap(ctx context.Context, pipe redis.Pipeliner, key string, cm CaveatMap) {
	data, _ := msgpack.Marshal(cm)
	pipe.Set(ctx, key, data, 0)
}
