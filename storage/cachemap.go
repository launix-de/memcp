/*
Copyright (C) 2025-2026  MemCP Contributors

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "fmt"
import "sync"
import "time"
import "context"
import "sync/atomic"
import "runtime/debug"
import "github.com/launix-de/memcp/scm"

// Per-entry overhead: cacheMapEntry struct (~80 bytes) + map bucket slot (~128 bytes) + softItem (~120 bytes)
const cacheMapEntryOverhead = 328

type cacheMapEntry struct {
	cm       *cacheMap
	key      string
	value    scm.Scmer
	size     int64
	lastUsed atomic.Int64 // UnixNano timestamp, lock-free for concurrent reads
}

type cacheMap struct {
	call      func(...scm.Scmer) scm.Scmer // immutable owner accessor, initialized before publication
	factories *cacheMapFactoryLifetime     // process owner, independent of request/entry lifetime
	// residentBytes is published at entry replacement/eviction boundaries.
	// Owning tables can include memo entries without taking the cache mutex.
	residentBytes atomic.Int64
	mu            sync.RWMutex
	entries       map[string]*cacheMapEntry
	flights       map[string]*cacheMapFlight
	closed        bool
	closeDone     chan struct{}
	publications  sync.WaitGroup
	producers     sync.WaitGroup // includes abandoned flights until their factories actually finish
}

type cacheMapFlight struct {
	done       chan struct{}
	cancel     context.CancelFunc
	value      scm.Scmer
	panicValue any
	failed     bool
	waiters    int
}

var cacheMapCallableType = &scm.TypeDescriptor{Kind: "func", Label: "cachemap", Description: "thread-safe cache accessor",
	Params: []*scm.TypeDescriptor{
		{Kind: "any", Label: "key", Description: "cache key", Optional: true},
		{Kind: "any", Label: "value_or_query_state", Description: "value to store, or query state when supplying a factory", Optional: true},
		{Kind: "func", CallsOnce: true, Label: "factory", Description: "zero-argument factory used on a cache miss", Optional: true, Params: []*scm.TypeDescriptor{}, Return: &scm.TypeDescriptor{Kind: "any", Label: "value"}},
	},
	Return: &scm.TypeDescriptor{Kind: "any", Label: "result", Description: "cached value, stored value, or key list depending on the operation"},
}

var cacheMapCallableTypeID = scm.RegisterCallableType(cacheMapCallableType)

// NewCacheMap creates a new cachemap and returns a Scheme function.
// (cachemap key value) — set entry
// (cachemap key) — get entry, using the optional constructor factory(key) on a miss
// (cachemap) — list all keys
// (cachemap key queryState factory) — get or run factory() once per concurrent miss
// The access-local factory overrides the constructor factory only on a miss.
// A cached nil is a hit; failures are not cached. Factories run outside cache locks.
// Each constructor owns an independent cache, whose lifetime is chosen by its caller.
func NewCacheMap(a ...scm.Scmer) scm.Scmer {
	if len(a) > 1 {
		panic("newcachemap: expected an optional factory")
	}
	factory := scm.NewNil()
	if len(a) == 1 {
		factory = a[0]
	}
	// The constructor factory is immutable and retained only by this accessor.
	cm := &cacheMap{
		entries:   make(map[string]*cacheMapEntry),
		flights:   make(map[string]*cacheMapFlight),
		factories: processCacheMapFactories,
	}
	cm.call = func(a ...scm.Scmer) scm.Scmer {
		switch len(a) {
		case 0:
			// list all keys
			cm.mu.RLock()
			if cm.closed {
				cm.mu.RUnlock()
				panic("cachemap is closed")
			}
			keys := make([]scm.Scmer, 0, len(cm.entries))
			for k := range cm.entries {
				keys = append(keys, scm.NewString(k))
			}
			cm.mu.RUnlock()
			return scm.NewSlice(keys)
		case 1:
			// get
			key := scm.String(a[0])
			cm.mu.RLock()
			if cm.closed {
				cm.mu.RUnlock()
				panic("cachemap is closed")
			}
			entry, ok := cm.entries[key]
			cm.mu.RUnlock()
			if !ok {
				if factory.IsNil() {
					return scm.NewNil()
				}
				cacheKey := a[0]
				return cm.getOrCompute(key, scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
					return scm.Apply(factory, cacheKey)
				}))
			}
			entry.lastUsed.Store(time.Now().UnixNano())
			return entry.value
		case 2:
			// set
			key := scm.String(a[0])
			value := a[1]
			cm.store(key, value)
			return value
		case 3:
			return cm.getOrCompute(scm.String(a[0]), a[1], a[2])
		default:
			panic("cachemap: expected 0, 1, 2, or 3 arguments")
		}
	}
	return scm.NewClusterFunc(cm.call, cm, cacheMapCallableTypeID)
}

func newCacheMapEntry(cm *cacheMap, key string, value scm.Scmer) *cacheMapEntry {
	entry := &cacheMapEntry{
		cm:    cm,
		key:   key,
		value: value,
		size:  int64(scm.ComputeSize(value)) + cacheMapEntryOverhead + int64(len(key)),
	}
	entry.lastUsed.Store(time.Now().UnixNano())
	return entry
}

func registerCacheMapEntry(entry *cacheMapEntry) {
	GlobalCache.AddItem(
		entry,
		entry.size,
		TypeCacheEntry,
		cacheMapCleanup,
		cacheMapGetLastUsed,
		nil,
	)
}

func (cm *cacheMap) store(key string, value scm.Scmer) {
	entry := newCacheMapEntry(cm, key, value)
	cm.mu.Lock()
	if cm.closed {
		cm.mu.Unlock()
		panic("cachemap is closed")
	}
	cm.publications.Add(1)
	defer cm.publications.Done()
	old := cm.entries[key]
	cm.entries[key] = entry
	delta := entry.size
	if old != nil {
		delta -= old.size
	}
	cm.residentBytes.Add(delta)
	cm.mu.Unlock()
	if old != nil {
		GlobalCache.Remove(old)
	}
	registerCacheMapEntry(entry)
}

func cacheMapContext(queryState scm.Scmer) context.Context {
	if queryState.IsNil() {
		return context.Background()
	}
	tx := scmerToTxContext(queryState)
	if tx == nil {
		return context.Background()
	}
	ss, seq := tx.QuerySessionState()
	if ss == nil || seq == 0 {
		return context.Background()
	}
	if ctx := ss.QueryContext(seq); ctx != nil {
		return ctx
	}
	return context.Background()
}

func (cm *cacheMap) getOrCompute(key string, queryState scm.Scmer, producer scm.Scmer) scm.Scmer {
	cm.mu.RLock()
	if cm.closed {
		cm.mu.RUnlock()
		panic("cachemap is closed")
	}
	if entry := cm.entries[key]; entry != nil {
		entry.lastUsed.Store(time.Now().UnixNano())
		cm.mu.RUnlock()
		return entry.value
	}
	cm.mu.RUnlock()

	cm.mu.Lock()
	if cm.closed {
		cm.mu.Unlock()
		panic("cachemap is closed")
	}
	if entry := cm.entries[key]; entry != nil {
		entry.lastUsed.Store(time.Now().UnixNano())
		cm.mu.Unlock()
		return entry.value
	}
	flight := cm.flights[key]
	var produceContext context.Context
	if flight == nil {
		compileCtx, cancel, admitted := cm.factories.admit()
		if !admitted {
			cm.mu.Unlock()
			panic("cachemap factories are shut down")
		}
		produceContext = compileCtx
		flight = &cacheMapFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		cm.flights[key] = flight
		// Close excludes new admissions under this mutex before joining. A
		// cancelled waiter may detach its flight from the key directory, but
		// that must not detach the running factory from its native owner.
		cm.producers.Add(1)
	} else {
		flight.waiters++
	}
	cm.mu.Unlock()
	// A factory may read the caller's transaction and declaration scope. Its
	// owner must join that work before cancellation can release or reuse them.
	// Other callers still share the flight and may cancel their own wait.
	if produceContext != nil {
		cm.runProducer(produceContext, key, producer, flight)
	}

	ctx := cacheMapContext(queryState)
	select {
	case <-flight.done:
		if flight.failed {
			panic(flight.panicValue)
		}
		return flight.value
	case <-ctx.Done():
		cm.cancelWaiter(key, flight)
		panic(ctx.Err())
	}
}

func (cm *cacheMap) cancelWaiter(key string, flight *cacheMapFlight) {
	cm.mu.Lock()
	if cm.flights[key] == flight {
		flight.waiters--
		if flight.waiters == 0 {
			delete(cm.flights, key)
			flight.cancel()
		}
	}
	cm.mu.Unlock()
}

func (cm *cacheMap) runProducer(ctx context.Context, key string, producer scm.Scmer, flight *cacheMapFlight) {
	// These outer defers finish last, after result publication, waiter wakeup
	// and the per-cache lifetime. Detached flights retain this process owner.
	defer cm.factories.producers.Done()
	defer flight.cancel()
	defer cm.producers.Done()
	// A finished owner call includes native cache registration. Waking waiters
	// earlier let a following lifecycle reset race the still-running producer.
	defer close(flight.done)
	value, panicValue, failed := runCacheMapProducer(ctx, producer)

	var entry *cacheMapEntry
	if !failed && ctx.Err() == nil {
		entry = newCacheMapEntry(cm, key, value)
	}

	cm.mu.Lock()
	if cm.flights[key] != flight {
		cm.mu.Unlock()
		return
	}
	delete(cm.flights, key)
	if cm.closed {
		entry = nil
		failed = true
		panicValue = "cachemap is closed"
	}
	flight.value = value
	flight.panicValue = panicValue
	flight.failed = failed || ctx.Err() != nil
	var old *cacheMapEntry
	if entry != nil {
		cm.publications.Add(1)
		defer cm.publications.Done()
		old = cm.entries[key]
		cm.entries[key] = entry
		delta := entry.size
		if old != nil {
			delta -= old.size
		}
		cm.residentBytes.Add(delta)
	}
	cm.mu.Unlock()

	if old != nil {
		GlobalCache.Remove(old)
	}
	if entry != nil {
		registerCacheMapEntry(entry)
	}
}

func runCacheMapProducer(ctx context.Context, producer scm.Scmer) (value scm.Scmer, panicValue any, failed bool) {
	failed = true
	defer func() {
		if recovered := recover(); recovered != nil {
			panicValue = recovered
			// Preserve diagnostics from the producer goroutine before its stack
			// unwinds. An existing carrier already owns the original failure.
			if _, hasStack := recovered.(interface{ OriginalStack() string }); !hasStack {
				panicValue = scanError{recovered, string(debug.Stack())}
			}
		}
	}()
	value = scm.Apply(producer)
	failed = false
	return
}

// cacheMapCleanup is called by CacheManager on eviction.
func cacheMapCleanup(pointer any, freedByType *[numEvictableTypes]int64) bool {
	entry := pointer.(*cacheMapEntry)
	entry.cm.mu.Lock()
	if entry.cm.entries[entry.key] == entry {
		delete(entry.cm.entries, entry.key)
		entry.cm.residentBytes.Add(-entry.size)
	}
	entry.cm.mu.Unlock()
	return true
}

// cacheMapGetLastUsed returns the last access time for LRU scoring.
func cacheMapGetLastUsed(pointer any) time.Time {
	entry := pointer.(*cacheMapEntry)
	return time.Unix(0, entry.lastUsed.Load())
}

func (*cacheMap) ClusterObjectType() string { return "cachemap" }
func (cm *cacheMap) executeClusterRequest(ctx context.Context, r scm.ClusterRequest) (any, error) {
	if err := ctx.Err(); err != nil {
		return scm.NewNil(), err
	}
	switch r.Method {
	case "view":
		cm.mu.RLock()
		defer cm.mu.RUnlock()
		pairs := make([]scm.Scmer, 0, len(cm.entries)*2)
		for key, entry := range cm.entries {
			pairs = append(pairs, scm.NewString(key), entry.value)
		}
		return scm.NewSlice(pairs), nil
	case "call":
		return cm.call(r.Arguments...), nil
	}
	return scm.NewNil(), fmt.Errorf("unsupported cachemap request %q", r.Method)
}
func (cm *cacheMap) ProjectClusterView(view scm.Scmer, demands []scm.ClusterCallDemand) (scm.Scmer, error) {
	pairs := view.Slice()
	prepared := append([]scm.Scmer(nil), pairs...)
	for _, demand := range demands {
		key := demand.Key
		if demand.Arity != 1 || key.IsNil() {
			continue
		}
		found := false
		for i := 0; i < len(pairs); i += 2 {
			if pairs[i].String() == key.String() {
				found = true
				break
			}
		}
		if !found {
			prepared = append(prepared, key, cm.call(key))
		}
	}
	return scm.ProjectClusterAssoc(scm.NewSlice(prepared), demands)
}
func init() {
	scm.RegisterClusterObjectType("cachemap", func(handle scm.ClusterHandle) scm.Scmer {
		return scm.NewClusterAssoc(handle, cacheMapCallableTypeID, true)
	})
}

func (*cacheMap) LocalCallableRecipe() bool { return false }
func (cm *cacheMap) Serialize(ctx *scm.SerializationContext) (scm.Scmer, error) {
	return ctx.ReferenceExpression(cm)
}

func (cm *cacheMap) HandleClusterRequest(ctx context.Context, payload []byte) {
	scm.ReceiveClusterValue(ctx, payload, func(request scm.ClusterRequest) (any, error) { return cm.executeClusterRequest(ctx, request) })
}

func (cm *cacheMap) ClusterView(ctx context.Context) (scm.Scmer, error) {
	value, err := cm.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
	return scm.ClusterViewValue(value, err)
}

// Close ends this native resource's actual lifetime, including independently
// retained GlobalCache entries and asynchronous factories. Invocation owners
// join their readers before closing a transaction-owned cache.
func (cm *cacheMap) Close() error {
	cm.mu.Lock()
	if cm.closed {
		done := cm.closeDone
		cm.mu.Unlock()
		<-done
		return nil
	}
	cm.closed = true
	cm.closeDone = make(chan struct{})
	defer close(cm.closeDone)
	for _, flight := range cm.flights {
		flight.cancel()
	}
	cm.mu.Unlock()
	cm.producers.Wait()
	cm.publications.Wait()
	cm.mu.Lock()
	entries := cm.entries
	cm.entries = nil
	cm.residentBytes.Store(0)
	cm.mu.Unlock()
	for _, entry := range entries {
		GlobalCache.Remove(entry)
	}
	return nil
}
