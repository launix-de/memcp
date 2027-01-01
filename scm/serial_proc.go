/*
Copyright (C) 2026  Carl-Philip Hänsch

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
package scm

import "runtime"

// SerialProcKind describes callback shapes consumed by serial list and storage
// operators. Specialized kernels dispatch on Kind outside their loops; Call is
// the common borrowed-frame interface, including JIT/interpreter selection.
type SerialProcKind uint8

const (
	SerialProcGeneral SerialProcKind = iota
	SerialProcConstant
	SerialProcArgument
	SerialProcNative
	SerialProcNativeArgConstant
	SerialProcJIT
	SerialProcRetainingNative
	// Metadata callbacks retain a relocatable funcval in the caller's descriptor,
	// rather than a heap Go closure which can capture an interior stack Proc.
	SerialProcJITMetadata
)

// SerialProc exposes trivial executable shapes to physical operators. Callers
// retain the original procedure when analysis or serialization needs it; not
// duplicating it here keeps every scan mapper compact. General programs own a
// mutable environment and call-frame stack; prepare one per serial worker and
// do not copy or share it after execution starts.
type SerialProc struct {
	Kind     SerialProcKind
	Value    Scmer // constant result or native-function identity
	Argument int16
	// ConstantFirst records whether Value is the first operand of the
	// binary native call represented by SerialProcNativeArgConstant.
	ConstantFirst bool
	Function      func(...Scmer) Scmer
	borrowed      func([]Scmer) Scmer
	jitEntry      *JITEntryPoint
	jitArity      int
	// Only bound native calls need this two-slot frame. Keep it separate from
	// the descriptor so passing the frame to a Go callback does not force every
	// SerialProc (including identity and constant callbacks) onto the heap.
	nativeArgs *[2]Scmer
}

// prepareSerialInterpreter prepares the residual procedure body after the
// public dispatcher has classified native, constant, argument and JIT shapes.
// One instance belongs to one serial worker. Capturing bodies get invocation-
// owned lexical environments; non-capturing bodies reuse their call storage.
func prepareSerialInterpreter(val Scmer) func([]Scmer) Scmer {
	proc := val.Proc()
	if proc.nativeCode() != 0 {
		return func(args []Scmer) Scmer { return proc.callJIT(args) }
	}
	p := proc.Snapshot()
	if serialExprMayCaptureEnv(p.Body) {
		// Optimized numbered bodies can reuse prepared expression structure,
		// while every invocation still owns the scope retained by its lambdas.
		if !p.NumberedOnly {
			return func(args []Scmer) Scmer { return ApplyEx(val, args, p.En) }
		}
		body := prepareSerialExpr(&p, p.Body)
		return func(args []Scmer) Scmer {
			en, _ := prepareProcCallWithArgs(&p, args)
			return body(en)
		}
	}
	numVars := p.NumVars
	// Numbered-only optimized lambdas carry their complete frame size as the
	// fourth lambda item. Walking a large generated callback again at every
	// adapter creation duplicates optimizer work and can dominate compilation.
	// Hand-built and named procedures retain the compatibility scan.
	if numVars == 0 || !p.NumberedOnly {
		if required := requiredNumberedSlots(p.Body); required > numVars {
			numVars = required
		}
	}
	var vars Vars
	en := &Env{Vars: vars, VarsNumbered: make([]Scmer, numVars), Outer: p.En, Nodefine: false}
	body := prepareSerialExpr(&p, p.Body)
	params := p.Params
	if stripped, ok := scmerStripSourceInfo(params); ok {
		params = stripped
	}
	if params.IsSlice() {
		paramSlice := params.Slice()
		if numVars > 0 {
			bindNamed := false
			if !p.NumberedOnly {
				named := make(map[Symbol]struct{}, len(paramSlice))
				for i, param := range paramSlice {
					if i >= numVars {
						break
					}
					if stripped, ok := scmerStripSourceInfo(param); ok {
						param = stripped
					}
					if param.IsSymbol() && !param.SymbolEquals("_") {
						named[mustSymbol(param)] = struct{}{}
					}
				}
				bindNamed = procBodyUsesNamedParam(p.Body, named)
				if bindNamed {
					vars = make(Vars, len(named))
					en.Vars = vars
				}
			}
			return func(args []Scmer) Scmer {
				for i := 0; i < numVars; i++ {
					if i < len(args) {
						en.VarsNumbered[i] = args[i]
					} else {
						en.VarsNumbered[i] = NewNil()
					}
				}
				if bindNamed {
					for i, param := range paramSlice {
						if stripped, ok := scmerStripSourceInfo(param); ok {
							param = stripped
						}
						if !param.IsSymbol() || param.SymbolEquals("_") {
							continue
						}
						sym := mustSymbol(param)
						if i < len(args) {
							en.Vars[sym] = args[i]
						} else {
							en.Vars[sym] = NewNil()
						}
					}
				}
				return body(en)
			}
		}
		vars = make(Vars, len(paramSlice))
		en.Vars = vars
		return func(args []Scmer) Scmer {
			for i, param := range paramSlice {
				if stripped, ok := scmerStripSourceInfo(param); ok {
					param = stripped
				}
				if !param.IsSymbol() || param.SymbolEquals("_") {
					continue
				}
				sym := mustSymbol(param)
				if i < len(args) {
					en.Vars[sym] = args[i]
				} else {
					en.Vars[sym] = NewNil()
				}
			}
			return body(en)
		}
	}
	if params.IsSymbol() {
		sym := mustSymbol(params)
		if p.NumVars > 0 {
			bindNamed := false
			if !p.NumberedOnly {
				bindNamed = procBodyUsesNamedParam(p.Body, map[Symbol]struct{}{sym: {}})
				if bindNamed {
					vars = make(Vars, 1)
					en.Vars = vars
				}
			}
			return func(args []Scmer) Scmer {
				argsList := NewSlice(append([]Scmer(nil), args...))
				en.VarsNumbered[0] = argsList
				if bindNamed {
					en.Vars[sym] = argsList
				}
				return body(en)
			}
		}
		vars = make(Vars, 1)
		en.Vars = vars
		return func(args []Scmer) Scmer {
			en.Vars[sym] = NewSlice(append([]Scmer(nil), args...))
			return body(en)
		}
	}
	return func(args []Scmer) Scmer {
		return body(en)
	}
}

func serialProcBody(v Scmer) Scmer {
	if stripped, ok := scmerStripSourceInfo(v); ok {
		return stripped
	}
	return v
}

func serialProcConstantBody(v Scmer) bool {
	switch v.GetTag() {
	case tagNil, tagBool, tagInt, tagFloat, tagString:
		return true
	default:
		return false
	}
}

func serialProcArgumentIndex(proc *Proc, body Scmer) (int, bool) {
	body = serialProcBody(body)
	params := serialProcBody(proc.Params)
	// A variadic procedure's numbered slot holds the complete owned argument
	// list. Only fixed formal parameters project individual call arguments;
	// later numbered slots can instead belong to locals or lexical captures.
	if !params.IsSlice() {
		return 0, false
	}
	if body.IsNthLocalVar() {
		argument := int(body.NthLocalVar())
		return argument, argument < len(params.Slice())
	}
	if !body.IsSymbol() {
		return 0, false
	}
	for i, param := range params.Slice() {
		param = serialProcBody(param)
		if param.IsSymbol() && mustSymbol(param) == mustSymbol(body) {
			return i, true
		}
	}
	return 0, false
}

func serialProcResolveNative(proc *Proc, value Scmer) (Scmer, bool) {
	value = serialProcBody(value)
	if value.GetTag() == tagFunc {
		return value, true
	}
	if !value.IsSymbol() {
		return NewNil(), false
	}
	environment := proc.En
	if environment == nil {
		environment = &Globalenv
	}
	resolved, ok := environment.Lookup(mustSymbol(value))
	return resolved, ok && resolved.GetTag() == tagFunc
}

func serialProcNativeForward(proc *Proc, body Scmer) (Scmer, bool) {
	body = serialProcBody(body)
	if !body.IsSlice() {
		return NewNil(), false
	}
	call := body.Slice()
	params := serialProcBody(proc.Params)
	if !params.IsSlice() || len(call) != len(params.Slice())+1 {
		return NewNil(), false
	}
	for i, operand := range call[1:] {
		argument, ok := serialProcArgumentIndex(proc, operand)
		if !ok || argument != i {
			return NewNil(), false
		}
	}
	native, ok := serialProcResolveNative(proc, call[0])
	if !ok {
		return NewNil(), false
	}
	// Operators reuse their argument buffers. A native function which retains
	// that variadic slice (not merely its values) must keep the adapter-created
	// fresh call frame or every retained result would alias the next row.
	declaration := DeclarationForValue(native)
	if declaration == nil || declaration.RetainsCallArgs {
		return NewNil(), false
	}
	return native, true
}

func serialProcLiteral(value Scmer) (Scmer, bool) {
	value = serialProcBody(value)
	if serialProcConstantBody(value) {
		return value, true
	}
	if value.SymbolEquals("true") || value.SymbolEquals("false") {
		return Globalenv.Vars[mustSymbol(value)], true
	}
	return NewNil(), false
}

func serialProcNativeArgConstant(proc *Proc, body Scmer) (native Scmer, argument int, constant Scmer, constantFirst bool, ok bool) {
	body = serialProcBody(body)
	if !body.IsSlice() || len(body.Slice()) != 3 {
		return NewNil(), 0, NewNil(), false, false
	}
	call := body.Slice()
	native, ok = serialProcResolveNative(proc, call[0])
	if !ok {
		return NewNil(), 0, NewNil(), false, false
	}
	declaration := DeclarationForValue(native)
	if declaration == nil || declaration.RetainsCallArgs {
		return NewNil(), 0, NewNil(), false, false
	}
	if argument, ok = serialProcArgumentIndex(proc, call[1]); ok {
		if constant, ok = serialProcLiteral(call[2]); ok {
			return native, argument, constant, false, true
		}
	}
	if argument, ok = serialProcArgumentIndex(proc, call[2]); ok {
		if constant, ok = serialProcLiteral(call[1]); ok {
			return native, argument, constant, true, true
		}
	}
	return NewNil(), 0, NewNil(), false, false
}

// PrepareSerialProc classifies the dominant constant, argument-projection and
// exact native-forwarding callback shapes. Compiled procedures dispatch to the
// JIT; other bodies use the serial interpreter with explicit frame ownership.
// Prepare once during serial worker/operator setup, outside callback closures
// and execution loops. Reuse Call and a borrowed argument frame; preparing per
// call repeats interpreter/frame allocation. Never share an active adapter
// between concurrent workers. An optional call bound lets one-use operators
// avoid building an interpreter tree which they cannot reuse. It is a setup
// cost hint, not a different callback contract.
func PrepareSerialProc(source Scmer, maxCalls ...int) SerialProc {
	prepared := classifySerialProc(source)
	if prepared.Kind == SerialProcGeneral {
		if len(maxCalls) != 0 && maxCalls[0] <= 1 {
			// A known single use cannot amortize compiling a residual evaluator.
			// Keep the same argument/capture semantics through ordinary Apply.
			prepared.borrowed = func(args []Scmer) Scmer { return Apply(source, args...) }
		} else {
			prepared.borrowed = prepareSerialInterpreter(source)
		}
	}
	return prepared
}

// ApplyOnce preserves the specialized and compiled callback dispatch,
// but does not compile a general interpreted AST for one invocation. Apply
// gives escaping closures their own lexical frame. Native callbacks keep the
// same argument ownership as SerialProc.Call. With nil arguments this is the
// reducer initializer contract: invoke a factory once, or retain a plain value.
// Factories, rather than container copies, provide per-reducer mutable state.
func ApplyOnce(source Scmer, args []Scmer) Scmer {
	prepared := classifySerialProc(source)
	if prepared.Kind == SerialProcGeneral {
		if source.Proc().compiled() == nil {
			return Apply(source, args...)
		}
		prepared.borrowed = prepareSerialInterpreter(source)
	}
	return prepared.Call(args)
}

// classifySerialProc recognizes cheap executable shapes without preparing a
// general interpreter program. The descriptor contains no reusable call frame
// until its consumer actually needs repeated general invocations.
func classifySerialProc(source Scmer) SerialProc {
	prepared := SerialProc{Argument: -1}
	if source.IsNil() {
		prepared.Kind = SerialProcConstant
		prepared.Value = NewNil()
		return prepared
	}
	if source.GetTag() == tagFunc {
		function := source.Func()
		if proc := JITProcForFunction(function); proc != nil && proc.compiled() != nil {
			params, fixedArity := scmerSlice(proc.Params)
			if jitEnabled && fixedArity && len(proc.compiled().HiddenArgs) == 0 {
				prepared.Kind = SerialProcJIT
				prepared.Function = function
				prepared.jitEntry = proc.compiled()
				prepared.jitArity = len(params)
				return prepared
			}
			if jitEnabled {
				prepared.Kind = SerialProcJITMetadata
				prepared.Function = function
				prepared.jitEntry = proc.compiled()
				return prepared
			}
		}
		prepared.Kind = SerialProcNative
		if declaration := DeclarationForValue(source); declaration == nil || declaration.RetainsCallArgs {
			prepared.Kind = SerialProcRetainingNative
		}
		prepared.Function = function
		prepared.Value = source
		return prepared
	}
	if source.GetTag() == tagAny {
		if fn, ok := source.Any().(func(...Scmer) Scmer); ok {
			prepared.Kind = SerialProcRetainingNative
			prepared.Function = fn
			prepared.Value = source
			return prepared
		}
	}
	if source.GetTag() != tagProc {
		prepared.Kind = SerialProcConstant
		prepared.Value = source
		return prepared
	}

	proc := source.Proc()
	// Compiled is the authoritative implementation of a Proc. Its retained
	// source body is diagnostic input, not necessarily an executable equivalent;
	// classifying that body could silently bypass code generation semantics.
	if proc.compiled() != nil {
		params, fixedArity := scmerSlice(proc.Params)
		if jitEnabled && fixedArity && len(proc.compiled().HiddenArgs) == 0 {
			prepared.Kind = SerialProcJIT
			prepared.Function = proc.jitFunction()
			if prepared.Function == nil {
				prepared.Function = proc.compiled().Native
			}
			prepared.jitEntry = proc.compiled()
			prepared.jitArity = len(params)
			return prepared
		}
		if jitEnabled {
			prepared.Kind = SerialProcJITMetadata
			prepared.Function = proc.jitFunction()
			if prepared.Function == nil {
				prepared.Function = proc.compiled().Native
			}
			prepared.jitEntry = proc.compiled()
			return prepared
		}
		prepared.Kind = SerialProcGeneral
		return prepared
	}
	body := serialProcBody(proc.Body)
	if serialProcConstantBody(body) {
		prepared.Kind = SerialProcConstant
		prepared.Value = body
		return prepared
	}
	if body.SymbolEquals("true") || body.SymbolEquals("false") {
		prepared.Kind = SerialProcConstant
		prepared.Value = Globalenv.Vars[mustSymbol(body)]
		return prepared
	}
	if argument, ok := serialProcArgumentIndex(proc, body); ok && argument <= 32767 {
		prepared.Kind = SerialProcArgument
		prepared.Argument = int16(argument)
		return prepared
	}
	if native, ok := serialProcNativeForward(proc, body); ok {
		prepared.Kind = SerialProcNative
		fn := native.Func()
		// Eval strips source annotations while resolving lambda arguments. Keep
		// exact forwarding equivalent for syntactic values such as a quoted
		// neutral list without allocating a fresh argument slice per call.
		prepared.Function = func(args ...Scmer) Scmer {
			for i, arg := range args {
				if stripped, ok := scmerStripSourceInfo(arg); ok {
					args[i] = stripped
				}
			}
			return fn(args...)
		}
		prepared.Value = native
		return prepared
	}
	if native, argument, constant, constantFirst, ok := serialProcNativeArgConstant(proc, body); ok && argument <= 32767 {
		prepared.Kind = SerialProcNativeArgConstant
		prepared.Function = native.Func()
		prepared.Argument = int16(argument)
		prepared.Value = constant
		prepared.ConstantFirst = constantFirst
		prepared.nativeArgs = new([2]Scmer)
		return prepared
	}

	prepared.Kind = SerialProcGeneral
	return prepared
}

// PrepareCallFrame extends an operator-owned public argument prefix to the
// exact native arity. Missing public parameters and bound lexical captures are
// installed once during physical callback setup, keeping the row loop direct
// and allocation-free.
func (p *SerialProc) PrepareCallFrame(args []Scmer) []Scmer {
	if p.Kind != SerialProcJIT {
		return args
	}
	provided := len(args)
	if provided > p.jitArity {
		panic("JIT map-reducer received more arguments than declared parameters")
	}
	if p.jitArity > cap(args) {
		frame := make([]Scmer, p.jitArity)
		copy(frame, args)
		args = frame
	} else {
		args = args[:p.jitArity]
	}
	for index := provided; index < p.jitArity; index++ {
		args[index] = NewNil()
	}
	return args
}

// NativeColumnReducer resolves the actual callable once during setup.
// A forwarding lambda can have its own argument conversions even when
// Value names the same builtin.
func (p *SerialProc) NativeColumnReducer() func(Scmer, []Scmer) Scmer {
	if p.Kind == SerialProcNative {
		if decl := declarationsByFunction[FunctionIdentity(p.Function)]; decl != nil {
			return decl.ReduceColumn
		}
	}
	return nil
}

// ReduceColumn folds a single column for a native or JIT serial callback.
// The prepared frame can include trailing slots beyond the two operands.
// Calibration and storage must measure and execute the same direct loop.
func (p *SerialProc) ReduceColumn(acc Scmer, args, values []Scmer, native func(Scmer, []Scmer) Scmer) Scmer {
	if native != nil {
		return native(acc, values)
	}
	reduce := p.Function
	_ = args[1]
	for _, value := range values {
		args[0], args[1] = acc, value
		acc = reduce(args...)
	}
	runtime.KeepAlive(p)
	return acc
}

// CallPrepared executes a frame returned by PrepareCallFrame. Physical loops
// use Function directly after dispatching on Kind; this method covers their
// shared slow path without appending the already installed bound arguments a
// second time.
func (p *SerialProc) CallPrepared(args []Scmer) Scmer {
	if p.Kind != SerialProcJIT {
		return p.Call(args)
	}
	if len(args) != p.jitArity {
		panic("JIT map-reducer received an unprepared call frame")
	}
	result := p.Function(args...)
	runtime.KeepAlive(p.jitEntry)
	return result
}

// CallOwned transfers a freshly allocated argument frame to the callback.
// The caller must not reuse or mutate its backing array afterwards. Unlike
// Call, this permits retaining natives to keep the original array without a
// defensive copy. Use Call for stack, pooled or otherwise reusable frames.
func (p *SerialProc) CallOwned(args []Scmer) Scmer {
	if p.Kind == SerialProcRetainingNative {
		return p.Function(args...)
	}
	return p.Call(args)
}

// Call evaluates a prepared callback with a caller-owned argument frame. Hot
// physical loops should dispatch dominant simple Kinds once; compound programs
// use Call so the prepared expression can reuse its nested native-call frames.
func (p *SerialProc) Call(args []Scmer) Scmer {
	switch p.Kind {
	case SerialProcConstant:
		return p.Value
	case SerialProcArgument:
		return args[int(p.Argument)]
	case SerialProcNative:
		return p.Function(args...)
	case SerialProcRetainingNative:
		// Callers own and reuse args. Unknown native callbacks, like declared
		// retaining callbacks, may keep the array rather than just its values.
		return p.Function(append([]Scmer(nil), args...)...)
	case SerialProcJIT:
		return p.CallPrepared(p.PrepareCallFrame(args))
	case SerialProcJITMetadata:
		return p.jitEntry.callFunction(p.Function, args)
	case SerialProcNativeArgConstant:
		call := p.nativeArgs
		if p.ConstantFirst {
			call[0], call[1] = p.Value, args[int(p.Argument)]
		} else {
			call[0], call[1] = args[int(p.Argument)], p.Value
		}
		return p.Function(call[:]...)
	default:
		return p.borrowed(args)
	}
}

// IsNative reports whether the prepared callback is exactly the named global
// native implementation. It is used only for algebraically dominant kernels
// such as constant-one reduction by +.
func (p *SerialProc) IsNative(name Symbol) bool {
	if p.Kind != SerialProcNative {
		return false
	}
	value, ok := Globalenv.Vars[name]
	return ok && value.GetTag() == tagFunc && value.ptr == p.Value.ptr && value.aux == p.Value.aux
}
