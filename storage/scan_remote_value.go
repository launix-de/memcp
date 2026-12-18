/*
Copyright (C) 2026 Carl-Philip Hänsch

This program is free software: you can redistribute it and/or modify it under
terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later version.
This program is distributed WITHOUT ANY WARRANTY; without even the implied
warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See
<https://www.gnu.org/licenses/> for a copy of the GNU General Public License.
*/
package storage

import "fmt"
import "bytes"
import "encoding/json"
import "github.com/launix-de/memcp/scm"

// schemeValue contains only existing Scheme reconstruction source; transport
// has no runtime type switch or aggregation semantics.
type schemeValue []byte

func (v schemeValue) MarshalJSON() ([]byte, error) {
	if len(v) == 0 {
		return []byte("null"), nil
	}
	return json.Marshal(string(v))
}
func (v *schemeValue) UnmarshalJSON(data []byte) error {
	var source string
	if err := json.Unmarshal(data, &source); err != nil {
		return err
	}
	*v = schemeValue(source)
	return nil
}

// The transport calls the ordinary serializer directly. Quoted lists remain
// data; Serialize emits constructors only where reconstruction requires them.
func freezeScanValue(value scm.Scmer, bindings ...*scm.SerializationContext) (data schemeValue, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			data = nil
			err = fmt.Errorf("value serialization: %v", failure)
		}
	}()
	if len(bindings) == 0 || bindings[0] == nil {
		bindings = []*scm.SerializationContext{new(scm.SerializationContext)}
	}
	value = value.WithoutSourceInfo()
	if value.IsSlice() || value.IsSymbol() {
		value = scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), value})
	}
	var source bytes.Buffer
	scm.Serialize(&source, value, &scm.Globalenv, bindings...)
	return schemeValue(source.Bytes()), nil
}
func (value schemeValue) reconstruct(decode ...scm.ProcedureDecode) (result scm.Scmer, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			result = scm.NewNil()
			err = fmt.Errorf("value reconstruction: %v", failure)
		}
	}()
	source := string(value)
	expression := scm.Read("cluster value", source, false)
	var option scm.ProcedureDecode
	if len(decode) > 0 {
		option = decode[0]
	}
	if option.Prepare != nil {
		expression, err = option.Prepare(expression)
		if err != nil {
			return scm.NewNil(), err
		}
	}
	expression, err = scm.ResolveSerializedObjects(expression, option.Resolve, option.ResolveHandle)
	if err != nil {
		return scm.NewNil(), err
	}
	// Serialized data and capture constructors need evaluation, not another
	// optimizer pass over the sender's already prepared code or quoted values.
	result = scm.Eval(expression, &scm.Globalenv).WithoutSourceInfo()
	if result.IsProc() {
		result = scm.CompileJIT(result, true)
	}
	return result, nil
}

// remoteScanAccess reuses the native persisted boundary representation and
// binds actual scalar operands. Candidate filtering/index deployment stays in
// the existing scan engine; no residual predicate or mandatory constraint is
// discarded by delegation. Runtime physical source sets remain nonportable.
type remoteScanAccess struct {
	CursorExtent   schemeValue              `json:"cursor_extent,omitempty"`
	MutationExtent *partitionMutationExtent `json:"mutation_extent,omitempty"`
	Mutation       bool                     `json:"mutation,omitempty"`
	Orders         [][]byte                 `json:"orders,omitempty"`
	Boundaries     []scm.Scmer              `json:"boundaries,omitempty"`
	Values         []schemeValue            `json:"values,omitempty"`
	Covered        bool                     `json:"covered,omitempty"`
}

func freezeScanAccess(access scanAccess, bindings ...*scm.SerializationContext) (remoteScanAccess, error) {
	// These carry physical invocation state beyond scalar filter operands.
	// Reject rather than silently omit their execution/lifetime semantics.
	if access.runtime != nil && access.runtime.prefixMerge != nil {
		return remoteScanAccess{}, fmt.Errorf("remote scan requires a portable read access contract")
	}
	out := remoteScanAccess{Mutation: access.runtime != nil && access.runtime.mutation, Covered: access.plannerFilterCovered || access.runtime != nil && access.runtime.filterCovered}
	if access.runtime != nil {
		out.MutationExtent = access.runtime.mutationExtent
		if !access.runtime.cursorExtent.IsNil() {
			var err error
			out.CursorExtent, err = freezeScanValue(access.runtime.cursorExtent, bindings...)
			if err != nil {
				return out, err
			}
		}
	}
	for i := 0; i < access.len(); i++ {
		original, operands := access.boundaryParts(i)
		box := *original
		appendValue := func(value scm.Scmer) (int, error) {
			frozen, err := freezeScanValue(value, bindings...)
			if err != nil {
				return 0, err
			}
			slot := len(out.Values)
			out.Values = append(out.Values, frozen)
			return slot, nil
		}
		if box.mapperSlot >= 0 {
			var err error
			box.mapperSlot, err = appendValue(operands[original.mapperSlot])
			if err != nil {
				return out, err
			}
		}
		if box.analyzer == RecSetMatcher {
			return out, fmt.Errorf("physical RecSet cannot leave its query node")
		}
		// Negative batch slots name fields in the serialized input batch. Do not
		// collapse them into a nil scalar before scanBatch binds each input row.
		for _, upper := range []bool{false, true} {
			slot := original.lowerSlot
			if upper {
				slot = original.upperSlot
			}
			if slot >= 0 {
				var err error
				slot, err = appendValue(access.boundValue(i, upper))
				if err != nil {
					return out, err
				}
			}
			if upper {
				box.upperSlot = slot
			} else {
				box.lowerSlot = slot
			}
		}
		var order []byte
		if box.order != nil {
			if _, _, collation := scm.LookupCollate(box.order); !collation {
				var err error
				var binding *scm.SerializationContext
				if len(bindings) > 0 {
					binding = bindings[0]
				}
				order, err = freezeScanDirection(box.order, binding)
				if err != nil {
					return out, err
				}
				box.order, box.orderMetadata = nil, ""
			}
		}
		out.Orders = append(out.Orders, order)
		out.Boundaries = append(out.Boundaries, NewScanBoundaryScmer(&box))
	}
	return out, nil
}
func (access remoteScanAccess) bind(decode ...scm.ProcedureDecode) (scanAccess, error) {
	if len(access.Orders) != 0 && len(access.Orders) != len(access.Boundaries) {
		return scanAccess{}, fmt.Errorf("invalid boundary order directory")
	}
	access.Boundaries = append([]scm.Scmer(nil), access.Boundaries...)
	for i, item := range access.Boundaries {
		if len(access.Orders) > 0 && len(access.Orders[i]) > 0 && string(access.Orders[i]) != "null" {
			options := scm.ProcedureDecode{}
			if len(decode) > 0 {
				options = decode[0]
			}
			directionValue, err := schemeValue(access.Orders[i]).reconstruct(options)
			if err != nil {
				return scanAccess{}, err
			}
			direction := scanSortDirections([]scm.Scmer{directionValue})[0]
			if !item.IsCustom(TagScanBoundary) {
				return scanAccess{}, fmt.Errorf("invalid ordered boundary")
			}
			box := *ScanBoundaryFromScmer(item).(*scanBoundaryBox)
			box.order, box.orderMetadata = direction, orderRelationMeta(direction)
			item = NewScanBoundaryScmer(&box)
			access.Boundaries[i] = item
		}
		if !item.IsCustom(TagScanBoundary) {
			return scanAccess{}, fmt.Errorf("invalid remote boundary")
		}
		box := ScanBoundaryFromScmer(item)
		if box.MapperSlot() < -1 || box.MapperSlot() >= len(access.Values) || box.Analyzer() == RecSetMatcher {
			return scanAccess{}, fmt.Errorf("unsupported remote physical input")
		}
		for _, slot := range []int{box.LowerSlot(), box.UpperSlot()} {
			if slot >= len(access.Values) {
				return scanAccess{}, fmt.Errorf("invalid remote boundary slot")
			}
		}
	}
	values := make([]scm.Scmer, len(access.Values))
	for i, value := range access.Values {
		var err error
		values[i], err = value.reconstruct(decode...)
		if err != nil {
			return scanAccess{}, err
		}
	}
	var owner scm.Scmer
	if len(access.CursorExtent) != 0 {
		var err error
		owner, err = access.CursorExtent.reconstruct(decode...)
		if err != nil {
			return scanAccess{}, err
		}
		if !owner.IsNativeFunc() {
			return scanAccess{}, fmt.Errorf("invalid partition writer callback")
		}
	}
	return scanAccess{runtime: &scanAccessRuntime{cursorExtent: owner, mutation: access.Mutation, mutationExtent: access.MutationExtent, suffix: scanAccessSegment{items: access.Boundaries, values: values}, filterCovered: access.Covered}}, nil
}

// A cancelled or rejected completion must retire offers its receiver never
// acquired, including references nested in callback captures and object views.
func serializedReferences(value schemeValue) []scm.ClusterReference {
	return scm.SerializedClusterReferences(value)
}

func referenceOffers(ref scm.ClusterReference) []scm.ClusterReference {
	result := []scm.ClusterReference{ref}
	for _, child := range scm.SerializedClusterReferences(ref.View) {
		result = append(result, referenceOffers(child)...)
	}
	return result
}
