/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package scm

import "fmt"
import "sync"
import "errors"
import "unsafe"
import "context"

// A local encoding failure before dispatch. It is safe to split an unsent
// output batch; a remote error or ambiguous completion must never be replayed.
var ErrClusterRequestTooLarge = errors.New("oversized MOSI message")

// ClusterObject is solely the serialization contract for captured runtime
// values. A raw channel handler need not be a serializable Scheme object.
type ClusterObject interface {
	Serialize(*SerializationContext) (Scmer, error)
	ClusterObjectType() string
}

// ClusterImmutableView marks a constructor view which never changes for this
// object identity. The sender may declare it once on an authenticated stream;
// invocation-dependent views must not implement this contract.
type ClusterImmutableView interface{ ClusterImmutableView() }

type ClusterRequest struct {
	// A borrowed delivery may cancel its local waiter while the native owner
	// retains and joins the remote invocation through its independent Close.
	// This local policy is never serialized and never releases the owner's state.
	CancelWithoutJoin bool `json:"-"`
	Method            string
	Arguments         []Scmer
	Payload           any `json:"-"` // private decoded protocol payload, never runtime serialization
}

// ClusterReference names an incarnation-bound owner endpoint. On the wire Token
// is an independent lifetime grant, established by the owner before sending.
// Duplicate imports share that grant; late GC never revokes a newer grant.
// View is an immutable invocation view, not the shared endpoint's mutable state.
type ClusterReference struct {
	Publication *SerializationContext `json:"-"`
	URI         string                `json:"uri"`
	Owner       string                `json:"owner"`
	Incarnation string                `json:"incarnation"`
	Token       string                `json:"token"`
	Type        string                `json:"type"`
	View        []byte                `json:"view"`
}

// ClusterHandle is owned by the imported value, not by a transport registry.
// Keeping a callable/reader alive therefore keeps its remote reference alive.
// The transport attaches GC cleanup to its private implementation of Call.
// ClusterLifetime is opaque peer-local ownership. Native factories opt into
// cache state; the registry never chooses a value's reconstruction/cache policy.
type ClusterLifetime interface{ LocalState(func() any) any }

// ClusterCallableObject owns the reconstruction contract of a callable,
// regardless of its source Scmer wrapper. LocalCallableRecipe promises native
// receiving-process code; false retains owner-bound callback/session semantics.
// This is an execution capability, not SQL syntax or type inference.
type ClusterCallableObject interface {
	ClusterObject
	LocalCallableRecipe() bool
}

type ClusterHandle struct {
	Lifetime  ClusterLifetime
	Reference ClusterReference
	View      Scmer // decoded immutable owner view, reconstructed before execution
	Call      func(context.Context, ClusterRequest) (Scmer, error)
}

var ClusterObjectResolver func(ClusterReference) (Scmer, error) // immutable package-startup adapter

var clusterFactories sync.Map // startup-only type -> immutable reconstruction function
func RegisterClusterObjectType(kind string, factory func(ClusterHandle) Scmer) {
	if _, exists := clusterFactories.LoadOrStore(kind, factory); exists {
		panic("duplicate cluster object type: " + kind)
	}
}
func ReconstructClusterObject(handle ClusterHandle) (Scmer, error) {
	factory, ok := clusterFactories.Load(handle.Reference.Type)
	if !ok {
		return NewNil(), fmt.Errorf("unknown cluster object type %q", handle.Reference.Type)
	}
	return factory.(func(ClusterHandle) Scmer)(handle), nil
}

// Native callables retain their existing first-field ABI and type descriptors.
// Only serialization inspects the extra, GC-visible owner pointer. There is no
// additional lookup, lock or indirection in the ordinary callable hot path.
type clusterCallable struct {
	call   func(...Scmer) Scmer
	object ClusterObject
}

var clusterCallableTypes sync.Map
var clusterValueExtractors sync.Map // startup-only custom tag -> object extractor
func RegisterClusterValueExtractor(tag uint8, extract func(Scmer) ClusterObject) {
	clusterValueExtractors.Store(tag, extract)
}

func NewClusterFunc(call func(...Scmer) Scmer, object ClusterCallableObject, kind CallableTypeID) Scmer {
	clusterCallableTypes.Store(kind, true)
	cell := &clusterCallable{call, object}
	return Scmer{(*byte)(unsafe.Pointer(cell)), makeAux(tagFunc, uint64(kind))}
}
func ClusterObjectOf(value Scmer) (ClusterObject, bool) {
	value = value.WithoutSourceInfo()
	if value.GetTag() == tagFunc {
		if _, ok := clusterCallableTypes.Load(CallableTypeID(auxVal(value.aux))); ok {
			return (*clusterCallable)(unsafe.Pointer(value.ptr)).object, true
		}
	}
	if value.GetTag() == tagAny {
		object, ok := value.Any().(ClusterObject)
		return object, ok
	}
	if extract, ok := clusterValueExtractors.Load(value.GetTag()); ok {
		return extract.(func(Scmer) ClusterObject)(value), true
	}
	return nil, false
}

// SerializationContext belongs to one statement. Demands are collected from native
// callback captures, for every object type alike. Objects produce their own
// immutable view once; each target peer gets a distinct registered handle.
type SerializationContext struct {
	Peer         *SerializationPeer
	publication  *serializationPublication
	ExportHandle func(Handle) (Scmer, error)
	Invocation   Scmer // native owner of invocation-scoped exported callbacks
	// Export must encode nested views with the actual envelope supplied here;
	// a captured parent may have a different native admission role.
	Export           func(*SerializationContext, ClusterObject, Scmer) (ClusterReference, error)
	root             *SerializationContext
	localComputation bool // this envelope requires receiving-process callables
	mu               sync.Mutex
	views            map[ClusterObject]*clusterViewCapture
	demands          map[ClusterObject]map[ClusterCallDemand]struct{}
	valueSnapshot    *serializationValueSnapshot
}

type clusterViewCapture struct {
	done chan struct{}
	view Scmer
	err  error
}

func (bindings *SerializationContext) Reference(object ClusterObject) (ClusterReference, error) {
	if bindings == nil || bindings.Export == nil {
		return ClusterReference{}, fmt.Errorf("cluster object %s requires an export context", object.ClusterObjectType())
	}
	export := bindings.Export
	envelope := bindings
	if bindings.root != nil {
		bindings = bindings.root
	}
	bindings.mu.Lock()
	if bindings.views == nil {
		bindings.views = make(map[ClusterObject]*clusterViewCapture)
	}
	capture, exists := bindings.views[object]
	if !exists {
		capture = &clusterViewCapture{done: make(chan struct{})}
		bindings.views[object] = capture
	}
	demands := make([]ClusterCallDemand, 0, len(bindings.demands[object]))
	for demand := range bindings.demands[object] {
		demands = append(demands, demand)
	}
	_, project := bindings.demands[object]
	bindings.mu.Unlock()
	if !exists {
		// Object code may itself schedule work. Never call it while holding the
		// publication mutex; concurrent captures join this one immutable result.
		func() {
			defer close(capture.done)
			defer func() {
				if failure := recover(); failure != nil {
					capture.err = fmt.Errorf("cluster view capture: %v", failure)
					panic(failure)
				}
			}()
			capture.view, capture.err = ClusterObjectValue(object, context.Background(), ClusterRequest{Method: "view"})
		}()
	} else {
		<-capture.done
	}
	if capture.err != nil {
		return ClusterReference{}, capture.err
	}
	view := capture.view
	if projection, ok := object.(ClusterReadProjection); ok && project {
		var err error
		view, err = projection.ProjectClusterView(view, demands)
		if err != nil {
			return ClusterReference{}, err
		}
	}
	return export(envelope, object, view)
}

// ReferenceExpression is the common reference representation, chosen explicitly
// by reference-backed implementations of Serialize. The object contract permits
// other reconstruction expressions without adding a type switch to the printer.
// Registration, peer ownership and demanded views stay in the supplied context;
// no storage transport is imported or initialized by standalone SCM.
func (bindings *SerializationContext) ReferenceExpression(object ClusterObject) (Scmer, error) {
	ref, err := bindings.Reference(object)
	if err != nil {
		return NewNil(), err
	}
	return ClusterReferenceExpression(ref), nil
}

// ClusterReferenceExpression reconstructs a previously registered reference.
func ClusterReferenceExpression(ref ClusterReference) Scmer {
	return NewSlice([]Scmer{NewSymbol("cluster_object"), NewString(ref.URI), NewString(ref.Owner), NewString(ref.Incarnation), NewString(ref.Token), NewString(ref.Type), NewString(string(ref.View))})
}

// ProcedureDecode is invocation-owned. Reconstruction is completed before
// Eval builds the callback, never lazily during its row execution.
type ProcedureDecode struct {
	ResolveHandle func(uint64) (Handle, error)
	// Prepare is an optional embedding-owned transformation of the validated
	// lambda. SCM knows neither the host's operators nor its execution context.
	Prepare func(Scmer) (Scmer, error)
	Resolve func(ClusterReference) (Scmer, error)
}

// ClusterReadProjection lets the object restrict its prepared read view to
// demanded arguments without teaching serialization about sessions/cachemaps.
// ClusterCallDemand describes a direct callable access. Arity -1 denotes an
// escaped callable or unknown apply; owners must retain its complete read view.
// The owner decides which operations read the prepared view and which use RPC.
type ClusterCallDemand struct {
	Arity int
	Key   Scmer // nil is a dynamically chosen key, not proof of an absent value
}

type ClusterReadProjection interface {
	ProjectClusterView(Scmer, []ClusterCallDemand) (Scmer, error)
}

func (bindings *SerializationContext) WithExport(export func(*SerializationContext, ClusterObject, Scmer) (ClusterReference, error)) *SerializationContext {
	handles := bindings.ExportHandle
	peer, publication := bindings.Peer, bindings.publication
	localComputation := bindings.localComputation
	if bindings.root != nil {
		bindings = bindings.root
	}
	return &SerializationContext{Peer: peer, publication: publication, Export: export, ExportHandle: handles, root: bindings, localComputation: localComputation}
}

// LocalComputation gives a native read-input recipe the existing serialization
// owner and lifetime, while requiring its executable captures to reconstruct
// locally. It does not change ordinary callback transport. Such envelopes are
// subject to the same callable admission when rebuilding captures. Existing
// peer entries contain capture-free code; each actual context value is still
// serialized under this role, using the existing one-evaluation snapshot.
func (bindings *SerializationContext) LocalComputation() *SerializationContext {
	if bindings == nil {
		bindings = new(SerializationContext)
	}
	result := bindings.WithExport(bindings.Export)
	result.localComputation = true
	return result
}

// Collect demands before Serialize exports the first object. Runtime lists and
// dictionaries contain values; their symbols are never interpreted as calls.
func (bindings *SerializationContext) prepare(value Scmer, literal bool, visiting []*lambdaContextSnapshot) {
	if bindings.Peer != nil {
		if proc := lambdaProcedure(value); proc != nil {
			snapshot := bindings.lambdaContext(proc)
			for _, active := range visiting {
				if active == snapshot {
					return
				}
			}
			visiting = append(visiting, snapshot)
			seen := make(map[int]bool)
			for _, demand := range snapshot.plan.demands {
				if object, ok := ClusterObjectOf(snapshot.values[demand.object]); ok {
					key := demand.key
					if demand.keyBinding >= 0 {
						if bound := snapshot.values[demand.keyBinding].WithoutSourceInfo(); bound.IsString() {
							key = bound
						}
					}
					bindings.demand(object, ClusterCallDemand{Arity: demand.arity, Key: key})
					seen[demand.object] = true
				}
			}
			for index, capture := range snapshot.values {
				// Direct access demands already include conservative escape uses.
				// Revisiting the object as a literal would erase every projection.
				if _, direct := ClusterObjectOf(capture); direct && seen[index] {
					continue
				}
				bindings.prepare(capture, true, visiting)
			}
			return
		}
	}
	value = value.WithoutSourceInfo()
	if value.IsProc() {
		bindings.prepare(CloseProcedure(value).Proc().Body, false, visiting)
		return
	}
	if value.IsFastDict() {
		for _, item := range value.FastDict().Pairs {
			bindings.prepare(item, true, visiting)
		}
		return
	}
	if object, ok := ClusterObjectOf(value); ok {
		bindings.demand(object, ClusterCallDemand{Arity: -1})
		return
	}
	if !value.IsSlice() {
		return
	}
	items := value.Slice()
	if !literal && len(items) == 2 && scmerIsSymbol(items[0], "quote") {
		bindings.prepare(items[1], true, visiting)
		return
	}
	if !literal && len(items) > 0 {
		if object, ok := ClusterObjectOf(items[0]); ok {
			key := NewNil()
			if len(items) == 2 && items[1].WithoutSourceInfo().IsString() {
				key = items[1].WithoutSourceInfo()
			}
			bindings.demand(object, ClusterCallDemand{Arity: len(items) - 1, Key: key})
			items = items[1:]
		}
	}
	for _, item := range items {
		bindings.prepare(item, literal, visiting)
	}
}

func (bindings *SerializationContext) demand(object ClusterObject, demand ClusterCallDemand) {
	if bindings.root != nil {
		bindings = bindings.root
	}
	bindings.mu.Lock()
	defer bindings.mu.Unlock()
	if bindings.demands == nil {
		bindings.demands = make(map[ClusterObject]map[ClusterCallDemand]struct{})
	}
	if bindings.demands[object] == nil {
		bindings.demands[object] = make(map[ClusterCallDemand]struct{})
	}
	bindings.demands[object][demand] = struct{}{}
}

func ResolveSerializedObjects(value Scmer, resolve func(ClusterReference) (Scmer, error), resolveHandle func(uint64) (Handle, error)) (Scmer, error) {
	values := make(map[string]Scmer)
	return resolveProcedureObjectTree(value, false, 0, make(map[int64]*serializedCapture), resolveHandle, func(ref ClusterReference) (Scmer, error) {
		key := ref.URI + "/" + ref.Token
		if value, exists := values[key]; exists {
			return value, nil
		}
		if resolve == nil {
			return NewNil(), fmt.Errorf("cluster object requires a reconstruction context")
		}
		value, err := resolve(ref)
		if err == nil {
			values[key] = value
		}
		return value, err
	})
}

// A lambda arriving over the network MUST restore its enclosed runtime values
// exactly once BEFORE compilation/execution. Deferring this to the first mapped
// row leaks owner reservations on empty shards and constructs multiple leases
// for repeated rows. The decoded Go value owns the peer's GC cleanup lease.
type serializedCapture struct {
	value Scmer
	ready bool
}

func serializedValueLiteral(value Scmer) Scmer {
	plain := value.WithoutSourceInfo()
	if plain.IsSlice() || plain.IsFastDict() || plain.IsSymbol() {
		return NewSlice([]Scmer{compilerSpecialForm("quote"), value})
	}
	return value
}

// Validation and import must see the same capture IDs in the same order.
// The syntax pass exposes only registered special forms. All other constructors
// remain inert until the embedding has accepted the original wire expression.
func resolveProcedureObjectTree(value Scmer, syntaxOnly bool, depth int, captures map[int64]*serializedCapture, resolveHandle func(uint64) (Handle, error), resolve func(ClusterReference) (Scmer, error)) (Scmer, error) {
	if syntaxOnly && depth > 128 {
		return NewNil(), fmt.Errorf("procedure exceeds wire nesting limit")
	}
	plain := value.WithoutSourceInfo()
	if !plain.IsSlice() {
		return value, nil
	}
	items := plain.Slice()
	// Numbered locals have a textual wire spelling. Restore their native
	// representation during decoding, without rerunning the optimizer.
	if len(items) == 2 && scmerIsSymbol(items[0], "var") {
		index := items[1].WithoutSourceInfo()
		if !index.IsInt() || index.Int() < 0 || index.Int() >= 65536 {
			return NewNil(), fmt.Errorf("invalid serialized local variable")
		}
		return NewNthLocalVar(NthLocalVar(index.Int())), nil
	}
	if len(items) == 3 && scmerIsSymbol(items[0], "serialized_value") {
		id := items[1].WithoutSourceInfo()
		if !id.IsInt() || id.Int() <= 0 {
			return NewNil(), fmt.Errorf("invalid serialized capture ID")
		}
		if capture := captures[id.Int()]; capture != nil {
			if !capture.ready {
				return NewNil(), fmt.Errorf("cyclic serialized capture")
			}
			if syntaxOnly && capture.value.GetTag() != tagSpecialForm {
				return value, nil
			}
			return serializedValueLiteral(capture.value), nil
		}
		capture := &serializedCapture{}
		captures[id.Int()] = capture
		expression, err := resolveProcedureObjectTree(items[2], syntaxOnly, depth+1, captures, resolveHandle, resolve)
		if err != nil {
			return NewNil(), err
		}
		if syntaxOnly {
			capture.ready = true
			if name := items[2].WithoutSourceInfo(); name.IsSymbol() {
				if decl, _ := Globalenv.lookupNativeDeclaration(name.Symbol()); decl != nil && decl.IsSpecialForm {
					capture.value = decl.specialFormValue
					return capture.value, nil
				}
			}
			// Import evaluates this constructor in Globalenv before any
			// receiving formals exist. Check it in that same scope once,
			// then expose just the capture reference to the enclosing body.
			if err := validateProcedureWire(expression, nil, &Globalenv, false, depth+1); err != nil {
				return NewNil(), err
			}
			return NewSlice([]Scmer{items[0], items[1], NewNil()}), nil
		}
		capture.value = Eval(expression, &Globalenv)
		capture.ready = true
		return serializedValueLiteral(capture.value), nil
	}
	if len(items) == 2 && scmerIsSymbol(items[0], "cluster_handle") {
		if syntaxOnly {
			return value, nil
		}
		if resolveHandle == nil {
			return NewNil(), fmt.Errorf("handle requires a reconstruction context")
		}
		address := items[1].WithoutSourceInfo()
		if !address.IsInt() || address.Int() <= 0 {
			return NewNil(), fmt.Errorf("invalid handle address")
		}
		handle, err := resolveHandle(uint64(address.Int()))
		return NewAny(handle), err
	}
	if len(items) == 7 && scmerIsSymbol(items[0], "cluster_object") {
		if syntaxOnly {
			return value, nil
		}
		if resolve == nil {
			return NewNil(), fmt.Errorf("cluster object requires a reconstruction context")
		}
		reference := ClusterReference{URI: items[1].String(), Owner: items[2].String(), Incarnation: items[3].String(), Token: items[4].String(), Type: items[5].String(), View: []byte(items[6].String())}
		return resolve(reference)
	}
	if len(items) > 0 && scmerIsSymbol(items[0], "quote") {
		return value, nil
	}
	var result []Scmer
	for i, item := range items {
		resolved, err := resolveProcedureObjectTree(item, syntaxOnly, depth+1, captures, resolveHandle, resolve)
		if err != nil {
			return NewNil(), err
		}
		if resolved != item && result == nil {
			result = append([]Scmer(nil), items...)
		}
		if result != nil {
			result[i] = resolved
		}
	}
	if result == nil {
		return value, nil
	}
	return NewSlice(result), nil
}

func initClusterObjects() {
	initHandles()
	Declare(&Globalenv, &Declaration{Name: "serialized_date", Fn: func(a ...Scmer) Scmer {
		return NewDateWithZone(a[0].Int(), int(a[1].Int()))
	}, Type: &TypeDescriptor{Kind: "func", Const: true,
		Params: []*TypeDescriptor{{Kind: "number"}, {Kind: "number"}}, Return: &TypeDescriptor{Kind: "date"}}})
	// Outside wire decoding ordinary Scheme evaluation already constructs the
	// argument before this identity call. Wire import consumes the marker first,
	// restoring one capture per ID before building the executable lambda.
	Declare(&Globalenv, &Declaration{Name: "serialized_value", Fn: func(a ...Scmer) Scmer { return a[1] },
		Type: &TypeDescriptor{Kind: "func", HasSideEffects: true, Params: []*TypeDescriptor{{Kind: "int", Label: "id"}, {Kind: "any", Label: "value"}}, Return: &TypeDescriptor{Kind: "any"}}})
	Declare(&Globalenv, &Declaration{Name: "cluster_object", Fn: func(a ...Scmer) Scmer {
		if ClusterObjectResolver == nil {
			panic("cluster object resolver is unavailable")
		}
		ref := ClusterReference{URI: a[0].String(), Owner: a[1].String(), Incarnation: a[2].String(), Token: a[3].String(), Type: a[4].String(), View: []byte(a[5].String())}
		value, err := ClusterObjectResolver(ref)
		if err != nil {
			panic(err)
		}
		return value
	}, Type: &TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{{Kind: "string", Variadic: true}}, Return: &TypeDescriptor{Kind: "any"}}})

}

func init() { RegisterClusterObjectType("session", newClusterSession) }

// SerializedClusterReferences inspects the serializer's inert source envelope.
// It never evaluates source and ignores ordinary quoted program data.
func SerializedClusterReferences(data []byte) []ClusterReference {
	source := string(data)
	if len(data) > 0 && data[0] == procedureWireVersion {
		source = string(data[1:])
	}
	var result []ClusterReference
	var walk func(Scmer)
	walk = func(value Scmer) {
		value = value.WithoutSourceInfo()
		if !value.IsSlice() {
			return
		}
		items := value.Slice()
		if len(items) > 0 && scmerIsSymbol(items[0], "quote") {
			return
		}
		if len(items) == 7 && scmerIsSymbol(items[0], "cluster_object") && items[1].WithoutSourceInfo().IsString() {
			result = append(result, ClusterReference{URI: items[1].String(), Owner: items[2].String(), Incarnation: items[3].String(), Token: items[4].String(), Type: items[5].String(), View: []byte(items[6].String())})
			return
		}
		for _, item := range items {
			walk(item)
		}
	}
	walk(Read("cluster reference manifest", source, false))
	return result
}

// ClusterObjectValue is the checked runtime boundary. Native protocol objects
// may return wire DTOs; Scheme callbacks can receive only explicit Scmer values.
func ClusterObjectValue(object ClusterObject, ctx context.Context, request ClusterRequest) (Scmer, error) {
	if request.Method == "view" {
		if view, ok := object.(interface {
			ClusterView(context.Context) (Scmer, error)
		}); ok {
			return view.ClusterView(ctx)
		}
		return NewNil(), fmt.Errorf("runtime value has no reference view")
	}
	receiver, ok := object.(ClusterRequestHandler)
	if !ok {
		return NewNil(), fmt.Errorf("runtime value has no receiving channel")
	}
	payload, err := EncodeClusterRequest(request)
	if err != nil {
		return NewNil(), err
	}
	var result Scmer
	replied := false
	ctx = WithClusterValueDelivery(ctx, ProcedureDecode{}, func(value Scmer, failure error) { result, err, replied = value, failure, true })
	receiver.HandleClusterRequest(ctx, payload)
	if !replied {
		return NewNil(), fmt.Errorf("local object operation did not complete")
	}
	return result, err
}

func ClusterViewValue(result any, err error) (Scmer, error) {
	if err != nil {
		return NewNil(), err
	}
	if result == nil {
		return NewNil(), nil
	}
	value, ok := result.(Scmer)
	if !ok {
		return NewNil(), fmt.Errorf("cluster response is not a runtime value")
	}
	return value, nil
}

// Invocation binding is object-owned too. In particular a transaction reference
// borrows the current native executor/cancellation scope; no transport switch
// knows transaction fields or installs per-row network probes.
type ClusterInvocationBinder interface{ BindClusterInvocation(Scmer) (Scmer, error) }

func BindClusterInvocation(value, scope Scmer) (Scmer, error) {
	if object, ok := ClusterObjectOf(value); ok {
		if binder, ok := object.(ClusterInvocationBinder); ok {
			return binder.BindClusterInvocation(scope)
		}
	}
	return value, nil
}

func plainClusterLiteral(value Scmer, depth int) bool {
	if depth > 64 {
		return false
	}
	switch value.GetTag() {
	case tagNil, tagBool, tagInt, tagFloat, tagDate, tagString, tagCString, tagBString, tagConcat, tagSymbol:
		return true
	case tagSlice:
		for _, item := range value.Slice() {
			if !plainClusterLiteral(item, depth+1) {
				return false
			}
		}
		return true
	case tagFastDict:
		if dict := value.FastDict(); dict != nil {
			for _, item := range dict.Pairs {
				if !plainClusterLiteral(item, depth+1) {
					return false
				}
			}
		}
		return true
	}
	return false
}
