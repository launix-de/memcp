/*
Copyright (C) 2026-2027  Carl-Philip Hänsch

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

// jitgen reads Go source files, finds Declare() calls, builds SSA for the
// operator function bodies, and generates JIT emitter closures.
//
// Usage:
//
//	go run ./tools/jitgen/ scm/alu.go                    # list operators
//	go run ./tools/jitgen/ -dump=+ scm/alu.go             # SSA dump for +
//	go run ./tools/jitgen/ -patch scm/alu.go              # patch source
package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

var dumpOp string
var onlyOp string
var doPatch bool
var doWipe bool
var verbose bool
var missingOnly bool
var policyOnly bool
var jobs = runtime.GOMAXPROCS(0)

// Analysis follows the loaded package's target layout, independently of the
// architecture on which jitgen itself runs. Supported native backends use the
// same 64-bit Scmer representation; 32-bit targets require a separate ABI port.
var targetSizes = types.SizesFor("gc", runtime.GOARCH)

const generatedBanner = "/* DO NEVER MANUALLY EDIT THIS SECTION. RUN make jitgen TO UPDATE */"
const phiSlotBytes = 16
const phiStoreChunkSize = 3
const inlineInstructionBudget = 256
const emitterInlineInstructionBudget = 2048

func main() {
	var files []string
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "-dump=") {
			dumpOp = arg[len("-dump="):]
		} else if strings.HasPrefix(arg, "-only=") {
			onlyOp = arg[len("-only="):]
		} else if arg == "-patch" {
			doPatch = true
		} else if arg == "-wipe" {
			doWipe = true
		} else if arg == "-missing-only" {
			missingOnly = true
		} else if arg == "-policy-only" {
			policyOnly = true
		} else if arg == "-v" || arg == "--verbose" {
			verbose = true
		} else if strings.HasPrefix(arg, "-jobs=") {
			parsed, err := strconv.Atoi(strings.TrimPrefix(arg, "-jobs="))
			if err != nil || parsed < 1 {
				fmt.Fprintf(os.Stderr, "invalid worker count %q\n", arg)
				os.Exit(1)
			}
			jobs = parsed
		} else {
			files = append(files, arg)
		}
	}
	if len(files) == 0 {
		fmt.Fprintf(os.Stderr, "usage: jitgen [-dump=OP] [-patch] [-missing-only] [-policy-only] [-wipe] [-jobs=N] <file.go> ...\n")
		os.Exit(1)
	}

	if doWipe {
		wipeFiles(files)
		return
	}

	// Determine package from file paths
	pkgDir := "./" + filepath.Dir(files[0])
	overlay, preservedEmitterOffsets, err := generatedEmitterOverlay(pkgDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to prepare source overlay: %v\n", err)
		os.Exit(1)
	}

	// Load package with full type info for SSA
	cfg := &packages.Config{
		Mode: packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedTypesSizes | packages.NeedDeps | packages.NeedImports | packages.NeedName | packages.NeedModule,
		Overlay: overlay,
	}
	pkgs, err := packages.Load(cfg, pkgDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load package: %v\n", err)
		os.Exit(1)
	}
	if len(pkgs) == 0 {
		fmt.Fprintf(os.Stderr, "no packages found\n")
		os.Exit(1)
	}
	pkg := pkgs[0]
	if pkg.TypesSizes == nil || pkg.TypesSizes.Sizeof(types.Typ[types.Uintptr]) != 8 {
		fmt.Fprintln(os.Stderr, "jitgen requires a target with a 64-bit pointer ABI")
		os.Exit(1)
	}
	targetSizes = pkg.TypesSizes
	if len(pkg.Errors) > 0 {
		for _, e := range pkg.Errors {
			fmt.Fprintf(os.Stderr, "  %v\n", e)
		}
		// Generated bodies are already hidden by the overlay. Any remaining
		// error prevents SSA construction and must not look like a successful
		// regeneration that silently skipped the package's methods.
		os.Exit(1)
	}
	fset := pkg.Fset

	// Build SSA for our semantic source and module-local helpers. Dependencies
	// supply types and Go call boundaries, not implementation bodies. In
	// particular, their Go version can use syntax the SSA builder does not yet
	// support (Go 1.27 permits promoted fields in struct literals).
	prog, _ := ssautil.Packages(moduleAnalysisPackages(pkgs), 0)
	prog.Build()

	// Index all SSA functions by source position.
	// Prefer non-synthetic functions when multiple share the same position
	// (e.g. method vs thunk).
	ssaFuncs := map[token.Pos]*ssa.Function{}
	ssaFuncsByName := map[string]*ssa.Function{}
	for fn := range ssautil.AllFunctions(prog) {
		if fn.Pkg == nil || fn.Pkg.Pkg == nil || fn.Pkg.Pkg.Path() != pkg.PkgPath || fn.Synthetic != "" {
			continue
		}
		// A bare Go identifier in Declaration.Fn can only denote a package-level
		// function. Do not let an unrelated method with the same name win this
		// index nondeterministically.
		if fn.Signature == nil || fn.Signature.Recv() == nil {
			ssaFuncsByName[fn.Name()] = fn
		}
		if fn.Pos().IsValid() {
			if existing, ok := ssaFuncs[fn.Pos()]; ok {
				// Keep the non-synthetic one (real function, not thunk)
				if existing.Synthetic != "" && fn.Synthetic == "" {
					ssaFuncs[fn.Pos()] = fn
				}
			} else {
				ssaFuncs[fn.Pos()] = fn
			}
		}
	}

	// Index declared functions and methods independently of call-graph reachability.
	// Hoisting prepared Go entries must not determine which storage bodies can be
	// regenerated after the old emitter bodies have been removed by the overlay.
	for _, object := range pkg.TypesInfo.Defs {
		function, ok := object.(*types.Func)
		if !ok {
			continue
		}
		fn := prog.FuncValue(function)
		if fn == nil || fn.Synthetic != "" {
			continue
		}
		ssaFuncs[fn.Pos()] = fn
		if fn.Signature.Recv() == nil {
			ssaFuncsByName[fn.Name()] = fn
		}
	}

	// Which files to process
	absFiles := map[string]bool{}
	for _, f := range files {
		abs, _ := filepath.Abs(f)
		absFiles[abs] = true
	}

	// Collect operators from AST (for patching byte offsets)
	var ops []operatorInfo
	var helpers []jitHelperInfo
	var storageFiles []storageASTFile
	for _, astFile := range pkg.Syntax {
		fname := fset.Position(astFile.Pos()).Filename
		abs, _ := filepath.Abs(fname)
		if !absFiles[abs] {
			continue
		}
		ops = append(ops, collectOperators(fset, astFile, fname)...)
		helpers = append(helpers, collectJITHelpers(astFile, fname)...)
		storageFiles = append(storageFiles, storageASTFile{file: astFile, path: fname})
	}
	stInfos := collectStorageMethods(storageFiles)
	for i := range ops {
		if ops[i].jitExpr == nil {
			continue
		}
		path, _ := filepath.Abs(ops[i].path)
		offset := fset.Position(ops[i].jitExpr.Pos()).Offset
		ops[i].preservedEnd = preservedEmitterOffsets[path][offset]
	}

	// Generate operator emitters in parallel after the package and SSA graph have
	// been built once. Patches are still assembled and applied serially below so
	// source rewriting and diagnostics remain deterministic.
	generated := generateOperators(ops, ssaFuncs, ssaFuncsByName)

	// Process each operator (pattern 1: Declare)
	patches := map[string][]patchEntry{}
	for _, helper := range helpers {
		if policyOnly || (onlyOp != "" && helper.sourceName != onlyOp && helper.emitterName != onlyOp) {
			continue
		}
		ssaFn := ssaFuncs[helper.sourcePos]
		if ssaFn == nil {
			fmt.Fprintf(os.Stderr, "  %s: %s — helper SSA function not found\n", helper.path, helper.sourceName)
			continue
		}
		body, genErr := generateJITHelperBody(ssaFn)
		if genErr != "" {
			fmt.Fprintf(os.Stderr, "  %s: %s helper failed: %s\n", helper.path, helper.sourceName, genErr)
			continue
		}
		fmt.Printf("  %s: %s HELPER OK\n", helper.path, helper.sourceName)
		if doPatch {
			start := fset.Position(helper.body.Lbrace).Offset + 1
			end := fset.Position(helper.body.Rbrace).Offset
			patches[helper.path] = append(patches[helper.path], patchEntry{
				startOff: start, endOff: end, newText: "\n" + body + "\n",
				opName: helper.emitterName,
			})
		}
	}
	for opIndex, op := range ops {
		if onlyOp != "" && op.name != onlyOp {
			continue
		}
		if operatorHasCustomJITEmit(op) {
			continue
		}
		generation := generated[opIndex]
		ssaFn := generation.ssaFn
		if ssaFn == nil {
			fmt.Fprintf(os.Stderr, "  %s: %s — SSA function not found\n", op.path, op.name)
			os.Exit(1)
		}

		if dumpOp == op.name {
			dumpSSA(ssaFn)
		}

		newText, genErr := generation.newText, generation.genErr
		if genErr != "" && verbose {
			fmt.Fprintln(os.Stderr, newText)
		}
		usesFallback := false
		usesNativeCall := false
		inlineCallbacks := generation.inlineCallbacks || hasDynamicSSACall(ssaFn)
		if reason := interfaceAssertionBoundaryReason(ssaFn); reason != "" {
			usesNativeCall = true
			inlineCallbacks = false
			fmt.Printf("  %s: %s CALL: %s\n", op.path, op.name, reason)
			newText = generateNativeCallClosure(op.name, reason)
		} else if genErr == "" {
			fmt.Printf("  %s: %s OK\n", op.path, op.name)
		} else if reason := nativeCallBoundaryReason(ssaFn); reason != "" {
			usesNativeCall = true
			inlineCallbacks = false
			fmt.Printf("  %s: %s CALL: %s (%s)\n", op.path, op.name, reason, genErr)
			newText = generateNativeCallClosure(op.name, reason)
		} else {
			usesFallback = true
			fmt.Printf("  %s: %s FALLBACK: %s\n", op.path, op.name, genErr)
			if verbose {
				dumpSSA(ssaFn)
			}
			newText = generateFallbackClosure(op.name)
		}
		inlineCost := generation.inlineCost
		if usesFallback || usesNativeCall {
			inlineCost = math.MaxUint16
		}
		// Declaration emitters are expressions nested one indentation level below
		// their TypeDescriptor field. Keep generated output gofmt-stable both when
		// inserting a new JITEmit field and when replacing an existing closure.
		newText = strings.ReplaceAll(newText, "\n", "\n\t")

		if doPatch {
			if missingOnly && !operatorJITEmitMissing(op) {
				continue
			}
			if policyOnly {
				costText := strconv.FormatUint(uint64(inlineCost), 10)
				if op.jitInlineCostExpr != nil {
					pos := fset.Position(op.jitInlineCostExpr.Pos())
					end := fset.Position(op.jitInlineCostExpr.End())
					patches[op.path] = append(patches[op.path], patchEntry{startOff: pos.Offset, endOff: end.Offset, newText: costText, opName: op.name + ".JITInlineCost"})
				} else if op.typeInsertPos.IsValid() {
					insertPos := fset.Position(op.typeInsertPos)
					patches[op.path] = append(patches[op.path], patchEntry{startOff: insertPos.Offset, endOff: insertPos.Offset, newText: "\tJITInlineCost: " + costText + ",\n\t\t", opName: op.name + ".JITInlineCost"})
				}
				continue
			}
			// Eligibility is metadata only. Both forms use the same JITEmit.
			unboxed := generation.unboxed.enabled && !usesFallback && !usesNativeCall
			if field := op.jitUnboxedExpr; field != nil {
				patches[op.path] = append(patches[op.path], patchEntry{startOff: fset.Position(field.Pos()).Offset, endOff: fset.Position(field.End()).Offset, newText: strconv.FormatBool(unboxed), opName: op.name + ".jitUnboxed"})
			} else if unboxed && op.typeInsertPos.IsValid() {
				insert := fset.Position(op.typeInsertPos).Offset
				patches[op.path] = append(patches[op.path], patchEntry{startOff: insert, endOff: insert, newText: "\tjitUnboxed: true,\n\t\t", opName: op.name + ".jitUnboxed"})
			}
			for _, meta := range []struct {
				name  string
				field ast.Expr
				mask  uint8
			}{
				{"jitNonzeroArgs", op.jitNonzeroExpr, generation.unboxed.nonzero},
				{"jitLaneRegions", op.jitLaneExpr, generation.unboxed.laneRegions},
			} {
				mask := meta.mask
				if !unboxed {
					mask = 0
				}
				if field := meta.field; field != nil {
					patches[op.path] = append(patches[op.path], patchEntry{startOff: fset.Position(field.Pos()).Offset, endOff: fset.Position(field.End()).Offset, newText: strconv.Itoa(int(mask)), opName: op.name + "." + meta.name})
				} else if mask != 0 && op.typeInsertPos.IsValid() {
					insert := fset.Position(op.typeInsertPos).Offset
					patches[op.path] = append(patches[op.path], patchEntry{startOff: insert, endOff: insert, newText: fmt.Sprintf("\t%s: %d,\n\t\t", meta.name, mask), opName: op.name + "." + meta.name})
				}
			}
			var pos, end token.Position
			if op.jitExpr != nil {
				pos = fset.Position(op.jitExpr.Pos())
				end = fset.Position(op.jitExpr.End())
				if op.preservedEnd > 0 {
					end.Offset = op.preservedEnd
				}
			} else {
				pos = fset.Position(op.jitInsertPos)
				end = pos
				newText = "\tJITEmit: " + newText + ",\n\t\t"
				if usesFallback && op.jitVirtualExpr == nil {
					newText += "JITVirtualArgs: true,\n\t\t"
				}
			}
			patches[op.path] = append(patches[op.path], patchEntry{
				startOff: pos.Offset,
				endOff:   end.Offset,
				newText:  newText,
				opName:   op.name,
			})
			if (usesFallback || usesNativeCall) && op.jitExpr != nil {
				if op.jitVirtualExpr != nil {
					virtualPos := fset.Position(op.jitVirtualExpr.Pos())
					virtualEnd := fset.Position(op.jitVirtualExpr.End())
					patches[op.path] = append(patches[op.path], patchEntry{
						startOff: virtualPos.Offset,
						endOff:   virtualEnd.Offset,
						newText:  "true",
						opName:   op.name + ".JITVirtualArgs",
					})
				} else if op.typeInsertPos.IsValid() {
					insertPos := fset.Position(op.typeInsertPos)
					patches[op.path] = append(patches[op.path], patchEntry{
						startOff: insertPos.Offset,
						endOff:   insertPos.Offset,
						newText:  "\tJITVirtualArgs: true,\n\t\t",
						opName:   op.name + ".JITVirtualArgs",
					})
				}
			}
			if op.jitInlineCallbacksExpr != nil || inlineCallbacks || hasDynamicSSACall(ssaFn) {
				value := "false"
				if inlineCallbacks && !usesFallback {
					value = "true"
				}
				if op.jitInlineCallbacksExpr != nil {
					pos := fset.Position(op.jitInlineCallbacksExpr.Pos())
					end := fset.Position(op.jitInlineCallbacksExpr.End())
					patches[op.path] = append(patches[op.path], patchEntry{startOff: pos.Offset, endOff: end.Offset, newText: value, opName: op.name + ".JITInlineCallbacks"})
				} else if op.typeInsertPos.IsValid() {
					insertPos := fset.Position(op.typeInsertPos)
					patches[op.path] = append(patches[op.path], patchEntry{startOff: insertPos.Offset, endOff: insertPos.Offset, newText: "\tJITInlineCallbacks: " + value + ",\n\t\t", opName: op.name + ".JITInlineCallbacks"})
				}
			}
			costText := strconv.FormatUint(uint64(inlineCost), 10)
			if op.jitInlineCostExpr != nil {
				pos := fset.Position(op.jitInlineCostExpr.Pos())
				end := fset.Position(op.jitInlineCostExpr.End())
				patches[op.path] = append(patches[op.path], patchEntry{startOff: pos.Offset, endOff: end.Offset, newText: costText, opName: op.name + ".JITInlineCost"})
			} else if op.typeInsertPos.IsValid() {
				insertPos := fset.Position(op.typeInsertPos)
				patches[op.path] = append(patches[op.path], patchEntry{startOff: insertPos.Offset, endOff: insertPos.Offset, newText: "\tJITInlineCost: " + costText + ",\n\t\t", opName: op.name + ".JITInlineCost"})
			}
		}
	}

	// Process each scalar or bulk storage method. Bulk methods retain their
	// original SSA loops and encoding-specific batching optimizations.
	for _, si := range stInfos {
		if policyOnly {
			continue
		}
		if onlyOp != "" && si.typeName != onlyOp && si.typeName+"."+si.sourceName != onlyOp {
			continue
		}
		ssaFn := ssaFuncs[si.sourcePos]
		if ssaFn == nil {
			fmt.Fprintf(os.Stderr, "  %s: %s.%s — SSA function not found\n", si.path, si.typeName, si.sourceName)
			os.Exit(1)
		}

		if dumpOp == si.typeName || dumpOp == si.typeName+"."+si.sourceName {
			dumpSSA(ssaFn)
		}

		newText, genErr := generateStorageBody(si.typeName, ssaFn, nil, si.stableInputs)
		if genErr == "" {
			fmt.Printf("  %s: %s.%s OK\n", si.path, si.typeName, si.sourceName)
		} else {
			fmt.Printf("  %s: %s.%s FALLBACK: %s\n", si.path, si.typeName, si.sourceName, genErr)
			if verbose {
				dumpSSA(ssaFn)
			}
			newText = storageFallbackEmitter(si, genErr)
		}

		if si.sourceName == "GetValue" {
			newText = storageVectorEmitter(ssaFn, si.typeName) + newText
		}
		if doPatch {
			// Patch body of JITEmit method (between { and })
			bodyStart := fset.Position(si.emitterBody.Lbrace).Offset + 1
			bodyEnd := fset.Position(si.emitterBody.Rbrace).Offset
			patches[si.path] = append(patches[si.path], patchEntry{
				startOff: bodyStart,
				endOff:   bodyEnd,
				newText:  "\n" + newText,
				opName:   si.typeName + "." + si.emitterName,
			})
		}
	}

	if doPatch {
		for path, plist := range patches {
			applyPatches(path, plist)
		}
	}
}

func moduleAnalysisPackages(initial []*packages.Package) []*packages.Package {
	modules := make(map[string]bool)
	for _, pkg := range initial {
		if pkg.Module != nil {
			modules[pkg.Module.Path] = true
		}
	}
	selected := make(map[string]*packages.Package)
	for _, pkg := range initial {
		selected[pkg.PkgPath] = pkg
	}
	packages.Visit(initial, nil, func(pkg *packages.Package) {
		if pkg.Module != nil && modules[pkg.Module.Path] {
			selected[pkg.PkgPath] = pkg
		}
	})
	paths := make([]string, 0, len(selected))
	for path := range selected {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	result := make([]*packages.Package, 0, len(paths))
	for _, path := range paths {
		result = append(result, selected[path])
	}
	return result
}

type operatorGeneration struct {
	unboxed         unboxedPolicy
	ssaFn           *ssa.Function
	newText         string
	genErr          string
	inlineCost      uint16
	inlineCallbacks bool
}

func generateOperators(ops []operatorInfo, ssaFuncs map[token.Pos]*ssa.Function, ssaFuncsByName map[string]*ssa.Function) []operatorGeneration {
	results := make([]operatorGeneration, len(ops))
	work := make(chan int)
	workerCount := jobs
	if workerCount > len(ops) {
		workerCount = len(ops)
	}
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range work {
				op := ops[index]
				if onlyOp != "" && op.name != onlyOp {
					continue
				}
				if operatorHasCustomJITEmit(op) {
					continue
				}
				var fn *ssa.Function
				if op.funcLit != nil {
					fn = ssaFuncs[op.funcLit.Pos()]
				} else {
					fn = ssaFuncsByName[op.funcName]
				}
				result := operatorGeneration{ssaFn: fn}
				if fn != nil {
					result.newText, result.genErr, result.inlineCost, result.inlineCallbacks, result.unboxed = generateClosureCost(op.name, fn, nil, op.jitNativeFP, op.path)
					if result.genErr == "" {
						if _, err := parser.ParseExpr(result.newText); err != nil {
							result.genErr = "generated invalid Go expression: " + err.Error()
						}
					}
				}
				results[index] = result
			}
		}()
	}
	for index := range ops {
		work <- index
	}
	close(work)
	workers.Wait()
	return results
}

// generatedEmitterOverlay replaces Declaration emitter expressions only for
// SSA package loading. Their source spans and line breaks stay intact, so patch
// offsets remain valid and x/tools only analyzes builtin Fn bodies.
func generatedEmitterOverlay(pkgDir string) (map[string][]byte, map[string]map[int]int, error) {
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return nil, nil, err
	}
	overlay := map[string][]byte{}
	preserved := map[string]map[int]int{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path, err := filepath.Abs(filepath.Join(pkgDir, entry.Name()))
		if err != nil {
			return nil, nil, err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, source, parser.ParseComments)
		if err != nil {
			return nil, nil, err
		}
		stub := "func(*JITContext,[]Scmer,[]JITValueDesc,JITValueDesc)JITValueDesc{panic(0)},"
		for _, imported := range file.Imports {
			if imported.Path.Value == `"unsafe"` {
				stub = "func(*JITContext,[]Scmer,[]JITValueDesc,JITValueDesc)JITValueDesc{_=unsafe.Pointer(nil);panic(0)},"
				break
			}
		}
		patched := append([]byte(nil), source...)
		changed := false
		ast.Inspect(file, func(node ast.Node) bool {
			kv, ok := node.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "JITEmit" {
				return true
			}
			start := fset.Position(kv.Value.Pos()).Offset
			end := fset.Position(kv.Value.End()).Offset
			if start < 0 || end > len(source) || start >= end {
				return true
			}
			if _, ok := kv.Value.(*ast.FuncLit); !ok {
				return true
			}
			replaceEnd := end
			if replaceEnd < len(source) && source[replaceEnd] == ',' {
				replaceEnd++
			}
			span := patched[start:replaceEnd]
			firstNewline := bytes.IndexByte(span, '\n')
			if firstNewline >= 0 && firstNewline < len(stub) {
				return true
			}
			for i := range span {
				if span[i] != '\n' && span[i] != '\r' {
					span[i] = ' '
				}
			}
			copy(span, stub)
			if preserved[path] == nil {
				preserved[path] = map[int]int{}
			}
			preserved[path][start] = end
			changed = true
			return false
		})
		// Storage emitters must also be hidden: regeneration consumes the Go
		// reader bodies, even when the previous generated code does not compile.
		for _, decl := range file.Decls {
			method, ok := decl.(*ast.FuncDecl)
			if !ok || method.Recv == nil || method.Body == nil {
				continue
			}
			switch method.Name.Name {
			case "JITEmit", "JITEmitGetValueRange", "JITEmitGetValueMulti":
			default:
				continue
			}
			start := fset.Position(method.Body.Lbrace).Offset + 1
			end := fset.Position(method.Body.Rbrace).Offset
			if !bytes.Contains(source[start:end], []byte(generatedBanner)) {
				continue
			}
			body := "panic(0)"
			if strings.Contains(stub, "unsafe.Pointer") {
				body = "_ = unsafe.Pointer(nil); panic(0)"
			}
			span := patched[start:end]
			for index := range span {
				if span[index] != '\n' && span[index] != '\r' {
					span[index] = ' '
				}
			}
			copy(span, body)
			changed = true
		}
		// Reusable helper emitters are ordinary functions rather than Declaration
		// fields. Hide their generated bodies from SSA for the same reason: only
		// the annotated semantic source function must participate in generation.
		for _, helper := range collectJITHelpers(file, path) {
			start := fset.Position(helper.body.Lbrace).Offset + 1
			end := fset.Position(helper.body.Rbrace).Offset
			if start < 0 || end > len(source) || start >= end || !bytes.Contains(source[start:end], []byte(generatedBanner)) {
				continue
			}
			stubBody := "\n\t_ = ctx\n\t_ = args\n\t_ = result\n\tpanic(0)\n"
			span := patched[start:end]
			if len(stubBody) > len(span) {
				continue
			}
			for index := range span {
				if span[index] != '\n' && span[index] != '\r' {
					span[index] = ' '
				}
			}
			copy(span, stubBody)
			changed = true
		}
		if changed {
			overlay[path] = patched
		}
	}
	return overlay, preserved, nil
}

func operatorJITEmitMissing(op operatorInfo) bool {
	if op.preservedEnd > 0 {
		return false
	}
	if op.jitExpr == nil {
		return true
	}
	ident, ok := op.jitExpr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

func operatorHasCustomJITEmit(op operatorInfo) bool {
	if op.jitExpr == nil {
		return false
	}
	if _, generated := op.jitExpr.(*ast.FuncLit); generated {
		return false
	}
	ident, ok := op.jitExpr.(*ast.Ident)
	return !ok || ident.Name != "nil"
}

func dynamicSSACalls(fn *ssa.Function) []*ssa.Call {
	var calls []*ssa.Call
	reachability := analyzeSSAReachability(fn, nil)
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instr := range block.Instrs {
			call, ok := instr.(*ssa.Call)
			if !ok || call.Call.StaticCallee() != nil {
				continue
			}
			if _, builtin := call.Call.Value.(*ssa.Builtin); builtin {
				continue
			}
			calls = append(calls, call)
		}
	}
	return calls
}

func hasDynamicSSACall(fn *ssa.Function) bool {
	return len(dynamicSSACalls(fn)) != 0
}

// interfaceAssertionBoundaryReason keeps interface type assertions in Go.
// Their itab/data pair and comma-ok result must remain one GC-visible native
// operation; splitting the tuple across generated CFG paths can expose a
// partially live interface at a safepoint. The surrounding Scheme expression
// is still JIT compiled and calls this declaration through its compact native
// boundary.
func interfaceAssertionBoundaryReason(fn *ssa.Function) string {
	seen := map[*ssa.Function]bool{}
	var inspect func(*ssa.Function) bool
	inspect = func(current *ssa.Function) bool {
		if current == nil || seen[current] {
			return false
		}
		seen[current] = true
		reachability := analyzeSSAReachability(current, nil)
		for _, block := range current.Blocks {
			if !reachability.blocks[block] {
				continue
			}
			for _, instr := range block.Instrs {
				assertion, ok := instr.(*ssa.TypeAssert)
				if !ok {
					continue
				}
				if _, isInterface := assertion.AssertedType.Underlying().(*types.Interface); isInterface {
					return true
				}
			}
		}
		for _, block := range current.Blocks {
			if !reachability.blocks[block] {
				continue
			}
			for _, instruction := range block.Instrs {
				if closure, ok := instruction.(*ssa.MakeClosure); ok {
					if nested, ok := closure.Fn.(*ssa.Function); ok && inspect(nested) {
						return true
					}
				}
			}
		}
		return false
	}
	if inspect(fn) {
		return "interface type assertion"
	}
	return ""
}

// nativeCallBoundaryReason identifies Go semantics that cannot safely execute
// inside generated machine code. These operations retain a deliberate native
// call boundary instead of being reported as an accidental JITGen fallback.
func nativeCallBoundaryReason(fn *ssa.Function) string {
	if fn != nil && fn.Signature != nil {
		params := fn.Signature.Params()
		results := fn.Signature.Results()
		variadicScmer := fn.Signature.Variadic() && params.Len() == 1 && func() bool {
			slice, ok := params.At(0).Type().Underlying().(*types.Slice)
			return ok && isScmerType(slice.Elem())
		}()
		if !variadicScmer || results.Len() != 1 || !isScmerType(results.At(0).Type()) {
			return "non-Scheme native declaration signature"
		}
	}
	seen := map[*ssa.Function]bool{}
	var inspect func(*ssa.Function) string
	inspect = func(current *ssa.Function) string {
		if current == nil || seen[current] {
			return ""
		}
		seen[current] = true
		reachability := analyzeSSAReachability(current, nil)
		for _, block := range current.Blocks {
			if !reachability.blocks[block] {
				continue
			}
			for _, instr := range block.Instrs {
				switch value := instr.(type) {
				case *ssa.MakeChan:
					return "channel construction"
				case *ssa.Go:
					return "goroutine launch"
				case *ssa.Defer:
					return "deferred call"
				case *ssa.Select:
					return "channel select"
				case *ssa.Range:
					return "native range iterator"
				case *ssa.MakeClosure:
					return "escaping or recursive Go closure"
				case *ssa.Call:
					if callee := value.Call.StaticCallee(); callee != nil && goCallSignatureNeedsArrayBoundary(callee.Signature) {
						return "stack-assigned array in Go call"
					}
					for _, arg := range value.Call.Args {
						if _, ok := arg.(*ssa.Function); ok {
							return "static Go callback value"
						}
					}
				}
			}
		}
		for _, nested := range current.AnonFuncs {
			if reason := inspect(nested); reason != "" {
				return reason
			}
		}
		return ""
	}
	return inspect(fn)
}

func generateFallbackClosure(opName string) string {
	return fmt.Sprintf(`func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {
	ctx.Coverage.NativeCalls++
	declaration := declarations[%q]
	return jitEmitGeneratedCallBoundary(ctx, declaration, sourceArgs, args, result)
}`, opName)
}

func generateNativeCallClosure(opName, reason string) string {
	return fmt.Sprintf(`func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {
	// JITGen native call boundary: %s.
	ctx.Coverage.NativeCalls++
	declaration := declarations[%q]
	return jitEmitGeneratedCallBoundary(ctx, declaration, sourceArgs, args, result)
}`, reason, opName)
}

func generateEmitterGuard(opName string) string {
	return fmt.Sprintf(`	declaration := declarations[%[1]q]
	if !jitGeneratedEmitterInline(ctx, declaration, args) {
		ctx.Coverage.NativeCalls++
		return jitEmitGeneratedCallBoundary(ctx, declaration, sourceArgs, args, result)
	}
`, opName)
}

// --- AST operator collection (for patching byte offsets) ---

type operatorInfo struct {
	name                   string
	path                   string
	line                   int
	funcLit                *ast.FuncLit
	funcName               string
	jitExpr                ast.Expr
	jitUnboxedExpr         ast.Expr
	jitNonzeroExpr         ast.Expr
	jitLaneExpr            ast.Expr
	jitVirtualExpr         ast.Expr
	jitInlineCallbacksExpr ast.Expr
	jitInlineCostExpr      ast.Expr
	jitNativeFP            bool
	jitInsertPos           token.Pos
	typeInsertPos          token.Pos
	preservedEnd           int
}

type jitHelperInfo struct {
	path        string
	sourceName  string
	emitterName string
	sourcePos   token.Pos
	body        *ast.BlockStmt
}

// collectJITHelpers pairs a normal Go implementation with the emitter named by
// its //jitgen:emitter annotation. The source remains the semantic authority;
// the target function contains only generated JITValueDesc code.
func collectJITHelpers(file *ast.File, path string) []jitHelperInfo {
	const prefix = "jitgen:emitter "
	functions := make(map[string]*ast.FuncDecl)
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if ok && function.Recv == nil {
			functions[function.Name.Name] = function
		}
	}

	var helpers []jitHelperInfo
	for _, source := range functions {
		if source.Doc == nil {
			continue
		}
		for _, comment := range source.Doc.List {
			text := strings.TrimSpace(strings.TrimPrefix(comment.Text, "//"))
			if !strings.HasPrefix(text, prefix) {
				continue
			}
			emitterName := strings.TrimSpace(strings.TrimPrefix(text, prefix))
			emitter := functions[emitterName]
			if emitter == nil || emitter.Body == nil {
				panic(fmt.Sprintf("jitgen: %s names missing emitter %s", source.Name.Name, emitterName))
			}
			helpers = append(helpers, jitHelperInfo{
				path: path, sourceName: source.Name.Name, emitterName: emitterName,
				sourcePos: source.Name.Pos(), body: emitter.Body,
			})
		}
	}
	return helpers
}

func keyedValue(comp *ast.CompositeLit, name string) ast.Expr {
	for _, elt := range comp.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if ok && key.Name == name {
			return kv.Value
		}
	}
	return nil
}

func collectOperators(fset *token.FileSet, f *ast.File, path string) []operatorInfo {
	var ops []operatorInfo
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		ident, ok := call.Fun.(*ast.Ident)
		if !ok || ident.Name != "Declare" || len(call.Args) < 2 {
			return true
		}
		unary, ok := call.Args[1].(*ast.UnaryExpr)
		if !ok || unary.Op != token.AND {
			return true
		}
		comp, ok := unary.X.(*ast.CompositeLit)
		if !ok {
			return true
		}

		var nameExpr, fnExpr, jitExpr, jitUnboxedExpr, jitNonzeroExpr, jitLaneExpr, jitVirtualExpr, jitInlineCallbacksExpr, jitInlineCostExpr ast.Expr
		var jitNativeFP bool
		var jitInsertPos token.Pos
		var typeInsertPos token.Pos
		if len(comp.Elts) > 0 {
			if _, keyed := comp.Elts[0].(*ast.KeyValueExpr); keyed {
				nameExpr = keyedValue(comp, "Name")
				fnExpr = keyedValue(comp, "Fn")
				typeExpr := keyedValue(comp, "Type")
				if unaryType, ok := typeExpr.(*ast.UnaryExpr); ok && unaryType.Op == token.AND {
					if typeComp, ok := unaryType.X.(*ast.CompositeLit); ok {
						kind, ok := stringLiteral(keyedValue(typeComp, "Kind"))
						if !ok || kind != "func" {
							return true
						}
						jitExpr = keyedValue(typeComp, "JITEmit")
						jitUnboxedExpr = keyedValue(typeComp, "jitUnboxed")
						jitNonzeroExpr = keyedValue(typeComp, "jitNonzeroArgs")
						jitLaneExpr = keyedValue(typeComp, "jitLaneRegions")
						jitVirtualExpr = keyedValue(typeComp, "JITVirtualArgs")
						jitInlineCallbacksExpr = keyedValue(typeComp, "JITInlineCallbacks")
						jitInlineCostExpr = keyedValue(typeComp, "JITInlineCost")
						if ident, ok := keyedValue(typeComp, "JITNativeFP").(*ast.Ident); ok {
							jitNativeFP = ident.Name == "true"
						}
						typeInsertPos = typeComp.Rbrace
						if jitExpr == nil {
							jitInsertPos = typeComp.Rbrace
						}
					}
				}
			} else if len(comp.Elts) >= 11 {
				nameExpr = comp.Elts[0]
				fnExpr = comp.Elts[6]
				jitExpr = comp.Elts[10]
			}
		}
		nameLit, ok := nameExpr.(*ast.BasicLit)
		if !ok || nameLit.Kind != token.STRING || (jitExpr == nil && !jitInsertPos.IsValid()) {
			return true
		}
		funcLit, isLiteral := fnExpr.(*ast.FuncLit)
		funcName := ""
		if ident, ok := fnExpr.(*ast.Ident); ok {
			// A nil Fn denotes a compiler special form, not a Go function.
			if ident.Name == "nil" {
				return true
			}
			funcName = ident.Name
		}
		if !isLiteral && funcName == "" {
			return true
		}
		ops = append(ops, operatorInfo{
			name:                   strings.Trim(nameLit.Value, "\""),
			path:                   path,
			line:                   fset.Position(nameLit.Pos()).Line,
			funcLit:                funcLit,
			funcName:               funcName,
			jitExpr:                jitExpr,
			jitUnboxedExpr:         jitUnboxedExpr,
			jitNonzeroExpr:         jitNonzeroExpr,
			jitLaneExpr:            jitLaneExpr,
			jitVirtualExpr:         jitVirtualExpr,
			jitInlineCallbacksExpr: jitInlineCallbacksExpr,
			jitInlineCostExpr:      jitInlineCostExpr,
			jitNativeFP:            jitNativeFP,
			jitInsertPos:           jitInsertPos,
			typeInsertPos:          typeInsertPos,
		})
		return true
	})
	return ops
}

func stringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}

// --- Storage method collection (pattern 2: ColumnStorage.GetValue → JITEmit) ---

type storageInfo struct {
	typeName     string
	path         string
	recvName     string
	sourceName   string
	emitterName  string
	sourcePos    token.Pos
	emitterBody  *ast.BlockStmt
	stableInputs []string
}

type storageASTFile struct {
	file *ast.File
	path string
}

func storageFallbackEmitter(info storageInfo, reason string) string {
	header := "\n\t/* TODO: " + reason + " */\n\tctx.TrackPointer(unsafe.Pointer(s))\n\tthisptr := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uintptr(unsafe.Pointer(s)))), NoHeapPointer: true}\n"
	switch info.sourceName {
	case "GetValue":
		return header + "\treturn ctx.EmitGoCallScalar(scm.GoFuncAddr((*" + info.typeName + ").GetValue), []scm.JITValueDesc{thisptr, idx}, 2)\n"
	case "GetValueRange":
		return header + "\tctx.EmitGoCallVoid(scm.GoFuncAddr((*" + info.typeName + ").GetValueRange), []scm.JITValueDesc{thisptr, recid, count, target, stride})\n\treturn result\n"
	case "GetValueMulti":
		return header + "\tctx.EmitGoCallVoid(scm.GoFuncAddr((*" + info.typeName + ").GetValueMulti), []scm.JITValueDesc{thisptr, recids, target, stride})\n\treturn result\n"
	default:
		panic("unknown storage getter " + info.sourceName)
	}
}

// collectStorageMethods pairs each GetValue variant with its generated emitter.
// Sources and generated entry points deliberately may live in separate files.
func collectStorageMethods(files []storageASTFile) []storageInfo {
	const stablePrefix = "jitgen:control-flow-stable "
	// First pass: collect all methods by receiver type name
	type methodInfo struct {
		funcPos      token.Pos // position of func name (for SSA lookup)
		body         *ast.BlockStmt
		recvName     string // receiver variable name
		path         string
		stableInputs []string
	}
	methods := map[string]map[string]methodInfo{}

	for _, sourceFile := range files {
		for _, decl := range sourceFile.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			// Extract receiver type name (handle *T)
			recvType := fn.Recv.List[0].Type
			if star, ok := recvType.(*ast.StarExpr); ok {
				recvType = star.X
			}
			ident, ok := recvType.(*ast.Ident)
			if !ok {
				continue
			}
			typeName := ident.Name
			recvName := ""
			if len(fn.Recv.List[0].Names) > 0 {
				recvName = fn.Recv.List[0].Names[0].Name
			}

			if methods[typeName] == nil {
				methods[typeName] = map[string]methodInfo{}
			}
			var stableInputs []string
			if fn.Doc != nil {
				for _, comment := range fn.Doc.List {
					text := strings.TrimSpace(strings.TrimPrefix(comment.Text, "//"))
					if !strings.HasPrefix(text, stablePrefix) {
						continue
					}
					stableInputs = strings.Fields(strings.TrimPrefix(text, stablePrefix))
					if len(stableInputs) == 0 {
						panic("jitgen: control-flow-stable requires at least one parameter")
					}
				}
			}
			switch fn.Name.Name {
			case "GetValue", "GetValueRange", "GetValueMulti", "JITEmit", "JITEmitGetValueRange", "JITEmitGetValueMulti":
				methods[typeName][fn.Name.Name] = methodInfo{
					funcPos: fn.Name.Pos(), body: fn.Body, recvName: recvName,
					path: sourceFile.path, stableInputs: stableInputs,
				}
			}
		}
	}

	var result []storageInfo
	pairs := [...]struct{ source, emitter string }{
		{"GetValue", "JITEmit"},
		{"GetValueRange", "JITEmitGetValueRange"},
		{"GetValueMulti", "JITEmitGetValueMulti"},
	}
	for typeName, typeMethods := range methods {
		for _, pair := range pairs {
			source, sourceOK := typeMethods[pair.source]
			emitter, emitterOK := typeMethods[pair.emitter]
			if !sourceOK || !emitterOK {
				continue
			}
			result = append(result, storageInfo{
				typeName: typeName, path: emitter.path, recvName: emitter.recvName,
				sourceName: pair.source, emitterName: pair.emitter,
				sourcePos: source.funcPos, emitterBody: emitter.body,
				stableInputs: append([]string(nil), source.stableInputs...),
			})
		}
	}
	return result
}

// --- SSA dump ---

func dumpSSA(fn *ssa.Function) {
	fmt.Printf("\n  SSA for %s (%d blocks):\n", fn.Name(), len(fn.Blocks))
	for _, block := range fn.Blocks {
		fmt.Printf("    BB%d:", block.Index)
		if len(block.Preds) > 0 {
			preds := make([]string, len(block.Preds))
			for i, p := range block.Preds {
				preds[i] = fmt.Sprintf("BB%d", p.Index)
			}
			fmt.Printf(" <- %s", strings.Join(preds, ", "))
		}
		fmt.Println()
		for _, instr := range block.Instrs {
			fmt.Printf("      %-60s %T\n", instr, instr)
		}
		succs := block.Succs
		if len(succs) > 0 {
			ss := make([]string, len(succs))
			for i, s := range succs {
				ss[i] = fmt.Sprintf("BB%d", s.Index)
			}
			fmt.Printf("      -> %s\n", strings.Join(ss, ", "))
		}
		fmt.Println()
	}
}

// --- codegen ---

// genVal tracks how an SSA value is represented in the generated Go emitter.
// goVar does not name a value in the final machine program. It names a Go
// variable which describes where that value will live when the emitted machine
// program runs: either a JITValueDesc (isDesc=true) or a raw Reg.
//
// There are consequently two independent notions of lifetime here:
//   - SSA lifetime decides whether two runtime values may share a planned home.
//   - descriptor lifetime is the time during which jitgen-generated Go code may
//     mutate allocator bookkeeping while it emits the machine program.
//
// Conflating the two is a correctness bug. In particular, graph coloring may
// assign the same physical home to disjoint phis even though all of their Go
// descriptor variables are declared together at the start of the emitter.
//
// Scmer runtime layout contract (important for emitter generation):
//   - Scmer is split into two machine words: ptr + aux.
//   - ptr always carries pointer-typed data (or type-sentinel pointers for int/float).
//   - aux always carries non-pointer payload/tag bits (int payload, float bits, string/slice len, etc.).
//   - JITValueDesc{Loc: LocRegPair} means both halves are live and must be preserved.
//   - JITValueDesc{Loc: LocReg/LocImm} means scalar payload only; ptr half is not materialized yet.
//   - If Type is known (not JITTypeUnknown), tag information is compile-time known and must not consume
//     an extra runtime register.
type genVal struct {
	constant *ssa.Const // SSA proof, preserved across helper argument binding

	goVar            string
	isDesc           bool   // true = JITValueDesc (Scmer ptr+aux pair or scalar payload descriptor), false = Reg (raw scalar)
	argIdx           int    // >= 0: deferred arg reference from IndexAddr (constant index), not yet loaded
	argIdxVar        string // non-empty: deferred arg reference with variable index (goVar of index desc)
	argBase          int    // compile-time offset into the emitter's variadic args
	marker           string // "_newbool"/"_newint"/"_newfloat" for deferred constructors
	resultTargetVar  string // generated bool: scalar payload was emitted directly into result.Reg2
	deferredIndexSSA string // SSA name of index operand (for deferred IndexAddr on slices)
	deferredBaseSSA  string // SSA name of base operand for deferred local FieldAddr deref
	offsetExpr       string // Go expression for byte offset from thisptr (for _fieldaddr/_fieldconst markers)
	stackBase        string
	stackLen         int
	virtualArgs      string // compiler-side descriptor directory; empty means the root args
	sourceInput      int
	hasSourceInput   bool
	sliceInput       int
	hasSliceInput    bool
	lengthInput      int
	hasLengthInput   bool
	// pinAcrossBlock marks a descriptor whose placement is part of the machine
	// code contract between separately rendered basic blocks. Such a value must
	// be stabilized before another renderer is allowed to reuse its registers;
	// copying the descriptor alone does not copy the runtime value.
	pinAcrossBlock  bool
	tuple           []genVal
	closureFn       *ssa.Function
	closureBindings []closureBinding
	cellName        string
	cellScope       uint32
	fieldBaseType   types.Type
	fieldType       types.Type
	fieldName       string
	aggregateType   types.Type
	// canonicalIntBits describes the machine representation already guaranteed
	// by the producer. It prevents widening conversions from re-emitting masks
	// that the typed ABI or a width-specific load has already established.
	canonicalIntBits   int
	canonicalIntSigned bool
}

// variadicArgs is compiler data, never a runtime []Scmer allocation. Views keep
// arity-derived bounds in the one-pass emitter so a tail callback can remain a
// lambda descriptor instead of crossing a native materialization boundary.
func variadicArgs(value genVal) string {
	if value.virtualArgs != "" {
		return value.virtualArgs
	}
	return "args"
}

type closureBinding struct {
	outerName string
	value     genVal
	scope     uint32
}

// ssaValueRewriter can replace SSA values while traversing instructions.
// Returning nil keeps the original node.
type ssaValueRewriter func(in ssa.Value) ssa.Value

type codeGen struct {
	inlineCallbacks bool // actual emitter capability, including recursively inlined helpers
	reachability    *ssaReachability
	inlineHomes     []descSnapshot // immutable compiler homes restored at inline CFG entries

	w             strings.Builder
	wDecl         strings.Builder
	vals          map[string]genVal
	paramName     string
	nextDesc      int
	nextReg       int
	nextLabel     int
	fn            *ssa.Function
	bbLabels      map[uint64]string // scoped BB id → label var name
	bbPosVars     map[uint64]string // scoped BB id → int32 machine code position var
	bbDone        map[uint64]bool   // scoped BB id → already generated
	bbQueued      map[uint64]bool   // scoped BB id → queued for future generation
	bbQueue       []int             // queue of BB indices to generate
	bbScope       uint32            // current BB namespace id
	nextBBScope   uint32            // monotonically increasing fallback namespace id
	inlineCallSeq map[uint64]uint32 // caller scoped-BB id -> inline call ordinal
	phiRegs       map[string]string // SSA phi name → stack offset string (e.g. "0", "8", "16")
	phiPair       map[string]bool   // SSA phi name → true if value occupies 2 words (16 bytes)
	phiTriple     map[string]bool   // SSA phi name → true if value occupies 3 words (24 bytes)
	phiTypeTag    map[string]string // SSA phi name → static JIT tag constant (or JITTypeUnknown)
	bbPhiBase     map[int]int       // BB index → phi base stack offset (bytes)
	phiStackSize  int               // total bytes reserved on stack for phi nodes (local to current function/inline)
	phiFrameFixup string            // Go var name for the current function's local phi-frame base
	registerPlan  staticRegisterPlan
	phiHomeRegs   map[string]string // SSA phi name → physical register selected by the backend
	phiHomeOK     map[string]string // SSA phi name → generated availability boolean
	curBlock      int               // current BB index being generated
	currentInstr  ssa.Instruction   // caller instruction retained while a nested helper is emitted
	multiBlock    bool              // true if function has >1 block
	endLabel      string            // label for shared epilogue (multi-block)
	storageMode   bool              // true for ColumnStorage.GetValue pattern (vs Declare pattern)
	typeName      string            // struct type name for FieldAddr (e.g. "StorageInt")
	storageRoot   *ssa.Function     // outer getter; nested inlined CFGs must retain their own edge homes
	// storageInputHomes describes generated ABI descriptors that must survive
	// every backedge of a bulk reader. words optionally narrows a register-only
	// emission to a live prefix of a multiword Go value; zero preserves all
	// words. SSA parameter identifiers are not stable after body substitution.
	storageInputHomes []storageInputHome

	// Inline call state (non-empty when processing an inlined function)
	inlineReturnRegVar  string   // Go variable naming the result register (multi-block inline)
	inlineReturnReg2Var string   // Go variable naming the second Scmer result register
	inlineReturnsScm    bool     // true when current inline callee returns Scmer
	inlineReturnTuple   []genVal // stack-backed destinations for multi-result inline returns
	inlineEndLabel      string   // label after inlined blocks
	// Top-level multi-block storage returns are merged through a register-based
	// virtual phi (instead of writing result directly in each return block).
	returnPhiReg  string
	returnPhiReg2 string

	// Field deduplication: cache FieldAddr+UnOp deref results by field name
	fieldCache map[string]genVal

	// Reference counting for SSA values (remaining uses)
	refCounts map[string]int
	// Values consumed in another basic block have a stable stack home. Their
	// descriptor must remain nameable while sibling renderers are generated;
	// global emission-order reference counting cannot free them path-locally.
	crossBlockValues map[string]bool

	// Scalar values consumed by the constructor returned from the same block.
	// Arithmetic may produce these directly in result.Reg2.
	directResultPayloads map[string]string

	// SSA name aliases (e.g. Convert no-ops redirect to source)
	ssaAliases map[string]string

	// Top-level package path (the output package, not the inlined callee's package)
	topLevelPkgPath  string
	importedPkgAlias map[string]string
	opName           string

	// Phi register protection: tracks registers protected during phi loads
	// at a block header. Cleared when the first non-Phi instruction is emitted.
	phiProtectedRegVars []string

	// When true, emitters are generated as recursive BBDescriptor.Render()
	// closures and branch lowering must recurse via bbs[i].Render().
	bbClosureMode bool
	// forceLegacyCFG disables closure-recursive If/Jump lowering while keeping
	// descriptor predeclaration/assignment mode active.
	forceLegacyCFG bool
	// Descriptor predeclarations used by recursive BB closure mode, so
	// descriptors can flow across closure boundaries without scope breakage.
	closureDescDecl map[string]bool
	// Register predeclarations for closure-mode fixup handles (EmitSubRSP32Fixup).
	closureRegDecl map[string]bool
	// Optional callback-based SSA node rewrite hook.
	valueRewriter      ssaValueRewriter
	inlineInstructions int
	nativeFP           bool // declaration explicitly permits typed FP register lowering
	rawReturn          bool // helper emitters return the Go scalar, not a boxed Scmer
}

type storageInputHome struct {
	name  string
	words uint8
}

func cloneMap[K comparable, V any](src map[K]V) map[K]V {
	if src == nil {
		return nil
	}
	dst := make(map[K]V, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

// clone creates an isolated code-generation transaction. Inlining is allowed
// to discover unsupported SSA by panicking; no partially emitted instructions,
// register names, phi state, or descriptor ownership may leak into the local
// Go-call fallback that follows.
func (g *codeGen) clone() *codeGen {
	clone := *g
	clone.w = strings.Builder{}
	clone.w.WriteString(g.w.String())
	clone.wDecl = strings.Builder{}
	clone.wDecl.WriteString(g.wDecl.String())
	clone.vals = cloneMap(g.vals)
	clone.inlineHomes = append([]descSnapshot(nil), g.inlineHomes...)
	clone.bbLabels = cloneMap(g.bbLabels)
	clone.bbPosVars = cloneMap(g.bbPosVars)
	clone.bbDone = cloneMap(g.bbDone)
	clone.bbQueued = cloneMap(g.bbQueued)
	clone.bbQueue = append([]int(nil), g.bbQueue...)
	clone.inlineCallSeq = cloneMap(g.inlineCallSeq)
	clone.phiRegs = cloneMap(g.phiRegs)
	clone.phiPair = cloneMap(g.phiPair)
	clone.phiTriple = cloneMap(g.phiTriple)
	clone.phiTypeTag = cloneMap(g.phiTypeTag)
	clone.phiHomeRegs = cloneMap(g.phiHomeRegs)
	clone.phiHomeOK = cloneMap(g.phiHomeOK)
	clone.storageInputHomes = append([]storageInputHome(nil), g.storageInputHomes...)
	clone.bbPhiBase = cloneMap(g.bbPhiBase)
	clone.fieldCache = cloneMap(g.fieldCache)
	clone.refCounts = cloneMap(g.refCounts)
	clone.directResultPayloads = cloneMap(g.directResultPayloads)
	clone.ssaAliases = cloneMap(g.ssaAliases)
	clone.importedPkgAlias = cloneMap(g.importedPkgAlias)
	clone.phiProtectedRegVars = append([]string(nil), g.phiProtectedRegVars...)
	clone.closureDescDecl = cloneMap(g.closureDescDecl)
	clone.closureRegDecl = cloneMap(g.closureRegDecl)
	return &clone
}

type descSnapshot struct {
	desc string
	snap string
}

// overlayDescVar returns the currently active descriptor variable for an SSA value.
// Deferred emit patterns must not keep stale Go variable snapshots across BB
// boundaries; they should rebind to the latest SSA descriptor mapping.
func (g *codeGen) overlayDescVar(fallback, ssaName string) string {
	if ssaName == "" {
		return fallback
	}
	if cur, ok := g.vals[ssaName]; ok && cur.isDesc && cur.goVar != "" {
		return cur.goVar
	}
	return fallback
}

func (g *codeGen) rewriteSSAValue(v ssa.Value) ssa.Value {
	if v == nil {
		return v
	}
	if g.reachability != nil {
		v = g.reachability.replacement(v)
	}
	if g.valueRewriter == nil {
		return v
	}
	if rv := g.valueRewriter(v); rv != nil {
		return rv
	}
	return v
}

func (g *codeGen) declareClosureDesc(name string) {
	if g.closureDescDecl == nil {
		g.closureDescDecl = map[string]bool{}
	}
	if !g.closureDescDecl[name] {
		g.closureDescDecl[name] = true
		fmt.Fprintf(&g.wDecl, "\t\t\tvar %s JITValueDesc\n", name)
		fmt.Fprintf(&g.wDecl, "\t\t\t_ = %s\n", name)
	}
}

func (g *codeGen) allocDesc() string {
	name := fmt.Sprintf("d%d", g.nextDesc)
	g.nextDesc++
	if g.bbClosureMode {
		g.declareClosureDesc(name)
	}
	return name
}

func (g *codeGen) allocReg() string {
	name := fmt.Sprintf("r%d", g.nextReg)
	g.nextReg++
	return name
}

func (g *codeGen) allocLabel() string {
	name := fmt.Sprintf("lbl%d", g.nextLabel)
	g.nextLabel++
	return name
}

func (g *codeGen) allocTemp(prefix string) string {
	name := fmt.Sprintf("%s%d", prefix, g.nextDesc)
	g.nextDesc++
	return name
}

func (g *codeGen) allClosureDescVars() []string {
	if len(g.closureDescDecl) == 0 && len(g.vals) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(g.closureDescDecl)+len(g.vals))
	stableCells := make(map[string]struct{})
	for _, gv := range g.vals {
		if gv.cellName != "" && gv.marker == "_slice" && gv.goVar != "" {
			stableCells[gv.goVar] = struct{}{}
		}
	}
	names := make([]string, 0, len(g.closureDescDecl)+len(g.vals))
	for name := range g.closureDescDecl {
		if _, stable := stableCells[name]; stable {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, gv := range g.vals {
		if !gv.isDesc {
			continue
		}
		name := gv.goVar
		if _, stable := stableCells[name]; stable {
			continue
		}
		if len(name) < 2 || name[0] != 'd' {
			continue
		}
		if _, err := parseDescNum(name); err != nil {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	sortDescNames(names)
	return names
}

func sortDescNames(names []string) {
	sort.Slice(names, func(i, j int) bool {
		ni, ei := parseDescNum(names[i])
		nj, ej := parseDescNum(names[j])
		if ei == nil && ej == nil {
			if ni == nj {
				return names[i] < names[j]
			}
			return ni < nj
		}
		if ei == nil {
			return true
		}
		if ej == nil {
			return false
		}
		return names[i] < names[j]
	})
}

func parseDescNum(name string) (int, error) {
	if len(name) < 2 || name[0] != 'd' {
		return 0, fmt.Errorf("not a descriptor: %s", name)
	}
	return strconv.Atoi(name[1:])
}

func (g *codeGen) normalizeDescVarList(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" || !strings.HasPrefix(n, "d") && !g.storageMode {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sortDescNames(out)
	return out
}

func (g *codeGen) neededDescVarsForBlock(bbIdx int) []string {
	if bbIdx < 0 || bbIdx >= len(g.fn.Blocks) {
		return nil
	}
	block := g.fn.Blocks[bbIdx]
	var names []string
	for _, instr := range block.Instrs {
		for _, op := range instr.Operands(nil) {
			if *op == nil {
				continue
			}
			if _, isConst := (*op).(*ssa.Const); isConst {
				continue
			}
			name := (*op).Name()
			if alias, ok := g.ssaAliases[name]; ok {
				name = alias
			}
			gv, ok := g.vals[name]
			if !ok || !gv.isDesc || gv.goVar == "" {
				continue
			}
			names = append(names, gv.goVar)
		}
	}
	// Include successor-phi edge inputs as well: these values are consumed by
	// emitEdgePhiMoves when rendering this block's outgoing branches, but they
	// are often not direct operands of this block's own instructions.
	for succPos, succ := range block.Succs {
		edgeIdx, ok := g.phiEdgeIndexForSucc(succ.Index, succPos)
		if !ok {
			continue
		}
		for _, instr := range succ.Instrs {
			phi, ok := instr.(*ssa.Phi)
			if !ok {
				break
			}
			if edgeIdx < 0 || edgeIdx >= len(phi.Edges) {
				continue
			}
			edge := phi.Edges[edgeIdx]
			if edge == nil {
				continue
			}
			if _, isConst := edge.(*ssa.Const); isConst {
				continue
			}
			name := edge.Name()
			if alias, ok := g.ssaAliases[name]; ok {
				name = alias
			}
			gv, ok := g.vals[name]
			if !ok || !gv.isDesc || gv.goVar == "" {
				continue
			}
			names = append(names, gv.goVar)
		}
	}
	return g.normalizeDescVarList(names)
}

func (g *codeGen) emitSaveClosureDescState(names []string) []descSnapshot {
	if !g.bbClosureMode {
		return nil
	}
	names = g.normalizeDescVarList(names)
	if len(names) == 0 {
		return nil
	}
	out := make([]descSnapshot, 0, len(names))
	for _, name := range names {
		snap := g.allocTemp("snap")
		g.emit("%s := %s", snap, name)
		out = append(out, descSnapshot{desc: name, snap: snap})
	}
	return out
}

func (g *codeGen) emitRestoreClosureDescState(snaps []descSnapshot) {
	for _, s := range snaps {
		g.emit("%s = %s", s.desc, s.snap)
	}
}

func (g *codeGen) emitProtectIncomingArgRegs() string {
	if g.storageMode {
		// Scalar and bulk storage readers can cross CFG edges. Call-free emission
		// keeps their ABI descriptors resident; the conservative retry gives each
		// descriptor a rooted stack home. In either case the home descriptor owns
		// the location: generated blocks reset their working copies from it, so it
		// must remain the register owner's stable address throughout codegen.
		homes := g.storageInputHomeNames()
		if len(homes) == 0 {
			return ""
		}
		g.emit("storageInputsProtected := ctx.StorageInputsInRegisters")
		for _, home := range homes {
			name := home.name
			g.emit("storage%sHome = %s", strings.Title(name), name)
			g.emit("if storageInputsProtected {")
			if home.words != 0 {
				g.emit("\tctx.AdoptDescPrefix(&%s, &storage%sHome, %d)", name, strings.Title(name), home.words)
			}
			g.emit("\tctx.ProtectDescRegisters(&storage%sHome)", strings.Title(name))
			g.emit("} else {")
			g.emit("\tctx.StabilizeDescForControlFlow(&storage%sHome)", strings.Title(name))
			g.emit("}")
		}
		return "storageInputsProtected"
	}
	// Reusable helper emitters receive caller-owned descriptor copies and append
	// directly to the caller's machine-code stream. Caller liveness has already
	// stabilized values needed afterwards; preserving every helper argument here
	// would turn known scalar tags back into stack values before specialization.
	if g.rawReturn {
		return ""
	}
	// A generated callee may use every register in the shared allocator. Give
	// incoming register values stable stack homes instead of reserving their
	// registers for the complete builtin body; nested emitters can then spill
	// and reuse the full bank without invalidating caller values.
	g.emit("for i := range args {")
	g.emit("\tctx.StabilizeDescForControlFlow(&args[i])")
	g.emit("}")
	return ""
}

// storageInputHomeNames derives the bulk-reader ABI shape from descriptors
// already installed by generateStorageBody. This deliberately does not key on
// the SSA function name: storage source substitution retains the wrapper name
// in some generator paths while replacing its body with GetValueRange/Multi.
func (g *codeGen) storageInputHomeNames() []storageInputHome {
	return g.storageInputHomes
}

func (g *codeGen) emitUnprotectIncomingArgRegs(pinned string) {
	if g.storageMode && pinned != "" {
		for _, home := range g.storageInputHomeNames() {
			g.emit("if %s { ctx.UnprotectDescRegisters(&storage%sHome) }", pinned, strings.Title(home.name))
		}
		return
	}
	// Incoming registers are released by the deferred emitter epilogue. Returns
	// are emitted directly from SSA blocks, so an appended cleanup statement
	// would be unreachable for single-block functions.
	_ = pinned
}

func (g *codeGen) emitStorageInputHomeDeclarations() {
	for _, input := range g.storageInputHomeNames() {
		name := strings.Title(input.name)
		g.emit("var storage%sHome JITValueDesc", name)
	}
}

func (g *codeGen) resetStorageInputsToHomes() {
	for _, home := range g.storageInputHomeNames() {
		g.emit("%s = storage%sHome", home.name, strings.Title(home.name))
	}
}

func (g *codeGen) scopedBBID(bbIdx int) uint64 {
	return (uint64(g.bbScope) << 32) | uint64(uint32(bbIdx))
}

// emitAllocRegExcept emits a ctx.AllocRegExcept(gv.Reg) when guard is true and
// gv is a register-located descriptor, otherwise emits ctx.AllocReg().
//
// This prevents the eviction-alias bug: without the guard, AllocReg() might
// evict gv.Reg and return it as the new register, making any subsequent
// EmitMovRegReg(dst, gv.Reg) a no-op self-copy (and letting the following
// ALU op destroy the original value).
//
// The generated one-liner is architecture-agnostic and hides the
// protect/unprotect implementation detail from the caller.
func (g *codeGen) emitAllocRegExcept(dstVar, indent string, guard bool, gv genVal) {
	if guard && gv.isDesc {
		g.emit("%s%s := ctx.AllocRegExcept(%s.Reg)", indent, dstVar, gv.goVar)
	} else {
		g.emit("%s%s := ctx.AllocReg()", indent, dstVar)
	}
}

// emitNormalizeUnsignedNarrow canonicalizes an integer descriptor to unsigned
// N-bit semantics (N < 64). Arithmetic executes in 64-bit registers, so this
// keeps uint8/uint16/uint32 wrap-around behavior correct.
func (g *codeGen) emitNormalizeUnsignedNarrow(descVar string, bits int) {
	if bits <= 0 || bits >= 64 {
		return
	}
	mask := (uint64(1) << uint(bits)) - 1
	shift := 64 - bits
	g.emit("if %s.Loc == LocImm {", descVar)
	g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: %s.Type, Imm: NewInt(int64(uint64(%s.Imm.Int()) & 0x%x))}", descVar, descVar, descVar, mask)
	g.emit("} else {")
	g.emit("\tctx.EmitShlRegImm8(%s.Reg, %d)", descVar, shift)
	g.emit("\tctx.EmitShrRegImm8(%s.Reg, %d)", descVar, shift)
	g.emit("}")
}

// emitNormalizeSignedNarrow canonicalizes an integer descriptor to signed
// N-bit semantics (N < 64) by sign-extending from bit N-1.
func (g *codeGen) emitNormalizeSignedNarrow(descVar string, bits int) {
	if bits <= 0 || bits >= 64 {
		return
	}
	shift := 64 - bits
	g.emit("if %s.Loc == LocImm {", descVar)
	switch bits {
	case 8:
		g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: %s.Type, Imm: NewInt(int64(int8(%s.Imm.Int())))}", descVar, descVar, descVar)
	case 16:
		g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: %s.Type, Imm: NewInt(int64(int16(%s.Imm.Int())))}", descVar, descVar, descVar)
	case 32:
		g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: %s.Type, Imm: NewInt(int64(int32(%s.Imm.Int())))}", descVar, descVar, descVar)
	default:
		g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: %s.Type, Imm: NewInt(%s.Imm.Int())}", descVar, descVar, descVar)
	}
	g.emit("} else {")
	g.emit("\tctx.EmitShlRegImm8(%s.Reg, %d)", descVar, shift)
	g.emit("\tctx.EmitSarRegImm8(%s.Reg, %d)", descVar, shift)
	g.emit("}")
}

func (g *codeGen) emit(format string, a ...any) {
	line := fmt.Sprintf(format, a...)
	trimmed := strings.TrimLeft(line, "\t ")
	indent := line[:len(line)-len(trimmed)]
	if g.bbClosureMode && strings.HasPrefix(trimmed, "var ") && strings.HasSuffix(trimmed, " JITValueDesc") {
		name := strings.TrimSuffix(strings.TrimPrefix(trimmed, "var "), " JITValueDesc")
		if _, err := parseDescNum(name); err == nil {
			// A renderer-local declaration would shadow the shared descriptor and
			// require a copying overlay to cross the next basic-block boundary.
			g.declareClosureDesc(name)
			return
		}
	}
	if g.bbClosureMode && generatedDescDeclaration(trimmed) {
		if i := strings.Index(trimmed, " := "); i > 1 {
			name := trimmed[:i]
			g.declareClosureDesc(name)
			line = indent + name + " = " + trimmed[i+4:]
		}
	} else if g.bbClosureMode && strings.Contains(trimmed, " := ctx.AllocStack(") {
		if i := strings.Index(trimmed, " := "); i > 0 {
			name := trimmed[:i]
			if g.closureRegDecl == nil {
				g.closureRegDecl = map[string]bool{}
			}
			if !g.closureRegDecl[name] {
				g.closureRegDecl[name] = true
				fmt.Fprintf(&g.wDecl, "\t\t\tvar %s int32\n", name)
			}
			line = indent + name + " = " + trimmed[i+4:]
		}
	}
	fmt.Fprintf(&g.w, "\t\t\t%s\n", line)
}

func generatedDescDeclaration(line string) bool {
	i := strings.Index(line, " := ")
	if i < 2 || line[0] != 'd' {
		return false
	}
	for _, char := range line[1:i] {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func goCallWordCount(t types.Type) int {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		if u.Kind() == types.String {
			return 2
		}
		return 1
	case *types.Pointer, *types.Signature, *types.Map, *types.Chan:
		return 1
	case *types.Interface:
		return 2
	case *types.Slice:
		return 3
	case *types.Struct:
		sz := targetSizes.Sizeof(t)
		if sz > 0 && sz <= 24 && sz%8 == 0 {
			return int(sz / 8)
		}
		return 0
	case *types.Array:
		sz := targetSizes.Sizeof(t)
		if sz > 0 && sz <= 24 {
			return int((sz + 7) / 8)
		}
		return 0
	default:
		return 0
	}
}

// goCallHasStackArray checks the Go ABIInternal register-assignment boundary,
// independently of the packed memory widths used by goCallWordCount. Arrays
// with more than one element (including fields of structs) are stack-assigned;
// the current generic call emitter only maps register results and flat words.
func goCallHasStackArray(t types.Type) bool {
	if targetSizes.Sizeof(t) == 0 {
		return false
	}
	switch value := t.Underlying().(type) {
	case *types.Array:
		return value.Len() > 1 || (value.Len() == 1 && goCallHasStackArray(value.Elem()))
	case *types.Struct:
		for i := 0; i < value.NumFields(); i++ {
			if goCallHasStackArray(value.Field(i).Type()) {
				return true
			}
		}
	}
	return false
}

func goCallSignatureNeedsArrayBoundary(signature *types.Signature) bool {
	if receiver := signature.Recv(); receiver != nil && goCallHasStackArray(receiver.Type()) {
		return true
	}
	for i := 0; i < signature.Params().Len(); i++ {
		if goCallHasStackArray(signature.Params().At(i).Type()) {
			return true
		}
	}
	for i := 0; i < signature.Results().Len(); i++ {
		resultType := signature.Results().At(i).Type()
		// A single large aggregate already uses the existing heap-pointer
		// wrapper; only direct register-shaped results need rejection here.
		if signature.Results().Len() == 1 && goCallWordCount(resultType) == 0 {
			continue
		}
		if goCallHasStackArray(resultType) {
			return true
		}
	}
	return false
}

// This is a language-type property used for specialization, not a GC bitmap.
// Actual result pointer locations come from runtime/jit at compilation time.
func goCallContainsPointers(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() == types.String || u.Kind() == types.UnsafePointer
	case *types.Pointer, *types.Signature, *types.Map, *types.Chan, *types.Interface, *types.Slice:
		return true
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if goCallContainsPointers(u.Field(i).Type()) {
				return true
			}
		}
	case *types.Array:
		return u.Len() != 0 && goCallContainsPointers(u.Elem())
	}
	return false
}

func (g *codeGen) staticFuncExpr(callee *ssa.Function) (string, bool) {
	if callee == nil || callee.Signature == nil {
		return "", false
	}
	if callee.Pkg == nil || callee.Pkg.Pkg == nil {
		return "", false
	}
	calleePkgPath := callee.Pkg.Pkg.Path()
	alias, imported := g.importedPkgAlias[calleePkgPath]
	if calleePkgPath != g.topLevelPkgPath && (!imported || !token.IsExported(callee.Name())) {
		return "", false
	}
	if recv := callee.Signature.Recv(); recv != nil {
		qualifier := func(pkg *types.Package) string {
			if pkg == nil || pkg.Path() == g.topLevelPkgPath {
				return ""
			}
			if importedAlias, ok := g.importedPkgAlias[pkg.Path()]; ok {
				return importedAlias
			}
			return pkg.Name()
		}
		return "(" + types.TypeString(recv.Type(), qualifier) + ")." + callee.Name(), true
	}
	if callee.Pkg.Pkg.Path() == g.topLevelPkgPath {
		return callee.Name(), true
	}
	return alias + "." + callee.Name(), true
}

func (g *codeGen) staticConstExpr(value *ssa.Const, target types.Type) (string, bool) {
	if value == nil || value.Value == nil {
		return "", false
	}
	base := ""
	switch value.Value.Kind() {
	case constant.String:
		base = strconv.Quote(constant.StringVal(value.Value))
	case constant.Int:
		base = value.Value.ExactString()
	case constant.Bool:
		base = value.Value.ExactString()
	default:
		return "", false
	}
	if _, named := target.(*types.Named); named {
		qualifier := func(pkg *types.Package) string {
			if pkg == nil || pkg.Path() == g.topLevelPkgPath {
				return ""
			}
			return pkg.Name()
		}
		return types.TypeString(target, qualifier) + "(" + base + ")", true
	}
	return base, true
}

func (g *codeGen) sourceTypeExpr(t types.Type) string {
	return types.TypeString(t, func(pkg *types.Package) string {
		if pkg == nil || pkg.Path() == g.topLevelPkgPath {
			return ""
		}
		if alias, ok := g.importedPkgAlias[pkg.Path()]; ok {
			return alias
		}
		panic(fmt.Sprintf("source type %s requires missing import %q", t, pkg.Path()))
	})
}

func (g *codeGen) globalSourceExpr(global *ssa.Global) (string, bool) {
	if global == nil || global.Pkg == nil || global.Pkg.Pkg == nil {
		return "", false
	}
	expr := global.Name()
	if global.Pkg.Pkg.Path() != g.topLevelPkgPath {
		alias, ok := g.importedPkgAlias[global.Pkg.Pkg.Path()]
		if !ok || !token.IsExported(global.Name()) {
			return "", false
		}
		expr = alias + "." + expr
	}
	return expr, true
}

func allocIsClosureCell(v *ssa.Alloc) bool {
	if v.Referrers() == nil {
		return false
	}
	for _, ref := range *v.Referrers() {
		closure, ok := ref.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		for _, binding := range closure.Bindings {
			if binding == v {
				return true
			}
		}
	}
	return false
}

func closureHasStaticCall(fn *ssa.Function, name string) bool {
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			call, ok := instr.(*ssa.Call)
			if !ok {
				continue
			}
			if callee := call.Call.StaticCallee(); callee != nil && callee.Name() == name {
				return true
			}
		}
	}
	return false
}

func isForwardingMergeClosure(fn *ssa.Function) bool {
	if fn == nil || len(fn.FreeVars) != 1 || fn.Signature.Params().Len() != 2 || fn.Signature.Results().Len() != 1 || !isScmerType(fn.Signature.Results().At(0).Type()) {
		return false
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			call, ok := instr.(*ssa.Call)
			if ok && call.Call.StaticCallee() == nil && len(call.Call.Args) == 1 {
				return true
			}
		}
	}
	return false
}

// emitGenericStaticCall lowers a static non-method Go call using signature-driven
// ABI word mapping. Returns true if it emitted code, false if caller should fall back.
func (g *codeGen) emitGenericStaticCall(name string, callee *ssa.Function, args []ssa.Value) bool {
	funcExpr, ok := g.staticFuncExpr(callee)
	if !ok {
		return false
	}
	if goCallSignatureNeedsArrayBoundary(callee.Signature) {
		return false
	}
	sig := callee.Signature
	params := sig.Params()
	argOffset := 0
	if sig.Recv() != nil {
		argOffset = 1
	}
	if params.Len()+argOffset != len(args) {
		return false
	}
	results := sig.Results()
	retWords := 0
	indirectResult := false
	if results.Len() == 1 && name == "" {
		return false
	}
	resultHasPointers := make([]bool, results.Len())
	for i := 0; i < results.Len(); i++ {
		words := goCallWordCount(results.At(i).Type())
		if results.Len() == 1 && words == 0 {
			switch results.At(i).Type().Underlying().(type) {
			case *types.Struct, *types.Array:
				indirectResult = true
				words = 1
			}
		}
		if words < 1 || words > 3 || retWords+words > 16 {
			return false
		}
		if indirectResult {
			resultHasPointers[i] = true
		} else {
			resultHasPointers[i] = goCallContainsPointers(results.At(i).Type())
		}
		retWords += words
	}
	resolved := make([]genVal, len(args))
	argVars := make([]string, 0, len(args))
	constantArgs := make([]bool, len(args))
	indirectArgs := make([]bool, len(args))
	for i, a := range args {
		_, constantArgs[i] = a.(*ssa.Const)
		_, globalArg := a.(*ssa.Global)
		if !constantArgs[i] && !globalArg {
			candidate, exists := g.vals[g.rewriteSSAValue(a).Name()]
			if !exists || (candidate.goVar == "" && candidate.marker != "_variadic_args") {
				return false
			}
		}
		resolved[i] = g.resolveCallValue(a)
		if resolved[i].marker == "_variadic_args" {
			materialized := g.allocDesc()
			g.emit("%s := jitMaterializeVirtualGoSlice(ctx, %s)", materialized, variadicArgs(resolved[i]))
			resolved[i] = genVal{goVar: materialized, isDesc: true, marker: "_slice"}
		}
		paramType := func() types.Type {
			if i == 0 && argOffset == 1 {
				return sig.Recv().Type()
			}
			return params.At(i - argOffset).Type()
		}()
		wordCount := goCallWordCount(paramType)
		if _, isAggregate := paramType.Underlying().(*types.Struct); isAggregate && resolved[i].marker == "_aggregate_ptr" && wordCount == 0 {
			indirectArgs[i] = true
			argVars = append(argVars, resolved[i].goVar)
			continue
		}
		switch wordCount {
		case 0:
			// Zero-sized values have no Go internal-ABI words. Keep them in the
			// source-level signature, but do not invent a machine operand.
			if targetSizes.Sizeof(paramType) != 0 {
				return false
			}
			continue
		case 1:
			// If the value is currently an aggregate, this call shape is not representable.
			g.emit("if %s.Loc == LocRegPair || %s.Loc == LocStackPair || %s.Loc == LocRegTriple || %s.Loc == LocStackTriple {", resolved[i].goVar, resolved[i].goVar, resolved[i].goVar, resolved[i].goVar)
			g.emit("\tpanic(\"jit: generic call arg expects 1-word value\")")
			g.emit("}")
		case 2:
			// Scmer values may be folded to one-word scalars by the JIT type
			// system, but every native Go boundary still requires ptr+aux.
			if isScmerType(paramType) {
				prepare := "JITPrepareScmerGoArg"
				if g.storageMode {
					prepare = "scm." + prepare
				}
				g.emit("%s = %s(ctx, %s)", resolved[i].goVar, prepare, resolved[i].goVar)
				break
			}
			g.emit("ctx.EnsureDesc(&%s)", resolved[i].goVar)
			g.emit("if %s.Loc == LocImm {", resolved[i].goVar)
			g.emit("\ttmpPair := JITValueDesc{Loc: LocRegPair, Type: %s.Type, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}", resolved[i].goVar)
			if basic, ok := paramType.Underlying().(*types.Basic); ok && basic.Kind() == types.String {
				g.emit("\tctx.TrackImm(%s.Imm)", resolved[i].goVar)
				g.emit("\tptrWord, _ := %s.Imm.RawWords()", resolved[i].goVar)
				g.emit("\tctx.EmitMovRegImm64(tmpPair.Reg, uint64(ptrWord))")
				g.emit("\tctx.EmitMovRegImm64(tmpPair.Reg2, uint64(len(%s.Imm.String())))", resolved[i].goVar)
			} else {
				g.emit("\tif %s.Imm.GetTag() == tagBool {", resolved[i].goVar)
				g.emit("\t\tctx.EmitMakeBool(tmpPair, %s)", resolved[i].goVar)
				g.emit("\t} else if %s.Imm.GetTag() == tagInt {", resolved[i].goVar)
				g.emit("\t\tctx.EmitMakeInt(tmpPair, %s)", resolved[i].goVar)
				g.emit("\t} else if %s.Imm.GetTag() == tagFloat {", resolved[i].goVar)
				g.emit("\t\tctx.EmitMakeFloat(tmpPair, %s)", resolved[i].goVar)
				g.emit("\t} else if %s.Imm.GetTag() == tagNil {", resolved[i].goVar)
				g.emit("\t\tctx.EmitMakeNil(tmpPair)")
				g.emit("\t} else {")
				g.emit("\t\tptrWord, auxWord := %s.Imm.RawWords()", resolved[i].goVar)
				g.emit("\t\tctx.EmitMovRegImm64(tmpPair.Reg, uint64(ptrWord))")
				g.emit("\t\tctx.EmitMovRegImm64(tmpPair.Reg2, auxWord)")
				g.emit("\t}")
			}
			g.emit("\t%s = tmpPair", resolved[i].goVar)
			g.emit("} else if %s.Loc == LocReg {", resolved[i].goVar)
			g.emit("\ttmpPair := JITValueDesc{Loc: LocRegPair, Type: %s.Type, Reg: ctx.AllocRegExcept(%s.Reg), Reg2: ctx.AllocRegExcept(%s.Reg)}", resolved[i].goVar, resolved[i].goVar, resolved[i].goVar)
			g.emit("\tswitch %s.Type {", resolved[i].goVar)
			g.emit("\tcase tagBool:")
			g.emit("\t\tctx.EmitMakeBool(tmpPair, %s)", resolved[i].goVar)
			g.emit("\tcase tagInt:")
			g.emit("\t\tctx.EmitMakeInt(tmpPair, %s)", resolved[i].goVar)
			g.emit("\tcase tagFloat:")
			g.emit("\t\tctx.EmitMakeFloat(tmpPair, %s)", resolved[i].goVar)
			g.emit("\tdefault:")
			g.emit("\t\tpanic(\"jit: generic call arg scalar type unknown for 2-word value\")")
			g.emit("\t}")
			g.emit("\tctx.FreeDesc(&%s)", resolved[i].goVar)
			g.emit("\t%s = tmpPair", resolved[i].goVar)
			g.emit("}")
			g.emit("if %s.Loc != LocRegPair && %s.Loc != LocStackPair && %s.Loc != LocInputPair {", resolved[i].goVar, resolved[i].goVar, resolved[i].goVar)
			g.emit("\tpanic(\"jit: generic call arg expects 2-word value (%s arg%d)\")", funcExpr, i)
			g.emit("}")
		case 3:
			prepare := "JITPrepareGoSliceArg"
			if g.storageMode {
				prepare = "scm." + prepare
			}
			g.emit("%s = %s(ctx, %s)", resolved[i].goVar, prepare, resolved[i].goVar)
			g.emit("if %s.Loc != LocRegTriple && %s.Loc != LocStackTriple {", resolved[i].goVar, resolved[i].goVar)
			g.emit("\tpanic(\"jit: generic call arg expects 3-word Go slice (%s arg%d)\")", funcExpr, i)
			g.emit("}")
		default:
			if _, isAggregate := paramType.Underlying().(*types.Struct); isAggregate && resolved[i].marker == "_aggregate_ptr" {
				indirectArgs[i] = true
				break
			}
			return false
		}
		argVars = append(argVars, resolved[i].goVar)
	}
	needsWrapper := indirectResult
	for _, indirect := range indirectArgs {
		needsWrapper = needsWrapper || indirect
	}
	if needsWrapper {
		if results.Len() > 1 {
			return false
		}
		paramsExpr := make([]string, len(args))
		callExpr := make([]string, len(args))
		for i, arg := range args {
			typeExpr := g.sourceTypeExpr(arg.Type())
			if indirectArgs[i] {
				paramsExpr[i] = fmt.Sprintf("arg%d *%s", i, typeExpr)
				callExpr[i] = fmt.Sprintf("*arg%d", i)
			} else {
				paramsExpr[i] = fmt.Sprintf("arg%d %s", i, typeExpr)
				callExpr[i] = fmt.Sprintf("arg%d", i)
			}
		}
		if sig.Variadic() && len(callExpr) > 0 {
			callExpr[len(callExpr)-1] += "..."
		}
		originalCall := fmt.Sprintf("%s(%s)", funcExpr, strings.Join(callExpr, ", "))
		if results.Len() == 0 {
			funcExpr = fmt.Sprintf("(func(%s) { %s })", strings.Join(paramsExpr, ", "), originalCall)
		} else if indirectResult {
			resultType := g.sourceTypeExpr(results.At(0).Type())
			funcExpr = fmt.Sprintf("(func(%s) *%s { value := %s; return &value })", strings.Join(paramsExpr, ", "), resultType, originalCall)
		} else {
			resultType := g.sourceTypeExpr(results.At(0).Type())
			funcExpr = fmt.Sprintf("(func(%s) %s { return %s })", strings.Join(paramsExpr, ", "), resultType, originalCall)
		}
	}
	// Materializing a later argument may spill an earlier one. Refresh every
	// descriptor only after all arguments have been prepared so flattenArgs
	// observes the final register/stack placement for the complete call.
	for _, arg := range resolved {
		if arg.isDesc && arg.goVar != "" {
			g.emit("ctx.SyncDesc(&%s)", arg.goVar)
		}
	}
	argList := strings.Join(argVars, ", ")
	if results.Len() == 0 {
		g.emit("ctx.EmitGoCallVoid(GoFuncAddr(%s), []JITValueDesc{%s})", funcExpr, argList)
		for i, isConstant := range constantArgs {
			if isConstant {
				g.emit("ctx.FreeDesc(&%s)", resolved[i].goVar)
			}
		}
		return true
	}
	if results.Len() > 1 {
		dv := g.allocTemp("callResults")

		g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(%s), []JITValueDesc{%s})", dv, funcExpr, argList)
		for i, isConstant := range constantArgs {
			if isConstant {
				g.emit("ctx.FreeDesc(&%s)", resolved[i].goVar)
			}
		}
		tuple := make([]genVal, results.Len())
		for i := 0; i < results.Len(); i++ {
			resultDesc := g.allocDesc()
			g.emit("%s := %s[%d]", resultDesc, dv, i)
			g.emit("_ = %s", resultDesc)
			marker := ""
			if _, ok := results.At(i).Type().Underlying().(*types.Slice); ok {
				marker = "_slice"
			}
			if basic, ok := results.At(i).Type().Underlying().(*types.Basic); ok && basic.Kind() == types.String {
				marker = "_gostring"
			}
			if _, ok := results.At(i).Type().Underlying().(*types.Array); ok {
				marker = "_goarrayvalue"
			}
			if _, ok := results.At(i).Type().Underlying().(*types.Signature); ok {
				marker = "_gofunc_variadic"
			}
			tuple[i] = genVal{goVar: resultDesc, isDesc: true, marker: marker}
		}
		g.vals[name] = genVal{tuple: tuple}
		return true
	}
	retType := results.At(0).Type()
	dv := g.allocDesc()
	if g.crossBlockValues[name] && retWords == 2 && isScmerType(retType) {
		helper := "JITEmitGoCallScmerToFrame"
		if g.storageMode {
			helper = "scm." + helper
		}
		g.emit("%s := %s(ctx, GoFuncAddr(%s), []JITValueDesc{%s})", dv, helper, funcExpr, argList)
	} else {
		g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(%s), []JITValueDesc{%s}, %d)", dv, funcExpr, argList, retWords)
	}
	g.emit("%s.NoHeapPointer = %t", dv, !resultHasPointers[0])
	if basic, ok := retType.Underlying().(*types.Basic); ok && basic.Kind() == types.Bool {
		// Go's internal ABI only defines the low byte of a bool result. Clear
		// unspecified upper bits before generated CFG conditions consume it as
		// a full register value.
		g.emit("ctx.EmitAndRegImm32(%s.Reg, 1)", dv)
		g.emit("%s.Type = tagBool", dv)
	}
	// Bind and protect GoCall result registers. The nil-ownership from
	// EmitGoCallScalar prevents spilling, but BindReg makes it trackable.
	// We protect until freeDeadOperands releases this value.
	if g.crossBlockValues[name] && retWords == 2 && isScmerType(retType) {
		// The result already owns a rooted RBP-relative home.
	} else if retWords == 1 {
		g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
	} else if retWords == 2 {
		g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
		g.emit("ctx.BindReg(%s.Reg2, &%s)", dv, dv)
	} else if retWords == 3 {
		g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
		g.emit("ctx.BindReg(%s.Reg2, &%s)", dv, dv)
		g.emit("ctx.BindReg(%s.Reg3, &%s)", dv, dv)
	}
	for i, isConstant := range constantArgs {
		if isConstant {
			g.emit("ctx.FreeDesc(&%s)", resolved[i].goVar)
		}
	}
	marker := ""
	if bt, ok := retType.Underlying().(*types.Basic); ok && bt.Kind() == types.String {
		marker = "_gostring"
	}
	if _, ok := retType.Underlying().(*types.Slice); ok {
		marker = "_slice"
	}
	if _, ok := retType.Underlying().(*types.Array); ok {
		marker = "_goarrayvalue"
	}
	if _, ok := retType.Underlying().(*types.Signature); ok {
		marker = "_gofunc_variadic"
	}
	g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker}
	if indirectResult {
		g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_aggregate_ptr", pinAcrossBlock: true}
	}
	return true
}

// emitNestedStorageGetter emits a direct native Go call for a nested storage
// method. The outer GetValue variant still comes from its complete SSA body,
// while the boundary keeps independently specialized child storages isolated
// from the parent's register allocator and code-size budget.
func (g *codeGen) emitNestedStorageGetter(name string, call *ssa.Call, callee *ssa.Function) bool {
	if !g.storageMode || callee == nil || len(call.Call.Args) == 0 {
		return false
	}
	switch callee.Name() {
	case "GetValue", "GetValueRange", "GetValueMulti":
	default:
		return false
	}

	receiver := g.resolveValue(call.Call.Args[0])
	receiverExpr := ""
	switch {
	case receiver.marker == "_storage_recv":
		receiverExpr = "s"
	case strings.HasPrefix(receiver.marker, "_fieldaddr:") || strings.HasPrefix(receiver.marker, "_fieldconst:"):
		receiverType := g.sourceTypeExpr(call.Call.Args[0].Type())
		receiverExpr = fmt.Sprintf("(%s)(unsafe.Pointer(uintptr(unsafe.Pointer(s)) + uintptr(%s)))", receiverType, receiver.offsetExpr)
	default:
		return false
	}

	receiverDesc := g.allocDesc()
	g.emit("ctx.TrackPointer(unsafe.Pointer(%s))", receiverExpr)
	g.emit("%s := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uintptr(unsafe.Pointer(%s)))), RelocatablePointer: true}", receiverDesc, receiverExpr)
	receiverName := call.Call.Args[0].Name()
	previous, existed := g.vals[receiverName]
	g.vals[receiverName] = genVal{goVar: receiverDesc, isDesc: true}
	ok := g.emitGenericStaticCall(name, callee, call.Call.Args)
	if existed {
		g.vals[receiverName] = previous
	} else {
		delete(g.vals, receiverName)
	}
	return ok
}

func (g *codeGen) recordSliceResult(name string, producer ssa.Value, desc string) {
	if phiTarget, shape, direct := g.directPhiTarget(producer); direct && shape == phiTargetTriple {
		phiDesc := g.allocDesc()
		g.emit("%s := JITValueDesc{Loc: LocStackTriple, Type: tagSlice, StackOff: %s}", phiDesc, phiTarget)
		g.emit("ctx.EmitCopyDescWords(&%s, &%s, 3)", phiDesc, desc)
		g.emit("ctx.FreeDesc(&%s)", desc)
		g.emit("%s = %s", desc, phiDesc)
	}
	g.vals[name] = genVal{goVar: desc, isDesc: true, marker: "_slice", pinAcrossBlock: true}
}

// stabilizeLiveSliceIndicesAcrossCallback gives loop indices reused by a
// post-callback slice access a fixed frame home. Their register descriptor is
// otherwise vulnerable to speculative CFG rendering of the callback while all
// ordinary caller values remain covered by the register-save protocol.
func (g *codeGen) stabilizeLiveSliceIndicesAcrossCallback() {
	byDescriptor := make(map[string]struct{})
	for _, block := range g.fn.Blocks {
		for _, instruction := range block.Instrs {
			indexAddress, ok := instruction.(*ssa.IndexAddr)
			if !ok {
				continue
			}
			name := indexAddress.Index.Name()
			if alias, exists := g.ssaAliases[name]; exists {
				name = alias
			}
			value, exists := g.vals[name]
			if !exists || !value.isDesc || value.goVar == "" || g.ssaValueUsesRemaining(name) <= 0 {
				continue
			}
			byDescriptor[value.goVar] = struct{}{}
		}
	}
	descriptors := make([]string, 0, len(byDescriptor))
	for descriptor := range byDescriptor {
		descriptors = append(descriptors, descriptor)
	}
	sort.Slice(descriptors, func(i, j int) bool {
		left, leftErr := parseDescNum(descriptors[i])
		right, rightErr := parseDescNum(descriptors[j])
		if leftErr == nil && rightErr == nil {
			return left < right
		}
		return descriptors[i] < descriptors[j]
	})
	for _, descriptor := range descriptors {
		g.emit("ctx.StabilizeDescAcrossNestedCall(&%s)", descriptor)
	}
}

// emitSerialCallableCall lowers a call through a callback prepared by
// PrepareSerialProc. SSA represents these calls
// either as an indirect function call or as a statically resolved
// (*SerialProc).Call method. Keeping both representations on this path lets a
// known lambda recursively invoke its JIT emitter at the actual callback site.
func (g *codeGen) emitSerialCallableCall(name string, producer ssa.Value, callable, callArgs genVal) {
	// Both paths support known runtime callbacks. Dynamic-arity frames need
	// materialized callables; the declaration admission rejects lambda
	// templates for variadic callback signatures before reaching this path.
	g.inlineCallbacks = true
	if callArgs.marker == "_slice" || callArgs.marker == "_variadic_args" {
		argsDesc := callArgs
		if callArgs.marker == "_variadic_args" {
			materialized := g.allocDesc()
			g.emit("%s := jitMaterializeVirtualGoSlice(ctx, %s)", materialized, variadicArgs(callArgs))
			argsDesc = genVal{goVar: materialized, isDesc: true, marker: "_slice"}
		}
		callbackCallable := g.allocDesc()
		g.emit("%s := jitCopyScmerToPair(ctx, %s)", callbackCallable, callable.goVar)
		dv := g.allocDesc()
		g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(jitInvokeCallbackSlice), []JITValueDesc{%s, %s}, 2)", dv, callbackCallable, argsDesc.goVar)
		g.vals[name] = genVal{goVar: dv, isDesc: true}
		return
	}
	if callArgs.stackBase == "" {
		panic("serial callback args are not a local Scmer array")
	}
	dv := g.allocDesc()
	argsVar := g.allocTemp("callbackArgs")
	g.emit("%s := make([]JITValueDesc, %d)", argsVar, callArgs.stackLen)
	for i := 0; i < callArgs.stackLen; i++ {
		g.emit("%s[%d] = JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: int32(%s)+%d}", argsVar, i, callArgs.stackBase, i*16)
	}
	g.emit("var %s JITValueDesc", dv)
	// Callbacks can be invoked for their effects while their return value is
	// unused. Keep write-only results valid in single-block Go emitters too.
	g.emit("_ = %s", dv)
	callbackTargetOff := ""
	phiTarget, phiShape, directPhiTarget := g.directPhiTarget(producer)
	directPhiTarget = directPhiTarget && phiShape == phiTargetPair
	if directPhiTarget {
		callbackTargetOff = phiTarget
	} else {
		callbackResultOff := g.allocTemp("callbackResultOff")
		g.emit("%s := ctx.AllocStack(16)", callbackResultOff)
		g.emit("ctx.PrepareScmerStackTarget(int32(%s))", callbackResultOff)
		callbackTargetOff = "int32(" + callbackResultOff + ")"
	}
	callbackTarget := fmt.Sprintf("JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: %s, ID: 0}", callbackTargetOff)
	g.emit("ctx.FreeDesc(&%s)", callArgs.goVar)
	g.stabilizeLiveSliceIndicesAcrossCallback()
	g.emit("if %s.Loc == LocLambdaTemplate && %s.Lambda != nil {", callable.goVar, callable.goVar)
	stableArgs := g.allocTemp("stableCallbackArgs")
	g.emit("\t%s := ctx.StabilizeCallbackArgs(%s)", stableArgs, argsVar)
	preservedVar := g.allocTemp("outerRegs")
	g.emit("\tctx.ReclaimUntrackedRegs()")
	g.emit("\t%s := ctx.PreserveOuterRegs()", preservedVar)
	g.emit("\t%s = JITEmitProcInlineWithOuter(ctx, %s.Lambda.Proc, %s.Lambda.Outer, %s, ctx.SliceBase, %s)", dv, callable.goVar, callable.goVar, stableArgs, callbackTarget)
	g.emit("\tctx.RestoreOuterRegs(%s)", preservedVar)
	g.emit("\tctx.ReclaimUntrackedRegs()")
	g.emit("} else {")
	knownResult := g.allocDesc()
	knownFlag := g.allocTemp("knownBuiltin")
	g.emit("\t%s, %s := jitEmitKnownDeclaration(ctx, %s, %s, %s)", knownResult, knownFlag, callable.goVar, argsVar, callbackTarget)
	g.emit("\tif %s {", knownFlag)
	g.emit("\t\t%s = %s", dv, knownResult)
	g.emit("\t} else {")
	g.emit("\t\tctx.Coverage.DynamicCalls++")
	callbackCallable := g.allocDesc()
	g.emit("\t\t%s := jitCopyScmerToPair(ctx, %s)", callbackCallable, callable.goVar)
	if callArgs.stackLen < 1 || callArgs.stackLen > 4 {
		panic(fmt.Sprintf("dynamic callback with unsupported arity: %d", callArgs.stackLen))
	}
	g.emit("\t\t%s = jitEmitDynamicCallableAt(ctx, %s, %s, int32(%s), %s)", dv, callbackCallable, argsVar, callArgs.stackBase, callbackTarget)
	g.emit("\t}")
	g.emit("}")
	g.vals[name] = genVal{goVar: dv, isDesc: true}
}

func isSerialProcCall(callee *ssa.Function) bool {
	if callee == nil || callee.Name() != "Call" || callee.Signature.Recv() == nil {
		return false
	}
	receiver := callee.Signature.Recv().Type().String()
	return strings.HasSuffix(receiver, ".SerialProc") || strings.HasSuffix(receiver, "*SerialProc")
}

// emitInterfaceInvoke lowers an SSA invoke through a small typed adapter. The
// interface dispatch remains a native Go call boundary, while all surrounding
// argument/result flow stays visible to the JIT register allocator.
func (g *codeGen) emitInterfaceInvoke(name string, call *ssa.Call) bool {
	if call == nil || !call.Call.IsInvoke() || call.Call.Method == nil {
		return false
	}
	sig, ok := call.Call.Method.Type().(*types.Signature)
	if !ok || sig.Variadic() || sig.Results().Len() > 1 || sig.Params().Len() != len(call.Call.Args) {
		return false
	}
	receiver := g.resolveValue(call.Call.Value)
	if receiver.goVar == "" || !receiver.isDesc {
		return false
	}
	receiverType := g.sourceTypeExpr(call.Call.Value.Type())
	params := []string{"receiver " + receiverType}
	callArgs := make([]string, len(call.Call.Args))
	descVars := []string{receiver.goVar}
	for i, arg := range call.Call.Args {
		words := goCallWordCount(arg.Type())
		if words < 1 || words > 3 {
			return false
		}
		resolved := g.resolveValue(arg)
		if resolved.goVar == "" || !resolved.isDesc {
			return false
		}
		paramName := fmt.Sprintf("arg%d", i)
		params = append(params, paramName+" "+g.sourceTypeExpr(arg.Type()))
		callArgs[i] = paramName
		descVars = append(descVars, resolved.goVar)
	}
	invoke := fmt.Sprintf("receiver.%s(%s)", call.Call.Method.Name(), strings.Join(callArgs, ", "))
	if sig.Results().Len() == 0 {
		adapter := fmt.Sprintf("func(%s) { %s }", strings.Join(params, ", "), invoke)
		g.emit("ctx.EmitGoCallVoid(GoFuncAddr(%s), []JITValueDesc{%s})", adapter, strings.Join(descVars, ", "))
		return true
	}
	resultType := sig.Results().At(0).Type()
	words := goCallWordCount(resultType)
	if words < 1 || words > 3 || name == "" {
		return false
	}
	resultTypeExpr := g.sourceTypeExpr(resultType)
	adapter := fmt.Sprintf("func(%s) %s { return %s }", strings.Join(params, ", "), resultTypeExpr, invoke)
	dv := g.allocDesc()
	g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(%s), []JITValueDesc{%s}, %d)", dv, adapter, strings.Join(descVars, ", "), words)
	marker := ""
	switch resultType.Underlying().(type) {
	case *types.Interface:
		marker = "_goiface"
	case *types.Slice:
		marker = "_slice"
	case *types.Map:
		marker = "_gomap"
	case *types.Signature:
		marker = "_gofunc_variadic"
	}
	g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: words > 1}
	return true
}

// bothImmCond returns the Go condition for "both x and y are LocImm".
// When x == y (self-comparison, e.g. NaN check), emits only one check to avoid vet warning.
func bothImmCond(x, y string) string {
	if x == y {
		return x + ".Loc == LocImm"
	}
	return x + ".Loc == LocImm && " + y + ".Loc == LocImm"
}

func fitsInt32(v int64) bool {
	return v >= -2147483648 && v <= 2147483647
}

func (g *codeGen) emitMulConstOnReg(regExpr string, k int64, indent string) {
	switch k {
	case 0:
		g.emit("%sctx.EmitMovRegImm64(%s, 0)", indent, regExpr)
	case 1:
		// no-op
	case 2:
		g.emit("%sctx.EmitAddInt64(%s, %s)", indent, regExpr, regExpr)
	default:
		if fitsInt32(k) {
			g.emit("%sctx.EmitImulRegImm32(%s, int32(%d))", indent, regExpr, k)
		} else {
			g.emit("%sctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%d))", indent, k)
			g.emit("%sctx.EmitImulInt64(%s, ctx.ScratchReg)", indent, regExpr)
		}
	}
}

// isFieldCachedDesc reports whether goVar is one of the cached field descriptors.
// Cached field values are semantically read-only sources and must not be
// destructively modified in-place by ALU emission.
func (g *codeGen) isFieldCachedDesc(goVar string) bool {
	for _, cached := range g.fieldCache {
		if cached.goVar == goVar && cached.isDesc {
			return true
		}
	}
	return false
}

// ensureBBLabel returns the label var name for a BB, reserving it if needed.
func (g *codeGen) ensureBBLabel(bbIdx int) string {
	bbID := g.scopedBBID(bbIdx)
	if lbl, ok := g.bbLabels[bbID]; ok {
		return lbl
	}
	lbl := g.allocLabel()
	g.bbLabels[bbID] = lbl
	g.emit("%s := ctx.ReserveLabel()", lbl)
	g.emit("_ = %s", lbl)
	return lbl
}

func (g *codeGen) ensureBBPosVar(bbIdx int) string {
	bbID := g.scopedBBID(bbIdx)
	if v, ok := g.bbPosVars[bbID]; ok {
		return v
	}
	v := fmt.Sprintf("bbpos_%d_%d", g.bbScope, bbIdx)
	g.bbPosVars[bbID] = v
	g.emit("%s := int32(-1)", v)
	g.emit("_ = %s", v)
	return v
}

// isGeneralBB reports BBs that should always get a label because they may be
// branch targets outside pure linear one-pass fallthrough.
func (g *codeGen) isGeneralBB(bbIdx int) bool {
	if bbIdx < 0 || bbIdx >= len(g.fn.Blocks) {
		return false
	}
	bb := g.fn.Blocks[bbIdx]
	if len(bb.Preds) > 1 {
		return true
	}
	for _, p := range bb.Preds {
		if p.Index >= bbIdx {
			return true
		}
	}
	return false
}

// enqueueBB adds a BB to the processing queue if not already done/queued.
func (g *codeGen) enqueueBB(bbIdx int) {
	bbID := g.scopedBBID(bbIdx)
	if g.bbDone[bbID] || g.bbQueued[bbID] {
		return
	}
	g.bbQueue = append(g.bbQueue, bbIdx)
	g.bbQueued[bbID] = true
}

// enqueueBBFront adds a BB to the front of the processing queue if not already done/queued.
func (g *codeGen) enqueueBBFront(bbIdx int) {
	bbID := g.scopedBBID(bbIdx)
	if g.bbDone[bbID] {
		return
	}
	if g.bbQueued[bbID] {
		// Keep fallthrough semantics: if we intentionally avoid emitting a jump,
		// the target block must be emitted next. Move existing queued target to front.
		for i, q := range g.bbQueue {
			if q == bbIdx {
				if i == 0 {
					return
				}
				copy(g.bbQueue[1:i+1], g.bbQueue[0:i])
				g.bbQueue[0] = bbIdx
				return
			}
		}
		// Safety: if queued map is stale, fall through and requeue at front.
	}
	g.bbQueue = append([]int{bbIdx}, g.bbQueue...)
	g.bbQueued[bbID] = true
}

func (g *codeGen) blockPhis(bbIdx int) []*ssa.Phi {
	if bbIdx < 0 || bbIdx >= len(g.fn.Blocks) {
		return nil
	}
	var out []*ssa.Phi
	for _, instr := range g.fn.Blocks[bbIdx].Instrs {
		phi, ok := instr.(*ssa.Phi)
		if !ok {
			break
		}
		if g.reachability != nil && g.reachability.replacement(phi) != phi {
			continue
		}
		out = append(out, phi)
	}
	return out
}

func (g *codeGen) phiSlotOffExpr(bbIdx int, phiIdx int) string {
	phis := g.blockPhis(bbIdx)
	if phiIdx >= 0 && phiIdx < len(phis) {
		if off, ok := g.phiRegs[phis[phiIdx].Name()]; ok {
			if g.forceLegacyCFG && g.phiFrameFixup != "" {
				return fmt.Sprintf("int32(%s)+int32(%s)", g.phiFrameFixup, off)
			}
			offset, err := strconv.Atoi(off)
			if err == nil {
				return fmt.Sprintf("int32(bbs[%d].PhiBase)+int32(%d)", bbIdx, offset-g.bbPhiBase[bbIdx])
			}
		}
	}
	return fmt.Sprintf("int32(bbs[%d].PhiBase)+int32(%d)", bbIdx, phiIdx*phiSlotBytes)
}

// directPhiNode returns the sole phi fed by a producer on its block's sole
// outgoing edge. A producer before a branch must not write early: another edge
// may retain the phi's previous value.
func (g *codeGen) directPhiNode(value ssa.Value) (*ssa.Phi, bool) {
	refs := value.Referrers()
	if refs == nil {
		return nil, false
	}
	var phi *ssa.Phi
	for _, ref := range *refs {
		candidate, ok := ref.(*ssa.Phi)
		if !ok {
			continue
		}
		if phi != nil && phi != candidate {
			return nil, false
		}
		phi = candidate
	}
	if phi == nil {
		return nil, false
	}
	producer, ok := value.(ssa.Instruction)
	if !ok {
		return nil, false
	}
	producerBlock := producer.Block()
	if producerBlock == nil || len(producerBlock.Succs) != 1 || producerBlock.Succs[0] != phi.Block() {
		return nil, false
	}
	directEdge := false
	for edgeIndex, edge := range phi.Edges {
		if edge != value {
			continue
		}
		if edgeIndex >= len(phi.Block().Preds) || phi.Block().Preds[edgeIndex] != producerBlock {
			return nil, false
		}
		directEdge = true
	}
	if !directEdge {
		return nil, false
	}
	return phi, true
}

// directPhiTarget returns the stack slot and shape for a direct phi producer.
func (g *codeGen) directPhiTarget(value ssa.Value) (string, JITTargetShape, bool) {
	phi, ok := g.directPhiNode(value)
	if !ok {
		return "", phiTargetScalar, false
	}
	shape := phiTargetScalar
	if isPhiTripleType(phi.Type()) {
		shape = phiTargetTriple
	} else if isPhiPairType(phi.Type()) {
		shape = phiTargetPair
	}
	for phiIdx, candidate := range g.blockPhis(phi.Block().Index) {
		if candidate == phi {
			if _, _, planned := g.phiRegisterHome(phi.Name()); planned {
				return "", phiTargetScalar, false
			}
			return g.phiSlotOffExpr(phi.Block().Index, phiIdx), shape, true
		}
	}
	return "", phiTargetScalar, false
}

type JITTargetShape uint8

const (
	phiTargetScalar JITTargetShape = iota
	phiTargetPair
	phiTargetTriple
)

type plannedRegisterTarget struct {
	reg       string
	available string
	aliases   map[string]bool
}

// plannedPhiTarget selects the destination home for a scalar producer on an
// unconditional phi edge. Reusing the old phi's register is legal only after
// its final use in the producer block; otherwise the allocator chooses another
// temporary and the edge emits a move.
func (g *codeGen) plannedPhiTarget(value *ssa.BinOp) plannedRegisterTarget {
	if value == nil || value.Block() == nil || len(value.Block().Succs) != 1 {
		return plannedRegisterTarget{}
	}
	refs := value.Referrers()
	if refs == nil {
		return plannedRegisterTarget{}
	}
	var target *ssa.Phi
	for _, ref := range *refs {
		phi, ok := ref.(*ssa.Phi)
		if !ok {
			continue
		}
		if target != nil && target != phi {
			return plannedRegisterTarget{}
		}
		target = phi
	}
	if target == nil || target.Block() != value.Block().Succs[0] || isPhiPairType(target.Type()) || isPhiTripleType(target.Type()) {
		return plannedRegisterTarget{}
	}
	reg, available, ok := g.phiRegisterHome(target.Name())
	if !ok {
		return plannedRegisterTarget{}
	}
	result := plannedRegisterTarget{reg: reg, available: available, aliases: map[string]bool{}}
	for _, operand := range []ssa.Value{value.X, value.Y} {
		if operand != target || registerPlanValueUsedAfter(value, operand) {
			continue
		}
		generated, exists := g.vals[operand.Name()]
		if exists && generated.isDesc {
			result.aliases[generated.goVar+".Reg"] = true
		}
	}
	return result
}

func registerPlanValueUsedAfter(producer ssa.Instruction, value ssa.Value) bool {
	seenProducer := false
	for _, instruction := range producer.Block().Instrs {
		if instruction == producer {
			seenProducer = true
			continue
		}
		if !seenProducer {
			continue
		}
		for _, operand := range instruction.Operands(nil) {
			if operand != nil && *operand == value {
				return true
			}
		}
	}
	return false
}

// ssaValueNeededAfterInstruction answers the path-sensitive part of argument
// preservation for an inlined helper. References in sibling branches are not
// live after the current call, while references in successors and loop
// backedges are. This operates on the existing SSA graph and creates no IR.
func ssaValueNeededAfterInstruction(instruction ssa.Instruction, value ssa.Value) bool {
	if instruction == nil || instruction.Block() == nil || value == nil || value.Referrers() == nil {
		return true
	}
	block := instruction.Block()
	position := -1
	for index, candidate := range block.Instrs {
		if candidate == instruction {
			position = index
			break
		}
	}
	if position < 0 {
		return true
	}

	reachable := map[*ssa.BasicBlock]bool{}
	queue := append([]*ssa.BasicBlock(nil), block.Succs...)
	for len(queue) > 0 {
		candidate := queue[0]
		queue = queue[1:]
		if candidate == nil || reachable[candidate] {
			continue
		}
		reachable[candidate] = true
		queue = append(queue, candidate.Succs...)
	}
	for _, reference := range *value.Referrers() {
		if reference == instruction || reference.Block() == nil {
			continue
		}
		if reference.Block() != block {
			if reachable[reference.Block()] {
				return true
			}
			continue
		}
		for index := position + 1; index < len(block.Instrs); index++ {
			if block.Instrs[index] == reference {
				return true
			}
		}
		// A reference earlier in the same block is live only when a successor
		// reaches the block again, i.e. on a loop backedge.
		if reachable[block] {
			return true
		}
	}
	return false
}

func (g *codeGen) phiValueAlreadyStored(value ssa.Value, targetBBIdx, phiIdx int) bool {
	phis := g.blockPhis(targetBBIdx)
	if phiIdx < 0 || phiIdx >= len(phis) {
		return false
	}
	target := phis[phiIdx]
	if value == target {
		return true
	}
	if !jitgenProducerSupportsPhiTarget(value) {
		return false
	}
	off, _, ok := g.directPhiTarget(value)
	return ok && off == g.phiSlotOffExpr(targetBBIdx, phiIdx)
}

func jitgenProducerSupportsPhiTarget(value ssa.Value) bool {
	switch v := value.(type) {
	case *ssa.MakeSlice:
		return true
	case *ssa.Call:
		if builtin, ok := v.Call.Value.(*ssa.Builtin); ok {
			return builtin.Name() == "append"
		}
		callee := v.Call.StaticCallee()
		if callee == nil {
			return true
		}
		switch callee.Name() {
		case "NewBool", "NewInt", "NewFloat", "NewNil":
			return true
		default:
			return false
		}
	case *ssa.BinOp:
		return true
	default:
		return false
	}
}

func (g *codeGen) emitDirectPhiStore(value ssa.Value) {
	if _, ok := value.(*ssa.BinOp); !ok {
		return
	}
	target, shape, ok := g.directPhiTarget(value)
	if !ok || shape != phiTargetScalar {
		return
	}
	gv, ok := g.vals[value.Name()]
	if !ok || !gv.isDesc || gv.goVar == "" {
		return
	}
	g.emit("ctx.EnsureDesc(&%s)", gv.goVar)
	g.emit("ctx.EmitStoreToStack(%s, %s)", gv.goVar, target)
}

func (g *codeGen) emitBBPhiLayout() {
	for bbIdx := range g.fn.Blocks {
		base, ok := g.bbPhiBase[bbIdx]
		if !ok {
			continue
		}
		if g.phiFrameFixup != "" {
			g.emit("bbs[%d].PhiBase = int32(%s) + int32(%d)", bbIdx, g.phiFrameFixup, base)
		} else {
			g.emit("bbs[%d].PhiBase = int32(%d)", bbIdx, base)
		}
	}
}

// phiEdgeIndexForSucc resolves the phi edge index in targetBB for the
// outgoing edge at succPos of the current block. This handles duplicated
// successor blocks (then/else targeting the same BB).
func (g *codeGen) phiEdgeIndexForSucc(targetBBIdx int, succPos int) (int, bool) {
	if g.curBlock < 0 || g.curBlock >= len(g.fn.Blocks) {
		return 0, false
	}
	cur := g.fn.Blocks[g.curBlock]
	if succPos < 0 || succPos >= len(cur.Succs) {
		return 0, false
	}
	if cur.Succs[succPos].Index != targetBBIdx {
		return 0, false
	}
	dupOrd := 0
	for i := 0; i <= succPos; i++ {
		if cur.Succs[i].Index == targetBBIdx {
			dupOrd++
		}
	}
	target := g.fn.Blocks[targetBBIdx]
	seen := 0
	for i, pred := range target.Preds {
		if pred.Index == g.curBlock {
			seen++
			if seen == dupOrd {
				return i, true
			}
		}
	}
	return 0, false
}

func isScmerType(t types.Type) bool {
	named, ok := t.(*types.Named)
	return ok && named.Obj() != nil && named.Obj().Name() == "Scmer"
}

func isByteType(t types.Type) bool {
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Uint8
}

func isByteSliceType(t types.Type) bool {
	slice, ok := t.Underlying().(*types.Slice)
	return ok && isByteType(slice.Elem())
}

func phiStartsWithBoundedEmptySlice(phi *ssa.Phi) bool {
	for _, edge := range phi.Edges {
		makeSlice, ok := edge.(*ssa.MakeSlice)
		if !ok || makeSlice.Cap == nil {
			continue
		}
		length, ok := makeSlice.Len.(*ssa.Const)
		if !ok || length.Value == nil || length.Value.Kind() != constant.Int {
			continue
		}
		lengthValue, exact := constant.Int64Val(length.Value)
		if exact && lengthValue == 0 && makeSlice.Cap != makeSlice.Len {
			return true
		}
	}
	return false
}

func jitTagForSSAType(t types.Type) string {
	if t == nil {
		return "JITTypeUnknown"
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return "tagBool"
		case u.Info()&types.IsInteger != 0:
			return "tagInt"
		case u.Info()&types.IsFloat != 0:
			return "tagFloat"
		case u.Kind() == types.String:
			return "tagString"
		}
	}
	return "JITTypeUnknown"
}

// phiEdgeSpecializationScore estimates how specific an incoming edge is for
// target BB phis. Higher scores are preferred for immediate fallthrough.
func (g *codeGen) phiEdgeSpecializationScore(targetBBIdx int, succPos int) int {
	targetBlock := g.fn.Blocks[targetBBIdx]
	edgeIdx, ok := g.phiEdgeIndexForSucc(targetBBIdx, succPos)
	if !ok {
		return 0
	}
	score := 0
	for _, phi := range g.blockPhis(targetBlock.Index) {
		if edgeIdx < 0 || edgeIdx >= len(phi.Edges) {
			continue
		}
		edge := phi.Edges[edgeIdx]
		if _, ok := edge.(*ssa.Const); ok {
			score += 4
		}
		if edge.Type() != nil {
			if isScmerType(edge.Type()) {
				score++
			} else {
				score += 2
			}
		}
	}
	return score
}

func (g *codeGen) preferredIfFallthrough(thenBB, elseBB int) int {
	thenScore := g.phiEdgeSpecializationScore(thenBB, 0)
	elseScore := g.phiEdgeSpecializationScore(elseBB, 1)
	if thenScore > elseScore {
		return thenBB
	}
	if elseScore > thenScore {
		return elseBB
	}
	return elseBB
}

func (g *codeGen) emitProtectDescVars(descVars []string) {
	for _, dv := range descVars {
		g.emit("ctx.SyncDesc(&%s)", dv)
		g.emit("if %s.Loc == LocReg || %s.Loc == LocFPReg {", dv, dv)
		g.emit("\tctx.ProtectReg(%s.Reg)", dv)
		g.emit("} else if %s.Loc == LocRegPair {", dv)
		g.emit("\tctx.ProtectReg(%s.Reg)", dv)
		g.emit("\tctx.ProtectReg(%s.Reg2)", dv)
		g.emit("}")
	}
}

func (g *codeGen) emitUnprotectDescVars(descVars []string) {
	for _, dv := range descVars {
		g.emit("if %s.Loc == LocReg || %s.Loc == LocFPReg {", dv, dv)
		g.emit("\tctx.UnprotectReg(%s.Reg)", dv)
		g.emit("} else if %s.Loc == LocRegPair {", dv)
		g.emit("\tctx.UnprotectReg(%s.Reg)", dv)
		g.emit("\tctx.UnprotectReg(%s.Reg2)", dv)
		g.emit("}")
	}
}

func (g *codeGen) externalDescVars(block *ssa.BasicBlock) []string {
	seen := make(map[string]struct{})
	vars := make([]string, 0)
	for _, instr := range block.Instrs {
		for _, operand := range instr.Operands(nil) {
			if operand == nil || *operand == nil {
				continue
			}
			value := *operand
			if definition, ok := value.(ssa.Instruction); ok && definition.Block() == block {
				continue
			}
			generated, ok := g.vals[value.Name()]
			if !ok || !generated.isDesc || generated.goVar == "" || !generated.pinAcrossBlock {
				continue
			}
			if _, exists := seen[generated.goVar]; exists {
				continue
			}
			seen[generated.goVar] = struct{}{}
			vars = append(vars, generated.goVar)
		}
	}
	sort.Strings(vars)
	return vars
}

func (g *codeGen) emitPinDescVars(descVars []string) string {
	for _, variable := range descVars {
		storageInput := false
		if g.storageMode {
			for _, input := range g.storageInputHomeNames() {
				storageInput = storageInput || input.name == variable
			}
		}
		if storageInput {
			// Storage CFG entries reconstruct this working descriptor from its
			// dedicated home. The optimistic home already reserves the incoming
			// ABI registers, while the conservative home is already rooted on the
			// stack. Stabilizing the short-lived working copy here would defeat the
			// register-resident path on every loop iteration.
			continue
		}
		g.emit("ctx.StabilizeDescForControlFlow(&%s)", variable)
	}
	return ""
}

func (g *codeGen) emitIfClosure(v *ssa.If) {
	thenBB := v.Block().Succs[0].Index
	elseBB := v.Block().Succs[1].Index
	if succPos, known := g.reachability.successor(v); known {
		targetBB := v.Block().Succs[succPos].Index
		g.emitEdgePhiMoves(targetBB, succPos)
		g.emit("return bbs[%d].Render()", targetBB)
		return
	}
	cond := g.vals[v.Cond.Name()]
	if !cond.isDesc {
		panic(fmt.Sprintf("If: %s unimplemented for %s.Loc (descriptor missing: isDesc=false, goVar=%s, marker=%q; expected LocImm|LocReg)",
			v, v.Cond.Name(), cond.goVar, cond.marker))
	}

	condVar := g.allocDesc()
	g.emit("%s := %s", condVar, cond.goVar)
	if cond.marker == "_flags" {
		g.emit("ctx.SyncDesc(&%s)", condVar)
	} else {
		g.emit("ctx.EnsureDesc(&%s)", condVar)
	}
	if cond.marker == "_flags" {
		g.emit("if %s.Loc != LocImm && %s.Loc != LocFlags {", condVar, condVar)
		g.emit("\tpanic(\"jit: fused If condition is neither LocImm nor LocFlags\")")
	} else {
		g.emit("if %s.Loc != LocImm && %s.Loc != LocReg {", condVar, condVar)
		g.emit("\tpanic(\"jit: If condition is neither LocImm nor LocReg\")")
	}
	g.emit("}")

	// Constant-pruned branch: recurse into exactly one successor. Every renderer
	// uses canonical phi homes; specialization of the input descriptors still
	// determines whether this branch can be pruned during emitter execution.
	g.emit("if %s.Loc == LocImm {", condVar)
	g.emit("\tif %s.Imm.Bool() {", condVar)
	g.emitEdgePhiMoves(thenBB, 0)
	g.emit("\t\treturn bbs[%d].Render()", thenBB)
	g.emit("\t}")
	g.emitEdgePhiMoves(elseBB, 1)
	g.emit("\treturn bbs[%d].Render()", elseBB)
	g.emit("}")

	// Dynamic branch: emit edge helpers with runtime condition and render both
	// successors in general mode.
	thenLbl := g.ensureBBLabel(thenBB)
	elseLbl := g.ensureBBLabel(elseBB)
	thenMoves := g.collectEdgePhiMoves(thenBB, 0)
	elseMoves := g.collectEdgePhiMoves(elseBB, 1)
	thenEdgeLbl := thenLbl
	elseEdgeLbl := elseLbl
	if len(thenMoves) != 0 {
		thenEdgeLbl = g.allocLabel()
		g.emit("%s := ctx.ReserveLabel()", thenEdgeLbl)
	}
	if len(elseMoves) != 0 {
		elseEdgeLbl = g.allocLabel()
		g.emit("%s := ctx.ReserveLabel()", elseEdgeLbl)
	}
	directFallthrough := len(thenMoves) == 0 && len(elseMoves) == 0
	preferred := g.preferredIfFallthrough(thenBB, elseBB)
	if directFallthrough && preferred == thenBB {
		if cond.marker == "_flags" {
			g.emit("ctx.EmitJump(InvertJITCondition(%s.Condition), %s)", condVar, elseLbl)
		} else {
			g.emit("ctx.EmitCmpRegImm32(%s.Reg, 0)", condVar)
			g.emit("ctx.EmitJump(CondEqual, %s)", elseLbl)
		}
		// A fallthrough is valid only while its block is still going to be
		// emitted immediately after this branch. Recursive CFG rendering may
		// already have placed it elsewhere; in that case close the edge with an
		// explicit jump instead of falling into whichever sibling is emitted next.
		g.emit("if bbs[%d].Rendered { ctx.EmitJmp(%s) }", thenBB, thenLbl)
	} else {
		if cond.marker == "_flags" {
			g.emit("ctx.EmitJump(%s.Condition, %s)", condVar, thenEdgeLbl)
		} else {
			g.emit("ctx.EmitCmpRegImm32(%s.Reg, 0)", condVar)
			g.emit("ctx.EmitJump(CondNotEqual, %s)", thenEdgeLbl)
		}
		if !directFallthrough {
			g.emit("ctx.EmitJmp(%s)", elseEdgeLbl)
		} else {
			g.emit("if bbs[%d].Rendered { ctx.EmitJmp(%s) }", elseBB, elseLbl)
		}
	}
	if cond.marker == "_flags" {
		g.emit("ctx.FreeDesc(&%s)", cond.goVar)
	}
	// Edge helpers are mutually exclusive machine-code paths. Emitting the
	// first helper may spill a live descriptor while preparing its phi moves;
	// that edge-local spill does not dominate the other helper. Restore the
	// compiler allocation and descriptor state before emitting either sibling,
	// otherwise the second helper can load from a stack slot initialized only
	// by the first one.
	if !directFallthrough {
		edgeSnaps := g.emitSaveClosureDescState(g.allClosureDescVars())
		edgeAllocSnap := g.allocTemp("alloc")
		g.emit("%s := ctx.SnapshotAllocState()", edgeAllocSnap)
		if len(thenMoves) != 0 {
			g.emit("ctx.MarkLabel(%s)", thenEdgeLbl)
			g.emitEdgePhiMoves(thenBB, 0)
			g.emit("ctx.EmitJmp(%s)", thenLbl)
			g.emit("ctx.RestoreAllocState(%s)", edgeAllocSnap)
			g.emitRestoreClosureDescState(edgeSnaps)
		}
		if len(elseMoves) != 0 {
			g.emit("ctx.MarkLabel(%s)", elseEdgeLbl)
			g.emitEdgePhiMoves(elseBB, 1)
			g.emit("ctx.EmitJmp(%s)", elseLbl)
			g.emit("ctx.RestoreAllocState(%s)", edgeAllocSnap)
			g.emitRestoreClosureDescState(edgeSnaps)
		}
	} else {
		// With no phi helpers there is no edge-local state to rewind. Preserve
		// the snapshot's materialization barrier without copying every shared
		// descriptor and immediately assigning the same values back twice.
		g.emit("ctx.FlushRegisterMoves()")
	}

	// Only a renderer which is actually entered can mutate the sibling state.
	// The edge helper section has already flushed pending register moves.
	firstBB, secondBB := elseBB, thenBB
	if preferred == thenBB {
		firstBB, secondBB = thenBB, elseBB
	}
	g.emit("if !bbs[%d].Rendered {", firstBB)
	snaps := g.emitSaveClosureDescState(g.allClosureDescVars())
	allocSnap := g.allocTemp("alloc")
	g.emit("%s := ctx.SnapshotAllocState()", allocSnap)
	g.emit("bbs[%d].Render()", firstBB)
	g.emit("ctx.RestoreAllocState(%s)", allocSnap)
	g.emitRestoreClosureDescState(snaps)
	g.emit("}")
	g.emit("if !bbs[%d].Rendered {", secondBB)
	g.emit("\treturn bbs[%d].Render()", secondBB)
	g.emit("}")
	g.emit("return result")
}

// comparisonFeedsImmediateIf reports whether a comparison's machine flags can
// be consumed directly by the block terminator. Keeping this proof in jitgen
// makes LocFlags deliberately short-lived: the runtime emitter never performs
// flags liveness analysis and remains a single pass.
func comparisonFeedsImmediateIf(v *ssa.BinOp) bool {
	if opToCC(v.Op) == "" {
		return false
	}
	return valueFeedsImmediateIf(v)
}

// An immediate scalar return (optionally wrapped in NewBool) can carry flags
// across an emitter boundary. Shared values and intervening instructions are
// deliberately excluded; runtime CFG merges still materialize their arms.
func valueFeedsImmediateReturn(v ssa.Value) bool {
	instr, ok := v.(ssa.Instruction)
	if !ok || v.Referrers() == nil || len(*v.Referrers()) != 1 {
		return false
	}
	next := (*v.Referrers())[0]
	if call, ok := next.(*ssa.Call); ok && call.Block() == instr.Block() {
		callee := call.Call.StaticCallee()
		if callee != nil && callee.Name() == "NewBool" && len(call.Call.Args) == 1 {
			items := instr.Block().Instrs
			for i := 0; i+1 < len(items); i++ {
				if items[i] == instr && items[i+1] == call {
					return valueFeedsImmediateReturn(call)
				}
			}
		}
		return false
	}
	ret, ok := next.(*ssa.Return)
	if !ok || ret.Block() != instr.Block() || len(ret.Results) != 1 || ret.Results[0] != v {
		return false
	}
	items := instr.Block().Instrs
	return len(items) >= 2 && items[len(items)-2] == instr && items[len(items)-1] == ret
}

// valueFeedsImmediateIf proves that a value is consumed only by the block's
// terminating branch. Intrinsics such as math.IsNaN can then return LocFlags
// just like a directly written comparison, without materializing a Go bool.
func valueFeedsImmediateIf(v ssa.Value) bool {
	instr, ok := v.(ssa.Instruction)
	if !ok {
		return false
	}
	refs := v.Referrers()
	if refs == nil || len(*refs) != 1 {
		return false
	}
	branch, ok := (*refs)[0].(*ssa.If)
	if !ok || branch.Cond != v || branch.Block() != instr.Block() {
		return false
	}
	instructions := instr.Block().Instrs
	return len(instructions) >= 2 && instructions[len(instructions)-2] == instr && instructions[len(instructions)-1] == branch
}

func (g *codeGen) emitJumpClosure(v *ssa.Jump) {
	targetBB := v.Block().Succs[0].Index
	g.emitEdgePhiMoves(targetBB, 0)
	g.emit("return bbs[%d].Render()", targetBB)
}

// emitEdgePhiMoves emits machine-code-level MOVs for phi edges to targetBB from
// the successor edge succPos of the current block.
func (g *codeGen) emitEdgePhiMoves(targetBBIdx int, succPos int) {
	moves := g.collectEdgePhiMoves(targetBBIdx, succPos)
	if len(moves) == 0 {
		return
	}
	if g.phiMovesRequireSingleChunk(moves) {
		deps := g.phiMoveDepsForRange(moves, 0, len(moves))
		g.emitProtectDescVars(deps)
		for i := 0; i < len(moves); i++ {
			m := moves[i]
			g.emitPhiMov(m.phiName, m.phiOff, m.edge, m.phiType)
		}
		g.emitUnprotectDescVars(deps)
		return
	}
	for start := 0; start < len(moves); start += phiStoreChunkSize {
		end := start + phiStoreChunkSize
		if end > len(moves) {
			end = len(moves)
		}
		deps := g.phiMoveDepsForRange(moves, start, end)
		g.emitProtectDescVars(deps)
		for i := start; i < end; i++ {
			m := moves[i]
			g.emitPhiMov(m.phiName, m.phiOff, m.edge, m.phiType)
		}
		g.emitUnprotectDescVars(deps)
	}
}

type phiEdgeMove struct {
	phiName string
	phiOff  string
	edge    ssa.Value
	phiType types.Type
}

func (g *codeGen) collectEdgePhiMoves(targetBBIdx int, succPos int) []phiEdgeMove {
	targetBlock := g.fn.Blocks[targetBBIdx]
	edgeIdx, ok := g.phiEdgeIndexForSucc(targetBBIdx, succPos)
	if !ok {
		return nil
	}
	out := make([]phiEdgeMove, 0, len(targetBlock.Instrs))
	phiIdx := 0
	for _, phi := range g.blockPhis(targetBlock.Index) {
		if edgeIdx < 0 || edgeIdx >= len(phi.Edges) {
			panic(fmt.Sprintf("phi edge index out of range for %s: edge=%d len=%d", phi.Name(), edgeIdx, len(phi.Edges)))
		}
		edge := phi.Edges[edgeIdx]
		if g.phiValueAlreadyStored(edge, targetBBIdx, phiIdx) {
			phiIdx++
			continue
		}
		out = append(out, phiEdgeMove{
			phiName: phi.Name(),
			phiOff:  g.phiSlotOffExpr(targetBBIdx, phiIdx),
			edge:    edge,
			phiType: phi.Type(),
		})
		phiIdx++
	}
	return out
}

func (g *codeGen) phiMoveDepsForRange(moves []phiEdgeMove, start, end int) []string {
	var out []string
	for i := start; i < end; i++ {
		edge := moves[i].edge
		if edge == nil {
			continue
		}
		if _, isConst := edge.(*ssa.Const); isConst {
			continue
		}
		name := edge.Name()
		if alias, ok := g.ssaAliases[name]; ok {
			name = alias
		}
		gv, ok := g.vals[name]
		if !ok || !gv.isDesc || gv.goVar == "" {
			continue
		}
		out = append(out, gv.goVar)
	}
	return g.normalizeDescVarList(out)
}

// phiMovesRequireSingleChunk returns true if phi edge stores for this successor
// depend on phi values that are themselves stored in one of the destination
// slots on the same edge. In that case, chunking can clobber stack-backed
// sources before they are materialized.
func (g *codeGen) phiMovesRequireSingleChunk(moves []phiEdgeMove) bool {
	if len(moves) < 2 {
		return false
	}
	writes := make(map[string]struct{}, len(moves))
	for _, m := range moves {
		writes[m.phiOff] = struct{}{}
	}
	for _, m := range moves {
		edge := m.edge
		if edge == nil {
			continue
		}
		if _, isConst := edge.(*ssa.Const); isConst {
			continue
		}
		name := edge.Name()
		if alias, ok := g.ssaAliases[name]; ok {
			name = alias
		}
		// If a source is a phi value whose slot is also written on this edge,
		// emit all moves in one protected block to preserve simultaneous semantics.
		if srcOff, ok := g.phiRegs[name]; ok {
			if _, exists := writes[srcOff]; exists {
				return true
			}
		}
	}
	return false
}

func (g *codeGen) emitScalarPhiMove(phiName, phiOff, source string) {
	if home, available, planned := g.phiRegisterHome(phiName); planned {
		g.emit("if %s {", available)
		g.emit("\tctx.EmitMovToReg(%s, %s)", home, source)
		g.emit("} else {")
		g.emit("\tctx.EmitStoreToStack(%s, %s)", source, phiOff)
		g.emit("}")
		return
	}
	g.emit("ctx.EmitStoreToStack(%s, %s)", source, phiOff)
}

// emitPhiMov emits a machine-code move from an SSA edge value to its planned
// register home or canonical stack slot.
func (g *codeGen) emitPhiMov(phiName, phiOff string, v ssa.Value, phiType types.Type) {
	phiTriple := isPhiTripleType(phiType)
	phiPair := isPhiPairType(phiType)
	phiOffHi := "(" + phiOff + ")+8"
	if c, ok := v.(*ssa.Const); ok {
		if c.Value == nil {
			if phiPair {
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewInt(0)}, %s)", phiOff)
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(0)}, %s)", phiOffHi)
			} else {
				g.emitScalarPhiMove(phiName, phiOff, "JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewInt(0)}")
			}
		} else if c.Value.Kind() == constant.String {
			sval := constant.StringVal(c.Value)
			if phiPair {
				g.emit("ctx.EmitStoreScmerToStack(JITValueDesc{Loc: LocImm, Type: tagString, Imm: NewString(%q)}, %s)", sval, phiOff)
			} else {
				g.emitScalarPhiMove(phiName, phiOff, fmt.Sprintf("JITValueDesc{Loc: LocImm, Type: tagString, Imm: NewString(%q)}", sval))
			}
		} else if c.Value.Kind() == constant.Bool {
			bval := constant.BoolVal(c.Value)
			value := 0
			if bval {
				value = 1
			}
			if phiPair {
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewInt(%d)}, %s)", value, phiOff)
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(0)}, %s)", phiOffHi)
			} else {
				g.emitScalarPhiMove(phiName, phiOff, fmt.Sprintf("JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewInt(%d)}", value))
			}
		} else if c.Value.Kind() == constant.Int {
			ival := constWordValue(c.Value)
			if signed, bits, ok := intTypeInfo(phiType); ok {
				ival = normalizeIntConstForType(ival, signed, bits)
			}
			if phiPair {
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%d)}, %s)", ival, phiOff)
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(0)}, %s)", phiOffHi)
			} else {
				g.emitScalarPhiMove(phiName, phiOff, fmt.Sprintf("JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%d)}", ival))
			}
		} else if c.Value.Kind() == constant.Float {
			fval, _ := constant.Float64Val(c.Value)
			if phiPair {
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(%v)}, %s)", fval, phiOff)
				g.emit("ctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(0)}, %s)", phiOffHi)
			} else {
				g.emitScalarPhiMove(phiName, phiOff, fmt.Sprintf("JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(%v)}", fval))
			}
		} else {
			panic(fmt.Sprintf("unsupported phi constant: %s", c))
		}
	} else {
		src := g.vals[v.Name()]
		if src.marker == "_variadic_args" {
			if !phiTriple {
				panic(fmt.Sprintf("variadic args require a slice phi: %s", v))
			}
			materialized := g.allocDesc()
			g.emit("%s := jitMaterializeVirtualGoSlice(ctx, %s)", materialized, variadicArgs(src))
			g.emit("ctx.EmitStoreRegMem(%s.Reg, ctx.StackReg, %s)", materialized, phiOff)
			g.emit("ctx.EmitStoreRegMem(%s.Reg2, ctx.StackReg, %s+8)", materialized, phiOff)
			g.emit("ctx.EmitStoreRegMem(%s.Reg3, ctx.StackReg, %s+16)", materialized, phiOff)
			g.emit("ctx.FreeDesc(&%s)", materialized)
			return
		}
		if src.isDesc {
			edgeSrc := g.allocDesc()
			g.emit("%s := %s", edgeSrc, src.goVar)
			g.emit("if %s.Loc == LocNone { panic(\"jit: phi source has no location\") }", edgeSrc)
			if phiTriple {
				g.emit("ctx.SyncDesc(&%s)", edgeSrc)
				g.emit("if %s.Loc == LocStackTriple {", edgeSrc)
				g.emit("\tctx.EmitCopyStackWords(%s, %s, 3)", edgeSrc, phiOff)
				g.emit("} else {")
				g.emit("\tif %s.Loc != LocRegTriple { panic(\"jit: slice phi source is not a triple\") }", edgeSrc)
				g.emit("\tctx.EmitStoreRegMem(%s.Reg, ctx.StackReg, %s)", edgeSrc, phiOff)
				g.emit("\tctx.EmitStoreRegMem(%s.Reg2, ctx.StackReg, %s+8)", edgeSrc, phiOff)
				g.emit("\tctx.EmitStoreRegMem(%s.Reg3, ctx.StackReg, %s+16)", edgeSrc, phiOff)
				g.emit("}")
				return
			}
			if phiPair {
				g.emit("ctx.SyncDesc(&%s)", edgeSrc)
				g.emit("if %s.Loc == LocStackPair {", edgeSrc)
				g.emit("\tctx.EmitCopyStackWords(%s, %s, 2)", edgeSrc, phiOff)
				g.emit("} else if %s.Loc == LocInputPair {", edgeSrc)
				g.emit("\tctx.EnsureDesc(&%s)", edgeSrc)
				g.emit("\tctx.EmitStoreScmerToStack(%s, %s)", edgeSrc, phiOff)
				g.emit("} else if %s.Loc == LocRegPair || %s.Loc == LocImm {", edgeSrc, edgeSrc)
				g.emit("\tctx.EmitStoreScmerToStack(%s, %s)", edgeSrc, phiOff)
				g.emit("} else {")
				g.emit("\tctx.EnsureDesc(&%s)", edgeSrc)
				g.emit("\tctx.EmitStoreToStack(%s, %s)", edgeSrc, phiOff)
				g.emit("\tctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(0)}, %s)", phiOffHi)
				g.emit("}")
				return
			}
			g.emit("ctx.EnsureDesc(&%s)", edgeSrc)
			if signed, bits, ok := intTypeInfo(phiType); ok && bits > 0 && bits < 64 &&
				(src.canonicalIntBits != bits || src.canonicalIntSigned != signed) {
				// The producer may already have applied the exact Go-width wrap.
				// Repeating it on the back edge adds two shifts to every loop
				// iteration and carries no additional semantic information.
				tmp := g.allocDesc()
				g.emit("%s := %s", tmp, edgeSrc)
				if signed {
					g.emitNormalizeSignedNarrow(tmp, bits)
				} else {
					g.emitNormalizeUnsignedNarrow(tmp, bits)
				}
				g.emitScalarPhiMove(phiName, phiOff, tmp)
			} else {
				g.emitScalarPhiMove(phiName, phiOff, edgeSrc)
			}
			// Note: we do NOT call useOperand here. Phi edge references keep the
			// value alive (inflated refcount) but are not consumed. This prevents
			// over-decrement when the same value appears on mutually exclusive
			// conditional paths (each path's emitPhiMov runs at codegen time).
		} else {
			panic(fmt.Sprintf("phi edge references unknown value in BB%d: %s", g.curBlock, v))
		}
	}
}

// emitEdgePhiMovesIndent is like emitEdgePhiMoves but with a given indent prefix.
func (g *codeGen) emitEdgePhiMovesIndent(targetBBIdx int, succPos int, indent string) {
	targetBlock := g.fn.Blocks[targetBBIdx]
	edgeIdx, ok := g.phiEdgeIndexForSucc(targetBBIdx, succPos)
	if !ok {
		return
	}
	phiIdx := 0
	for _, instr := range targetBlock.Instrs {
		phi, ok := instr.(*ssa.Phi)
		if !ok {
			break
		}
		_ = indent
		if edgeIdx < 0 || edgeIdx >= len(phi.Edges) {
			panic(fmt.Sprintf("phi edge index out of range for %s: edge=%d len=%d", phi.Name(), edgeIdx, len(phi.Edges)))
		}
		edge := phi.Edges[edgeIdx]
		g.emitPhiMov(phi.Name(), g.phiSlotOffExpr(targetBBIdx, phiIdx), edge, phi.Type())
		phiIdx++
	}
}

// emitPhiMovIndent emits a phi stack store with a given indent prefix.
func (g *codeGen) emitPhiMovIndent(phiOff string, v ssa.Value, indent string) {
	if c, ok := v.(*ssa.Const); ok {
		if c.Value == nil {
			fmt.Fprintf(&g.w, "\t\t\t%sctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(0)}, %s)\n", indent, phiOff)
		} else if c.Value.Kind() == constant.String {
			sval := constant.StringVal(c.Value)
			fmt.Fprintf(&g.w, "\t\t\t%sctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Type: tagString, Imm: NewString(%q)}, %s)\n", indent, sval, phiOff)
		} else if c.Value.Kind() == constant.Bool {
			bval := constant.BoolVal(c.Value)
			var ival int
			if bval {
				ival = 1
			}
			fmt.Fprintf(&g.w, "\t\t\t%sctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(%d)}, %s)\n", indent, ival, phiOff)
		} else if c.Value.Kind() == constant.Int {
			ival := constWordValue(c.Value)
			fmt.Fprintf(&g.w, "\t\t\t%sctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewInt(%d)}, %s)\n", indent, ival, phiOff)
		} else if c.Value.Kind() == constant.Float {
			fval, _ := constant.Float64Val(c.Value)
			fmt.Fprintf(&g.w, "\t\t\t%sctx.EmitStoreToStack(JITValueDesc{Loc: LocImm, Imm: NewFloat(%v)}, %s)\n", indent, fval, phiOff)
		} else {
			panic(fmt.Sprintf("unsupported phi constant: %s", c))
		}
	} else {
		src := g.vals[v.Name()]
		if src.isDesc {
			fmt.Fprintf(&g.w, "\t\t\t%sctx.EmitStoreToStack(%s, %s)\n", indent, src.goVar, phiOff)
			// Note: no useOperand — same reasoning as emitPhiMov.
		} else {
			panic(fmt.Sprintf("phi edge references unknown value: %s", v))
		}
	}
}

// allocPhiRegs pre-scans the function for phis, counts all phi nodes across BBs,
// and assigns fixed 16-byte stack slots.
// Phi values live on the stack at [RSP + offset] to avoid register pressure.
// A temp register is allocated on each read and freed after use.
//
// Offsets are local to this function's phi frame. Every inlined helper reserves
// its own frame through AllocStack, so carrying the caller's absolute offset into
// the callee would add the frame base twice.
func (g *codeGen) allocPhiRegs() {
	offset := 0
	for _, block := range g.fn.Blocks {
		if !g.reachability.blocks[block] {
			continue
		}
		phis := g.blockPhis(block.Index)
		if len(phis) == 0 {
			continue
		}
		g.bbPhiBase[block.Index] = offset
		for _, phi := range phis {
			phiName := phi.Name()
			triple := isPhiTripleType(phi.Type())
			pair := isPhiPairType(phi.Type())
			g.phiRegs[phiName] = fmt.Sprintf("%d", offset)
			g.phiPair[phiName] = pair
			g.phiTriple[phiName] = triple
			g.phiTypeTag[phiName] = jitTagForSSAType(phi.Type())
			if triple {
				offset += 24
			} else {
				offset += phiSlotBytes
			}
		}
	}
	g.phiStackSize = offset

	// Allocate phi space from the unified frame. Generated CFGs may reserve
	// additional callback and spill homes after these slots, so the bump
	// allocator cannot release only this prefix at the emitter epilogue.
	// No SUB RSP here — the outer compiler owns the frame.
	if g.phiStackSize > 0 {
		phiBaseVar := g.allocTemp("phiBase")
		if g.bbClosureMode {
			if g.closureRegDecl == nil {
				g.closureRegDecl = map[string]bool{}
			}
			if !g.closureRegDecl[phiBaseVar] {
				g.closureRegDecl[phiBaseVar] = true
				fmt.Fprintf(&g.wDecl, "\t\t\tvar %s int32\n", phiBaseVar)
				fmt.Fprintf(&g.wDecl, "\t\t\t_ = %s\n", phiBaseVar)
			}
			g.emit("%s = ctx.AllocStack(int32(%d))", phiBaseVar, g.phiStackSize)
		} else {
			g.emit("%s := ctx.AllocStack(int32(%d))", phiBaseVar, g.phiStackSize)
		}
		g.phiFrameFixup = phiBaseVar
	}
}

func (g *codeGen) emitRegisterHomes() {
	if g.registerPlan.colorCount == 0 {
		return
	}
	homes := g.allocTemp("registerHomes")
	planItems := make([]string, 0, len(g.registerPlan.slots))
	for _, slot := range g.registerPlan.slots {
		weight := slot.weight
		if weight > 65535 {
			weight = 65535
		}
		if slot.class == "JITRegisterClassFP" {
			planItems = append(planItems, fmt.Sprintf("{Color: %d, Width: %d, Class: JITRegisterClassFP, Cost: %d}", slot.color, slot.width, weight))
		} else {
			planItems = append(planItems, fmt.Sprintf("{Color: %d, Width: %d, Cost: %d}", slot.color, slot.width, weight))
		}
	}
	g.emit("%s := ctx.AllocRegisterHomes(JITRegisterPlan{Slots: [16]JITRegisterSlot{%s}, Count: %d})", homes, strings.Join(planItems, ", "), len(planItems))
	g.emit("defer ctx.ReleaseRegisterHomes(%s)", homes)

	names := make([]string, 0, len(g.registerPlan.colorByValue))
	for name := range g.registerPlan.colorByValue {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		left, _ := strconv.Atoi(g.phiRegs[names[i]])
		right, _ := strconv.Atoi(g.phiRegs[names[j]])
		return left < right
	})
	for _, name := range names {
		color := g.registerPlan.colorByValue[name]
		width := g.registerPlan.widthByValue[name]
		if width == 0 {
			width = 1
		}
		reg := g.allocReg()
		available := g.allocTemp("phiHomeOK")
		g.emit("var %s %s", reg, g.regTypeName())
		mask := (1 << width) - 1
		g.emit("%s := %s.Available&(uint16(%d)<<%d) == uint16(%d)<<%d", available, homes, mask, color, mask, color)
		g.emit("if %s { %s = %s.Registers[%d] }", available, reg, homes, color)
		g.phiHomeRegs[name] = reg
		g.phiHomeOK[name] = available
	}
}

func (g *codeGen) regTypeName() string {
	if g.storageMode {
		return "scm.Reg"
	}
	return "Reg"
}

func (g *codeGen) phiRegisterHome(name string) (reg, available string, ok bool) {
	if g.registerPlan.widthByValue[name] != 1 {
		return "", "", false
	}
	reg, ok = g.phiHomeRegs[name]
	if !ok {
		return "", "", false
	}
	return reg, g.phiHomeOK[name], true
}

// initAllPhiDescs materializes descriptors for all phi values so resolveValue
// works independently from BB declaration order while emitting recursive
// renderers.
func (g *codeGen) initAllPhiDescs() {
	for _, bb := range g.fn.Blocks {
		for _, instr := range bb.Instrs {
			phi, ok := instr.(*ssa.Phi)
			if !ok {
				break
			}
			name := phi.Name()
			phiOff, ok := g.phiRegs[name]
			if !ok {
				continue
			}
			phiTag := g.phiTypeTag[name]
			if phiTag == "" {
				phiTag = "JITTypeUnknown"
			}
			dv := g.allocDesc()
			phiBaseExpr := ""
			if g.phiFrameFixup != "" {
				phiBaseExpr = "int32(" + g.phiFrameFixup + ")+"
			}
			if g.phiTriple[name] {
				g.emit("%s := JITValueDesc{Loc: LocStackTriple, Type: %s, StackOff: %sint32(%s)}", dv, phiTag, phiBaseExpr, phiOff)
				g.emit("ctx.PreparePointerStackTarget(%sint32(%s), 3)", phiBaseExpr, phiOff)
			} else if g.phiPair[name] {
				g.emit("%s := JITValueDesc{Loc: LocStackPair, Type: %s, StackOff: %sint32(%s)}", dv, phiTag, phiBaseExpr, phiOff)
				g.emit("ctx.PrepareScmerStackTarget(%sint32(%s))", phiBaseExpr, phiOff)
			} else {
				registerClass := g.registerPlan.classByValue[name]
				if home, available, planned := g.phiRegisterHome(name); planned {
					g.emit("var %s JITValueDesc", dv)
					g.emit("if %s {", available)
					if registerClass == "JITRegisterClassFP" {
						g.emit("\t%s = JITValueDesc{Loc: LocFPReg, Type: %s, RegClass: JITRegisterClassFP, Reg: %s, ID: 0}", dv, phiTag, home)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: %s, Reg: %s, ID: 0}", dv, phiTag, home)
					}
					g.emit("} else {")
					if registerClass == "JITRegisterClassFP" {
						g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: %s, RegClass: JITRegisterClassFP, StackOff: %sint32(%s)}", dv, phiTag, phiBaseExpr, phiOff)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: %s, StackOff: %sint32(%s)}", dv, phiTag, phiBaseExpr, phiOff)
					}
					g.emit("}")
				} else {
					if registerClass == "JITRegisterClassFP" {
						g.emit("%s := JITValueDesc{Loc: LocStack, Type: %s, RegClass: JITRegisterClassFP, StackOff: %sint32(%s)}", dv, phiTag, phiBaseExpr, phiOff)
					} else {
						g.emit("%s := JITValueDesc{Loc: LocStack, Type: %s, StackOff: %sint32(%s)}", dv, phiTag, phiBaseExpr, phiOff)
					}
				}
			}
			g.emit("_ = %s", dv)
			generated := genVal{goVar: dv, isDesc: true}
			if g.phiTriple[name] {
				generated.marker = "_slice"
				generated.pinAcrossBlock = true
			} else if _, ok := phi.Type().Underlying().(*types.Signature); ok {
				generated.marker = "_gofunc"
				generated.pinAcrossBlock = true
			}
			g.vals[name] = generated
		}
	}
}

// inlineCall inlines a callee's SSA into the current code generation.
// The callee's params are mapped to the caller's args, and the callee's
// return value is captured. Returns the genVal representing the result.
func (g *codeGen) inlineCall(callee *ssa.Function, callArgs []ssa.Value, proof *ssaReachability) genVal {
	return g.inlineCallCaptured(callee, callArgs, nil, proof)
}

// stabilizeLiveAcrossInlineCFG gives caller values one home shared by every
// callee branch. A spill emitted in only one arm cannot define the caller's
// location after the join, including for live values not passed as arguments.
func (g *codeGen) stabilizeLiveAcrossInlineCFG(arguments []ssa.Value) {
	argumentNames := map[string]bool{}
	for _, argument := range arguments {
		argumentNames[argument.Name()] = true
	}
	seen := map[string]bool{}
	var descriptors []string
	consider := func(value ssa.Value) {
		if argumentNames[value.Name()] {
			return
		}
		// Phi locations are owned by the caller register plan and its edge moves.
		if _, phi := value.(*ssa.Phi); phi {
			return
		}
		if !ssaValueNeededAfterInstruction(g.currentInstr, value) {
			return
		}
		name := value.Name()
		if alias, ok := g.ssaAliases[name]; ok {
			name = alias
		}
		generated, ok := g.vals[name]
		if !ok || !generated.isDesc || generated.goVar == "" || generated.goVar == "thisptr" || generated.marker == "_storage_recv" || seen[generated.goVar] {
			return
		}
		for _, input := range g.storageInputHomeNames() {
			if input.name == generated.goVar {
				return
			}
		}
		seen[generated.goVar] = true
		descriptors = append(descriptors, generated.goVar)
	}
	for _, parameter := range g.fn.Params {
		consider(parameter)
	}
	for _, capture := range g.fn.FreeVars {
		consider(capture)
	}
	for _, block := range g.fn.Blocks {
		for _, instruction := range block.Instrs {
			if value, ok := instruction.(ssa.Value); ok {
				consider(value)
			}
		}
	}
	sortDescNames(descriptors)
	for _, descriptor := range descriptors {
		g.emit("%s = ctx.StabilizeForNested(%s)", descriptor, descriptor)
	}
}

func (g *codeGen) inlineCallCaptured(callee *ssa.Function, callArgs []ssa.Value, captures []closureBinding, proof *ssaReachability) genVal {
	callerInstruction := g.currentInstr
	if len(callee.Blocks) > 1 {
		g.stabilizeLiveAcrossInlineCFG(callArgs)
	}
	// Resolve caller's arguments BEFORE switching state
	resolvedArgs := make([]genVal, len(callArgs))
	for i, arg := range callArgs {
		resolvedArgs[i] = g.resolveValue(arg)
	}

	// Save caller state
	savedInlineHomes := g.inlineHomes
	g.inlineHomes = nil
	savedFn := g.fn
	savedReachability := g.reachability
	savedBBQueue := g.bbQueue
	savedBBDone := g.bbDone
	savedBBQueued := g.bbQueued
	savedBBLabels := g.bbLabels
	savedBBPosVars := g.bbPosVars
	savedBBScope := g.bbScope
	savedCurBlock := g.curBlock
	savedPhiRegs := g.phiRegs
	savedPhiPair := g.phiPair
	savedPhiTriple := g.phiTriple
	savedPhiTypeTag := g.phiTypeTag
	savedBBPhiBase := g.bbPhiBase
	savedPhiStackSize := g.phiStackSize
	savedPhiFrameFixup := g.phiFrameFixup
	savedRegisterPlan := g.registerPlan
	savedPhiHomeRegs := g.phiHomeRegs
	savedPhiHomeOK := g.phiHomeOK
	savedVals := g.vals
	savedMultiBlock := g.multiBlock
	savedEndLabel := g.endLabel
	savedInlineReturnReg := g.inlineReturnRegVar
	savedInlineReturnReg2 := g.inlineReturnReg2Var
	savedInlineReturnsScm := g.inlineReturnsScm
	savedInlineReturnTuple := g.inlineReturnTuple
	savedInlineEndLabel := g.inlineEndLabel
	savedReturnPhiReg := g.returnPhiReg
	savedReturnPhiReg2 := g.returnPhiReg2
	savedRefCounts := g.refCounts
	savedCrossBlockValues := g.crossBlockValues
	savedAliases := g.ssaAliases
	savedFieldCache := g.fieldCache
	savedPhiProtected := g.phiProtectedRegVars
	savedTypeName := g.typeName
	savedForceLegacyCFG := g.forceLegacyCFG

	// Set up callee state
	g.fn = callee
	bindings := make(map[ssa.Value]*ssa.Const)
	for i, argument := range resolvedArgs {
		if argument.constant != nil {
			bindings[callee.Params[i]] = argument.constant
		}
	}
	for i, capture := range captures {
		if capture.value.constant != nil {
			bindings[callee.FreeVars[i]] = capture.value.constant
		}
	}
	g.reachability = proof
	if g.reachability == nil {
		g.reachability = analyzeSSAReachability(callee, bindings)
	}
	if recv := callee.Signature.Recv(); recv != nil {
		switch rt := recv.Type().(type) {
		case *types.Pointer:
			if n, ok := rt.Elem().(*types.Named); ok && n.Obj() != nil {
				g.typeName = n.Obj().Name()
			}
		case *types.Named:
			if rt.Obj() != nil {
				g.typeName = rt.Obj().Name()
			}
		}
	}
	g.bbQueue = nil
	g.bbDone = map[uint64]bool{}
	g.bbQueued = map[uint64]bool{}
	g.bbLabels = map[uint64]string{}
	g.bbPosVars = map[uint64]string{}
	// Allocate a globally unique namespace for each inline call.
	g.nextBBScope++
	g.bbScope = g.nextBBScope
	g.phiRegs = map[string]string{}
	g.phiPair = map[string]bool{}
	g.phiTriple = map[string]bool{}
	g.phiTypeTag = map[string]string{}
	g.bbPhiBase = map[int]int{}
	g.phiFrameFixup = ""
	// The top-level planner deliberately excludes inlined helper CFGs. They are
	// emitted into the caller's register universe and retain stack phis until a
	// joint interprocedural plan can model their interference.
	g.registerPlan = staticRegisterPlan{colorByValue: map[string]int{}, widthByValue: map[string]int{}, classByValue: map[string]string{}}
	g.phiHomeRegs = map[string]string{}
	g.phiHomeOK = map[string]string{}
	g.vals = map[string]genVal{}
	g.refCounts = computeRefCounts(callee, g.reachability)
	g.crossBlockValues = computeCrossBlockValues(callee, g.reachability)
	g.ssaAliases = map[string]string{}
	// Do not share cached field loads across inline boundaries:
	// the callee receiver may be a different sub-struct (e.g. multiple inlined
	// StorageInt receivers inside StorageString/StorageSeq).
	g.fieldCache = map[string]genVal{}
	g.forceLegacyCFG = true
	calleeMultiBlock := len(callee.Blocks) > 1

	// Map callee params -> resolved caller args.
	// Always use per-inline descriptor copies so callee-side FreeDesc/Loc
	// rewrites cannot mutate caller descriptor variables by alias.
	for i, param := range callee.Params {
		arg := resolvedArgs[i]
		isReceiverParam := arg.goVar == "thisptr" || arg.marker == "_storage_recv"
		if arg.isDesc && !isReceiverParam && g.refCounts[param.Name()] > 0 {
			pv := g.allocDesc()
			g.emit("%s := %s", pv, arg.goVar)
			g.emit("_ = %s", pv)
			// A single-block helper may consume its private descriptor copy in
			// place. Caller values which remain live are protected below; forcing
			// every argument through a stack home here penalizes leaf helpers such
			// as StorageInt.GetValueUInt without adding a correctness property.
			if calleeMultiBlock {
				g.emit("ctx.StabilizeDescForControlFlow(&%s)", pv)
				home := g.allocTemp("inlineHome")
				g.emit("%s := %s", home, pv)
				g.emit("%s.ID = 0", home)
				g.inlineHomes = append(g.inlineHomes, descSnapshot{desc: pv, snap: home})
			}
			copied := arg
			copied.goVar = pv
			g.vals[param.Name()] = copied
		} else {
			g.vals[param.Name()] = arg
		}
	}
	if len(captures) != len(callee.FreeVars) {
		panic(fmt.Sprintf("closure capture count %d does not match %d free variables", len(captures), len(callee.FreeVars)))
	}
	for i, freeVar := range callee.FreeVars {
		g.vals[freeVar.Name()] = captures[i].value
	}

	// Give caller values that remain live after the inline call a stable stack
	// home. Recursive/multi-block emitters may then use the complete register
	// bank without accumulating register protections across their CFG.
	for i, arg := range callArgs {
		// The outer storage emitter owns and pins its receiver for the whole
		// generated function.  Turning that descriptor into a stack home here
		// would discard the pinned register while nested field loads still use
		// the receiver as their address base.
		if resolvedArgs[i].goVar == "thisptr" || resolvedArgs[i].marker == "_storage_recv" {
			continue
		}
		if _, isConst := arg.(*ssa.Const); isConst {
			continue
		}
		argName := arg.Name()
		if alias, ok := savedAliases[argName]; ok {
			argName = alias
		}
		// Preserve only values reachable after this call site. A global SSA
		// reference count also sees mutually exclusive sibling branches and used
		// to spill an argument merely because the other specialized arm called
		// the same helper. Reachability keeps loop/backedge uses conservative
		// while allowing compile-time branch folding to remain allocation-free.
		g.refCounts[callee.Params[i].Name()]++
		if savedRefCounts[argName] <= 1 || !ssaValueNeededAfterInstruction(callerInstruction, arg) {
			continue
		}
		resolved := resolvedArgs[i]
		if resolved.isDesc {
			g.emit("ctx.StabilizeDescForControlFlow(&%s)", resolved.goVar)
		}
	}

	// Pre-allocate phi regs for callee
	g.allocPhiRegs()
	g.initAllPhiDescs()

	isMultiBlock := calleeMultiBlock
	g.multiBlock = isMultiBlock

	// Detect if callee returns Scmer (2-word pair) or scalar (1 word).
	returnsScmer := false
	results := callee.Signature.Results()
	if results.Len() == 1 {
		if named, ok := results.At(0).Type().(*types.Named); ok && named.Obj().Name() == "Scmer" {
			returnsScmer = true
		}
	}

	// For multi-block, reserve only an end label.
	// Return registers are allocated lazily on first encountered Return.
	if isMultiBlock {
		g.inlineReturnRegVar = ""
		g.inlineReturnReg2Var = ""
		g.inlineReturnsScm = returnsScmer
		g.inlineReturnTuple = nil
		// Nested multi-result calls share the register allocator. Their caller's
		// Scmer return must own a stable join home, rather than untracked raw
		// registers which sibling blocks or nested return values can reuse.
		stackBackedSingleResult := results.Len() == 1 && goCallWordCount(results.At(0).Type()) > 0 && (g.storageMode || goCallWordCount(results.At(0).Type()) > 1 && (!returnsScmer || functionCallsMultipleResults(callee, g.reachability)))
		if results.Len() > 1 || stackBackedSingleResult {
			g.inlineReturnTuple = make([]genVal, results.Len())
			for i := 0; i < results.Len(); i++ {
				words := goCallWordCount(results.At(i).Type())
				if words < 1 || words > 3 {
					panic(fmt.Sprintf("unsupported inline result type %s", results.At(i).Type()))
				}
				off := g.allocTemp("inlineResultOff")
				dv := g.allocDesc()
				g.emit("%s := ctx.AllocStack(int32(%d))", off, words*8)
				loc := "LocStack"
				marker := ""
				if words == 2 {
					loc = "LocStackPair"
				} else if words == 3 {
					loc = "LocStackTriple"
					marker = "_slice"
				}
				if basic, ok := results.At(i).Type().Underlying().(*types.Basic); ok && basic.Kind() == types.String {
					marker = "_gostring"
				}
				g.emit("%s := JITValueDesc{Loc: %s, Type: %s, StackOff: %s}", dv, loc, jitTagForSSAType(results.At(i).Type()), off)
				g.inlineReturnTuple[i] = genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: true}
			}
		}

		inlineEnd := g.allocLabel()
		g.emit("%s := ctx.ReserveLabel()", inlineEnd)
		g.inlineEndLabel = inlineEnd
		g.endLabel = "" // don't use outer endLabel
	} else {
		g.inlineReturnRegVar = ""
		g.inlineReturnReg2Var = ""
		g.inlineReturnsScm = false
		g.inlineReturnTuple = nil
		g.inlineEndLabel = ""
		g.endLabel = ""
	}

	// Process callee blocks
	var singleBlockResult genVal
	for i, block := range callee.Blocks {
		if !g.reachability.blocks[block] {
			continue
		}
		g.ensureBBPosVar(i)
		// A branch may discover an edge to a block that has already been
		// rendered in the generator's work-list order. Reserving every block
		// label up front guarantees that such cross- and back-edges target the
		// label marked at block entry instead of creating an orphaned label.
		g.ensureBBLabel(i)
	}
	g.bbQueue = []int{0}
	g.bbQueued[g.scopedBBID(0)] = true
	for len(g.bbQueue) > 0 {
		bbIdx := g.bbQueue[0]
		g.bbQueue = g.bbQueue[1:]
		bbID := g.scopedBBID(bbIdx)
		delete(g.bbQueued, bbID)
		if g.bbDone[bbID] {
			continue
		}
		g.bbDone[bbID] = true
		g.curBlock = bbIdx
		// Cached descriptors name instructions emitted on one control-flow
		// path. A sibling block must emit its own field loads.
		g.fieldCache = map[string]genVal{}

		if posVar, ok := g.bbPosVars[bbID]; ok {
			g.emit("%s = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))", posVar)
		}
		if lbl, ok := g.bbLabels[bbID]; ok {
			g.emit("ctx.MarkLabel(%s)", lbl)
			g.emit("ctx.ResolveFixups()")
		}
		// Helper blocks are rendered in compiler order, not execution order.
		// Restore immutable entry/producer homes before a sibling can reuse
		// another block's register reload or its speculative spill location.
		g.emitRestoreClosureDescState(g.inlineHomes)
		g.resetAllPhiDescsToStack()
		g.bindActivePhiRegisterHomes(bbIdx)
		g.emit("ctx.ReclaimUntrackedRegs()")

		block := callee.Blocks[bbIdx]
		if !g.reachability.blocks[block] {
			continue
		}
		if blockEndsInPanic(block) {
			// Error-only blocks stay native but do not participate in register
			// allocation for successful paths. Scheme treats unsupported inputs
			// as panics; constructing the helper's formatted Go error here would
			// otherwise retain an unnecessary Go-call boundary in every emitter.
			g.emit("ctx.EmitGoPanic(%q)", "jit: invalid arguments for inlined Go helper")
			continue
		}
		for _, instr := range block.Instrs {
			g.emit("ctx.ReclaimUntrackedRegs()")
			if ret, ok := instr.(*ssa.Return); ok && !isMultiBlock {
				// Single-block: capture return value directly, no code emitted
				if len(ret.Results) == 1 {
					if value, ok := g.vals[ret.Results[0].Name()]; ok && value.marker == "_flags" {
						// A returned comparison remains owned by its descriptor. The
						// caller's branch can consume it without boxing/materializing.
						singleBlockResult = value
					} else {
						singleBlockResult = g.resolveValue(ret.Results[0])
					}
				} else if len(ret.Results) > 1 {
					values := make([]genVal, len(ret.Results))
					for i, returned := range ret.Results {
						values[i] = g.resolveValue(returned)
					}
					singleBlockResult = genVal{tuple: values}
				}
				break
			} else {
				g.emitInstr(instr)
				g.stabilizeCrossBlockValue(instr)
				g.freeDeadOperands(instr)
				if _, isRet := instr.(*ssa.Return); isRet {
					break
				}
			}
		}
	}

	if isMultiBlock {
		g.emit("ctx.MarkLabel(%s)", g.inlineEndLabel)
	}
	// Resolve fixups only once at top-level end. Inline bodies may run while
	// outer-function labels are still pending.
	// Note: no ADD RSP for inlined callee's phis — the unified phi frame
	// is managed by the outer function (allocated via fixup, freed at end).

	// Determine result
	var result genVal
	if isMultiBlock {
		if results.Len() == 0 {
			result = genVal{}
		} else if len(g.inlineReturnTuple) > 0 {
			if results.Len() == 1 {
				result = g.inlineReturnTuple[0]
			} else {
				result = genVal{tuple: g.inlineReturnTuple}
			}
		} else if g.inlineReturnRegVar == "" {
			panic(fmt.Sprintf("inline callee has no return register: %s", callee))
		} else if g.inlineReturnsScm {
			dv := g.allocDesc()
			// Wrap the register pair in a JITValueDesc (Scmer = 2 words)
			g.emit("%s := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: %s, Reg2: %s}", dv, g.inlineReturnRegVar, g.inlineReturnReg2Var)
			g.emit("ctx.BindReg(%s, &%s)", g.inlineReturnRegVar, dv)
			g.emit("ctx.BindReg(%s, &%s)", g.inlineReturnReg2Var, dv)
			result = genVal{goVar: dv, isDesc: true}
		} else {
			dv := g.allocDesc()
			// Wrap the bare register in a JITValueDesc for type safety
			g.emit("%s := JITValueDesc{Loc: LocReg, Reg: %s}", dv, g.inlineReturnRegVar)
			g.emit("ctx.BindReg(%s, &%s)", g.inlineReturnRegVar, dv)
			result = genVal{goVar: dv, isDesc: true}
		}
	} else {
		result = singleBlockResult
	}

	updatedCaptures := make([]genVal, len(captures))
	for i, freeVar := range callee.FreeVars {
		updatedCaptures[i] = g.vals[freeVar.Name()]
	}
	updatedCells := make(map[string]genVal)
	for _, value := range g.vals {
		if value.cellName == "" || value.cellScope != g.bbScope {
			continue
		}
		// Store updates the allocation's SSA key. Use that canonical cell entry;
		// selecting an arbitrary alias from the map can return an older value or
		// even a differently shaped intermediate carrying the same cellName.
		if authoritative, ok := g.vals[value.cellName]; ok {
			updatedCells[value.cellName] = authoritative
		}
	}

	// Restore caller state
	mutatesFields := functionWritesMemory(callee, g.reachability)
	g.fn = savedFn
	g.inlineHomes = savedInlineHomes
	g.reachability = savedReachability
	g.bbQueue = savedBBQueue
	g.bbDone = savedBBDone
	g.bbQueued = savedBBQueued
	g.bbLabels = savedBBLabels
	g.bbPosVars = savedBBPosVars
	g.bbScope = savedBBScope
	g.curBlock = savedCurBlock
	g.phiRegs = savedPhiRegs
	g.phiPair = savedPhiPair
	g.phiTriple = savedPhiTriple
	g.phiTypeTag = savedPhiTypeTag
	g.bbPhiBase = savedBBPhiBase
	g.phiStackSize = savedPhiStackSize
	g.phiFrameFixup = savedPhiFrameFixup
	g.registerPlan = savedRegisterPlan
	g.phiHomeRegs = savedPhiHomeRegs
	g.phiHomeOK = savedPhiHomeOK
	g.vals = savedVals
	g.multiBlock = savedMultiBlock
	g.endLabel = savedEndLabel
	g.inlineReturnRegVar = savedInlineReturnReg
	g.inlineReturnReg2Var = savedInlineReturnReg2
	g.inlineReturnsScm = savedInlineReturnsScm
	g.inlineReturnTuple = savedInlineReturnTuple
	g.inlineEndLabel = savedInlineEndLabel
	g.returnPhiReg = savedReturnPhiReg
	g.returnPhiReg2 = savedReturnPhiReg2
	g.refCounts = savedRefCounts
	g.crossBlockValues = savedCrossBlockValues
	g.ssaAliases = savedAliases
	if mutatesFields {
		g.fieldCache = map[string]genVal{}
	} else {
		g.fieldCache = savedFieldCache
	}
	g.phiProtectedRegVars = savedPhiProtected
	g.typeName = savedTypeName
	g.forceLegacyCFG = savedForceLegacyCFG
	for cellName, updated := range updatedCells {
		if updated.cellScope == savedBBScope {
			g.vals[cellName] = updated
		}
	}
	for i, capture := range captures {
		// A closure can flow through another inlined function before it is
		// invoked. SSA temporary names are only unique within one function;
		// never let such a transitive capture overwrite an unrelated value
		// (notably a phi) in the intermediate caller's namespace.
		if capture.scope == savedBBScope {
			g.vals[capture.outerName] = updatedCaptures[i]
		}
	}

	return result
}

func inlineInstructionCount(fn *ssa.Function, reachability *ssaReachability) int {
	count := 0
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		count += len(block.Instrs)
	}
	return count
}

// functionBuildsScmerStruct reports helpers which assemble Scmer through a
// local aggregate and FieldAddr stores. Storage lowering supports these
// descriptor-owned constructors; builtin inlining retains its existing budget
// policy for expanding aggregate construction.
func functionBuildsScmerStruct(fn *ssa.Function, reachability *ssaReachability) bool {
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instruction := range block.Instrs {
			allocation, ok := instruction.(*ssa.Alloc)
			if !ok {
				continue
			}
			pointer, ok := allocation.Type().Underlying().(*types.Pointer)
			if ok && isScmerType(pointer.Elem()) {
				return true
			}
		}
	}
	return false
}

func functionWritesMemory(fn *ssa.Function, reachability *ssaReachability) bool {
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instruction := range block.Instrs {
			switch instruction.(type) {
			case *ssa.Store, *ssa.MapUpdate, *ssa.Send, *ssa.Go, *ssa.Defer:
				return true
			}
		}
	}
	return false
}

func functionCallsMultipleResults(fn *ssa.Function, reachability *ssaReachability) bool {
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instruction := range block.Instrs {
			call, ok := instruction.(*ssa.Call)
			if !ok {
				continue
			}
			if tuple, ok := call.Type().Underlying().(*types.Tuple); ok && tuple.Len() > 1 {
				return true
			}
		}
	}
	return false
}

func functionJITEmitter(fn *ssa.Function) (string, bool) {
	const prefix = "jitgen:emitter "
	decl, ok := fn.Syntax().(*ast.FuncDecl)
	if !ok || decl.Doc == nil {
		return "", false
	}
	for _, comment := range decl.Doc.List {
		text := strings.TrimSpace(strings.TrimPrefix(comment.Text, "//"))
		if strings.HasPrefix(text, prefix) {
			name := strings.TrimSpace(strings.TrimPrefix(text, prefix))
			return name, name != ""
		}
	}
	return "", false
}

func functionHasJITGenAnnotation(fn *ssa.Function, annotation string) bool {
	declaration, ok := fn.Syntax().(*ast.FuncDecl)
	if !ok || declaration.Doc == nil {
		return false
	}
	for _, comment := range declaration.Doc.List {
		if strings.TrimSpace(strings.TrimPrefix(comment.Text, "//")) == annotation {
			return true
		}
	}
	return false
}

func blockEndsInPanic(block *ssa.BasicBlock) bool {
	return block != nil && len(block.Instrs) > 0 && func() bool {
		_, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Panic)
		return ok
	}()
}

// A closure's identity alone does not prove that its captured variable cells
// survive another helper's CFG. Until such mutable bindings have a shared
// interprocedural home, they must not trigger additional receiver expansion.
// Stores through a captured array/pointer are different: they update memory,
// rather than replacing the binding, and retain their ordinary lowering.
func closureRebindsCapture(fn *ssa.Function) bool {
	for _, block := range fn.Blocks {
		for _, instruction := range block.Instrs {
			if store, ok := instruction.(*ssa.Store); ok {
				if _, captured := store.Addr.(*ssa.FreeVar); captured {
					return true
				}
			}
		}
	}
	return false
}

// tryInlineCall prefers SSA visibility for small helpers, but treats an
// unsupported instruction as a local boundary instead of rejecting the whole
// builtin. The cloned generator makes this rollback exact.
func (g *codeGen) tryInlineCall(callee *ssa.Function, callArgs []ssa.Value, assumptions map[ssa.Value]*ssa.Const) (result genVal, ok bool) {
	bindings := make(map[ssa.Value]*ssa.Const)
	if callee != nil {
		for i, argument := range callArgs {
			if i >= len(callee.Params) {
				break
			}
			if c, known := g.rewriteSSAValue(argument).(*ssa.Const); known {
				bindings[callee.Params[i]] = c
			}
		}
	}
	for value, c := range assumptions {
		bindings[value] = c
	}
	reachability := analyzeSSAReachability(callee, bindings)
	if callee == nil || callee.Blocks == nil || callee.Signature.Results().Len() > 1 {
		return genVal{}, false
	}
	if functionHasJITGenAnnotation(callee, "jitgen:noinline") {
		return genVal{}, false
	}
	// Inline package-local helpers because they expose the builtin's own type and
	// callback flow to JITGen. Larger calls into other packages are already
	// optimized Go entry points; expanding their implementation duplicates
	// library machinery and crosses an implementation boundary which the emitter
	// does not own. Tiny foreign helpers remain eligible when a native call cannot
	// represent their receiver efficiently.
	if callee.Pkg != nil && callee.Pkg.Pkg != nil && callee.Pkg.Pkg.Path() != g.topLevelPkgPath && inlineInstructionCount(callee, reachability) > 32 {
		return genVal{}, false
	}

	// Expanding mutable receiver CFGs and tuple-producing call graphs is only
	// worthwhile when specialization actually removes control flow. Otherwise
	// keep their compact native implementation, as before; blindly expanding
	// every local method duplicates library machinery throughout all emitters.
	specialized := len(bindings) > 0 && len(reachability.blocks) < len(callee.Blocks)
	// A known Go closure with stable bindings is also real specialization: crossing a native method
	// boundary would erase its captured lambda and reintroduce an indirect call.
	// Expand that method under the normal budget, even when no SSA branch folds.
	for _, argument := range callArgs {
		value := g.vals[g.rewriteSSAValue(argument).Name()]
		if value.marker == "_serial_callable" || value.marker == "_go_closure" && !closureRebindsCapture(value.closureFn) {
			specialized = true
			break
		}
	}
	if receiver := callee.Signature.Recv(); receiver != nil {
		if _, pointer := receiver.Type().Underlying().(*types.Pointer); pointer && !specialized && (len(reachability.blocks) != 1 || functionWritesMemory(callee, reachability)) {
			return genVal{}, false
		}
	}
	if functionCallsMultipleResults(callee, reachability) && !specialized {
		if branch, _ := g.callShapeCondition(callee, callArgs, reachability); len(bindings) == 0 || branch == nil {
			return genVal{}, false
		}
	}

	if callee.Signature.Results().Len() == 1 && goCallWordCount(callee.Signature.Results().At(0).Type()) == 0 {
		return genVal{}, false
	}

	if !g.storageMode && functionBuildsScmerStruct(callee, reachability) {
		return genVal{}, false
	}

	if cost := inlineInstructionCount(callee, reachability); cost > inlineInstructionBudget {
		if verbose {
			fmt.Fprintf(os.Stderr, "jitgen: not inlining %s: cost %d exceeds budget %d\n", callee, cost, inlineInstructionBudget)
		}
		return genVal{}, false
	}
	cost := inlineInstructionCount(callee, reachability)
	if g.inlineInstructions+cost > emitterInlineInstructionBudget {
		if verbose {
			fmt.Printf("jitgen: emitter budget skips %s cost=%d used=%d\n", callee, cost, g.inlineInstructions)
		}
		return genVal{}, false
	}
	if guarded, valid := g.tryShapeSpecialization(callee, callArgs, bindings, reachability); valid {
		return guarded, true
	}
	trial := g.clone()
	trial.inlineInstructions += cost
	defer func() {
		if recovered := recover(); recovered != nil {
			if verbose {
				fmt.Fprintf(os.Stderr, "jitgen: cannot inline %s locally: %v\n", callee, recovered)
			}
			result = genVal{}
			ok = false
		}
	}()
	result = trial.inlineCall(callee, callArgs, reachability)
	generated := trial.w.String()
	declarations := trial.wDecl.String()
	trial.w = strings.Builder{}
	trial.wDecl = strings.Builder{}
	*g = *trial
	g.w.WriteString(generated)
	g.wDecl.WriteString(declarations)
	return result, true
}

// tryEmitJITHelperCall invokes a generated emitter while the enclosing emitter
// is producing machine code. This is not a machine-code call boundary: the
// helper receives the concrete JITValueDesc arguments and can fold their tags
// before appending instructions to the same JITContext.
func (g *codeGen) tryEmitJITHelperCall(name string, callee *ssa.Function, callArgs []ssa.Value) bool {
	emitter, annotated := functionJITEmitter(callee)
	if !annotated || callee.Pkg == nil || callee.Pkg.Pkg == nil || callee.Pkg.Pkg.Path() != g.topLevelPkgPath {
		return false
	}
	if callee.Signature.Results().Len() != 1 || goCallWordCount(callee.Signature.Results().At(0).Type()) != 1 || name == "" {
		return false
	}
	if len(callArgs) != len(callee.Params) {
		return false
	}
	arguments := make([]string, len(callArgs))
	for index, argument := range callArgs {
		if !isScmerType(callee.Params[index].Type()) {
			return false
		}
		resolved := g.resolveValue(argument)
		if !resolved.isDesc || resolved.goVar == "" {
			return false
		}
		// A reusable helper may spill its private descriptor copies while emitting
		// a CFG. Give caller values that remain live a canonical home first.
		if ssaValueNeededAfterInstruction(g.currentInstr, argument) {
			g.emit("ctx.StabilizeDescForControlFlow(&%s)", resolved.goVar)
		}
		arguments[index] = resolved.goVar
	}
	descriptor := g.allocDesc()
	resultType := callee.Signature.Results().At(0).Type().Underlying()
	resultTag := jitTagForSSAType(callee.Signature.Results().At(0).Type())
	targetExpression := "JITValueDesc{Loc: LocAny}"
	targetVar := ""
	if g.directResultPayloads[name] != "" {
		target := g.allocDesc()
		targetVar = g.allocTemp("resultTarget")
		g.emit("%s := JITValueDesc{Loc: LocAny}", target)
		g.emit("%s := result.Loc == LocRegPair", targetVar)
		g.emit("if %s { %s = JITValueDesc{Loc: LocReg, Type: %s, Reg: result.Reg2, ID: 0} }", targetVar, target, resultTag)
		targetExpression = target
	}
	g.emit("%s := %s(ctx, []JITValueDesc{%s}, %s)", descriptor, emitter, strings.Join(arguments, ", "), targetExpression)
	generated := genVal{goVar: descriptor, isDesc: true, resultTargetVar: targetVar}
	if basic, ok := resultType.(*types.Basic); ok {
		switch basic.Kind() {
		case types.Bool:
			g.emit("%s.Type = tagBool", descriptor)
			generated.canonicalIntBits = 1
		case types.Int, types.Int64:
			generated.canonicalIntBits = 64
			generated.canonicalIntSigned = true
		case types.Uint, types.Uint64, types.Uintptr:
			generated.canonicalIntBits = 64
		}
	}
	g.vals[name] = generated
	return true
}

func (g *codeGen) tryInlineClosure(closure genVal, callArgs []ssa.Value) (result genVal, ok bool) {
	bindings := make(map[ssa.Value]*ssa.Const)
	if closure.closureFn != nil {
		for i, argument := range callArgs {
			if i < len(closure.closureFn.Params) {
				if c, known := g.rewriteSSAValue(argument).(*ssa.Const); known {
					bindings[closure.closureFn.Params[i]] = c
				}
			}
		}
		for i, capture := range closure.closureBindings {
			if capture.value.constant != nil {
				bindings[closure.closureFn.FreeVars[i]] = capture.value.constant
			}
		}
	}
	reachability := analyzeSSAReachability(closure.closureFn, bindings)

	if closure.closureFn == nil || closure.closureFn.Signature.Results().Len() > 1 || inlineInstructionCount(closure.closureFn, reachability) > inlineInstructionBudget {
		return genVal{}, false
	}
	cost := inlineInstructionCount(closure.closureFn, reachability)
	if g.inlineInstructions+cost > emitterInlineInstructionBudget {
		return genVal{}, false
	}
	trial := g.clone()
	trial.inlineInstructions += cost
	defer func() {
		if recovered := recover(); recovered != nil {
			if verbose {
				fmt.Fprintf(os.Stderr, "jitgen: cannot inline closure %s locally: %v\n", closure.closureFn, recovered)
			}
			result = genVal{}
			ok = false
		}
	}()
	result = trial.inlineCallCaptured(closure.closureFn, callArgs, closure.closureBindings, reachability)
	generated := trial.w.String()
	declarations := trial.wDecl.String()
	trial.w = strings.Builder{}
	trial.wDecl = strings.Builder{}
	*g = *trial
	g.w.WriteString(generated)
	g.wDecl.WriteString(declarations)
	return result, true
}

// tryInlineStorageMethod keeps encoding helpers in the specialized reader
// without imposing the builtin inlining budget. If a helper contains a real
// native boundary (locks, defers, maps, I/O), generation rolls back cleanly and
// the caller emits one Go call for that helper instead.
func (g *codeGen) tryInlineStorageMethod(callee *ssa.Function, callArgs []ssa.Value) (result genVal, ok bool) {
	reachability := analyzeSSAReachability(callee, nil)
	if callee == nil || callee.Blocks == nil || callee.Pkg != g.fn.Pkg || callee.Signature == nil || callee.Signature.Recv() == nil {
		return genVal{}, false
	}
	if functionHasJITGenAnnotation(callee, "jitgen:noinline") || functionWritesMemory(callee, reachability) {
		return genVal{}, false
	}
	// Extend the existing leaf-helper policy to branching Scmer readers. Their
	// joined value can flow directly into an operator. Scalar searches and
	// multi-result decoders retain the existing leaf-helper policy.
	if len(reachability.blocks) != 1 && (callee.Signature.Results().Len() != 1 || !isScmerType(callee.Signature.Results().At(0).Type())) {
		return genVal{}, false
	}
	// Wide tuples use Go's native multi-result ABI. Keeping them behind one
	// call also avoids expanding their nested storage reads into every bulk
	// reader; scalar helpers remain visible for immutable-field folding.
	if callee.Signature.Results().Len() > 2 {
		return genVal{}, false
	}
	trial := g.clone()
	defer func() {
		if recovered := recover(); recovered != nil {
			if verbose {
				fmt.Fprintf(os.Stderr, "jitgen: storage helper %s remains a native boundary: %v\n", callee, recovered)
			}
			result = genVal{}
			ok = false
		}
	}()
	result = trial.inlineCall(callee, callArgs, reachability)
	generated := trial.w.String()
	declarations := trial.wDecl.String()
	trial.w = strings.Builder{}
	trial.wDecl = strings.Builder{}
	*g = *trial
	g.w.WriteString(generated)
	g.wDecl.WriteString(declarations)
	return result, true
}

// emitRecursiveBBRenderers emits each reachable block once at its canonical
// phi homes. The old specialized entry always generalized immediately because
// its unsigned VisitCount >= 0 test was unconditional. That mode decision is
// static; concrete argument types, immediates, register owners and roots remain
// dynamic, including LocImm branch pruning in emitIfClosure.
//
// Non-phi descriptors are shared invocation locals. A direct renderer call sees
// the current values; sibling calls restore both those locals and the allocator.
// No incoming overlay array or alias lookup is necessary. Inlined callees use
// private descriptor copies and preserve their caller's live values separately.
func (g *codeGen) emitRecursiveBBRenderers() {
	prevMode := g.bbClosureMode
	g.bbClosureMode = true
	defer func() { g.bbClosureMode = prevMode }()

	for i, block := range g.fn.Blocks {
		if !g.reachability.blocks[block] {
			continue
		}
		g.ensureBBPosVar(i)
		g.ensureBBLabel(i)
	}

	for bbIdx, block := range g.fn.Blocks {
		if !g.reachability.blocks[block] {
			continue
		}
		bbID := g.scopedBBID(bbIdx)
		lbl := g.bbLabels[bbID]
		posVar := g.bbPosVars[bbID]

		g.emit("bbs[%d].Render = func() JITValueDesc {", bbIdx)
		g.emit("if bbs[%d].Rendered {", bbIdx)
		g.emit("\tctx.EmitJmp(%s)", lbl)
		g.emit("\treturn result")
		g.emit("}")
		g.emit("bbs[%d].Rendered = true", bbIdx)
		g.emit("ctx.FlushRegisterMoves()")
		g.emit("%s = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))", posVar)
		g.emit("ctx.MarkLabel(%s)", lbl)
		g.emit("ctx.ResolveFixups()")

		g.curBlock = bbIdx
		// Keep field-load deduplication local to the block whose machine code
		// defines the descriptor.
		g.fieldCache = map[string]genVal{}
		g.resetAllPhiDescsToStack()
		g.initBlockPhiDescs(bbIdx)
		g.resetStorageInputsToHomes()
		g.bindActivePhiRegisterHomes(bbIdx)
		g.emit("ctx.ReclaimUntrackedRegs()")
		// An unconditional single-predecessor edge has no sibling renderer and
		// cannot be re-entered as a loop header. Its predecessor's live register
		// descriptors therefore remain valid; forcing them through stack homes
		// would only materialize an artificial SSA block boundary.
		linearEntry := false
		if len(block.Preds) == 1 {
			predecessor := block.Preds[0]
			if len(predecessor.Instrs) != 0 {
				_, linearEntry = predecessor.Instrs[len(predecessor.Instrs)-1].(*ssa.Jump)
			}
		}
		if !linearEntry {
			g.emitPinDescVars(g.externalDescVars(block))
		}
		if blockEndsInPanic(block) && !g.storageMode && g.opName != "" {
			g.emit("_ = jitEmitGoVariadicCallFromDescs(ctx, declarations[%q].Fn, args, result)", g.opName)
			g.emit("ctx.EmitGoPanic(%q)", "jit: builtin panic boundary unexpectedly returned")
			g.emit("return result")
			g.emit("}")
			continue
		}

		for _, instr := range block.Instrs {
			g.emitInstr(instr)
			g.stabilizeCrossBlockValue(instr)
			g.freeDeadOperands(instr)
			if _, isRet := instr.(*ssa.Return); isRet {
				break
			}
		}
		g.emit("return result")
		g.emit("}")
	}
}

// generateClosure tries to generate a JIT emitter closure for the given SSA function.
// Returns (closureCode, "") on success, or ("", errorDescription) on failure.
func computeCrossBlockValues(fn *ssa.Function, reachability *ssaReachability) map[string]bool {
	result := make(map[string]bool)
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instruction := range block.Instrs {
			if value, ok := instruction.(ssa.Value); ok && ssaValueCrossesControlFlow(value) {
				result[value.Name()] = true
			}
		}
	}
	return result
}

func newCodeGen(fn *ssa.Function, rewrite ssaValueRewriter, sourceAliases ...map[string]string) *codeGen {
	imports := make(map[string]string)
	if len(sourceAliases) > 0 {
		for path, alias := range sourceAliases[0] {
			imports[path] = alias
		}
	} else {
		for _, imported := range fn.Pkg.Pkg.Imports() {
			imports[imported.Path()] = imported.Name()
		}
	}
	reachability := analyzeSSAReachability(fn, nil)
	return &codeGen{
		reachability:         reachability,
		vals:                 map[string]genVal{},
		fn:                   fn,
		bbLabels:             map[uint64]string{},
		bbPosVars:            map[uint64]string{},
		bbDone:               map[uint64]bool{},
		bbQueued:             map[uint64]bool{},
		inlineCallSeq:        map[uint64]uint32{},
		phiRegs:              map[string]string{},
		phiPair:              map[string]bool{},
		phiTriple:            map[string]bool{},
		phiTypeTag:           map[string]string{},
		registerPlan:         planLoopPhiRegisters(fn, false, reachability),
		phiHomeRegs:          map[string]string{},
		phiHomeOK:            map[string]string{},
		bbPhiBase:            map[int]int{},
		fieldCache:           map[string]genVal{},
		refCounts:            computeRefCounts(fn, reachability),
		crossBlockValues:     computeCrossBlockValues(fn, reachability),
		directResultPayloads: computeDirectResultPayloads(fn),
		ssaAliases:           map[string]string{},
		topLevelPkgPath:      fn.Pkg.Pkg.Path(),
		importedPkgAlias:     imports,
		valueRewriter:        rewrite,
	}
}

// emitBodyConfig parametrizes the divergent parts of the shared emitter body.
type emitBodyConfig struct {
	useReturnPhiRegs bool   // allocate returnPhiReg/Reg2 for multi-block merge (storage only)
	bbsDeclPrefix    string // "scm." for storage package, "" for scm package
}

// emitBody generates the shared core: phi allocation, BB renderers, entry call, epilogue.
// For single-block functions, it skips the BB closure infrastructure entirely.
func (g *codeGen) emitBody(cfg emitBodyConfig) {
	g.allocPhiRegs()
	storageVoid := g.storageMode && g.fn.Signature.Results().Len() == 0

	// Single-block fast path: no BB closures, no phi state, just emit instructions inline.
	if len(g.fn.Blocks) == 1 {
		g.initAllPhiDescs()
		pinnedArgRegs := g.emitProtectIncomingArgRegs()
		g.curBlock = 0
		for _, instr := range g.fn.Blocks[0].Instrs {
			g.emitInstr(instr)
			g.freeDeadOperands(instr)
			if _, isRet := instr.(*ssa.Return); isRet {
				break
			}
		}
		g.emitUnprotectIncomingArgRegs(pinnedArgRegs)
		g.emit("return result")
		return
	}

	// Multi-block path: full BB closure infrastructure.
	if !g.storageMode {
		g.emit("branchSerial := ctx.branchSerial")
		g.emit("_ = branchSerial")
	}
	// Merge only return arms actually visited by the one-pass renderer. Typed
	// inputs can eliminate the NULL arm; a declared return kind cannot prove
	// that. The accumulator belongs to this emitter invocation, not its helpers.
	if !g.storageMode && !g.rawReturn {
		g.emit("returnType := uint8(JITTypeUnknown)")
		g.emit("returnTypeSeen := false")
		// Panic-only builtins have no rendered return arm. Do not declare a
		// merge helper unless a block can actually use it.
		for _, block := range g.fn.Blocks {
			if len(block.Instrs) == 0 || blockEndsInPanic(block) {
				continue
			}
			if _, returns := block.Instrs[len(block.Instrs)-1].(*ssa.Return); returns {
				g.emit("mergeReturnType := func(t uint8) { if !returnTypeSeen { returnType, returnTypeSeen = t, true } else if returnType != t { returnType = JITTypeUnknown } }")
				break
			}
		}
	}
	g.emit("var bbs [%d]%sBBDescriptor", len(g.fn.Blocks), cfg.bbsDeclPrefix)
	g.emitBBPhiLayout()
	g.emitStorageInputHomeDeclarations()
	pinnedArgRegs := g.emitProtectIncomingArgRegs()
	g.emitRegisterHomes()
	g.initAllPhiDescs()

	if g.multiBlock && !storageVoid {
		g.emit("if result.Loc == LocAny {")
		if g.rawReturn {
			g.emit("\tresult = JITValueDesc{Loc: LocReg, Type: JITTypeUnknown, Reg: ctx.AllocReg()}")
			g.emit("\tctx.BindReg(result.Reg, &result)")
		} else {
			g.emit("\tresult = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
			g.emit("\tctx.BindReg(result.Reg, &result)")
			g.emit("\tctx.BindReg(result.Reg2, &result)")
		}
		g.emit("}")
		// A multi-block emitter writes every return arm into the caller-selected
		// pair. Reserve that pair for the complete CFG render: path-local register
		// reclamation must never recycle an output register before the arm which
		// actually produces the runtime result has been emitted.
		if g.rawReturn {
			g.emit("resultRegsProtected := result.Loc == LocReg")
		} else {
			g.emit("resultRegsProtected := result.Loc == LocRegPair")
		}
		g.emit("if resultRegsProtected {")
		g.emit("\tctx.ProtectReg(result.Reg)")
		if !g.rawReturn {
			g.emit("\tctx.ProtectReg(result.Reg2)")
		}
		g.emit("}")
		if cfg.useReturnPhiRegs {
			g.returnPhiReg = g.allocReg()
			g.returnPhiReg2 = g.allocReg()
			g.emit("%s := ctx.AllocReg()", g.returnPhiReg)
			g.emit("%s := ctx.AllocRegExcept(%s)", g.returnPhiReg2, g.returnPhiReg)
		}
	}
	g.endLabel = g.allocLabel()
	g.emit("%s := ctx.ReserveLabel()", g.endLabel)

	g.emitRecursiveBBRenderers()
	if !g.storageMode {
		g.emit("returned := bbs[0].Render()")
		g.emit("if ctx.hasBooleanFlags(returned) {")
		g.emit("\tif resultRegsProtected {")
		if !g.rawReturn {
			g.emit("\t\tctx.UnprotectReg(result.Reg2)")
		}
		g.emit("\t\tctx.UnprotectReg(result.Reg)")
		g.emit("\t}")
		g.emitUnprotectIncomingArgRegs(pinnedArgRegs)
		g.emit("\treturn returned")
		g.emit("}")
	} else {
		g.emit("_ = bbs[0].Render()")
	}

	// Epilogue
	if g.multiBlock {
		g.emit("ctx.MarkLabel(%s)", g.endLabel)
		if !storageVoid && cfg.useReturnPhiRegs && g.returnPhiReg != "" && g.returnPhiReg2 != "" {
			dv := g.allocDesc()
			g.emit("%s := JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, g.returnPhiReg, g.returnPhiReg2)
			g.emit("ctx.EmitMovPairToResult(&%s, &result)", dv)
			g.emit("ctx.FreeReg(%s)", g.returnPhiReg)
			g.emit("ctx.FreeReg(%s)", g.returnPhiReg2)
		}
		g.emit("ctx.ResolveFixups()")
	}
	if g.multiBlock && !storageVoid {
		g.emit("if resultRegsProtected {")
		if !g.rawReturn {
			g.emit("\tctx.UnprotectReg(result.Reg2)")
		}
		g.emit("\tctx.UnprotectReg(result.Reg)")
		g.emit("}")
	}
	g.emitUnprotectIncomingArgRegs(pinnedArgRegs)
	if g.storageMode && g.multiBlock {
		g.emit("ctx.EndStandaloneFrame(standaloneFrame)")
	}
	if !g.storageMode && !g.rawReturn {
		g.emit("result.Type = returnType")
		g.emit("result.ReturnTypeMerged = returnTypeSeen")
	}
	g.emit("return result")
}

func generateClosure(opName string, fn *ssa.Function, rewrite ssaValueRewriter, sourcePath ...string) (string, string) {
	code, errMsg, _, _, _ := generateClosureCost(opName, fn, rewrite, false, sourcePath...)
	return code, errMsg
}

// inlineRegisterPlanSafe reports whether fn's SSA contains every environment
// whose values can be live while the generated loop runs. A dynamic call can
// enter a Scheme callback compiled in the surrounding Proc; that callback is
// absent from fn's standalone graph, so independently assigning phi homes
// would violate caller/callee interference. Static callees are expanded by
// inlineCallCaptured into this emitter and share its allocator state.
func inlineRegisterPlanSafe(fn *ssa.Function, reachability *ssaReachability) bool {
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instruction := range block.Instrs {
			call, ok := instruction.(*ssa.Call)
			if ok && call.Common().StaticCallee() == nil {
				return false
			}
		}
	}
	return true
}

func generateClosureCost(opName string, fn *ssa.Function, rewrite ssaValueRewriter, nativeFP bool, sourcePath ...string) (code string, errMsg string, inlineCost uint16, inlineCallbacks bool, unboxed unboxedPolicy) {
	defer func() {
		if r := recover(); r != nil {
			if os.Getenv("JITGEN_DEBUG_PANIC") == "1" && (dumpOp == "" || dumpOp == opName) {
				panic(r)
			}
			code = ""
			errMsg = fmt.Sprintf("%v", r)
			inlineCost = 0
		}
	}()

	aliases := map[string]string{}
	if len(sourcePath) > 0 {
		parsed, parseErr := parser.ParseFile(token.NewFileSet(), sourcePath[0], nil, parser.ImportsOnly)
		if parseErr != nil {
			panic(parseErr)
		}
		for _, imported := range parsed.Imports {
			path, unquoteErr := strconv.Unquote(imported.Path.Value)
			if unquoteErr != nil {
				panic(unquoteErr)
			}
			alias := filepath.Base(path)
			if imported.Name != nil && imported.Name.Name != "." && imported.Name.Name != "_" {
				alias = imported.Name.Name
			}
			aliases[path] = alias
		}
	}
	g := newCodeGen(fn, rewrite, aliases)
	g.nativeFP = nativeFP
	g.registerPlan = planLoopPhiRegisters(fn, nativeFP, g.reachability)
	// Native-FP declarations keep their own typed loop homes across callbacks.
	// The FP allocator protects those homes while recursively emitted callbacks
	// use the same allocator, and Go-call boundaries spill every live FP owner.
	// Generic GPR plans retain the stricter historical rule because callback
	// aliases may still contain pointer-bearing multiword values.
	if !inlineRegisterPlanSafe(fn, g.reachability) && !nativeFP {
		g.registerPlan = staticRegisterPlan{colorByValue: map[string]int{}, widthByValue: map[string]int{}, classByValue: map[string]string{}}
	}
	g.opName = opName
	fmt.Fprintf(&g.w, "\t\t\t%s\n", generatedBanner)
	if len(fn.Params) > 0 {
		g.paramName = fn.Params[0].Name()
		if _, ok := fn.Params[0].Type().Underlying().(*types.Slice); ok {
			g.vals[fn.Params[0].Name()] = genVal{marker: "_variadic_args"}
		}
	}

	g.multiBlock = len(fn.Blocks) > 1

	g.emitBody(emitBodyConfig{
		bbsDeclPrefix: "",
	})

	// Keep generated native emitters out of vanilla binaries. jitEnabled is a
	// build-tag-selected constant, so the Go compiler eliminates either this
	// fallback or the (potentially very large) native emitter body completely.
	// This prevents adding JIT coverage from perturbing non-JIT instruction
	// layout and performance while retaining one generated source of truth.
	specialization, policy := g.unboxedSpecialization(fn)
	guard := specialization + generateEmitterGuard(opName)
	result := fmt.Sprintf("func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {\n%s%s%s\t\t}",
		guard, g.wDecl.String(), injectBindRegCalls(g.w.String()))
	cost := inlineInstructionCount(fn, g.reachability) + g.inlineInstructions
	if cost >= math.MaxUint16 {
		cost = math.MaxUint16 - 1
	}
	return result, "", uint16(cost), g.inlineCallbacks, policy
}

// generateJITHelperBody compiles a fixed-signature Go helper into a reusable
// emitter. Unlike a Declaration emitter, its result is the Go scalar described
// by the function signature; callers decide whether and how to box that value.
func generateJITHelperBody(fn *ssa.Function) (code string, errMsg string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			code = ""
			errMsg = fmt.Sprintf("%v", recovered)
		}
	}()
	if fn.Signature.Results().Len() != 1 || fn.Signature.Results().At(0).Type().String() != "bool" {
		panic(fmt.Sprintf("jitgen helper %s must return bool", fn.Name()))
	}

	g := newCodeGen(fn, nil)
	g.rawReturn = true
	g.directResultPayloads = computeRawReturnPayloads(fn)
	g.multiBlock = len(fn.Blocks) > 1
	for index, parameter := range fn.Params {
		if !isScmerType(parameter.Type()) {
			panic(fmt.Sprintf("jitgen helper %s parameter %s is not Scmer", fn.Name(), parameter.Name()))
		}
		g.vals[parameter.Name()] = genVal{goVar: fmt.Sprintf("args[%d]", index), isDesc: true}
	}
	// Unknown tags would make the reusable CFG render every type arm into the
	// caller. Keep that case behind one compact native boundary; any fully known
	// tag combination enters the generated renderer and prunes unreachable arms.
	fmt.Fprintln(&g.w, "\tfor i := range args {")
	fmt.Fprintln(&g.w, "\t\tif args[i].Type != JITTypeUnknown { continue }")
	nativeValues := make([]string, len(fn.Params))
	for index := range nativeValues {
		nativeValues[index] = fmt.Sprintf("args[%d]", index)
	}
	fmt.Fprintf(&g.w, "\t\tnativeArgs := [...]JITValueDesc{%s}\n", strings.Join(nativeValues, ", "))
	fmt.Fprintln(&g.w, "\t\tfor j := range nativeArgs { nativeArgs[j] = JITPrepareScmerGoArg(ctx, nativeArgs[j]) }")
	fmt.Fprintf(&g.w, "\t\tnative := ctx.EmitGoCallScalar(GoFuncAddr(%s), nativeArgs[:], 1)\n", fn.Name())
	fmt.Fprintln(&g.w, "\t\tctx.EmitAndRegImm32(native.Reg, 1)")
	fmt.Fprintln(&g.w, "\t\tnative.Type = tagBool")
	fmt.Fprintln(&g.w, "\t\tif result.Loc == LocAny { return native }")
	fmt.Fprintln(&g.w, "\t\tctx.EmitMovToReg(result.Reg, native)")
	fmt.Fprintln(&g.w, "\t\tresult.Type = tagBool")
	fmt.Fprintln(&g.w, "\t\treturn result")
	fmt.Fprintln(&g.w, "\t}")
	fmt.Fprintf(&g.w, "\t%s\n", generatedBanner)
	g.emitBody(emitBodyConfig{})
	return g.wDecl.String() + injectBindRegCalls(g.w.String()), ""
}

// generateStorageBody generates a JIT emitter from one GetValue variant's SSA.
func generateStorageBody(typeName string, fn *ssa.Function, rewrite ssaValueRewriter, stableInputs []string) (code string, errMsg string) {
	defer func() {
		if r := recover(); r != nil {
			code = ""
			errMsg = fmt.Sprintf("%v", r)
		}
	}()
	g := newCodeGen(fn, rewrite)
	g.storageMode = true
	g.typeName = typeName
	g.storageRoot = fn
	fmt.Fprintf(&g.w, "\t%s\n", generatedBanner)
	g.multiBlock = len(fn.Blocks) > 1
	g.returnPhiReg = ""
	g.returnPhiReg2 = ""

	// Map receiver to thisptr. finish passes it as LocImm, allowing immutable
	// post-finish fields to fold while the emitter is constructing machine code.
	if len(fn.Params) >= 1 {
		g.emit("ctx.TrackPointer(unsafe.Pointer(s))")
		g.emit("thisptr := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uintptr(unsafe.Pointer(s)))), NoHeapPointer: true}")
		g.vals[fn.Params[0].Name()] = genVal{goVar: "thisptr", isDesc: true, marker: "_storage_recv"}
	}
	if g.multiBlock {
		g.emit("standaloneFrame := ctx.BeginStandaloneFrame()")
	}
	switch fn.Name() {
	case "GetValue":
		g.mapStorageScalarIndex(fn)
	case "GetValueRange":
		if len(fn.Params) != 5 {
			panic(fmt.Sprintf("GetValueRange has %d parameters", len(fn.Params)))
		}
		g.vals[fn.Params[1].Name()] = genVal{goVar: "recid", isDesc: true, canonicalIntBits: 32}
		g.vals[fn.Params[2].Name()] = genVal{goVar: "count", isDesc: true, canonicalIntBits: 32}
		g.vals[fn.Params[3].Name()] = genVal{goVar: "target", isDesc: true, marker: "_slice", pinAcrossBlock: true}
		g.vals[fn.Params[4].Name()] = genVal{goVar: "stride", isDesc: true}
	case "GetValueMulti":
		if len(fn.Params) != 4 {
			panic(fmt.Sprintf("GetValueMulti has %d parameters", len(fn.Params)))
		}
		g.vals[fn.Params[1].Name()] = genVal{goVar: "recids", isDesc: true, marker: "_slice", pinAcrossBlock: true}
		g.vals[fn.Params[2].Name()] = genVal{goVar: "target", isDesc: true, marker: "_slice", pinAcrossBlock: true}
		g.vals[fn.Params[3].Name()] = genVal{goVar: "stride", isDesc: true}
	default:
		panic("unsupported storage getter " + fn.Name())
	}
	for _, annotatedParameter := range stableInputs {
		parameter := annotatedParameter
		words := uint8(0)
		if slash := strings.LastIndexByte(parameter, '/'); slash >= 0 {
			parsed, err := strconv.ParseUint(parameter[slash+1:], 10, 8)
			if err != nil || parsed == 0 || parsed > 3 {
				panic("jitgen: invalid control-flow-stable word prefix " + annotatedParameter)
			}
			parameter = parameter[:slash]
			words = uint8(parsed)
		}
		value, ok := g.vals[parameter]
		if !ok || !value.isDesc || value.goVar == "" {
			panic("jitgen: control-flow-stable names unknown parameter " + parameter)
		}
		if g.refCounts[parameter] == 0 {
			// An annotation describes every source-level value that may cross a
			// back-edge. Specialization can erase a value entirely (StorageConst
			// does not inspect its record id), in which case reserving its ABI
			// register would only manufacture pressure in the emitted function.
			continue
		}
		g.storageInputHomes = append(g.storageInputHomes, storageInputHome{name: value.goVar, words: words})
	}

	g.emitBody(emitBodyConfig{
		useReturnPhiRegs: false,
		bbsDeclPrefix:    "scm.",
	})

	code = g.wDecl.String() + g.w.String()
	if g.storageMode {
		code = addScmPrefix(code)
	}
	code = injectBindRegCalls(code)
	return code, ""
}

func (g *codeGen) mapStorageScalarIndex(fn *ssa.Function) {
	if len(fn.Params) >= 2 && g.refCounts[fn.Params[1].Name()] == 0 {
		g.emit("ctx.FreeDesc(&idx)")
	} else if len(fn.Params) >= 2 {
		// CompileJITStorageGetValue enters through func(uint32) Scmer. Go's ABI
		// has therefore already canonicalized the record id in the low 32 bits;
		// treating it like an arbitrary int64 here would add two shifts (and,
		// under pressure, a spill) to every scalar read.
		g.emit("var idxInt JITValueDesc")
		g.emit("if idx.Loc == LocImm {")
		g.emit("\tidxInt = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(idx.Imm.Int())}")
		g.emit("} else if idx.Loc == LocRegPair {")
		g.emit("\tctx.FreeReg(idx.Reg)") // free ptr, keep aux (integer value)
		g.emit("\tidxInt = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: idx.Reg2}")
		g.emit("} else {")
		g.emit("\tidxInt = idx")
		g.emit("}")
		if g.multiBlock {
			// Scalar readers can branch before the last use of their row ID, too.
			// Share the stable ABI home protocol with bulk readers: a sibling
			// renderer must never inherit an input released by another arm.
			g.storageInputHomes = append(g.storageInputHomes, storageInputHome{name: "idxInt"})
		}
		g.vals[fn.Params[1].Name()] = genVal{goVar: "idxInt", isDesc: true, canonicalIntBits: 32}
	}
}

func canonicalIntegerConversionIsNoop(srcSigned bool, srcBits int, dstSigned bool, dstBits int) bool {
	if srcBits <= 0 || dstBits <= 0 {
		return false
	}
	// Integer conversions preserve the low 64 bits. A 64-bit destination needs
	// no further canonicalization regardless of signedness.
	if dstBits == 64 || dstBits == srcBits {
		return true
	}
	if dstBits < srcBits {
		return false
	}
	// Widening preserves an equally-signed value. Unsigned inputs also fit in a
	// wider signed destination, so their existing zero extension is canonical.
	return srcSigned == dstSigned || !srcSigned
}

// addScmPrefix adds "scm." prefix to scm package identifiers in generated code.
// This is needed when the generated code goes into the storage package.
func addScmPrefix(code string) string {
	// Words that need the scm. prefix — these are exported identifiers from the scm package
	scmIdents := map[string]bool{
		"JITValueDesc": true, "JITTypeUnknown": true, "JITContext": true,
		"Reg": true, "JITRegisterPlan": true, "JITRegisterSlot": true,
		"BBDescriptor": true,
		"LocNone":      true, "LocReg": true, "LocRegPair": true, "LocRegTriple": true,
		"LocStack": true, "LocStackPair": true, "LocStackTriple": true, "LocInputPair": true, "LocMem": true, "LocImm": true, "LocAny": true, "LocFlags": true, "LocFPReg": true,
		"NewInt": true, "NewFloat": true, "NewBool": true, "NewNil": true, "NewString": true,
		"NewFastDict": true, "NewFastDictValue": true,
		"Scmer": true, "GoFuncAddr": true, "JITBuildMergeClosure": true,
		"JITIntDiv": true, "JITEmitGoCallResults": true, "JITCloneScmerSlice": true, "JITAppendScmerSlice": true, "JITAppendScmerSliceCopy": true, "JITNewSliceCopy": true,
		"JITPanic":             true,
		"InvertJITCondition":   true,
		"JITPrepareScmerGoArg": true,
		"JITAtomicAddUint64":   true,
		"EnsureDesc":           true,
		"ConcatStrings":        true,
		"PrepareSerialProc":    true,
		"CondEqual":            true, "CondNotEqual": true, "CondSignedLess": true, "CondSignedGreater": true, "CondSignedLessOrEqual": true, "CondSignedGreaterOrEqual": true,
		"CondParity":        true,
		"CondUnsignedBelow": true, "CondUnsignedAboveOrEqual": true, "CondUnsignedBelowOrEqual": true, "CondUnsignedAbove": true,
		"RegRAX": true, "RegRBX": true, "RegRCX": true, "RegRDX": true,
		"RegRSI": true, "RegRDI": true, "RegRSP": true, "RegRBP": true,
		"RegR8": true, "RegR9": true, "RegR10": true, "RegR11": true,
		"RegR12": true, "RegR13": true, "RegR14": true, "RegR15": true,
		"RegX0": true, "RegX1": true, "RegX2": true, "RegX3": true, "RegX4": true, "RegX5": true,
	}
	// Map unexported tag constants to their exported equivalents
	scmTagMap := map[string]string{
		"tagNil": "scm.TagNil", "tagBool": "scm.TagBool", "tagInt": "scm.TagInt",
		"tagFloat": "scm.TagFloat", "tagString": "scm.TagString", "tagSymbol": "scm.TagSymbol",
		"tagSlice": "scm.TagSlice", "tagFastDict": "scm.TagFastDict", "tagDate": "scm.TagDate",
		"jitCopyScmerSlice": "scm.JITCopyScmerSlice",
	}

	var result strings.Builder
	i := 0
	for i < len(code) {
		// Try to match an identifier starting at position i
		if isIdentStart(code[i]) {
			j := i + 1
			for j < len(code) && isIdentCont(code[j]) {
				j++
			}
			word := code[i:j]
			// Only prefix if not already preceded by a dot (e.g., not part of x.NewInt)
			preceded := i > 0 && code[i-1] == '.'
			fieldKey := j < len(code) && code[j] == ':'
			if !preceded {
				if mapped, ok := scmTagMap[word]; ok {
					result.WriteString(mapped)
					i = j
					continue
				}
				if scmIdents[word] && !fieldKey {
					result.WriteString("scm.")
				}
			}
			result.WriteString(word)
			i = j
		} else {
			result.WriteByte(code[i])
			i++
		}
	}
	return result.String()
}

func isIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// computeRefCounts counts how many times each SSA value is referenced as an
// operand across all blocks of the function. Constants are excluded.
func computeRefCounts(fn *ssa.Function, reachability *ssaReachability) map[string]int {
	counts := map[string]int{}
	for _, block := range fn.Blocks {
		if !reachability.blocks[block] {
			continue
		}
		for _, instr := range block.Instrs {
			if value, ok := instr.(ssa.Value); ok && reachability.replacement(value) != value {
				continue
			}
			for index, op := range instr.Operands(nil) {
				if *op == nil || reachability.constant(*op) != nil {
					continue
				}
				if phi, ok := instr.(*ssa.Phi); ok && !reachability.incoming(phi.Block(), index) {
					continue
				}
				counts[reachability.replacement(*op).Name()]++
			}
		}
	}
	return counts
}

// computeDirectResultPayloads finds scalar SSA values whose NewBool/NewInt/
// NewFloat wrapper is returned directly. Those payloads can use the
// caller-selected Scmer aux register as their ALU target.
func computeDirectResultPayloads(fn *ssa.Function) map[string]string {
	result := map[string]string{}
	if fn == nil {
		return result
	}
	// A Declaration body commonly has nil/error guards before its successful
	// return. Inspect every block: restricting this analysis to entry block made
	// precisely those wrappers lose the caller-selected result register.
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			ret, ok := instr.(*ssa.Return)
			if !ok || len(ret.Results) != 1 {
				continue
			}
			call, ok := ret.Results[0].(*ssa.Call)
			if !ok || len(call.Call.Args) != 1 {
				continue
			}
			callee := call.Call.StaticCallee()
			if callee == nil {
				continue
			}
			marker := ""
			switch callee.Name() {
			case "NewBool":
				marker = "_newbool"
			case "NewInt":
				marker = "_newint"
			case "NewFloat":
				marker = "_newfloat"
			}
			if marker != "" {
				producer, ok := call.Call.Args[0].(ssa.Instruction)
				if ok && producer.Block() == ret.Block() {
					result[call.Call.Args[0].Name()] = marker
				}
			}
		}
	}
	return result
}

func computeRawReturnPayloads(fn *ssa.Function) map[string]string {
	result := make(map[string]string)
	for _, block := range fn.Blocks {
		for _, instruction := range block.Instrs {
			returned, ok := instruction.(*ssa.Return)
			if !ok || len(returned.Results) != 1 {
				continue
			}
			producer, ok := returned.Results[0].(ssa.Instruction)
			if ok && producer.Block() == returned.Block() {
				result[returned.Results[0].Name()] = "_raw"
			}
		}
	}
	return result
}

// emitAllocResultAwareReg chooses the caller's requested scalar payload
// register when it cannot alias a still-live operand. The final EmitMake*
// remains unconditional; its architecture-specific register move is a no-op
// for this placement and materializes other destination forms normally.
func (g *codeGen) emitAllocResultAwareReg(dstVar, targetVar, indent string, direct bool, planned plannedRegisterTarget, excludes ...string) {
	if !direct && planned.reg == "" {
		g.emit("%s%s := ctx.AllocRegExcept(%s)", indent, dstVar, strings.Join(excludes, ", "))
		return
	}
	g.emit("%svar %s %s", indent, dstVar, g.regTypeName())
	if planned.reg != "" {
		condition := planned.available
		for _, exclude := range excludes {
			if !planned.aliases[exclude] {
				condition += " && " + planned.reg + " != " + exclude
			}
		}
		g.emit("%sif %s {", indent, condition)
		g.emit("%s\t%s = %s", indent, dstVar, planned.reg)
	}
	if direct {
		condition := "result.Loc == LocRegPair"
		for _, exclude := range excludes {
			condition += " && result.Reg2 != " + exclude
		}
		if planned.reg != "" {
			g.emit("%s} else if %s {", indent, condition)
		} else {
			g.emit("%sif %s {", indent, condition)
		}
		g.emit("%s\t%s = result.Reg2", indent, dstVar)
		g.emit("%s\t%s = true", indent, targetVar)
		g.emit("%s} else {", indent)
	} else {
		g.emit("%s} else {", indent)
	}
	g.emit("%s\t%s = ctx.AllocRegExcept(%s)", indent, dstVar, strings.Join(excludes, ", "))
	g.emit("%s}", indent)
}

// emitAllocResultAwareRegLazyOperand keeps right in its current location. A
// preferred fixed result must not overwrite a register operand. The ordinary
// allocator also protects a register operand, while an existing stack operand
// stays unmaterialized for the final instruction selector.
func (g *codeGen) emitAllocResultAwareRegLazyOperand(dstVar, targetVar, indent string, direct bool, planned plannedRegisterTarget, right string, excludes ...string) {
	if !direct && planned.reg == "" {
		g.emit("%s%s := ctx.AllocRegExceptOperand(&%s, %s)", indent, dstVar, right, strings.Join(excludes, ", "))
		return
	}
	g.emit("%svar %s %s", indent, dstVar, g.regTypeName())
	if planned.reg != "" {
		condition := planned.available + " && (" + right + ".Loc != LocReg || " + planned.reg + " != " + right + ".Reg)"
		for _, exclude := range excludes {
			if !planned.aliases[exclude] {
				condition += " && " + planned.reg + " != " + exclude
			}
		}
		g.emit("%sif %s {", indent, condition)
		g.emit("%s\t%s = %s", indent, dstVar, planned.reg)
	}
	if direct {
		condition := "result.Loc == LocRegPair && (" + right + ".Loc != LocReg || result.Reg2 != " + right + ".Reg)"
		for _, exclude := range excludes {
			condition += " && result.Reg2 != " + exclude
		}
		if planned.reg != "" {
			g.emit("%s} else if %s {", indent, condition)
		} else {
			g.emit("%sif %s {", indent, condition)
		}
		g.emit("%s\t%s = result.Reg2", indent, dstVar)
		g.emit("%s\t%s = true", indent, targetVar)
		g.emit("%s} else {", indent)
	} else {
		g.emit("%s} else {", indent)
	}
	g.emit("%s\t%s = ctx.AllocRegExceptOperand(&%s, %s)", indent, dstVar, right, strings.Join(excludes, ", "))
	g.emit("%s}", indent)
}

func (g *codeGen) emitAllocBooleanResultReg(dstVar, targetVar, indent, directMarker string, excludes ...string) {
	if directMarker == "" {
		g.emit("%s%s := ctx.AllocRegExcept(%s)", indent, dstVar, strings.Join(excludes, ", "))
		return
	}
	targetReg := "result.Reg2"
	targetLoc := "LocRegPair"
	if directMarker == "_raw" {
		targetReg = "result.Reg"
		targetLoc = "LocReg"
	}
	condition := "result.Loc == " + targetLoc
	for _, exclude := range excludes {
		condition += " && " + targetReg + " != " + exclude
	}
	g.emit("%svar %s %s", indent, dstVar, g.regTypeName())
	g.emit("%sif %s {", indent, condition)
	g.emit("%s\t%s = %s", indent, dstVar, targetReg)
	g.emit("%s\t%s = true", indent, targetVar)
	g.emit("%s} else {", indent)
	g.emit("%s\t%s = ctx.AllocRegExcept(%s)", indent, dstVar, strings.Join(excludes, ", "))
	g.emit("%s}", indent)
}

// useOperand decrements the refcount of an SSA value and emits FreeDesc when it reaches zero.
func (g *codeGen) useOperand(name string) {
	// Resolve aliases (from Convert no-ops): redirect to canonical SSA name
	if alias, ok := g.ssaAliases[name]; ok {
		name = alias
	}
	if g.crossBlockValues[name] {
		return
	}
	count, ok := g.refCounts[name]
	if !ok {
		return
	}
	count--
	g.refCounts[name] = count
	if count > 0 {
		return
	}
	gv, ok := g.vals[name]
	if !ok || !gv.isDesc || gv.goVar == "" {
		return
	}
	// Don't free markers or special values. The If emitters release their
	// short-lived LocFlags carrier immediately after emitting the Jcc.
	if gv.marker != "" {
		return
	}
	// Don't free field-cached values — their register is shared across
	// multiple SSA values and must stay alive for the duration.
	for _, cached := range g.fieldCache {
		if cached.goVar == gv.goVar {
			return
		}
	}
	g.emit("ctx.FreeDesc(&%s)", gv.goVar)
}

// keepAliveForMarker bumps the refcount of a marker argument (NewInt, NewFloat,
// NewBool) so that freeDeadOperands at the Call site doesn't free the argument's
// register. The register is later freed by the Return handler.
func (g *codeGen) keepAliveForMarker(arg ssa.Value) {
	if _, isConst := arg.(*ssa.Const); isConst {
		return
	}
	argName := arg.Name()
	if alias, ok := g.ssaAliases[argName]; ok {
		argName = alias
	}
	g.refCounts[argName]++
}

// freeDeadOperands decrements refcounts for all operands of an instruction
// and emits FreeDesc for any that reached zero.
func (g *codeGen) freeDeadOperands(instr ssa.Instruction) {
	if value, ok := instr.(ssa.Value); ok && g.reachability.replacement(value) != value {
		return
	}
	// Skip IndexAddr: it doesn't emit code (just creates a marker).
	// The actual code is deferred to the UnOp handler; freeing here would
	// release registers before the code that uses them is emitted.
	if _, isIdx := instr.(*ssa.IndexAddr); isIdx {
		return
	}
	// Skip FieldAddr: same pattern — just creates a marker, code emitted in UnOp.
	if _, isFA := instr.(*ssa.FieldAddr); isFA {
		return
	}
	// Skip Phi: phi edge operands are consumed by emitPhiMov (which calls
	// useOperand), not here. Decrementing here would prematurely reduce
	// refcounts for back-edge values before they are produced, causing
	// destructive ALU ops to consume values still needed by phi stores.
	if _, isPhi := instr.(*ssa.Phi); isPhi {
		return
	}
	// Skip Return: any cleanup emitted after a return statement would be
	// unreachable in generated Go code and may break compilation.
	if _, isRet := instr.(*ssa.Return); isRet {
		return
	}
	for _, op := range instr.Operands(nil) {
		if *op == nil {
			continue
		}
		if _, isConst := (*op).(*ssa.Const); isConst {
			continue
		}
		g.useOperand(g.rewriteSSAValue(*op).Name())
	}
}

// resetAllPhiDescsToStack restores every phi descriptor to its canonical home
// at BB-renderer entry. "Canonical" means the location written by predecessor
// edge code in the final machine program; it does not mean that the descriptor
// owns a register in the one-pass allocator yet.
//
// Renderer closures are invoked in code-generation order, not runtime control-
// flow order. A descriptor may therefore still contain the register/spill state
// left by whichever sibling renderer happened to be generated first. Resetting
// removes that order dependency. Register homes deliberately use ID 0 here:
// ownership becomes valid only for a phi in the BB where that phi is live.
func (g *codeGen) resetAllPhiDescsToStack() {
	phiNames := make([]string, 0, len(g.phiRegs))
	for phiName := range g.phiRegs {
		phiNames = append(phiNames, phiName)
	}
	sort.Slice(phiNames, func(i, j int) bool {
		left, leftErr := strconv.Atoi(g.phiRegs[phiNames[i]])
		right, rightErr := strconv.Atoi(g.phiRegs[phiNames[j]])
		if leftErr == nil && rightErr == nil && left != right {
			return left < right
		}
		return phiNames[i] < phiNames[j]
	})
	for _, phiName := range phiNames {
		phiOff := g.phiRegs[phiName]
		gv, ok := g.vals[phiName]
		if !ok || !gv.isDesc {
			// Phi descriptors are declared lazily when lowering the phi
			// instruction itself. Skip unseen phis here to avoid generating
			// unused temporary declarations in functions where some phi values
			// are not materialized on a given path.
			continue
		}
		phiTag := g.phiTypeTag[phiName]
		if phiTag == "" {
			phiTag = "JITTypeUnknown"
		}
		stackOff := "int32(" + phiOff + ")"
		if g.phiFrameFixup != "" {
			stackOff = "int32(" + g.phiFrameFixup + ")+" + stackOff
		}
		if g.phiTriple[phiName] {
			g.emit("%s = JITValueDesc{Loc: LocStackTriple, Type: %s, StackOff: %s}", gv.goVar, phiTag, stackOff)
		} else if g.phiPair[phiName] {
			g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: %s, StackOff: %s}", gv.goVar, phiTag, stackOff)
		} else {
			registerClass := g.registerPlan.classByValue[phiName]
			if home, available, planned := g.phiRegisterHome(phiName); planned {
				g.emit("if %s {", available)
				if registerClass == "JITRegisterClassFP" {
					g.emit("\t%s = JITValueDesc{Loc: LocFPReg, Type: %s, RegClass: JITRegisterClassFP, Reg: %s, ID: 0}", gv.goVar, phiTag, home)
				} else {
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: %s, Reg: %s, ID: 0}", gv.goVar, phiTag, home)
				}
				g.emit("} else {")
				if registerClass == "JITRegisterClassFP" {
					g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: %s, RegClass: JITRegisterClassFP, StackOff: %s}", gv.goVar, phiTag, stackOff)
				} else {
					g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: %s, StackOff: %s}", gv.goVar, phiTag, stackOff)
				}
				g.emit("}")
			} else {
				if registerClass == "JITRegisterClassFP" {
					g.emit("%s = JITValueDesc{Loc: LocStack, Type: %s, RegClass: JITRegisterClassFP, StackOff: %s}", gv.goVar, phiTag, stackOff)
				} else {
					g.emit("%s = JITValueDesc{Loc: LocStack, Type: %s, StackOff: %s}", gv.goVar, phiTag, stackOff)
				}
			}
		}
	}
}

// bindActivePhiRegisterHomes establishes spill ownership for the phi values
// which are live at the current basic-block entry. A physical home is a stable
// location, not a permanent descriptor owner: graph coloring intentionally
// lets non-overlapping phis reuse a color. Binding every function phi at every
// BB entry would therefore attach the register to an arbitrary inactive value,
// and a later spill/free would update the wrong descriptor.
//
// resetAllPhiDescsToStack marks register-home descriptors as borrowed (ID 0) so
// injectBindRegCalls leaves them alone. This function is the sole transition
// from that declarative placement to active allocator ownership.
func (g *codeGen) bindActivePhiRegisterHomes(bbIdx int) {
	for _, phi := range g.blockPhis(bbIdx) {
		generated, ok := g.vals[phi.Name()]
		if !ok || !generated.isDesc || generated.goVar == "" {
			continue
		}
		if home, available, planned := g.phiRegisterHome(phi.Name()); planned {
			g.emit("if %s && %s.Loc == LocReg {", available, generated.goVar)
			g.emit("\tctx.BindReg(%s, &%s)", home, generated.goVar)
			g.emit("}")
		}
	}
}

// initBlockPhiDescs creates any phi descriptor not already declared by an
// earlier block. Other descriptors are shared closure locals, so an immediate
// renderer call sees the predecessor's current state without an overlay copy.
// Sibling rendering must restore those locals and allocator metadata together.
func (g *codeGen) initBlockPhiDescs(bbIdx int) {
	phis := g.blockPhis(bbIdx)
	for phiIdx, phi := range phis {
		phiOff := g.phiSlotOffExpr(bbIdx, phiIdx)
		stackOff := "int32(" + phiOff + ")"
		if g.phiFrameFixup != "" {
			stackOff = "int32(" + g.phiFrameFixup + ")+" + stackOff
		}
		gv, ok := g.vals[phi.Name()]
		if !ok || !gv.isDesc {
			dv := g.allocDesc()
			phiTag := g.phiTypeTag[phi.Name()]
			if phiTag == "" {
				phiTag = "JITTypeUnknown"
			}
			if g.phiTriple[phi.Name()] {
				g.emit("%s := JITValueDesc{Loc: LocStackTriple, Type: %s, StackOff: %s}", dv, phiTag, stackOff)
			} else if g.phiPair[phi.Name()] {
				g.emit("%s := JITValueDesc{Loc: LocStackPair, Type: %s, StackOff: %s}", dv, phiTag, stackOff)
			} else {
				g.emit("%s := JITValueDesc{Loc: LocStack, Type: %s, StackOff: %s}", dv, phiTag, stackOff)
			}
			gv = genVal{goVar: dv, isDesc: true}
			if signed, bits, integer := intTypeInfo(phi.Type()); integer {
				// Every incoming edge is normalized by emitPhiMov. The phi home
				// therefore preserves the same canonical machine representation.
				gv.canonicalIntBits = bits
				gv.canonicalIntSigned = signed
			}
			if g.phiTriple[phi.Name()] {
				gv.marker = "_slice"
				gv.pinAcrossBlock = true
			}
			g.vals[phi.Name()] = gv
		}
	}
}

// ssaValueUsesRemaining returns how many remaining uses an SSA value has.
func (g *codeGen) ssaValueUsesRemaining(name string) int {
	if alias, ok := g.ssaAliases[name]; ok {
		name = alias
	}
	if count, ok := g.refCounts[name]; ok {
		return count
	}
	return 0
}

func (g *codeGen) stabilizeCrossBlockValue(instr ssa.Instruction) {
	if value, ok := instr.(ssa.Value); ok && g.reachability.replacement(value) != value {
		return
	}
	value, ok := instr.(ssa.Value)
	if !ok || value.Referrers() == nil || instr.Block() == nil {
		return
	}
	if phi, ok := value.(*ssa.Phi); ok {
		if _, _, planned := g.phiRegisterHome(phi.Name()); planned {
			return
		}
	}
	if producer, ok := value.(*ssa.BinOp); ok && g.plannedPhiTarget(producer).reg != "" {
		return
	}
	crossesBlock := false
	for _, ref := range *value.Referrers() {
		if ref.Block() != nil && ref.Block() != instr.Block() {
			crossesBlock = true
			break
		}
	}
	if !crossesBlock {
		return
	}
	if g.storageRoot == value.Parent() && g.storageRoot.Name() == "GetValue" && crossBlockValueHasSinglePredecessorConsumer(value) {
		// A value used only in one direct successor cannot be observed without
		// executing this producer. The sibling edge skips both the consumer and
		// the value, so retaining its register is a complete machine-level
		// contract; no join or backedge needs a canonical stack location. This is
		// the common load -> classify -> return-value shape of typed getters.
		return
	}
	generated, ok := g.vals[value.Name()]
	if !ok || !generated.isDesc || generated.goVar == "" {
		return
	}
	if generated.marker == "_dynamic_variadic_element" {
		panic(fmt.Sprintf("dynamic variadic element crosses a control-flow edge: %s", value))
	}
	g.emit("ctx.StabilizeDescForControlFlow(&%s)", generated.goVar)
	if g.forceLegacyCFG {
		if _, phi := value.(*ssa.Phi); !phi {
			home := g.allocTemp("inlineHome")
			g.emit("%s := %s", home, generated.goVar)
			g.emit("%s.ID = 0", home)
			g.inlineHomes = append(g.inlineHomes, descSnapshot{desc: generated.goVar, snap: home})
		}
	}
}

func crossBlockValueHasSinglePredecessorConsumer(value ssa.Value) bool {
	producer, ok := value.(ssa.Instruction)
	if !ok || producer.Block() == nil || value.Referrers() == nil || len(*value.Referrers()) == 0 {
		return false
	}
	var consumer *ssa.BasicBlock
	for _, ref := range *value.Referrers() {
		if ref.Block() == nil || ref.Block() == producer.Block() {
			continue
		}
		if consumer == nil {
			consumer = ref.Block()
		} else if consumer != ref.Block() {
			return false
		}
	}
	if consumer == nil || len(consumer.Preds) != 1 || consumer.Preds[0] != producer.Block() {
		return false
	}
	// A direct loop backedge has one predecessor as well, but the register then
	// describes a different dynamic iteration. Only forward-dominated consumers
	// may inherit the producer's one-shot register location.
	return producer.Block().Dominates(consumer) && !consumer.Dominates(producer.Block())
}

func ssaValueCrossesControlFlow(value ssa.Value) bool {
	instr, ok := value.(ssa.Instruction)
	if !ok || instr.Block() == nil || value.Referrers() == nil {
		return false
	}
	for _, ref := range *value.Referrers() {
		if ref.Block() != nil && ref.Block() != instr.Block() {
			return true
		}
	}
	return false
}

// usedByOutgoingPhi reports whether SSA value `name` appears as a phi edge
// operand on any outgoing edge of the current basic block.
func (g *codeGen) usedByOutgoingPhi(name string) bool {
	if g.fn == nil || g.curBlock < 0 || g.curBlock >= len(g.fn.Blocks) {
		return false
	}
	if alias, ok := g.ssaAliases[name]; ok {
		name = alias
	}
	cur := g.fn.Blocks[g.curBlock]
	for _, succ := range cur.Succs {
		for _, instr := range succ.Instrs {
			phi, ok := instr.(*ssa.Phi)
			if !ok {
				break
			}
			for i, pred := range succ.Preds {
				if pred.Index != g.curBlock {
					continue
				}
				edge := phi.Edges[i]
				if edge == nil {
					continue
				}
				if c, isConst := edge.(*ssa.Const); isConst && c != nil {
					continue
				}
				edgeName := edge.Name()
				if alias, ok := g.ssaAliases[edgeName]; ok {
					edgeName = alias
				}
				if edgeName == name {
					return true
				}
			}
		}
	}
	return false
}

// flushPhiProtections emits UnprotectReg for all phi-loaded registers
// collected during the current block's Phi instructions.
// Phi registers are protected during loading to prevent mutual eviction and
// to keep them live until the block body starts.
func (g *codeGen) flushPhiProtections() {
	for _, rv := range g.phiProtectedRegVars {
		g.emit("ctx.UnprotectReg(%s)", rv)
	}
	g.phiProtectedRegVars = nil
}

// emitGoCallScmer1 emits a 1-arg Go call returning Scmer and copies the
// returned pair into fresh registers so operand cleanup cannot free it via
// register aliasing with call inputs.
func (g *codeGen) emitInstrLegacy(instr ssa.Instruction) {
	// When we encounter the first non-Phi instruction in a block,
	// unprotect all phi-loaded registers. The protection was only needed
	// to prevent mutual spilling during the phi load sequence.
	if _, isPhi := instr.(*ssa.Phi); !isPhi && len(g.phiProtectedRegVars) > 0 {
		g.flushPhiProtections()
	}

	val, isVal := instr.(ssa.Value)
	name := ""
	if isVal {
		name = val.Name()
	}

	switch v := instr.(type) {
	case *ssa.Extract:
		tuple := g.lookup(v.Tuple)
		if v.Index < 0 || v.Index >= len(tuple.tuple) {
			panic(fmt.Sprintf("Extract index %d outside tuple of %d values", v.Index, len(tuple.tuple)))
		}
		g.vals[name] = tuple.tuple[v.Index]
	case *ssa.Lookup:
		container := g.lookup(v.X)
		fieldExpr := strings.TrimPrefix(container.marker, "_globalvalue:")
		mapType, isMap := v.X.Type().Underlying().(*types.Map)
		key, isConst := v.Index.(*ssa.Const)
		keyExpr, keyOK := g.staticConstExpr(key, func() types.Type {
			if isMap {
				return mapType.Key()
			}
			return nil
		}())
		if fieldExpr == container.marker || !isMap || !isConst || !keyOK || !isScmerType(mapType.Elem()) {
			if isMap && strings.HasPrefix(container.marker, "_globalvalue:") {
				globalMap := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func() %s { return %s }), nil, 1)", globalMap, g.sourceTypeExpr(v.X.Type()), strings.TrimPrefix(container.marker, "_globalvalue:"))
				container = genVal{goVar: globalMap, isDesc: true, marker: "_gomap"}
			}
			if !isMap || !container.isDesc || container.goVar == "" {
				panic(fmt.Sprintf("Lookup: %s (map=%t marker=%q desc=%t var=%q)", v, isMap, container.marker, container.isDesc, container.goVar))
			}
			keyValue := g.resolveValue(v.Index)
			valueWords := goCallWordCount(mapType.Elem())
			if valueWords < 1 || valueWords > 3 {
				panic(fmt.Sprintf("Lookup result has unsupported ABI shape: %s", v))
			}
			mapExpr := g.sourceTypeExpr(v.X.Type())
			keyExpr := g.sourceTypeExpr(mapType.Key())
			valueExpr := g.sourceTypeExpr(mapType.Elem())
			valueMarker := ""
			if isScmerType(mapType.Elem()) {
				valueMarker = "_scmer_struct"
			} else if _, ok := mapType.Elem().Underlying().(*types.Slice); ok {
				valueMarker = "_slice"
			} else if basic, ok := mapType.Elem().Underlying().(*types.Basic); ok && basic.Kind() == types.String {
				valueMarker = "_gostring"
			}
			if v.CommaOk {
				results := g.allocTemp("lookupResults")
				valueDesc := g.allocDesc()
				okDesc := g.allocDesc()
				g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(func(m %s, k %s) (%s, bool) { value, ok := m[k]; return value, ok }), []JITValueDesc{%s, %s})", results, mapExpr, keyExpr, valueExpr, container.goVar, keyValue.goVar)
				g.emit("%s := %s[0]", valueDesc, results)
				g.emit("_ = %s", valueDesc)
				g.emit("%s := %s[1]", okDesc, results)
				g.emit("ctx.EmitAndRegImm32(%s.Reg, 1)", okDesc)
				g.emit("%s.Type = tagBool", okDesc)
				g.vals[name] = genVal{tuple: []genVal{{goVar: valueDesc, isDesc: true, marker: valueMarker}, {goVar: okDesc, isDesc: true}}}
			} else {
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(m %s, k %s) %s { return m[k] }), []JITValueDesc{%s, %s}, %d)", dv, mapExpr, keyExpr, valueExpr, container.goVar, keyValue.goVar, valueWords)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: valueMarker}
			}
			break
		}
		valueVar := g.allocTemp("globalLookup")
		valueDesc := g.allocDesc()
		if v.CommaOk {
			okVar := g.allocTemp("globalLookupOK")
			okDesc := g.allocDesc()
			g.emit("%s, %s := %s[%s]", valueVar, okVar, fieldExpr, keyExpr)
			g.emit("ctx.TrackImm(%s)", valueVar)
			g.emit("%s := JITValueDesc{Loc: LocImm, Type: %s.GetTag(), Imm: %s, Rooted: true}", valueDesc, valueVar, valueVar)
			g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s), NoHeapPointer: true}", okDesc, okVar)
			g.vals[name] = genVal{tuple: []genVal{{goVar: valueDesc, isDesc: true}, {goVar: okDesc, isDesc: true}}}
		} else {
			g.emit("%s := %s[%s]", valueVar, fieldExpr, keyExpr)
			g.emit("ctx.TrackImm(%s)", valueVar)
			g.emit("%s := JITValueDesc{Loc: LocImm, Type: %s.GetTag(), Imm: %s, Rooted: true}", valueDesc, valueVar, valueVar)
			g.vals[name] = genVal{goVar: valueDesc, isDesc: true, marker: "_knownimm"}
		}

	case *ssa.Index:
		src := g.resolveValue(v.X)
		_, sourceIsSlice := v.X.Type().Underlying().(*types.Slice)
		sourceBasic, sourceIsBasic := v.X.Type().Underlying().(*types.Basic)
		sourceIsString := sourceIsBasic && sourceBasic.Kind() == types.String
		if src.goVar == "" || !src.isDesc || (!sourceIsSlice && !sourceIsString) {
			panic(fmt.Sprintf("Index: %s (source=%s marker=%q desc=%t goVar=%q)", v, v.X.Name(), src.marker, src.isDesc, src.goVar))
		}
		elem := func() types.Type {
			switch aggregate := v.X.Type().Underlying().(type) {
			case *types.Slice:
				return aggregate.Elem()
			case *types.Array:
				return aggregate.Elem()
			case *types.Basic:
				if aggregate.Kind() == types.String {
					return types.Typ[types.Uint8]
				}
			}
			return nil
		}()
		if elem == nil || !isByteType(elem) {
			panic(fmt.Sprintf("Index of unsupported element type: %s", v))
		}
		idx := g.resolveValue(v.Index)
		address := g.allocDesc()
		value := g.allocDesc()
		valueReg := g.allocReg()
		if sourceIsString {
			g.emit("ctx.EnsureGoStringHeader(&%s)", src.goVar)
		}
		g.emit("%s := ctx.EmitSliceElementAddress(&%s, &%s, 1)", address, src.goVar, idx.goVar)
		g.emit("ctx.EnsureDesc(&%s)", address)
		g.emit("%s := ctx.AllocRegExcept(%s.Reg)", valueReg, address)
		g.emit("ctx.EmitMovRegMemB(%s, %s.Reg, 0)", valueReg, address)
		g.emit("ctx.FreeDesc(&%s)", address)
		g.emit("%s := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s, NoHeapPointer: true}", value, valueReg)
		g.emit("ctx.BindReg(%s, &%s)", valueReg, value)
		g.vals[name] = genVal{goVar: value, isDesc: true}

	case *ssa.IndexAddr:
		if src := g.vals[v.X.Name()]; src.marker == "_variadic_args" {
			if c, ok := v.Index.(*ssa.Const); ok {
				idx, ok := constInt64Value(c.Value)
				if !ok {
					panic(fmt.Sprintf("IndexAddr expects int constant index: %s", c))
				}
				g.vals[name] = genVal{argIdx: int(idx), virtualArgs: src.virtualArgs}
			} else {
				idxVal := g.resolveValue(v.Index)
				g.vals[name] = genVal{argIdx: -1, argIdxVar: idxVal.goVar, virtualArgs: src.virtualArgs}
			}
		} else if src := g.vals[v.X.Name()]; src.marker == "_goarrayptr" {
			idx := g.resolveValue(v.Index)
			arrayType := v.X.Type().Underlying().(*types.Pointer).Elem()
			elemType := v.Type().Underlying().(*types.Pointer).Elem()
			g.vals[name] = genVal{goVar: src.goVar, argIdxVar: idx.goVar, marker: "_goarrayelem", aggregateType: arrayType, fieldType: elemType}
		} else if _, isGlobal := v.X.(*ssa.Global); isGlobal {
			// IndexAddr on a global array/slice (e.g. &pow10f[idx])
			globalName, resolved := g.globalSourceExpr(v.X.(*ssa.Global))
			if !resolved {
				panic(fmt.Sprintf("IndexAddr on inaccessible global: %s", v))
			}
			idxVal := g.resolveValue(v.Index)
			elemType := v.Type().Underlying().(*types.Pointer).Elem().Underlying()
			elemSize := elemSizeOf(elemType)
			idxSSAName := ""
			if _, isConst := v.Index.(*ssa.Const); !isConst {
				idxSSAName = v.Index.Name()
			}
			g.vals[name] = genVal{argIdx: -1, argIdxVar: idxVal.goVar,
				marker: fmt.Sprintf("_globaladdr:%d:%s", elemSize, globalName), deferredIndexSSA: idxSSAName}
		} else {
			// IndexAddr on a local slice (e.g. from Slice() or FieldAddr)
			src := g.vals[v.X.Name()]
			if src.marker == "_stackslice" {
				idx, ok := v.Index.(*ssa.Const)
				if !ok {
					panic(fmt.Sprintf("dynamic IndexAddr on local stack slice: %s", v))
				}
				idxValue, ok := constInt64Value(idx.Value)
				if !ok || idxValue < 0 || idxValue >= int64(src.stackLen) {
					panic(fmt.Sprintf("invalid IndexAddr on local stack slice: %s", v))
				}
				elemType := v.Type().Underlying().(*types.Pointer).Elem()
				elemSize := targetSizes.Sizeof(elemType)
				g.vals[name] = genVal{
					marker:     fmt.Sprintf("_stackaddr:%d", elemSize),
					offsetExpr: fmt.Sprintf("int32(%s)+int32(%d)", src.stackBase, idxValue*elemSize),
				}
			} else if strings.HasPrefix(src.marker, "_stackarray:") {
				parts := strings.Split(src.marker, ":")
				if len(parts) != 3 {
					panic(fmt.Sprintf("malformed stack array marker: %q", src.marker))
				}
				elemSize, err := strconv.ParseInt(parts[1], 10, 64)
				if err != nil {
					panic(fmt.Sprintf("malformed stack array element size: %q", src.marker))
				}
				idx, ok := v.Index.(*ssa.Const)
				if !ok {
					panic(fmt.Sprintf("dynamic IndexAddr on local stack array: %s", v))
				}
				idxValue, ok := constInt64Value(idx.Value)
				if !ok {
					panic(fmt.Sprintf("non-integer IndexAddr on local stack array: %s", v))
				}
				g.vals[name] = genVal{
					marker:     fmt.Sprintf("_stackaddr:%d", elemSize),
					offsetExpr: fmt.Sprintf("int32(%s)+int32(%d)", src.goVar, idxValue*elemSize),
				}
			} else if strings.HasPrefix(src.marker, "_fieldaddr:array:") {
				// Direct indexing on receiver array field address, e.g. &s.thresholds[i].
				idxVal := g.resolveValue(v.Index)
				elemType := v.Type().Underlying().(*types.Pointer).Elem().Underlying()
				elemSize := elemSizeOf(elemType)
				baseDesc := g.allocDesc()
				baseReg := g.allocReg()
				g.emit("var %s JITValueDesc", baseDesc)
				g.emit("%s := ctx.AllocReg()", baseReg)
				g.emit("if thisptr.Loc == LocImm {")
				g.emit("\tctx.EmitMovRegImm64(%s, uint64(uintptr(thisptr.Imm.Int()) + %s))", baseReg, src.offsetExpr)
				g.emit("} else {")
				g.emit("\tctx.EmitMovRegReg(%s, thisptr.Reg)", baseReg)
				g.emit("\tctx.EmitAddRegImm32(%s, int32(%s))", baseReg, src.offsetExpr)
				g.emit("}")
				g.emit("%s = JITValueDesc{Loc: LocReg, Reg: %s, GoArray: true, RelocatablePointer: true}", baseDesc, baseReg)
				idxSSAName := ""
				if _, isConst := v.Index.(*ssa.Const); !isConst {
					idxSSAName = v.Index.Name()
				}
				g.vals[name] = genVal{argIdx: -1, argIdxVar: idxVal.goVar,
					marker: fmt.Sprintf("_sliceaddr:%d:%s", elemSize, baseDesc), deferredIndexSSA: idxSSAName}
			} else if src.marker == "_slice" {
				// src.goVar is a JITValueDesc with Reg=data_ptr
				idxVal := g.resolveValue(v.Index)
				// Determine element size from pointed-to type
				elemType := v.Type().Underlying().(*types.Pointer).Elem().Underlying()
				elemSize := elemSizeOf(elemType)
				idxSSAName := ""
				if _, isConst := v.Index.(*ssa.Const); !isConst {
					idxSSAName = v.Index.Name()
				}
				g.vals[name] = genVal{argIdx: -1, argIdxVar: idxVal.goVar,
					marker: fmt.Sprintf("_sliceaddr:%d:%s", elemSize, src.goVar), deferredIndexSSA: idxSSAName}
			} else {
				panic(fmt.Sprintf("IndexAddr on non-parameter: %s (x=%s marker=%q isDesc=%v goVar=%s)", v, v.X.Name(), src.marker, src.isDesc, src.goVar))
			}
		}

	case *ssa.FieldAddr:
		// &s.field — struct field address (direct or nested)
		src := g.vals[v.X.Name()]
		globalExpr := ""
		if global, ok := v.X.(*ssa.Global); ok {
			var resolved bool
			globalExpr, resolved = g.globalSourceExpr(global)
			if !resolved {
				panic(fmt.Sprintf("FieldAddr on unresolved global: %s", v))
			}
		}

		// Extract field info from SSA types
		ptrType := v.X.Type().Underlying().(*types.Pointer)
		structType := ptrType.Elem().Underlying().(*types.Struct)
		field := structType.Field(v.Field)
		if field.Pkg() != nil && field.Pkg().Path() != g.topLevelPkgPath && !field.Exported() && !isScmerType(ptrType.Elem()) {
			panic(fmt.Sprintf("FieldAddr cannot name unexported external field: %s", v))
		}
		fieldName := field.Name()
		fieldType := field.Type().Underlying()

		// Determine the offset expression and struct type name for this field
		var offsetExpr string
		var cacheKey string
		var isImmutable bool
		localFieldAddr := false

		if globalExpr != "" {
			// Package globals are resolved by the generated emitter itself. This
			// preserves the symbolic field expression for constant map lookups.
		} else if !src.isDesc && (src.argIdx >= 0 || src.argIdxVar != "") && (fieldName == "ptr" || fieldName == "aux") {
			if src.argIdx < 0 {
				panic(fmt.Sprintf("dynamic variadic Scmer field address: %s", v))
			}
			base := g.allocDesc()
			g.emit("%s := %s[%d]", base, variadicArgs(src), src.argIdx)
			g.emit("%s.ID = 0", base)
			g.vals[name] = genVal{marker: "_descfield:" + fieldName + ":" + base}
			break
		} else if src.marker == "_storage_recv" {
			// Direct field of receiver
			tag := structType.Tag(v.Field)
			isImmutable = strings.Contains(tag, `jit:"immutable-after-finish"`)
			offsetExpr = fmt.Sprintf("unsafe.Offsetof((*%s)(nil).%s)", g.typeName, fieldName)
			cacheKey = fieldName
		} else if strings.HasPrefix(src.marker, "_fieldaddr:") || strings.HasPrefix(src.marker, "_fieldconst:") {
			// Nested field access: src is a pointer to a sub-struct within the top-level struct.
			// Cascade the offset: parent offset + inner field offset.
			// Compute inner field offset at jitgen time (handles unexported fields from external packages).
			sizes := targetSizes
			offsets := sizes.Offsetsof(fieldVarsOf(structType))
			innerOffset := offsets[v.Field]
			tag := structType.Tag(v.Field)
			isImmutable = strings.Contains(tag, `jit:"immutable-after-finish"`)
			offsetExpr = src.offsetExpr + fmt.Sprintf(" + %d", innerOffset)
			// Compound cache key from parent marker's field name
			parts := strings.SplitN(src.marker, ":", 3)
			parentField := parts[2]
			cacheKey = parentField + "." + fieldName
		} else if src.isDesc && (fieldName == "ptr" || fieldName == "aux") {
			// Descriptor-backed Scmer receiver (e.g. inlined methods with signature
			// like func (s Scmer) ...). Scmer is already split in JITValueDesc as
			// ptr+aux, so FieldAddr must reference descriptor halves, not thisptr.
			g.vals[name] = genVal{marker: "_descfield:" + fieldName + ":" + src.goVar}
			break
		} else if src.isDesc {
			// FieldAddr on a local pointer descriptor (non-receiver), e.g.
			// fd := a.FastDict(); &fd.Pairs
			sizes := targetSizes
			offsets := sizes.Offsetsof(fieldVarsOf(structType))
			innerOffset := offsets[v.Field]
			offsetExpr = fmt.Sprintf("%d", innerOffset)
			localFieldAddr = true
		} else {
			panic(fmt.Sprintf("FieldAddr on non-receiver: %s", v))
		}

		// Determine field size for the load instruction
		var sizeStr string
		var goTypeName string
		// Scmer is a two-word struct (ptr + aux), must be loaded as a pair.
		if isScmerType(field.Type()) {
			sizeStr = "scmer"
		} else {
			switch t := fieldType.(type) {
			case *types.Basic:
				goTypeName = t.Name()
				switch t.Kind() {
				case types.String:
					// Go strings have no capacity word.
					sizeStr = "string"
				case types.Bool, types.Uint8, types.Int8:
					sizeStr = "1"
				case types.Uint16, types.Int16:
					sizeStr = "2"
				case types.Uint32, types.Int32:
					sizeStr = "4"
				default:
					sizeStr = "8"
				}
			case *types.Slice:
				sizeStr = "slice"
			case *types.Array:
				// Keep array as addressable aggregate; indexed loads are lowered via IndexAddr.
				sizeStr = "array"
			case *types.Interface:
				// Go interfaces are the itab/type word followed by the data word.
				sizeStr = "interface"
			default:
				sizeStr = "8"
			}
		}

		// Create marker with offsetExpr
		if globalExpr != "" {
			g.vals[name] = genVal{marker: "_globalfield:" + globalExpr + "." + fieldName}
		} else if localFieldAddr {
			g.vals[name] = genVal{
				goVar:           src.goVar,
				marker:          "_fieldaddrlocal:" + sizeStr,
				offsetExpr:      offsetExpr,
				deferredBaseSSA: v.X.Name(),
				fieldBaseType:   ptrType.Elem(),
				fieldType:       field.Type(),
				fieldName:       fieldName,
			}
		} else if isImmutable && sizeStr == "scmer" {
			g.vals[name] = genVal{marker: "_fieldconst:scmer:" + cacheKey, offsetExpr: offsetExpr}
		} else if isImmutable && sizeStr == "slice" {
			g.vals[name] = genVal{marker: "_fieldconst:slice:" + cacheKey, offsetExpr: offsetExpr}
		} else if isImmutable && goTypeName != "" {
			g.vals[name] = genVal{marker: "_fieldconst:" + goTypeName + ":" + cacheKey, offsetExpr: offsetExpr}
		} else {
			g.vals[name] = genVal{marker: "_fieldaddr:" + sizeStr + ":" + cacheKey, offsetExpr: offsetExpr}
		}

	case *ssa.UnOp:
		if v.Op == token.SUB {
			src := g.resolveValue(v.X)
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", src.goVar)
			g.emit("\tif %s.Type == tagFloat {", src.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(-%s.Imm.Float())}", dv, src.goVar)
			g.emit("\t} else {")
			g.emit("\t\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(-%s.Imm.Int())}", dv, src.goVar)
			g.emit("\t}")
			g.emit("} else {")
			g.emit("\tif %s.Type == tagFloat {", src.goVar)
			negReg := g.allocReg()
			g.emit("\t\t%s := ctx.AllocRegExcept(%s.Reg)", negReg, src.goVar)
			g.emit("\t\tctx.EmitMovRegImm64(%s, 0)", negReg)
			g.emit("\t\tctx.EmitSubFloat64(%s, %s.Reg)", negReg, src.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s}", dv, negReg)
			g.emit("\t} else {")
			negIntReg := g.allocReg()
			g.emit("\t\t%s := ctx.AllocRegExcept(%s.Reg)", negIntReg, src.goVar)
			g.emit("\t\tctx.EmitMovRegImm64(%s, 0)", negIntReg)
			g.emit("\t\tctx.EmitSubInt64(%s, %s.Reg)", negIntReg, src.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, negIntReg)
			g.emit("\t}")
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.NOT {
			src := g.resolveValue(v.X)
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", src.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(!%s.Imm.Bool())}", dv, src.goVar)
			if !g.storageMode && g.ssaValueUsesRemaining(v.X.Name()) == 1 {
				g.emit("} else if ctx.hasBooleanFlags(%s) {", src.goVar)
				g.emit("\t%s = %s", dv, src.goVar)
				g.emit("\t%s.ID = 0", dv)
				g.emit("\t%s.Condition = InvertJITCondition(%s.Condition)", dv, dv)
				g.emit("\tctx.lazyFlags.Condition = %s.Condition", dv)
				g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
				g.emit("\t%s.Loc = LocNone", src.goVar)
			}
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", src.goVar)
			g.emit("\tnegReg := ctx.AllocReg()")
			g.emit("\tif %s.Loc == LocRegPair {", src.goVar)
			g.emit("\t\tctx.EmitMovRegReg(negReg, %s.Reg2)", src.goVar)
			g.emit("\t\tctx.EmitAndRegImm32(negReg, 1)")
			g.emit("\t\tctx.EmitCmpRegImm32(negReg, 0)")
			g.emit("\t\tctx.EmitSetcc(negReg, CondEqual)")
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: negReg}", dv)
			g.emit("\t} else if %s.Loc == LocReg {", src.goVar)
			g.emit("\t\tctx.EmitMovRegReg(negReg, %s.Reg)", src.goVar)
			g.emit("\t\tctx.EmitAndRegImm32(negReg, 1)")
			g.emit("\t\tctx.EmitCmpRegImm32(negReg, 0)")
			g.emit("\t\tctx.EmitSetcc(negReg, CondEqual)")
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: negReg}", dv)
			g.emit("\t} else {")
			g.emit("\t\tpanic(\"UnOp ! unsupported source location\")")
			g.emit("\t}")
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.MUL {
			src := g.vals[v.X.Name()]
			if global, ok := v.X.(*ssa.Global); ok {
				expr, resolved := g.globalSourceExpr(global)
				if !resolved {
					panic(fmt.Sprintf("unresolved global dereference: %s", v))
				}
				elemType := v.Type()
				words := goCallWordCount(elemType)
				if words == 0 && targetSizes.Sizeof(elemType) == 0 {
					g.vals[name] = genVal{marker: "_gozero", aggregateType: elemType}
					break
				}
				if words < 1 || words > 3 {
					panic(fmt.Sprintf("global dereference has unsupported ABI shape: %s", v))
				}
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func() %s { return %s }), nil, %d)", dv, g.sourceTypeExpr(elemType), expr, words)
				marker := ""
				switch elemType.Underlying().(type) {
				case *types.Slice:
					marker = "_slice"
				case *types.Map:
					marker = "_gomap"
				case *types.Signature:
					marker = "_gofunc_variadic"
				}
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: words > 1}
			} else if src.cellName != "" && src.marker != "_alloc" {
				if src.isDesc {
					copyDesc := g.allocDesc()
					g.emit("%s := %s", copyDesc, src.goVar)
					g.emit("_ = %s", copyDesc)
					src.goVar = copyDesc
				}
				src.cellName = ""
				src.cellScope = 0
				g.vals[name] = src
			} else if src.marker == "_goptr" {
				pointerType, ok := v.X.Type().Underlying().(*types.Pointer)
				if !ok {
					panic(fmt.Sprintf("aggregate pointer has non-pointer SSA type: %s", v))
				}
				switch pointerType.Elem().Underlying().(type) {
				case *types.Struct, *types.Array:
					g.vals[name] = genVal{goVar: src.goVar, isDesc: true, marker: "_aggregate_ptr", aggregateType: pointerType.Elem(), pinAcrossBlock: true}
				default:
					words := goCallWordCount(pointerType.Elem())
					if words < 1 || words > 3 {
						panic(fmt.Sprintf("unsupported pointer dereference ABI shape: %s", v))
					}
					dv := g.allocDesc()
					typeExpr := g.sourceTypeExpr(pointerType.Elem())
					g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(value *%s) %s { return *value }), []JITValueDesc{%s}, %d)", dv, typeExpr, typeExpr, src.goVar, words)
					marker := ""
					switch pointerType.Elem().Underlying().(type) {
					case *types.Slice:
						marker = "_slice"
					case *types.Map:
						marker = "_gomap"
					case *types.Signature:
						marker = "_gofunc_variadic"
					}
					g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: words > 1}
				}
			} else if strings.HasPrefix(src.marker, "_globalfield:") {
				g.vals[name] = genVal{marker: "_globalvalue:" + strings.TrimPrefix(src.marker, "_globalfield:")}
			} else if strings.HasPrefix(src.marker, "_descfield:") {
				// Deref of descriptor-backed Scmer field address.
				// marker format: "_descfield:<ptr|aux>:<descVar>"
				parts := strings.SplitN(src.marker, ":", 3)
				fieldName := parts[1]
				base := parts[2]
				dv := g.allocDesc()
				g.emit("var %s JITValueDesc", dv)
				g.emit("ctx.EnsureDesc(&%s)", base)
				g.emit("if %s.Loc == LocImm {", base)
				if fieldName == "ptr" {
					g.emit("\tptrWord, _ := %s.Imm.RawWords()", base)
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(ptrWord))}", dv)
				} else {
					g.emit("\t_, auxWord := %s.Imm.RawWords()", base)
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(auxWord))}", dv)
				}
				g.emit("} else {")
				g.emit("\tif %s.Loc != LocRegPair { panic(\"jitgen: desc field base is not LocRegPair\") }", base)
				rv := g.allocReg()
				g.emit("\t%s := ctx.AllocReg()", rv)
				if fieldName == "ptr" {
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", rv, base)
				} else {
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg2)", rv, base)
				}
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, rv)
				g.emit("}")
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else if strings.HasPrefix(src.marker, "_fieldaddrlocal:") {
				// Deref of FieldAddr on a local pointer descriptor (non-receiver).
				parts := strings.SplitN(src.marker, ":", 2) // "_fieldaddrlocal", size
				sizeStr := parts[1]
				base := src.goVar
				dv := g.allocDesc()
				g.emit("var %s JITValueDesc", dv)
				g.emit("ctx.EnsureDesc(&%s)", base)
				g.emit("if %s.Loc == LocImm {", base)
				g.emit("\tfieldAddr := uintptr(%s.Imm.Int()) + %s", base, src.offsetExpr)
				switch sizeStr {
				case "scmer":
					ptrReg := g.allocReg()
					auxReg := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", auxReg, ptrReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", ptrReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+8)", auxReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, ptrReg, auxReg)
				case "1":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem8(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "2":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem16(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "4":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem32(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "8":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "slice":
					ptrReg := g.allocReg()
					lenReg := g.allocReg()
					capReg := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg, lenReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", ptrReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+8)", lenReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+16)", capReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegTriple, Reg: %s, Reg2: %s, Reg3: %s}", dv, ptrReg, lenReg, capReg)
				case "interface", "string":
					itabReg := g.allocReg()
					dataReg := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", itabReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", dataReg, itabReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", itabReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+8)", dataReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, itabReg, dataReg)
				case "array":
					ptrReg := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", ptrReg)
					g.emit("\tctx.EmitMovRegImm64(%s, uint64(fieldAddr))", ptrReg)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s, GoArray: true, RelocatablePointer: true}", dv, ptrReg)
				}
				g.emit("} else {")
				g.emit("\toff := int32(%s)", src.offsetExpr)
				g.emit("\tbaseReg := %s.Reg", base)
				switch sizeStr {
				case "scmer":
					ptrReg := g.allocReg()
					auxReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(baseReg, %s)", auxReg, ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off)", ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off+8)", auxReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, ptrReg, auxReg)
				case "1":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", rv)
					g.emit("\tctx.EmitMovRegMemB(%s, baseReg, off)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "2":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", rv)
					g.emit("\tctx.EmitMovRegMemW(%s, baseReg, off)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "4":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", rv)
					g.emit("\tctx.EmitMovRegMemL(%s, baseReg, off)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "8":
					rv := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", rv)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "slice":
					ptrReg := g.allocReg()
					lenReg := g.allocReg()
					capReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(baseReg, %s)", lenReg, ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(baseReg, %s, %s)", capReg, ptrReg, lenReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off)", ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off+8)", lenReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off+16)", capReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegTriple, Reg: %s, Reg2: %s, Reg3: %s}", dv, ptrReg, lenReg, capReg)
				case "interface", "string":
					ptrReg := g.allocReg()
					lenReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(baseReg, %s)", lenReg, ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off)", ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, baseReg, off+8)", lenReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, ptrReg, lenReg)
				case "array":
					ptrReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(baseReg)", ptrReg)
					g.emit("\tctx.EmitMovRegReg(%s, baseReg)", ptrReg)
					g.emit("\tctx.EmitAddRegImm32(%s, off)", ptrReg)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s, GoArray: true, RelocatablePointer: true}", dv, ptrReg)
				}
				g.emit("}")
				if sizeStr == "slice" || sizeStr == "array" {
					g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice"}
				} else if sizeStr == "string" {
					g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_gostring", pinAcrossBlock: true}
				} else {
					g.vals[name] = genVal{goVar: dv, isDesc: true}
				}
				if src.deferredBaseSSA != "" {
					g.useOperand(src.deferredBaseSSA)
				}
			} else if strings.HasPrefix(src.marker, "_fieldconst:") {
				// Deref of immutable FieldAddr → constant-fold (LocImm thisptr) or runtime load (LocReg thisptr).
				parts := strings.SplitN(src.marker, ":", 3) // "_fieldconst", goType, fieldName
				goType := parts[1]
				fieldName := parts[2]

				if goType == "slice" {
					// A finalized receiver makes the complete slice header immutable.
					// Preserve it as compile-time metadata instead of spending three
					// registers and eventually spilling them around every loop. Indexed
					// lowering materializes only dataPtr; len/cap stay known constants.
					// Do NOT encode raw pointers as NewInt: they are unboxed addresses.
					cacheKey := fieldName
					if cached, ok := g.fieldCache[cacheKey]; ok {
						g.vals[name] = cached
						break
					}
					dv := g.allocDesc()
					g.emit("var %s JITValueDesc", dv)
					g.emit("if thisptr.Loc == LocImm {")
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\tdataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))")
					g.emit("\tsliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))")
					g.emit("\tsliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))")
					g.emit("\t%s = JITValueDesc{Loc: LocMem, Type: tagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}", dv)
					g.emit("} else {")
					// Register receiver: load the complete header from the field.
					ptrReg2 := g.allocReg()
					lenReg := g.allocReg()
					capReg := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", ptrReg2)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg2)
					g.emit("\t%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg2, lenReg)
					g.emit("\toff := int32(%s)", src.offsetExpr)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off)", ptrReg2)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off+8)", lenReg)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off+16)", capReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegTriple, Type: tagSlice, Reg: %s, Reg2: %s, Reg3: %s}", dv, ptrReg2, lenReg, capReg)
					g.emit("\tctx.BindReg(%s, &%s)", ptrReg2, dv)
					g.emit("\tctx.BindReg(%s, &%s)", lenReg, dv)
					g.emit("\tctx.BindReg(%s, &%s)", capReg, dv)
					g.emit("}")
					gv := genVal{goVar: dv, isDesc: true, marker: "_slice"}
					g.vals[name] = gv
					g.fieldCache[cacheKey] = gv
					break
				}

				if goType == "scmer" {
					// Immutable Scmer field: at JIT-compile-time, read the two-word
					// value from the struct and return it as LocImm (zero code emitted).
					// This enables maximum constant folding downstream.
					cacheKey := fieldName
					if cached, ok := g.fieldCache[cacheKey]; ok {
						g.vals[name] = cached
						break
					}
					dv := g.allocDesc()
					g.emit("var %s JITValueDesc", dv)
					g.emit("if thisptr.Loc == LocImm {")
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\tval := *(*Scmer)(unsafe.Pointer(fieldAddr))")
					g.emit("\tctx.TrackImm(val)")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: val.GetTag(), Imm: val}", dv)
					g.emit("} else {")
					// Register receiver: load both words at runtime
					ptrReg := g.allocReg()
					auxReg := g.allocReg()
					g.emit("\toff := int32(%s)", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", auxReg, ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off)", ptrReg)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off+8)", auxReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: %s, Reg2: %s}", dv, ptrReg, auxReg)
					g.emit("\tctx.BindReg(%s, &%s)", ptrReg, dv)
					g.emit("\tctx.BindReg(%s, &%s)", auxReg, dv)
					g.emit("}")
					gv := genVal{goVar: dv, isDesc: true}
					g.vals[name] = gv
					g.fieldCache[cacheKey] = gv
					break
				}

				// Scalar immutable field: no field deduplication (LocImm re-reads are free,
				// LocReg reloads use fresh short-lived registers to avoid pressure).

				// Determine register-relative load emit helper for LocReg thisptr path
				var emitLoadRel string
				switch goType {
				case "bool", "uint8", "int8":
					emitLoadRel = "EmitMovRegMemB"
				case "uint16", "int16":
					emitLoadRel = "EmitMovRegMemW"
				case "uint32", "int32":
					emitLoadRel = "EmitMovRegMemL"
				default: // int64, uint64
					emitLoadRel = "EmitMovRegMem"
				}

				dv := g.allocDesc()
				rv := g.allocReg()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if thisptr.Loc == LocImm {")
				// thisptr is compile-time constant → read immutable field at JIT compile time
				g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
				switch goType {
				case "bool":
					g.emit("\tval := *(*bool)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(val)}", dv)
				case "uint8":
					g.emit("\tval := *(*uint8)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				case "int8":
					g.emit("\tval := *(*int8)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				case "uint16":
					g.emit("\tval := *(*uint16)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				case "int16":
					g.emit("\tval := *(*int16)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				case "uint32":
					g.emit("\tval := *(*uint32)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				case "int32":
					g.emit("\tval := *(*int32)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				case "int", "int64":
					g.emit("\tval := *(*int64)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(val)}", dv)
				case "uint", "uintptr", "uint64":
					g.emit("\tval := *(*uint64)(unsafe.Pointer(fieldAddr))")
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(val))}", dv)
				default:
					panic(fmt.Sprintf("unsupported immutable field type %s for %s", goType, fieldName))
				}
				g.emit("} else {")
				// thisptr is in a register → emit register-relative load at runtime
				g.emit("\toff := int32(%s)", src.offsetExpr)
				g.emit("\t%s := ctx.AllocReg()", rv)
				g.emit("\tctx.%s(%s, thisptr.Reg, off)", emitLoadRel, rv)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				g.emit("}")
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else if strings.HasPrefix(src.marker, "_fieldaddr:") {
				// Deref of FieldAddr → load from struct field at compile-time address
				parts := strings.SplitN(src.marker, ":", 3) // "_fieldaddr", size, fieldName
				sizeStr := parts[1]
				fieldName := parts[2]

				// Field deduplication: reuse cached load if available
				cacheKey := fieldName
				if cached, ok := g.fieldCache[cacheKey]; ok {
					g.vals[name] = cached
					break
				}

				dv := g.allocDesc()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", "thisptr")
				// Compile-time: compute address and emit load from fixed memory
				switch sizeStr {
				case "1":
					rv := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem8(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "2":
					rv := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem16(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "4":
					rv := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem32(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "8":
					rv := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", rv)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", rv)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				case "slice":
					// Load slice header: ptr (8 bytes), len (8 bytes), cap (8 bytes)
					ptrReg := g.allocReg()
					lenReg := g.allocReg()
					capReg := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg, lenReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", ptrReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+8)", lenReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+16)", capReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegTriple, Reg: %s, Reg2: %s, Reg3: %s}", dv, ptrReg, lenReg, capReg)
				case "interface", "string":
					itabReg := g.allocReg()
					dataReg := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", itabReg)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", dataReg, itabReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr)", itabReg)
					g.emit("\tctx.EmitMovRegMem64(%s, fieldAddr+8)", dataReg)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, itabReg, dataReg)
				case "array":
					ptrReg := g.allocReg()
					g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", src.offsetExpr)
					g.emit("\t%s := ctx.AllocReg()", ptrReg)
					g.emit("\tctx.EmitMovRegImm64(%s, uint64(fieldAddr))", ptrReg)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s, GoArray: true, RelocatablePointer: true}", dv, ptrReg)
				}
				g.emit("} else {")
				// thisptr is in a register → emit register-relative loads
				g.emit("\toff := int32(%s)", src.offsetExpr)
				switch sizeStr {
				case "1":
					rv2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv2)
					g.emit("\tctx.EmitMovRegMemB(%s, thisptr.Reg, off)", rv2)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv2)
				case "2":
					rv2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv2)
					g.emit("\tctx.EmitMovRegMemW(%s, thisptr.Reg, off)", rv2)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv2)
				case "4":
					rv2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv2)
					g.emit("\tctx.EmitMovRegMemL(%s, thisptr.Reg, off)", rv2)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv2)
				case "8":
					rv2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", rv2)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off)", rv2)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv2)
				case "slice":
					ptrReg2 := g.allocReg()
					lenReg2 := g.allocReg()
					capReg2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", ptrReg2)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", lenReg2, ptrReg2)
					g.emit("\t%s := ctx.AllocRegExcept(%s, %s)", capReg2, ptrReg2, lenReg2)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off)", ptrReg2)    // data ptr
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off+8)", lenReg2)  // length
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off+16)", capReg2) // capacity
					g.emit("\t%s = JITValueDesc{Loc: LocRegTriple, Reg: %s, Reg2: %s, Reg3: %s}", dv, ptrReg2, lenReg2, capReg2)
				case "interface", "string":
					itabReg2 := g.allocReg()
					dataReg2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", itabReg2)
					g.emit("\t%s := ctx.AllocRegExcept(%s)", dataReg2, itabReg2)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off)", itabReg2)
					g.emit("\tctx.EmitMovRegMem(%s, thisptr.Reg, off+8)", dataReg2)
					g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv, itabReg2, dataReg2)
				case "array":
					ptrReg2 := g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", ptrReg2)
					g.emit("\tctx.EmitMovRegReg(%s, thisptr.Reg)", ptrReg2)
					g.emit("\tctx.EmitAddRegImm32(%s, off)", ptrReg2)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s, GoArray: true, RelocatablePointer: true}", dv, ptrReg2)
				}
				g.emit("}")
				if sizeStr == "slice" || sizeStr == "array" {
					gv := genVal{goVar: dv, isDesc: true, marker: "_slice"}
					g.vals[name] = gv
					g.fieldCache[cacheKey] = gv
				} else if sizeStr == "interface" || sizeStr == "string" {
					marker := "_goiface"
					if sizeStr == "string" {
						marker = "_gostring"
					}
					gv := genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: true}
					g.vals[name] = gv
					g.fieldCache[cacheKey] = gv
				} else {
					gv := genVal{goVar: dv, isDesc: true}
					g.vals[name] = gv
					g.fieldCache[cacheKey] = gv
				}
			} else if strings.HasPrefix(src.marker, "_sliceaddr:") {
				// IndexAddr+Deref on a local slice (from FieldAddr or Slice())
				// marker: "_sliceaddr:elemSize:descVar"
				parts := strings.SplitN(src.marker, ":", 3)
				elemSize := parts[1]
				sliceDescVar := parts[2]
				sliceDescVar = g.overlayDescVar(sliceDescVar, src.deferredBaseSSA)
				idxDescVar := g.overlayDescVar(src.argIdxVar, src.deferredIndexSSA)
				dv := g.allocDesc()
				switch elemSize {
				case "1", "2", "4", "8":
					g.emit("%s := ctx.EmitLoadScalarSliceElement(&%s, &%s, %s, %s)", dv, sliceDescVar, idxDescVar, elemSize, jitTagForSSAType(v.Type()))
					bits, _ := strconv.Atoi(elemSize)
					g.vals[name] = genVal{goVar: dv, isDesc: true, canonicalIntBits: bits * 8}
				default:
					addressDesc := g.allocDesc()
					g.emit("%s := ctx.EmitSliceElementAddress(&%s, &%s, %s)", addressDesc, sliceDescVar, idxDescVar, elemSize)
					// Load aux first, then reuse the address register for ptr. A Scmer
					// element therefore needs only two live registers even when its slice
					// header is pinned across recursive CFG blocks.
					if phiTarget, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetPair {
						g.emit("ctx.EmitLoadScmerToStack(&%s, %s)", addressDesc, phiTarget)
						g.emit("ctx.FreeDesc(&%s)", addressDesc)
						g.emit("%s := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: %s}", dv, phiTarget)
					} else {
						auxReg := g.allocReg()
						g.emit("ctx.EnsureDesc(&%s)", addressDesc)
						g.emit("%s := ctx.AllocRegExcept(%s.Reg)", auxReg, addressDesc)
						g.emit("ctx.EmitMovRegMem(%s, %s.Reg, 8)", auxReg, addressDesc)
						g.emit("ctx.EmitMovRegMem(%s.Reg, %s.Reg, 0)", addressDesc, addressDesc)
						g.emit("%s := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: %s.Reg, Reg2: %s}", dv, addressDesc, auxReg)
					}
					g.vals[name] = genVal{goVar: dv, isDesc: true}
				}
				// Free the deferred index operand from IndexAddr now that we've used it
				if src.deferredIndexSSA != "" {
					g.useOperand(src.deferredIndexSSA)
				}
			} else if strings.HasPrefix(src.marker, "_globaladdr:") {
				// IndexAddr+Deref on a global array (e.g. &pow10f[idx])
				// marker: "_globaladdr:elemSize:globalName"
				parts := strings.SplitN(src.marker, ":", 3)
				elemSize := parts[1]
				globalName := parts[2]
				dv := g.allocDesc()
				scratch := g.allocReg()
				idxDescVar := g.overlayDescVar(src.argIdxVar, src.deferredIndexSSA)
				g.emit("%s := ctx.AllocReg()", scratch)
				// Load base address of global array at compile time
				g.emit("ctx.EmitMovRegImm64(%s, uint64(uintptr(unsafe.Pointer(&%s[0]))))", scratch, globalName)
				// Compute byte offset: idx * elemSize, add to base
				idxReg := g.allocReg()
				g.emit("%s := ctx.AllocReg()", idxReg)
				g.emit("if %s.Loc == LocImm {", idxDescVar)
				g.emit("\tctx.EmitMovRegImm64(%s, uint64(%s.Imm.Int()) * %s)", idxReg, idxDescVar, elemSize)
				g.emit("} else {")
				g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", idxReg, idxDescVar)
				switch elemSize {
				case "8":
					g.emit("\tctx.EmitShlRegImm8(%s, 3)", idxReg) // *8
				default:
					g.emit("\tscratch2 := ctx.AllocReg()")
					g.emit("\tctx.EmitMovRegImm64(scratch2, %s)", elemSize)
					g.emit("\tctx.EmitImulInt64(%s, scratch2)", idxReg)
					g.emit("\tctx.FreeReg(scratch2)")
				}
				g.emit("}")
				// Add base pointer
				g.emit("ctx.EmitAddInt64(%s, %s)", scratch, idxReg)
				g.emit("ctx.FreeReg(%s)", idxReg)
				// Load value
				// Protect scratch so AllocReg cannot spill it and alias rv==scratch.
				rv := g.allocReg()
				g.emit("%s := ctx.AllocRegExcept(%s)", rv, scratch)
				g.emit("ctx.EmitMovRegMem(%s, %s, 0)", rv, scratch)
				g.emit("ctx.FreeReg(%s)", scratch)
				g.emit("%s := JITValueDesc{Loc: LocReg, Reg: %s}", dv, rv)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				// Free the deferred index operand
				if src.deferredIndexSSA != "" {
					g.useOperand(src.deferredIndexSSA)
				}
			} else if src.argIdx >= 0 {
				// Fused IndexAddr+Deref → args[i] already describes this argument
				dv := g.allocDesc()
				g.emit("%s := %s[%d]", dv, variadicArgs(src), src.argIdx)
				// Borrowed descriptor from caller: never own/free caller placements.
				g.emit("%s.ID = 0", dv)
				g.vals[name] = genVal{goVar: dv, isDesc: true, sourceInput: src.argIdx, hasSourceInput: src.virtualArgs == ""}
			} else if src.argIdxVar != "" {
				// Variable-index IndexAddr+Deref on emitter args.
				// If the index is known at emit-time, reuse args[idx] directly.
				// Otherwise, emit runtime selection across the fixed args list.
				dv := g.allocDesc()
				idxDescVar := g.overlayDescVar(src.argIdxVar, src.deferredIndexSSA)
				selectionOff := g.allocTemp("dynamicArgOff")
				doneLbl := g.allocLabel()
				oobLbl := g.allocLabel()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", idxDescVar)
				g.emit("\tidx := int(%s.Imm.Int()) + %d", idxDescVar, src.argBase)
				g.emit("\tif idx < 0 || idx >= len(%s) {", variadicArgs(src))
				g.emit("\t\tpanic(\"jitgen: dynamic args index out of range\")")
				g.emit("\t}")
				g.emit("\t%s = %s[idx]", dv, variadicArgs(src))
				g.emit("\t%s.ID = 0", dv)
				g.emit("} else {")
				g.emit("\tctx.EnsureDesc(&%s)", idxDescVar)
				g.emit("\t%s := ctx.AllocStack(16)", selectionOff)
				g.emit("\tctx.ProtectReg(%s.Reg)", idxDescVar)
				g.emit("\t%s := ctx.ReserveLabel()", doneLbl)
				g.emit("\t%s := ctx.ReserveLabel()", oobLbl)
				g.emit("\tctx.EmitCmpRegImm32(%s.Reg, int32(len(%s)-%d))", idxDescVar, variadicArgs(src), src.argBase)
				g.emit("\tctx.EmitJump(CondUnsignedAboveOrEqual, %s)", oobLbl)
				g.emit("\tfor i := %d; i < len(%s); i++ {", src.argBase, variadicArgs(src))
				g.emit("\t\tnextLbl := ctx.ReserveLabel()")
				g.emit("\t\tctx.EmitCmpRegImm32(%s.Reg, int32(i-%d))", idxDescVar, src.argBase)
				g.emit("\t\tctx.EmitJump(CondNotEqual, nextLbl)")
				g.emit("\t\tai := %s[i]", variadicArgs(src))
				g.emit("\t\tai.ID = 0")
				g.emit("\t\tctx.EmitStoreScmerToStack(ai, int32(%s))", selectionOff)
				g.emit("\t\tctx.EmitJmp(%s)", doneLbl)
				g.emit("\t\tctx.MarkLabel(nextLbl)")
				g.emit("\t}")
				g.emit("\tctx.MarkLabel(%s)", oobLbl)
				g.emit("\tctx.EmitStoreScmerToStack(JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}, int32(%s))", selectionOff)
				g.emit("\tctx.MarkLabel(%s)", doneLbl)
				g.emit("\tctx.UnprotectReg(%s.Reg)", idxDescVar)
				g.emit("\t%s = JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: int32(%s), Rooted: true}", dv, selectionOff)
				g.emit("}")
				if phiTarget, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetPair {
					g.emit("ctx.EmitStoreScmerToStack(%s, %s)", dv, phiTarget)
					g.emit("ctx.FreeDesc(&%s)", dv)
					g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: %s}", dv, phiTarget)
					g.vals[name] = genVal{goVar: dv, isDesc: true, pinAcrossBlock: true}
				} else if ssaValueCrossesControlFlow(v) {
					stableOff := g.allocTemp("dynamicArgOff")
					g.emit("%s := ctx.AllocStack(16)", stableOff)
					g.emit("ctx.EmitStoreScmerToStack(%s, int32(%s))", dv, stableOff)
					g.emit("ctx.FreeDesc(&%s)", dv)
					g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: int32(%s), Rooted: true}", dv, stableOff)
					g.vals[name] = genVal{goVar: dv, isDesc: true, pinAcrossBlock: true}
				} else {
					g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_dynamic_variadic_element"}
				}
			} else {
				panic(fmt.Sprintf("deref of non-arg pointer: %s", v))
			}
		} else {
			panic(fmt.Sprintf("unsupported UnOp %s", v.Op))
		}

	case *ssa.Call:
		// Check for builtins first (len, cap, etc.)
		if builtin, ok := v.Call.Value.(*ssa.Builtin); ok {
			switch builtin.Name() {
			case "append":
				if len(v.Call.Args) != 2 {
					panic(fmt.Sprintf("append with unsupported argument count: %s", v))
				}
				sliceType := v.Call.Args[0].Type().Underlying().(*types.Slice)
				slice := g.vals[v.Call.Args[0].Name()]
				elements := g.vals[v.Call.Args[1].Name()]
				if !isScmerType(sliceType.Elem()) {
					if !slice.isDesc || !elements.isDesc || slice.marker != "_slice" || elements.marker != "_slice" {
						panic(fmt.Sprintf("append of non-Scmer slices requires descriptors: %s", v))
					}
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					typeExpr := g.sourceTypeExpr(v.Call.Args[0].Type())
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(func(dst, src %s) %s { return append(dst, src...) }), []JITValueDesc{%s, %s})", callResults, typeExpr, typeExpr, slice.goVar, elements.goVar)
					g.emit("%s := %s[0]", dv, callResults)
					g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", pinAcrossBlock: true}
					break
				}
				if elements.marker == "_variadic_args" {
					materialized := g.allocDesc()
					g.emit("%s := jitMaterializeVirtualGoSlice(ctx, %s)", materialized, variadicArgs(elements))
					if constantSlice, ok := v.Call.Args[0].(*ssa.Const); ok && constantSlice.Value == nil {
						g.recordSliceResult(name, v, materialized)
						break
					}
					if slice.marker != "_slice" {
						panic(fmt.Sprintf("append virtual args to unsupported slice: %s (slice=%q)", v, slice.marker))
					}
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITAppendScmerSlice), []JITValueDesc{%s, %s})", callResults, slice.goVar, materialized)
					g.emit("%s := %s[0]", dv, callResults)
					g.recordSliceResult(name, v, dv)
					break
				}
				cloneWholeSlice := elements.marker == "_slice" && slice.marker == "_stackslice" && slice.stackLen == 0
				if constantSlice, ok := v.Call.Args[0].(*ssa.Const); ok && constantSlice.Value == nil && elements.marker == "_slice" {
					cloneWholeSlice = true
				}
				if cloneWholeSlice {
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITCloneScmerSlice), []JITValueDesc{%s})", callResults, elements.goVar)
					g.emit("%s := %s[0]", dv, callResults)
					g.recordSliceResult(name, v, dv)
					break
				}
				if slice.marker == "_slice" && elements.marker == "_slice" {
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITAppendScmerSlice), []JITValueDesc{%s, %s})", callResults, slice.goVar, elements.goVar)
					g.emit("%s := %s[0]", dv, callResults)
					g.recordSliceResult(name, v, dv)
					break
				}
				if slice.marker == "_stackslice" && slice.stackBase != "" && elements.marker == "_slice" {
					stackSlice := g.allocDesc()
					ptrReg := g.allocReg()
					lenReg := g.allocReg()
					capReg := g.allocReg()
					g.emit("%s := ctx.AllocReg()", ptrReg)
					g.emit("%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg)
					g.emit("%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg, lenReg)
					g.emit("%s := JITValueDesc{Loc: LocRegTriple, Type: tagSlice, Reg: %s, Reg2: %s, Reg3: %s, NoHeapPointer: false}", stackSlice, ptrReg, lenReg, capReg)
					g.emit("ctx.EmitLeaRegMem(%s.Reg, ctx.StackReg, int32(%s))", stackSlice, slice.stackBase)
					g.emit("ctx.EmitMovRegImm64(%s.Reg2, uint64(%d))", stackSlice, slice.stackLen)
					g.emit("ctx.EmitMovRegImm64(%s.Reg3, uint64(%d))", stackSlice, slice.stackLen)
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITAppendScmerSliceCopy), []JITValueDesc{%s, %s})", callResults, stackSlice, elements.goVar)
					g.emit("%s := %s[0]", dv, callResults)
					g.recordSliceResult(name, v, dv)
					break
				}
				if slice.marker == "_stackslice" && slice.stackBase != "" && elements.marker == "_stackslice" && elements.stackBase != "" {
					makeStackHeader := func(value genVal) string {
						header := g.allocDesc()
						ptrReg := g.allocReg()
						lenReg := g.allocReg()
						capReg := g.allocReg()
						g.emit("%s := ctx.AllocReg()", ptrReg)
						g.emit("%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg)
						g.emit("%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg, lenReg)
						g.emit("%s := JITValueDesc{Loc: LocRegTriple, Type: tagSlice, Reg: %s, Reg2: %s, Reg3: %s}", header, ptrReg, lenReg, capReg)
						g.emit("ctx.EmitLeaRegMem(%s.Reg, ctx.StackReg, int32(%s))", header, value.stackBase)
						g.emit("ctx.EmitMovRegImm64(%s.Reg2, uint64(%d))", header, value.stackLen)
						g.emit("ctx.EmitMovRegImm64(%s.Reg3, uint64(%d))", header, value.stackLen)
						return header
					}
					left := makeStackHeader(slice)
					right := makeStackHeader(elements)
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITAppendScmerSliceCopy), []JITValueDesc{%s, %s})", callResults, left, right)
					g.emit("%s := %s[0]", dv, callResults)
					g.recordSliceResult(name, v, dv)
					break
				}
				if slice.marker != "_slice" || elements.stackBase == "" {
					panic(fmt.Sprintf("append requires a descriptor slice and local Scmer elements: %s (slice=%q elements=%q/%d)", v, slice.marker, elements.marker, elements.stackLen))
				}
				// A statically bounded initial capacity does not prove that a loop's
				// phi reaches this append at most that many times. Keep Go's growth
				// semantics unless a future range proof covers the complete loop.
				boundedSingleAppend := false
				if !boundedSingleAppend {
					added := g.allocDesc()
					addedPtr := g.allocReg()
					addedLen := g.allocReg()
					addedCap := g.allocReg()
					g.emit("%s := ctx.AllocReg()", addedPtr)
					g.emit("%s := ctx.AllocRegExcept(%s)", addedLen, addedPtr)
					g.emit("%s := ctx.AllocRegExcept(%s, %s)", addedCap, addedPtr, addedLen)
					g.emit("%s := JITValueDesc{Loc: LocRegTriple, Type: JITTypeUnknown, Reg: %s, Reg2: %s, Reg3: %s}", added, addedPtr, addedLen, addedCap)
					g.emit("ctx.BindReg(%s, &%s)", addedPtr, added)
					g.emit("ctx.BindReg(%s, &%s)", addedLen, added)
					g.emit("ctx.BindReg(%s, &%s)", addedCap, added)
					g.emit("ctx.EmitLeaRegMem(%s.Reg, ctx.StackReg, int32(%s))", added, elements.stackBase)
					g.emit("ctx.EmitMovRegImm64(%s.Reg2, uint64(%d))", added, elements.stackLen)
					g.emit("ctx.EmitMovRegImm64(%s.Reg3, uint64(%d))", added, elements.stackLen)
					callResults := g.allocTemp("callResults")
					dv := g.allocDesc()
					g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITAppendScmerSlice), []JITValueDesc{%s, %s})", callResults, slice.goVar, added)
					g.emit("%s := %s[0]", dv, callResults)
					g.recordSliceResult(name, v, dv)
					break
				}
				g.emit("ctx.EnsureDesc(&%s)", slice.goVar)
				g.emit("if %s.Loc != LocRegTriple { panic(\"jit: append requires a Go slice header\") }", slice.goVar)
				g.emit("ctx.ProtectReg(%s.Reg)", slice.goVar)
				g.emit("ctx.ProtectReg(%s.Reg2)", slice.goVar)
				g.emit("ctx.ProtectReg(%s.Reg3)", slice.goVar)
				capacityOK := g.allocLabel()
				g.emit("%s := ctx.ReserveLabel()", capacityOK)
				g.emit("ctx.EmitCmpInt64(%s.Reg2, %s.Reg3)", slice.goVar, slice.goVar)
				g.emit("ctx.EmitJump(CondUnsignedBelow, %s)", capacityOK)
				g.emit("ctx.EmitGoPanic(\"jit: generated append exceeded its fixed capacity\")")
				g.emit("ctx.MarkLabel(%s)", capacityOK)
				index := g.allocDesc()
				g.emit("%s := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg2, NoHeapPointer: true}", index, slice.goVar)
				address := g.allocDesc()
				g.emit("%s := ctx.EmitSliceElementAddress(&%s, &%s, int32(16))", address, slice.goVar, index)
				value := g.allocDesc()
				g.emit("%s := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: int32(%s)}", value, elements.stackBase)
				g.emit("ctx.EmitStoreScmerAt(&%s, &%s)", address, value)
				g.emit("ctx.FreeDesc(&%s)", address)
				g.emit("ctx.EmitAddRegImm32(%s.Reg2, 1)", slice.goVar)
				g.emit("ctx.UnprotectReg(%s.Reg3)", slice.goVar)
				g.emit("ctx.UnprotectReg(%s.Reg2)", slice.goVar)
				g.emit("ctx.UnprotectReg(%s.Reg)", slice.goVar)
				dv := g.allocDesc()
				if phiTarget, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetTriple {
					g.emit("ctx.EmitStoreRegMem(%s.Reg, ctx.StackReg, %s)", slice.goVar, phiTarget)
					g.emit("ctx.EmitStoreRegMem(%s.Reg2, ctx.StackReg, %s+8)", slice.goVar, phiTarget)
					g.emit("ctx.EmitStoreRegMem(%s.Reg3, ctx.StackReg, %s+16)", slice.goVar, phiTarget)
					g.emit("ctx.FreeDesc(&%s)", slice.goVar)
					g.emit("%s := JITValueDesc{Loc: LocStackTriple, Type: tagSlice, StackOff: %s}", dv, phiTarget)
				} else {
					g.emit("%s := %s", dv, slice.goVar)
					g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
					g.emit("ctx.BindReg(%s.Reg2, &%s)", dv, dv)
					g.emit("ctx.BindReg(%s.Reg3, &%s)", dv, dv)
				}
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", pinAcrossBlock: true}
			case "len":
				arg := v.Call.Args[0]
				// len of a local descriptor-backed value (slice/string intermediates)
				src := g.vals[arg.Name()]
				if src.marker == "_variadic_args" {
					dv := g.allocDesc()
					g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(len(%s)))}", dv, variadicArgs(src))
					g.emit("_ = %s", dv)
					g.vals[name] = genVal{goVar: dv, isDesc: true}
				} else if src.marker == "_slice" || src.marker == "_gostring" || src.isDesc {
					dv := g.allocDesc()
					g.emit("var %s JITValueDesc", dv)
					g.emit("if %s.SliceSizeKnown {", src.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(%s.KnownSliceLen))}", dv, src.goVar)
					g.emit("} else if %s.Loc == LocImm {", src.goVar)
					if src.marker == "_gostring" {
						// LocImm Scmer string constant: derive Go-string length.
						g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(len(%s.Imm.String())))}", dv, src.goVar)
					} else {
						// Legacy LocImm slice path stores length in StackOff.
						g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(%s.StackOff))}", dv, src.goVar)
					}
					g.emit("} else if %s.Loc == LocStackTriple {", src.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: tagInt, StackOff: %s.StackOff + 8, NoHeapPointer: true}", dv, src.goVar)
					if src.marker == "_gostring" {
						g.emit("} else if %s.Loc == LocStackPair {", src.goVar)
						g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: tagInt, StackOff: %s.StackOff + 8, NoHeapPointer: true}", dv, src.goVar)
					}
					g.emit("} else {")
					g.emit("\tctx.EnsureDesc(&%s)", src.goVar)
					g.emit("\tif %s.Loc == LocRegPair || %s.Loc == LocRegTriple {", src.goVar, src.goVar)
					g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg2, ID: 0}", dv, src.goVar)
					g.emit("\t} else if %s.Loc == LocReg {", src.goVar)
					g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg, ID: 0}", dv, src.goVar)
					g.emit("\t} else {")
					g.emit("\t\tpanic(\"len on unsupported descriptor location\")")
					g.emit("\t}")
					g.emit("}")
					// A fresh slice header used only by len has no live pointer or
					// capacity after this instruction. Freeing any word clears
					// the entire register triple's ownership. Rebind the live length
					// immediately afterwards, before any subsequent allocation.
					if producer, ok := arg.(*ssa.Call); ok && !g.storageMode && producer.Block() == v.Block() {
						callee, uses := producer.Call.StaticCallee(), arg.Referrers()
						if callee != nil && callee.Name() == "asSlice" && uses != nil && len(*uses) == 1 && (*uses)[0] == v {
							g.emit("if %s.Loc == LocRegTriple {", src.goVar)
							g.emit("\tctx.FreeDesc(&%s)", src.goVar)
							g.emit("\tif %s.Loc == LocReg { ctx.BindReg(%s.Reg, &%s) }", dv, dv, dv)
							g.emit("}")
						}
					}
					g.emit("_ = %s", dv)
					g.vals[name] = genVal{goVar: dv, isDesc: true}
					if src.hasSliceInput {
						withProvenance := g.vals[name]
						withProvenance.lengthInput = src.sliceInput
						withProvenance.hasLengthInput = true
						g.vals[name] = withProvenance
					}
				} else {
					panic(fmt.Sprintf("len on non-parameter: %s", v))
				}
			case "cap":
				arg := v.Call.Args[0]
				src := g.vals[arg.Name()]
				if src.marker == "_variadic_args" {
					dv := g.allocDesc()
					g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(len(%s)))}", dv, variadicArgs(src))
					g.vals[name] = genVal{goVar: dv, isDesc: true}
					break
				}
				if src.goVar == "" || !src.isDesc || src.marker != "_slice" {
					panic(fmt.Sprintf("cap on unsupported value: %s", v))
				}
				dv := g.allocDesc()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.SliceSizeKnown {", src.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(%s.KnownSliceCap))}", dv, src.goVar)
				g.emit("} else if %s.Loc == LocStackTriple {", src.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: tagInt, StackOff: %s.StackOff + 16, NoHeapPointer: true}", dv, src.goVar)
				g.emit("} else {")
				g.emit("\tctx.EnsureDesc(&%s)", src.goVar)
				g.emit("\tif %s.Loc != LocRegTriple { panic(\"cap requires a slice triple\") }", src.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg3, ID: 0}", dv, src.goVar)
				g.emit("}")
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			case "StringData":
				// unsafe.StringData returns the first word of a Go string header.
				// Keep it borrowed: the string descriptor remains the owner and is
				// still live when the resulting pointer is consumed.
				src := g.resolveValue(v.Call.Args[0])
				dv := g.allocDesc()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", src.goVar)
				g.emit("\tptr, _ := %s.Imm.RawWords()", src.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(uintptr(unsafe.Pointer(ptr))))}", dv)
				g.emit("} else if %s.Loc == LocStackPair {", src.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocStack, Type: tagInt, StackOff: %s.StackOff}", dv, src.goVar)
				g.emit("} else {")
				g.emit("\tctx.EnsureDesc(&%s)", src.goVar)
				g.emit("\tif %s.Loc != LocRegPair { panic(\"StringData requires a Go string pair\") }", src.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg, ID: 0}", dv, src.goVar)
				g.emit("}")
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			case "copy":
				if len(v.Call.Args) != 2 {
					panic(fmt.Sprintf("copy with unsupported arity: %s", v))
				}
				dstType, dstOK := v.Call.Args[0].Type().Underlying().(*types.Slice)
				srcType, srcOK := v.Call.Args[1].Type().Underlying().(*types.Slice)
				if !dstOK || !srcOK || !types.Identical(dstType.Elem(), srcType.Elem()) {
					panic(fmt.Sprintf("copy of unsupported types: %s", v))
				}
				helper := ""
				switch {
				case isScmerType(dstType.Elem()):
					helper = "jitCopyScmerSlice"
				case isByteType(dstType.Elem()):
					helper = "jitCopyByteSlice"
				default:
					panic(fmt.Sprintf("copy of unsupported element type: %s", dstType.Elem()))
				}
				dst := g.resolveValue(v.Call.Args[0])
				src := g.resolveValue(v.Call.Args[1])
				// The Go-call lowerer accepts register- and stack-resident slice
				// headers. Keeping stabilized triples on the stack avoids needing
				// six simultaneous registers for copy(dst, src).
				callResults := g.allocTemp("callResults")
				dv := g.allocDesc()
				g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(%s), []JITValueDesc{%s, %s})", callResults, helper, dst.goVar, src.goVar)
				g.emit("%s := %s[0]", dv, callResults)
				g.emit("%s.Type = tagInt", dv)
				if name == "" {
					g.emit("_ = %s", dv)
				} else {
					g.vals[name] = genVal{goVar: dv, isDesc: true}
				}
			default:
				panic(fmt.Sprintf("unsupported builtin: %s", builtin.Name()))
			}
			break
		}
		callee := v.Call.StaticCallee()
		if callee == nil {
			if g.emitInterfaceInvoke(name, v) {
				break
			}
			callable := g.vals[v.Call.Value.Name()]
			if callable.marker == "_go_closure" {
				result, ok := g.tryInlineClosure(callable, v.Call.Args)
				if !ok {
					panic(fmt.Sprintf("unsupported known closure call: %s", v))
				}
				if name != "" {
					g.vals[name] = result
				}
				break
			}
			if callable.marker == "_gofunc_variadic" && len(v.Call.Args) == 1 {
				callArgs := g.vals[v.Call.Args[0].Name()]
				var argsDesc genVal
				switch callArgs.marker {
				case "_slice":
					argsDesc = callArgs
				case "_variadic_args":
					materialized := g.allocDesc()
					g.emit("%s := jitMaterializeVirtualGoSlice(ctx, %s)", materialized, variadicArgs(callArgs))
					argsDesc = genVal{goVar: materialized, isDesc: true, marker: "_slice"}
				case "_stackslice":
					ptrReg := g.allocReg()
					lenReg := g.allocReg()
					capReg := g.allocReg()
					header := g.allocDesc()
					g.emit("%s := ctx.AllocReg()", ptrReg)
					g.emit("%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg)
					g.emit("%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg, lenReg)
					g.emit("%s := JITValueDesc{Loc: LocRegTriple, Type: tagSlice, Reg: %s, Reg2: %s, Reg3: %s}", header, ptrReg, lenReg, capReg)
					g.emit("ctx.EmitLeaRegMem(%s.Reg, ctx.StackReg, int32(%s))", header, callArgs.stackBase)
					g.emit("ctx.EmitMovRegImm64(%s.Reg2, uint64(%d))", header, callArgs.stackLen)
					g.emit("ctx.EmitMovRegImm64(%s.Reg3, uint64(%d))", header, callArgs.stackLen)
					argsDesc = genVal{goVar: header, isDesc: true, marker: "_slice"}
				default:
					panic(fmt.Sprintf("dynamic Go call args are not a Scmer slice: %s", v))
				}
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(jitInvokeGoFunctionSlice), []JITValueDesc{%s, %s}, 2)", dv, callable.goVar, argsDesc.goVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
			if callable.marker == "_gofunc" {
				sig, ok := v.Call.Value.Type().Underlying().(*types.Signature)
				if !ok || sig.Params().Len() != 2 || sig.Results().Len() != 1 || !isScmerType(sig.Params().At(0).Type()) || !isScmerType(sig.Params().At(1).Type()) || !isScmerType(sig.Results().At(0).Type()) {
					panic(fmt.Sprintf("dynamic Go function has unsupported signature: %s", v))
				}
				left := g.resolveValue(v.Call.Args[0])
				right := g.resolveValue(v.Call.Args[1])
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(jitInvokeMergeCallback), []JITValueDesc{%s, %s, %s}, 2)", dv, callable.goVar, left.goVar, right.goVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
			if callable.marker != "_serial_callable" || len(v.Call.Args) != 1 {
				panic(fmt.Sprintf("dynamic call: %s", v))
			}
			g.emitSerialCallableCall(name, v, callable, g.vals[v.Call.Args[0].Name()])
			break
		}
		if callee.Name() == "ApplyOnce" && len(v.Call.Args) == 2 && isScmerType(v.Call.Args[0].Type()) {
			// Singleton map/reduce paths invoke their callback without preparing
			// a SerialProc. They still need the same lambda/stack-argument lowering;
			// compiler-only lambda templates are not Scmer Go-call arguments.
			if args, ok := v.Call.Args[1].(*ssa.Const); ok && args.Value == nil {
				// A reducer initializer is a value or a zero-argument factory.
				// Keep lambda templates compiler-owned and preserve scalar/list
				// literals rather than turning the entire reducer into a Go call.
				value := g.resolveCallValue(v.Call.Args[0])
				dv := g.allocDesc()
				g.emit("%s := jitEmitReducerInitializer(ctx, %s)", dv, value.goVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else {
				g.emitSerialCallableCall(name, v, g.resolveCallValue(v.Call.Args[0]), g.resolveCallValue(v.Call.Args[1]))
			}
			break
		}
		if isSerialProcCall(callee) {
			if len(v.Call.Args) != 2 {
				panic(fmt.Sprintf("SerialProc.Call with unsupported arity: %s", v))
			}
			callable := g.vals[v.Call.Args[0].Name()]
			if callable.marker != "_serial_callable" {
				panic(fmt.Sprintf("SerialProc.Call receiver is not a prepared callback: %s", v))
			}
			g.emitSerialCallableCall(name, v, callable, g.vals[v.Call.Args[1].Name()])
			break
		}
		atomicPkg := callee.Pkg != nil && callee.Pkg.Pkg != nil && callee.Pkg.Pkg.Path() == "sync/atomic"
		atomicLoad := callee.Name() == "LoadInt64" || (atomicPkg && callee.Name() == "Load")
		atomicStore := callee.Name() == "StoreInt64" || (atomicPkg && callee.Name() == "Store")
		if atomicPkg && callee.Name() == "AddUint64" {
			dst := g.vals[v.Call.Args[0].Name()]
			val := g.resolveValue(v.Call.Args[1])
			if !strings.HasPrefix(dst.marker, "_fieldaddr:") && !strings.HasPrefix(dst.marker, "_fieldconst:") {
				panic(fmt.Sprintf("AddUint64 dst is not a field address: marker=%q", dst.marker))
			}
			addr := g.allocDesc()
			reg := g.allocReg()
			g.emit("%s := ctx.AllocReg()", reg)
			g.emit("if thisptr.Loc == LocImm {")
			g.emit("\tctx.EmitMovRegImm64(%s, uint64(uintptr(thisptr.Imm.Int()) + %s))", reg, dst.offsetExpr)
			g.emit("} else {")
			g.emit("\tctx.EmitLeaRegMem(%s, thisptr.Reg, int32(%s))", reg, dst.offsetExpr)
			g.emit("}")
			g.emit("%s := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", addr, reg)
			g.emit("ctx.BindReg(%s, &%s)", reg, addr)
			resultDesc := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(JITAtomicAddUint64), []JITValueDesc{%s, %s}, 1)", resultDesc, addr, val.goVar)
			g.emit("_ = %s", resultDesc)
			if name != "" {
				g.vals[name] = genVal{goVar: resultDesc, isDesc: true}
			} else {
				g.emit("ctx.FreeDesc(&%s)", resultDesc)
			}
			break
		}
		if atomicLoad {
			// sync/atomic.LoadInt64(ptr) / (*sync/atomic.Int64).Load() → int64
			// SSA method form passes receiver pointer as first argument.
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			if strings.HasPrefix(arg.marker, "_fieldaddr:") || strings.HasPrefix(arg.marker, "_fieldconst:") {
				rv := g.allocReg()
				g.emit("%s := ctx.AllocReg()", rv)
				g.emit("if thisptr.Loc == LocImm {")
				g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", arg.offsetExpr)
				g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(fieldAddr))")
				g.emit("\tctx.EmitAtomicLoad64(%s, ctx.ScratchReg, 0)", rv)
				g.emit("} else {")
				g.emit("\toff := int32(%s)", arg.offsetExpr)
				g.emit("\tctx.EmitAtomicLoad64(%s, thisptr.Reg, off)", rv)
				g.emit("}")
				g.emit("%s := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, rv)
			} else {
				panic(fmt.Sprintf("LoadInt64 arg is not a field address: marker=%q", arg.marker))
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true}
			break
		}
		if atomicStore {
			// sync/atomic.StoreInt64(ptr, val) / (*sync/atomic.Int64).Store(val)
			var dst genVal
			var val genVal
			if callee.Name() == "StoreInt64" {
				dst = g.vals[v.Call.Args[0].Name()]
				val = g.resolveValue(v.Call.Args[1])
			} else {
				dst = g.vals[v.Call.Args[0].Name()]
				val = g.resolveValue(v.Call.Args[1])
			}
			if strings.HasPrefix(dst.marker, "_fieldaddr:") || strings.HasPrefix(dst.marker, "_fieldconst:") {
				g.emit("if thisptr.Loc == LocImm {")
				g.emit("\tbaseReg := ctx.AllocReg()")
				g.emit("\tif %s.Loc == LocReg {", val.goVar)
				g.emit("\t\tctx.FreeReg(baseReg)")
				g.emit("\t\tbaseReg = ctx.AllocRegExcept(%s.Reg)", val.goVar)
				g.emit("\t}")
				g.emit("\tctx.EmitMovRegImm64(baseReg, uint64(uintptr(thisptr.Imm.Int()) + %s))", dst.offsetExpr)
				g.emit("\tif %s.Loc == LocImm {", val.goVar)
				g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", val.goVar)
				g.emit("\t\tctx.EmitAtomicStore64(ctx.ScratchReg, baseReg, 0)")
				g.emit("\t} else {")
				g.emit("\t\tctx.EmitAtomicStore64(%s.Reg, baseReg, 0)", val.goVar)
				g.emit("\t}")
				g.emit("\tctx.FreeReg(baseReg)")
				g.emit("} else {")
				g.emit("\toff := int32(%s)", dst.offsetExpr)
				g.emit("\tif %s.Loc == LocImm {", val.goVar)
				g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", val.goVar)
				g.emit("\t\tctx.EmitAtomicStore64(ctx.ScratchReg, thisptr.Reg, off)")
				g.emit("\t} else {")
				g.emit("\t\tctx.EmitAtomicStore64(%s.Reg, thisptr.Reg, off)", val.goVar)
				g.emit("\t}")
				g.emit("}")
			} else {
				panic(fmt.Sprintf("StoreInt64 dst is not a field address: marker=%q", dst.marker))
			}
			break
		}
		if callee.Name() == "String" && len(v.Call.Args) > 0 && !isScmerType(v.Call.Args[0].Type()) {
			if !g.emitGenericStaticCall(name, callee, v.Call.Args) {
				panic(fmt.Sprintf("unsupported non-Scmer String method: %s", v))
			}
			break
		}
		switch callee.Name() {
		case "asSlice":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Type == tagSlice {", arg.goVar)
			g.emit("\t%s = jitKnownSliceHeader(ctx, &%s)", dv, arg.goVar)
			g.emit("} else {")
			g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(jitAsSlice), []JITValueDesc{%s}, 3)", dv, arg.goVar)
			g.emit("}")
			g.emit("if %s.Loc == LocRegTriple {", dv)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.emit("\tctx.BindReg(%s.Reg2, &%s)", dv, dv)
			g.emit("\tctx.BindReg(%s.Reg3, &%s)", dv, dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", sliceInput: arg.sourceInput, hasSliceInput: arg.hasSourceInput}
		case "GetTag":
			arg := g.vals[v.Call.Args[0].Name()]
			if !arg.isDesc {
				panic("GetTag expects Scmer descriptor")
			}
			borrowed := g.allocDesc()
			g.emit("%s := %s", borrowed, arg.goVar)
			g.emit("%s.ID = 0", borrowed)
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGetTagDesc(&%s, JITValueDesc{Loc: LocAny})", dv, borrowed)
			// EmitGetTagDesc already sets Type: tagInt on LocReg results
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsNil":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitTagEqualsBorrowed(&%s, tagNil, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsInt":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitTagEqualsBorrowed(&%s, tagInt, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsFloat":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitTagEqualsBorrowed(&%s, tagFloat, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsBool":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitTagEqualsBorrowed(&%s, tagBool, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsString":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitIsStringBorrowed(&%s, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsSlice":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitTagEqualsBorrowed(&%s, tagSlice, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "IsFastDict":
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitTagEqualsBorrowed(&%s, tagFastDict, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Bool":
			// (Scmer).Bool() — extract bool from Scmer.
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			tmp := g.allocDesc()
			g.emit("%s := %s", tmp, arg.goVar)
			g.emit("%s.ID = 0", tmp)
			g.emit("%s := ctx.EmitBoolDesc(&%s, JITValueDesc{Loc: LocAny})", dv, tmp)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Int":
			// (Scmer).Int() — extract int64 from Scmer.
			// Fast-path only when type is statically known int; otherwise call helper
			// for full runtime semantics (float/string/bool/date conversions).
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("if %s.Loc != LocImm { ctx.EnsureDesc(&%s) }", arg.goVar, arg.goVar)
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int())}", dv, arg.goVar)
			g.emit("} else if %s.Type == tagInt && %s.Loc == LocRegPair {", arg.goVar, arg.goVar)
			g.emit("\tctx.FreeReg(%s.Reg)", arg.goVar) // free ptr, keep aux
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg2}", dv, arg.goVar)
			g.emit("\tctx.BindReg(%s.Reg2, &%s)", arg.goVar, dv)
			g.emit("} else if %s.Type == tagInt && %s.Loc == LocReg {", arg.goVar, arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, arg.goVar)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", arg.goVar, dv)
			g.emit("} else {")
			g.emit("\tboxed := JITPrepareScmerGoArg(ctx, %s)", arg.goVar)
			g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(Scmer.Int), []JITValueDesc{boxed}, 1)", dv)
			g.emit("\t%s.Type = tagInt", dv)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Float":
			// (Scmer).Float() — extract float64 from Scmer.
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitFloatDesc(%s)", dv, arg.goVar)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "String":
			// (Scmer).String() string — extract Go string from Scmer
			// arg: Scmer (2 words), result: Go string (2 words: ptr+len)
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			pair := g.allocDesc()
			g.emit("%s := %s", pair, arg.goVar)
			g.emit("ctx.SyncDesc(&%s)", pair)
			g.emit("if %s.Loc == LocMem {", pair)
			g.emit("\ttmpScalar := JITValueDesc{Loc: LocReg, Type: %s.Type, Reg: ctx.AllocReg()}", pair)
			g.emit("\tscratch := ctx.AllocRegExcept(tmpScalar.Reg)")
			g.emit("\tctx.EmitMovRegImm64(scratch, uint64(%s.MemPtr))", pair)
			g.emit("\tctx.EmitMovRegMem(tmpScalar.Reg, scratch, 0)")
			g.emit("\tctx.FreeReg(scratch)")
			g.emit("\tctx.BindReg(tmpScalar.Reg, &tmpScalar)")
			g.emit("\t%s = tmpScalar", pair)
			g.emit("}")
			g.emit("%s = JITPrepareScmerGoArg(ctx, %s)", pair, pair)
			g.emit("if %s.Loc != LocRegPair && %s.Loc != LocStackPair && %s.Loc != LocInputPair {", pair, pair, pair)
			g.emit("\tpanic(\"jit: Scmer.String receiver not materialized as pair\")")
			g.emit("}")
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(Scmer.String), []JITValueDesc{%s}, 2)", dv, pair)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_gostring"}
		case "NewBool":
			src := g.resolveValue(v.Call.Args[0])
			g.keepAliveForMarker(v.Call.Args[0])
			if target, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetPair {
				dv := g.allocDesc()
				g.emit("ctx.EmitStoreTypedScmerToStack(%s, tagBool, %s)", src.goVar, target)
				g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: tagBool, StackOff: %s}", dv, target)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else {
				g.vals[name] = genVal{goVar: src.goVar, isDesc: src.isDesc, marker: "_newbool", resultTargetVar: src.resultTargetVar}
			}
		case "NewInt":
			src := g.resolveValue(v.Call.Args[0])
			g.keepAliveForMarker(v.Call.Args[0])
			if target, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetPair {
				dv := g.allocDesc()
				g.emit("ctx.EmitStoreTypedScmerToStack(%s, tagInt, %s)", src.goVar, target)
				g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: tagInt, StackOff: %s}", dv, target)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else {
				g.vals[name] = genVal{goVar: src.goVar, isDesc: src.isDesc, marker: "_newint", resultTargetVar: src.resultTargetVar}
			}
		case "NewFloat":
			src := g.resolveValue(v.Call.Args[0])
			g.keepAliveForMarker(v.Call.Args[0])
			if target, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetPair {
				dv := g.allocDesc()
				g.emit("ctx.EmitStoreTypedScmerToStack(%s, tagFloat, %s)", src.goVar, target)
				g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: tagFloat, StackOff: %s}", dv, target)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else {
				g.vals[name] = genVal{goVar: src.goVar, isDesc: src.isDesc, marker: "_newfloat", resultTargetVar: src.resultTargetVar}
			}
		case "NewNil":
			dv := g.allocDesc()
			if target, shape, direct := g.directPhiTarget(v); direct && shape == phiTargetPair {
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}", dv)
				g.emit("ctx.EmitStoreScmerToStack(%s, %s)", dv, target)
				g.emit("%s = JITValueDesc{Loc: LocStackPair, Type: tagNil, StackOff: %s}", dv, target)
			} else {
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}", dv)
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "NewString":
			if literal, ok := v.Call.Args[0].(*ssa.Const); ok && literal.Value != nil && literal.Value.Kind() == constant.String {
				g.vals[name] = g.resolveValue(literal)
				break
			}
			// NewString(s string) Scmer — arg is a Go string (2 words: ptr+len), result is Scmer (2 words)
			arg := g.resolveValue(v.Call.Args[0])
			g.keepAliveForMarker(v.Call.Args[0])
			g.vals[name] = genVal{goVar: arg.goVar, isDesc: arg.isDesc, marker: "_newstring"}
		case "NewFastDict":
			// NewFastDict(fd *FastDict) Scmer — construct Scmer from *FastDict ptr
			// arg: 1 word (raw pointer), result: 2 words (Scmer)
			src := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("ctx.EnsureDesc(&%s)", src.goVar)
			g.emit("if %s.Loc == LocImm {", src.goVar)
			g.emit("\tpanic(\"NewFastDict: LocImm not expected at JIT compile time\")")
			g.emit("} else {")
			auxReg := g.allocReg()
			g.emit("\t%s := ctx.AllocReg()", auxReg)
			g.emit("\tctx.EmitMovRegImm64(%s, makeAux(tagFastDict, 0))", auxReg)
			g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Type: tagFastDict, Reg: %s.Reg, Reg2: %s}", dv, src.goVar, auxReg)
			g.emit("\tctx.TransferReg(%s.Reg)", src.goVar)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", src.goVar, dv)
			g.emit("\tctx.BindReg(%s, &%s)", auxReg, dv)
			g.emit("\t%s.Loc = LocNone", src.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "NewFastDictValue":
			// NewFastDictValue(cap int) *FastDict — Go call, returns 1 word
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(NewFastDictValue), []JITValueDesc{%s}, 1)", dv, arg.goVar)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "NewSlice":
			arg := g.vals[v.Call.Args[0].Name()]
			if constantSlice, ok := v.Call.Args[0].(*ssa.Const); ok && constantSlice.Value == nil {
				dv := g.allocDesc()
				g.emit("%s := JITValueDesc{Loc: LocVirtualSlice, Type: tagSlice, Virtual: nil}", dv)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_newargslice"}
				break
			}
			if arg.marker == "_slice" {
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitNewSliceFromGoSlice(&%s)", dv, arg.goVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
			if arg.marker == "_stackslice" && arg.stackBase != "" {
				goSlice := g.allocDesc()
				goSlicePtr := g.allocReg()
				goSliceLen := g.allocReg()
				goSliceCap := g.allocReg()
				g.emit("%s := ctx.AllocReg()", goSlicePtr)
				g.emit("%s := ctx.AllocRegExcept(%s)", goSliceLen, goSlicePtr)
				g.emit("%s := ctx.AllocRegExcept(%s, %s)", goSliceCap, goSlicePtr, goSliceLen)
				g.emit("%s := JITValueDesc{Loc: LocRegTriple, Type: JITTypeUnknown, Reg: %s, Reg2: %s, Reg3: %s}", goSlice, goSlicePtr, goSliceLen, goSliceCap)
				g.emit("ctx.BindReg(%s, &%s)", goSlicePtr, goSlice)
				g.emit("ctx.BindReg(%s, &%s)", goSliceLen, goSlice)
				g.emit("ctx.BindReg(%s, &%s)", goSliceCap, goSlice)
				g.emit("ctx.EmitLeaRegMem(%s.Reg, ctx.StackReg, int32(%s))", goSlice, arg.stackBase)
				g.emit("ctx.EmitMovRegImm64(%s.Reg2, uint64(%d))", goSlice, arg.stackLen)
				g.emit("ctx.EmitMovRegImm64(%s.Reg3, uint64(%d))", goSlice, arg.stackLen)
				callResults := g.allocTemp("callResults")
				dv := g.allocDesc()
				g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(JITNewSliceCopy), []JITValueDesc{%s})", callResults, goSlice)
				g.emit("%s := %s[0]", dv, callResults)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
			if arg.marker != "_variadic_args" {
				panic(fmt.Sprintf("NewSlice on non-variadic parameter: %s", v))
			}
			dv := g.allocDesc()
			g.emit("%s := JITValueDesc{Loc: LocVirtualSlice, Type: tagSlice, Virtual: append([]JITValueDesc(nil), %s...)}", dv, variadicArgs(arg))
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_newargslice"}
		case "PrepareSerialProc":
			// Callback preparation is compiler-only when the callback
			// shape is known. Preserve the lambda template so the generated Call
			// instruction below recursively invokes its emitter at the loop site.
			// Known lambda templates remain compile-time values and can be inlined by
			// the generated caller. A dynamic callback may be hoisted into a hidden
			// entry argument only when it is an actual input of the enclosing JIT Proc.
			// Nested builtin arguments otherwise have no valid entry-point provenance;
			// preserve their callable Scmer so callback dispatch can select Proc.JIT or
			// the interpreter at the loop site.
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			if arg.marker == "_knownimm" {
				optimizedVar := g.allocTemp("optimizedCallback")
				g.emit("%s := jitPrepareCallback(%s.Imm)", optimizedVar, arg.goVar)
				g.emit("ctx.TrackImm(%s)", optimizedVar)
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagFunc, Imm: %s, Rooted: true}", dv, optimizedVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_serial_callable"}
				break
			}
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocLambdaTemplate {", arg.goVar)
			g.emit("\t%s = %s", dv, arg.goVar)
			g.emit("} else if %s.Loc == LocImm {", arg.goVar)
			optimizedVar := g.allocTemp("optimizedCallback")
			g.emit("\t%s := jitPrepareCallback(%s.Imm)", optimizedVar, arg.goVar)
			g.emit("\tctx.TrackImm(%s)", optimizedVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFunc, Imm: %s, Rooted: true}", dv, optimizedVar)
			g.emit("} else {")
			g.emit("\tif %s.Loc == LocInputPair && int(%s.StackOff) < ctx.InputArgCount {", arg.goVar, arg.goVar)
			g.emit("\t\t%s = ctx.RequestOptimizedCallback(int(%s.StackOff))", dv, arg.goVar)
			g.emit("\t} else {")
			g.emit("\t\t%s = jitCopyScmerToPair(ctx, %s)", dv, arg.goVar)
			g.emit("\t}")
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_serial_callable"}
		case "FastDict":
			// (Scmer).FastDict() *FastDict — extract ptr field, free aux
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("ctx.EnsureDesc(&%s)", arg.goVar)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\tpanic(\"FastDict: LocImm not expected at JIT compile time\")")
			g.emit("} else if %s.Loc != LocRegPair {", arg.goVar)
			g.emit("\tpanic(\"FastDict: expected Scmer register pair\")")
			g.emit("} else {")
			g.emit("\tctx.FreeReg(%s.Reg2)", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Reg: %s.Reg}", dv, arg.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", arg.goVar)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", arg.goVar, dv)
			g.emit("\t%s.Loc = LocNone", arg.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}

		case "IsNaN":
			if callee.Pkg == nil || callee.Pkg.Pkg == nil || callee.Pkg.Pkg.Path() != "math" {
				panic(fmt.Sprintf("unsupported IsNaN function: %s", callee.String()))
			}
			// math.IsNaN is x != x. When its result feeds the terminating If,
			// preserve UCOMISD's parity flag directly instead of emitting two
			// SETcc instructions, an OR, and a second integer comparison.
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.Float() != %s.Imm.Float())}", dv, arg.goVar, arg.goVar)
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", arg.goVar)
			sourceReg := g.allocTemp("nanSource")
			g.emit("\t%s := %s.Reg", sourceReg, arg.goVar)
			g.emit("\tif %s.Loc == LocRegPair { %s = %s.Reg2 }", arg.goVar, sourceReg, arg.goVar)
			if valueFeedsImmediateIf(v) {
				flagsReg := g.allocReg()
				g.emit("\t%s := ctx.AllocRegExcept(%s)", flagsReg, sourceReg)
				g.emit("\tctx.EmitCmpFloat64(%s, %s)", sourceReg, sourceReg)
				g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: CondParity}", dv, flagsReg)
				g.emit("\tctx.BindReg(%s, &%s)", flagsReg, dv)
			} else {
				resultReg := g.allocReg()
				g.emit("\t%s := ctx.AllocRegExcept(%s)", resultReg, sourceReg)
				g.emit("\tctx.EmitCmpFloat64(%s, %s)", sourceReg, sourceReg)
				g.emit("\tctx.EmitSetcc(%s, CondParity)", resultReg)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, resultReg)
				g.emit("\tctx.BindReg(%s, &%s)", resultReg, dv)
			}
			g.emit("}")
			marker := ""
			if valueFeedsImmediateIf(v) {
				marker = "_flags"
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker}
		case "Sqrt":
			// math.Sqrt(float64) float64 via bit-helper (Go ABI float args are not marshaled directly).
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			src := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(math.Sqrt(%s.Imm.Float()))}", dv, arg.goVar)
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", arg.goVar)
			g.emit("\tvar %s JITValueDesc", src)
			g.emit("\tif %s.Loc == LocRegPair {", arg.goVar)
			g.emit("\t\tctx.FreeReg(%s.Reg)", arg.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg2}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg2, &%s)", arg.goVar, src)
			g.emit("\t} else {")
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg, &%s)", arg.goVar, src)
			g.emit("\t}")
			g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(JITSqrtBits), []JITValueDesc{%s}, 1)", dv, src)
			g.emit("\t%s.Type = tagFloat", dv)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Floor":
			fallthrough
		case "archFloor":
			// math arch helper for floor(float64) float64
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			src := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(math.Floor(%s.Imm.Float()))}", dv, arg.goVar)
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", arg.goVar)
			g.emit("\tvar %s JITValueDesc", src)
			g.emit("\tif %s.Loc == LocRegPair {", arg.goVar)
			g.emit("\t\tctx.FreeReg(%s.Reg)", arg.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg2}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg2, &%s)", arg.goVar, src)
			g.emit("\t} else {")
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg, &%s)", arg.goVar, src)
			g.emit("\t}")
			g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(JITFloorBits), []JITValueDesc{%s}, 1)", dv, src)
			g.emit("\t%s.Type = tagFloat", dv)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Ceil":
			fallthrough
		case "archCeil":
			// math arch helper for ceil(float64) float64
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			src := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(math.Ceil(%s.Imm.Float()))}", dv, arg.goVar)
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", arg.goVar)
			g.emit("\tvar %s JITValueDesc", src)
			g.emit("\tif %s.Loc == LocRegPair {", arg.goVar)
			g.emit("\t\tctx.FreeReg(%s.Reg)", arg.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg2}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg2, &%s)", arg.goVar, src)
			g.emit("\t} else {")
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg, &%s)", arg.goVar, src)
			g.emit("\t}")
			g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(JITCeilBits), []JITValueDesc{%s}, 1)", dv, src)
			g.emit("\t%s.Type = tagFloat", dv)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "archTrunc":
			fallthrough
		case "Trunc":
			// trunc(float64) float64 without Go-call ABI float args.
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(math.Trunc(%s.Imm.Float()))}", dv, arg.goVar)
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", arg.goVar)
			g.emit("\tvar truncSrc %s", g.regTypeName())
			g.emit("\tif %s.Loc == LocRegPair {", arg.goVar)
			g.emit("\t\tctx.FreeReg(%s.Reg)", arg.goVar)
			g.emit("\t\ttruncSrc = %s.Reg2", arg.goVar)
			g.emit("\t} else {")
			g.emit("\t\ttruncSrc = %s.Reg", arg.goVar)
			g.emit("\t}")
			g.emit("\ttruncInt := ctx.AllocRegExcept(truncSrc)")
			g.emit("\tctx.EmitCvtFloatBitsToInt64(truncInt, truncSrc)")
			g.emit("\tctx.EmitInt64ToFloatBits(truncInt)")
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: truncInt}", dv)
			g.emit("\tctx.BindReg(truncInt, &%s)", dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Abs":
			// math.Abs(float64) float64 via bit-helper.
			arg := g.resolveValue(v.Call.Args[0])
			dv := g.allocDesc()
			src := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", arg.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(math.Abs(%s.Imm.Float()))}", dv, arg.goVar)
			g.emit("} else {")
			g.emit("\tctx.EnsureDesc(&%s)", arg.goVar)
			g.emit("\tvar %s JITValueDesc", src)
			g.emit("\tif %s.Loc == LocRegPair {", arg.goVar)
			g.emit("\t\tctx.FreeReg(%s.Reg)", arg.goVar)
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg2}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg2, &%s)", arg.goVar, src)
			g.emit("\t} else {")
			g.emit("\t\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", src, arg.goVar)
			g.emit("\t\tctx.BindReg(%s.Reg, &%s)", arg.goVar, src)
			g.emit("\t}")
			g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(JITAbsBits), []JITValueDesc{%s}, 1)", dv, src)
			g.emit("\t%s.Type = tagFloat", dv)
			g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "Slice":
			// (Scmer).Slice() []Scmer — decode the complete ptr/len/cap header.
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("%s := jitKnownSliceHeader(ctx, &%s)", dv, arg.goVar)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", sliceInput: arg.sourceInput, hasSliceInput: arg.hasSourceInput}
		case "JITBuildMergeClosure":
			// JITBuildMergeClosure(func(...Scmer) Scmer) func(Scmer, Scmer) Scmer
			// arg: 1 word, result: 1 word
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(JITBuildMergeClosure), []JITValueDesc{%s}, 1)", dv, arg.goVar)
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "LoadInt64":
			// sync/atomic.LoadInt64(ptr) int64 — atomic load from field address
			// Atomic memory ordering is provided by the target backend.
			arg := g.vals[v.Call.Args[0].Name()]
			dv := g.allocDesc()
			if strings.HasPrefix(arg.marker, "_fieldaddr:") || strings.HasPrefix(arg.marker, "_fieldconst:") {
				rv := g.allocReg()
				g.emit("%s := ctx.AllocReg()", rv)
				g.emit("if thisptr.Loc == LocImm {")
				g.emit("\tfieldAddr := uintptr(thisptr.Imm.Int()) + %s", arg.offsetExpr)
				g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(fieldAddr))")
				g.emit("\tctx.EmitAtomicLoad64(%s, ctx.ScratchReg, 0)", rv)
				g.emit("} else {")
				g.emit("\toff := int32(%s)", arg.offsetExpr)
				g.emit("\tctx.EmitAtomicLoad64(%s, thisptr.Reg, off)", rv)
				g.emit("}")
				g.emit("%s := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, rv)
			} else {
				panic(fmt.Sprintf("LoadInt64 arg is not a field address: marker=%q", arg.marker))
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		case "StoreInt64":
			// sync/atomic.StoreInt64(ptr, val) — atomic store to field address
			// Atomic memory ordering is provided by the target backend.
			dst := g.vals[v.Call.Args[0].Name()]
			val := g.resolveValue(v.Call.Args[1])
			if strings.HasPrefix(dst.marker, "_fieldaddr:") || strings.HasPrefix(dst.marker, "_fieldconst:") {
				g.emit("if thisptr.Loc == LocImm {")
				g.emit("\tbaseReg := ctx.AllocReg()")
				g.emit("\tif %s.Loc == LocReg {", val.goVar)
				g.emit("\t\tctx.FreeReg(baseReg)")
				g.emit("\t\tbaseReg = ctx.AllocRegExcept(%s.Reg)", val.goVar)
				g.emit("\t}")
				g.emit("\tctx.EmitMovRegImm64(baseReg, uint64(uintptr(thisptr.Imm.Int()) + %s))", dst.offsetExpr)
				g.emit("\tif %s.Loc == LocImm {", val.goVar)
				g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", val.goVar)
				g.emit("\t\tctx.EmitAtomicStore64(ctx.ScratchReg, baseReg, 0)")
				g.emit("\t} else {")
				g.emit("\t\tctx.EmitAtomicStore64(%s.Reg, baseReg, 0)", val.goVar)
				g.emit("\t}")
				g.emit("\tctx.FreeReg(baseReg)")
				g.emit("} else {")
				g.emit("\toff := int32(%s)", dst.offsetExpr)
				g.emit("\tif %s.Loc == LocImm {", val.goVar)
				g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", val.goVar)
				g.emit("\t\tctx.EmitAtomicStore64(ctx.ScratchReg, thisptr.Reg, off)")
				g.emit("\t} else {")
				g.emit("\t\tctx.EmitAtomicStore64(%s.Reg, thisptr.Reg, off)", val.goVar)
				g.emit("\t}")
				g.emit("}")
			} else {
				panic(fmt.Sprintf("StoreInt64 dst is not a field address: marker=%q", dst.marker))
			}
		default:
			if g.storageMode {
				if g.emitNestedStorageGetter(name, v, callee) {
					break
				}
				if g.tryEmitJITHelperCall(name, callee, v.Call.Args) {
					break
				}
				if result, ok := g.tryInlineCall(callee, v.Call.Args, nil); ok {
					if name != "" {
						g.vals[name] = result
					}
					break
				}
				// Methods that implement an encoding helper are part of the storage
				// reader, rather than a native boundary. Keep their SSA in the same
				// generated function so the finished receiver remains a compile-time
				// specialization input.
				if result, ok := g.tryInlineStorageMethod(callee, v.Call.Args); ok {
					if name != "" {
						g.vals[name] = result
					}
					break
				}
				if g.emitGenericStaticCall(name, callee, v.Call.Args) {
					break
				}
				if callee.Blocks == nil {
					panic(fmt.Sprintf("unsupported call: %s", v))
				}
				result := g.inlineCall(callee, v.Call.Args, nil)
				if name != "" {
					g.vals[name] = result
				}
				break
			}
			if g.tryEmitJITHelperCall(name, callee, v.Call.Args) {
				break
			}
			if result, ok := g.tryInlineCall(callee, v.Call.Args, nil); ok {
				if name != "" {
					if _, signature := v.Type().Underlying().(*types.Signature); signature {
						result.marker = "_gofunc_variadic"
					}
					g.vals[name] = result
				}
				break
			}
			if !g.emitGenericStaticCall(name, callee, v.Call.Args) {
				panic(fmt.Sprintf("unsupported call: %s", v))
			}
		}

	case *ssa.BinOp:
		// Check for string concatenation before integer path
		if basic, ok := v.X.Type().Underlying().(*types.Basic); ok && basic.Kind() == types.String {
			materializeString := func(value ssa.Value) genVal {
				resolved := g.resolveValue(value)
				if resolved.marker == "_gostring" {
					return resolved
				}
				dv := g.allocDesc()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", resolved.goVar)
				g.emit("\tctx.TrackImm(%s.Imm)", resolved.goVar)
				g.emit("\tptrWord, _ := %s.Imm.RawWords()", resolved.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocRegPair, Type: tagString, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}", dv)
				g.emit("\tctx.EmitMovRegImm64(%s.Reg, uint64(ptrWord))", dv)
				g.emit("\tctx.EmitMovRegImm64(%s.Reg2, uint64(len(%s.Imm.String())))", dv, resolved.goVar)
				g.emit("\tctx.BindReg(%s.Reg, &%s)", dv, dv)
				g.emit("\tctx.BindReg(%s.Reg2, &%s)", dv, dv)
				g.emit("} else {")
				g.emit("\t%s = %s", dv, resolved.goVar)
				g.emit("}")
				return genVal{goVar: dv, isDesc: true, marker: "_gostring"}
			}
			if v.Op == token.ADD {
				// String concatenation: call runtime concat function
				xVal := g.resolveValue(v.X)
				yVal := g.resolveValue(v.Y)
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(ConcatStrings), []JITValueDesc{%s, %s}, 2)", dv, xVal.goVar, yVal.goVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_gostring"}
				break
			}
			if v.Op == token.EQL || v.Op == token.NEQ {
				xVal := materializeString(v.X)
				yVal := materializeString(v.Y)
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(JITStringEqual), []JITValueDesc{%s, %s}, 1)", dv, xVal.goVar, yVal.goVar)
				g.emit("ctx.EmitAndRegImm32(%s.Reg, 1)", dv)
				if v.Op == token.NEQ {
					g.emit("ctx.EmitCmpRegImm32(%s.Reg, 0)", dv)
					g.emit("ctx.EmitSetcc(%s.Reg, CondEqual)", dv)
				}
				g.emit("%s.Type = tagBool", dv)
				g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
		}
		xVal := g.resolveValue(v.X)
		_, _, resultIsInteger := intTypeInfo(v.Type())
		_, _, leftIsInteger := intTypeInfo(v.X.Type())
		if (v.Op == token.ADD || v.Op == token.SUB) && resultIsInteger && leftIsInteger {
			if constantOperand, ok := v.Y.(*ssa.Const); ok {
				if value, exact := constant.Int64Val(constantOperand.Value); exact && value == 0 {
					sourceName := v.X.Name()
					if _, sourceIsConstant := v.X.(*ssa.Const); !sourceIsConstant {
						g.ssaAliases[name] = sourceName
						g.refCounts[sourceName] += g.refCounts[name]
						delete(g.refCounts, name)
					}
					g.vals[name] = xVal
					break
				}
			}
		}
		plannedTarget := g.plannedPhiTarget(v)
		directResultMarker := g.directResultPayloads[name]
		directResult := directResultMarker == "_newint" || directResultMarker == "_newfloat"
		directBoolResult := directResultMarker == "_newbool" || directResultMarker == "_raw"
		resultTargetVar := ""
		if directResult || directBoolResult {
			resultTargetVar = g.allocTemp("resultTarget")
			g.emit("%s := false", resultTargetVar)
			// A multi-block helper can route this value through a Phi that does
			// not retain the producer's placement marker. Raw-return lowering uses
			// the marker when it survives; other arms still need valid Go output.
			g.emit("_ = %s", resultTargetVar)
		}
		// Check if v.X has more remaining uses (excluding this one).
		// If so, destructive operations must copy before modifying.
		xMultiUse := false
		if _, isConst := v.X.(*ssa.Const); !isConst {
			xMultiUse = g.ssaValueUsesRemaining(v.X.Name()) > 1
		}
		if v.Op == token.SUB || v.Op == token.ADD {
			// Conservative for + and -: avoid destructive updates on x to prevent
			// alias/overwrite corner cases when SSA values are reused later.
			xMultiUse = true
		}
		if g.usedByOutgoingPhi(v.X.Name()) {
			xMultiUse = true
		}
		if g.storageMode {
			// Nested storage CFGs still share descriptors outside the static
			// alias set. Preserve those operands until the planner models the
			// complete inlined receiver graph.
			xMultiUse = true
		}
		if g.isFieldCachedDesc(xVal.goVar) {
			xMultiUse = true
		}
		if directResult {
			// Keep the input intact until the result placement is selected. The
			// selected register can then be the caller's result.Reg2.
			xMultiUse = true
		}
		if floatAluOp := floatAluEmitFunc(v.Op); floatAluOp != "" && isFloat64Type(v.Type()) && isFloat64Type(v.X.Type()) && isFloat64Type(v.Y.Type()) {
			if g.nativeFP {
				yVal := g.resolveValue(v.Y)
				dv := g.allocDesc()
				g.emit("%s := ctx.EmitFloatBinary(&%s, &%s, %s)", dv, xVal.goVar, yVal.goVar, floatAluEnum(v.Op))
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
			dv := g.allocDesc()
			goOp := goOpStr(v.Op)
			if c, ok := v.Y.(*ssa.Const); ok {
				cmpVal, ok := constFloat64Value(c.Value)
				if !ok {
					panic(fmt.Sprintf("unsupported float arithmetic const kind: %s", c))
				}
				bits := math.Float64bits(cmpVal)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(%s.Imm.Float() %s %g)}", dv, xVal.goVar, goOp, cmpVal)
				g.emit("} else {")
				if xMultiUse {
					g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directResult, plannedTarget, xVal.goVar+".Reg")
					g.emit("\tctx.EmitMovRegReg(scratch, %s.Reg)", xVal.goVar)
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%d))", bits)
					g.emit("\tctx.%s(scratch, ctx.ScratchReg)", floatAluOp)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: scratch}", dv)
				} else {
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%d))", bits)
					g.emit("\tctx.%s(%s.Reg, ctx.ScratchReg)", floatAluOp, xVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(%s.Imm.Float() %s %s.Imm.Float())}", dv, xVal.goVar, goOp, yVal.goVar)
				g.emit("} else if %s.Loc == LocImm {", xVal.goVar)
				g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directResult, plannedTarget, yVal.goVar+".Reg")
				g.emit("\t_, xBits := %s.Imm.RawWords()", xVal.goVar)
				g.emit("\tctx.EmitMovRegImm64(scratch, xBits)")
				g.emit("\tctx.%s(scratch, %s.Reg)", floatAluOp, yVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: scratch}", dv)
				g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
				if xMultiUse {
					g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directResult, plannedTarget, xVal.goVar+".Reg")
					g.emit("\tctx.EmitMovRegReg(scratch, %s.Reg)", xVal.goVar)
					g.emit("\t_, yBits := %s.Imm.RawWords()", yVal.goVar)
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, yBits)")
					g.emit("\tctx.%s(scratch, ctx.ScratchReg)", floatAluOp)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: scratch}", dv)
				} else {
					g.emit("\t_, yBits := %s.Imm.RawWords()", yVal.goVar)
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, yBits)")
					g.emit("\tctx.%s(%s.Reg, ctx.ScratchReg)", floatAluOp, xVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocResultAwareReg(copyReg, resultTargetVar, "\t", directResult, plannedTarget, xVal.goVar+".Reg", yVal.goVar+".Reg")
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tctx.%s(%s, %s.Reg)", floatAluOp, copyReg, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tctx.%s(%s.Reg, %s.Reg)", floatAluOp, xVal.goVar, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			if directResult {
				g.emit("if %s && %s.Loc == LocReg { ctx.BindReg(result.Reg2, &result) }", resultTargetVar, dv)
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true, resultTargetVar: resultTargetVar}
			break
		}
		xSigned, _, xIsInt := intTypeInfo(v.X.Type())
		ySigned, _, yIsInt := intTypeInfo(v.Y.Type())
		resSigned, resBits, resIsInt := intTypeInfo(v.Type())
		narrowUnsigned := resIsInt && !resSigned && resBits > 0 && resBits < 64
		cc := opToCC(v.Op)
		unsignedCompare := cc != "" && xIsInt && yIsInt && !xSigned && !ySigned
		if unsignedCompare {
			cc = opToCCUnsigned(v.Op)
		}
		goOp := goOpStr(v.Op)
		if cc != "" {
			lazyReturn := !g.storageMode && g.inlineEndLabel == "" && valueFeedsImmediateReturn(v)
			flagsOnly := comparisonFeedsImmediateIf(v) || lazyReturn
			dv := g.allocDesc()
			if c, ok := v.Y.(*ssa.Const); ok && c.Value == nil && (v.Op == token.EQL || v.Op == token.NEQ) {
				nilComparable := false
				switch v.X.Type().Underlying().(type) {
				case *types.Pointer, *types.Interface, *types.Slice, *types.Map, *types.Chan, *types.Signature:
					nilComparable = true
				}
				if nilComparable {
					// SSA MakeClosure carries its function and captures as compiler
					// data. It is provably non-nil and has no machine register to
					// compare; retain that proof through ordinary helper arguments.
					if xVal.marker == "_go_closure" {
						g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%t)}", dv, v.Op == token.NEQ)
						g.vals[name] = genVal{goVar: dv, isDesc: true}
						break
					}
					g.emit("var %s JITValueDesc", dv)
					g.emit("if %s.Loc == LocImm {", xVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.IsNil() %s true)}", dv, xVal.goVar, goOp)
					g.emit("} else {")
					g.emit("\tctx.EnsureDesc(&%s)", xVal.goVar)
					g.emit("\tif %s.Loc != LocReg && %s.Loc != LocRegPair && %s.Loc != LocRegTriple { panic(\"jit: nil comparison requires a register value\") }", xVal.goVar, xVal.goVar, xVal.goVar)
					rv := g.allocReg()
					if flagsOnly {
						g.emitAllocRegExcept(rv, "\t", xMultiUse, xVal)
					} else {
						g.emitAllocBooleanResultReg(rv, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg")
					}
					g.emit("\tctx.EmitCmpRegImm32(%s.Reg, 0)", xVal.goVar)
					if flagsOnly {
						if lazyReturn {
							g.emit("\t%s = ctx.DeferBooleanFlags(%s, %s)", dv, rv, cc)
						} else {
							g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: %s}", dv, rv, cc)
						}
						g.emit("\tctx.BindReg(%s, &%s)", rv, dv)
					} else {
						g.emit("\tctx.EmitSetcc(%s, %s)", rv, cc)
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, rv)
					}
					g.emit("}")
					marker := ""
					if flagsOnly {
						marker = "_flags"
					}
					g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, resultTargetVar: resultTargetVar}
					break
				}
			}
			if sbx, okx := v.X.Type().Underlying().(*types.Basic); okx && sbx.Kind() == types.String {
				if sby, oky := v.Y.Type().Underlying().(*types.Basic); oky && sby.Kind() == types.String {
					if c, ok := v.Y.(*ssa.Const); ok {
						s := constant.StringVal(c.Value)
						if s == "" && (v.Op == token.EQL || v.Op == token.NEQ) {
							g.emit("var %s JITValueDesc", dv)
							g.emit("if %s.Loc == LocImm {", xVal.goVar)
							g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.String() %s \"\")}", dv, xVal.goVar, goOp)
							g.emit("} else if %s.Loc == LocRegPair {", xVal.goVar)
							rv := g.allocReg()
							g.emitAllocBooleanResultReg(rv, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg", xVal.goVar+".Reg2")
							g.emit("\tctx.EmitCmpRegImm32(%s.Reg2, 0)", xVal.goVar)
							g.emit("\tctx.EmitSetcc(%s, %s)", rv, cc)
							g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, rv)
							g.emit("} else {")
							g.emit("\tpanic(\"jit: string compare expects LocRegPair or LocImm\")")
							g.emit("}")
							g.vals[name] = genVal{goVar: dv, isDesc: true, resultTargetVar: resultTargetVar}
							break
						}
					}
					panic(fmt.Sprintf("unsupported compare const kind: %s", v.Y))
				}
			}
			if isFloat64Type(v.X.Type()) && isFloat64Type(v.Y.Type()) {
				if g.nativeFP {
					yVal := g.resolveValue(v.Y)
					g.emit("%s := ctx.EmitFloatCompare(&%s, &%s, %s)", dv, xVal.goVar, yVal.goVar, cc)
					g.vals[name] = genVal{goVar: dv, isDesc: true, resultTargetVar: resultTargetVar}
					break
				}
				// Reversing LT/LE operands turns them into unsigned GT/GE flags.
				// Those conditions already reject unordered (NaN), so one Jcc
				// represents the result without SETcc/parity/boolean packaging.
				flagsFloat := flagsOnly && (v.Op == token.LSS || v.Op == token.LEQ || v.Op == token.GTR || v.Op == token.GEQ)
				emitComparison := func(dst, left, right string) {
					if !flagsFloat {
						g.emit("\tctx.EmitCmpFloat64Setcc(%s, %s, %s, %s)", dst, left, right, cc)
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, dst)
						return
					}
					if v.Op == token.LSS || v.Op == token.LEQ {
						left, right = right, left
					}
					condition := "CondUnsignedAbove"
					if v.Op == token.LEQ || v.Op == token.GEQ {
						condition = "CondUnsignedAboveOrEqual"
					}
					g.emit("\tctx.EmitCmpFloat64(%s, %s)", left, right)
					if lazyReturn {
						g.emit("\t%s = ctx.DeferBooleanFlags(%s, %s)", dv, dst, condition)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: %s}", dv, dst, condition)
					}
					g.emit("\tctx.BindReg(%s, &%s)", dst, dv)
				}
				if c, ok := v.Y.(*ssa.Const); ok {
					cmpVal, ok := constFloat64Value(c.Value)
					if !ok {
						panic(fmt.Sprintf("unsupported compare const kind: %s", c))
					}
					bits := math.Float64bits(cmpVal)
					g.emit("var %s JITValueDesc", dv)
					g.emit("if %s.Loc == LocImm {", xVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.Float() %s %g)}", dv, xVal.goVar, goOp, cmpVal)
					g.emit("} else {")
					rv := g.allocReg()
					g.emitAllocBooleanResultReg(rv, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg")
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%d))", bits)
					emitComparison(rv, xVal.goVar+".Reg", "ctx.ScratchReg")
					g.emit("}")
				} else {
					yVal := g.resolveValue(v.Y)
					g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
					g.emit("var %s JITValueDesc", dv)
					g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.Float() %s %s.Imm.Float())}", dv, xVal.goVar, goOp, yVal.goVar)
					g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
					rv := g.allocReg()
					g.emitAllocBooleanResultReg(rv, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg")
					g.emit("\t_, yBits := %s.Imm.RawWords()", yVal.goVar)
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, yBits)")
					emitComparison(rv, xVal.goVar+".Reg", "ctx.ScratchReg")
					g.emit("} else if %s.Loc == LocImm {", xVal.goVar)
					rv2 := g.allocReg()
					g.emitAllocBooleanResultReg(rv2, resultTargetVar, "\t", directResultMarker, yVal.goVar+".Reg")
					g.emit("\t_, xBits := %s.Imm.RawWords()", xVal.goVar)
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, xBits)")
					emitComparison(rv2, "ctx.ScratchReg", yVal.goVar+".Reg")
					g.emit("} else {")
					rv3 := g.allocReg()
					g.emitAllocBooleanResultReg(rv3, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg", yVal.goVar+".Reg")
					emitComparison(rv3, xVal.goVar+".Reg", yVal.goVar+".Reg")
					g.emit("}")
				}
				marker := ""
				if flagsFloat {
					marker = "_flags"
				}
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, resultTargetVar: resultTargetVar}
				break
			}
			if c, ok := v.Y.(*ssa.Const); ok {
				cmpVal, ok := constInt64Value(c.Value)
				if !ok {
					panic(fmt.Sprintf("unsupported compare const kind: %s", c))
				}
				// Constant-fold if x is LocImm
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				if unsignedCompare {
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(%s.Imm.Int()) %s uint64(0x%x))}", dv, xVal.goVar, goOp, uint64(cmpVal))
				} else {
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.Int() %s %d)}", dv, xVal.goVar, goOp, cmpVal)
				}
				g.emit("} else {")
				flagsReg := ""
				if flagsOnly {
					flagsReg = g.allocReg()
					g.emitAllocRegExcept(flagsReg, "\t", xMultiUse, xVal)
				}
				if fitsInt32(cmpVal) {
					g.emit("\tctx.EmitCmpRegImm32(%s.Reg, %d)", xVal.goVar, cmpVal)
				} else {
					g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, 0x%x)", uint64(cmpVal))
					g.emit("\tctx.EmitCmpInt64(%s.Reg, ctx.ScratchReg)", xVal.goVar)
				}
				if flagsOnly {
					if lazyReturn {
						g.emit("\t%s = ctx.DeferBooleanFlags(%s, %s)", dv, flagsReg, cc)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: %s}", dv, flagsReg, cc)
					}
					g.emit("\tctx.BindReg(%s, &%s)", flagsReg, dv)
				} else {
					// CMP is non-destructive, but SETcc requires a fresh result register.
					rv := g.allocReg()
					g.emitAllocBooleanResultReg(rv, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg")
					g.emit("\tctx.EmitSetcc(%s, %s)", rv, cc)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, rv)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				if unsignedCompare {
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(uint64(%s.Imm.Int()) %s uint64(%s.Imm.Int()))}", dv, xVal.goVar, goOp, yVal.goVar)
				} else {
					g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%s.Imm.Int() %s %s.Imm.Int())}", dv, xVal.goVar, goOp, yVal.goVar)
				}
				g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
				flagsRegY := ""
				if flagsOnly {
					flagsRegY = g.allocReg()
					g.emitAllocRegExcept(flagsRegY, "\t", xMultiUse, xVal)
				}
				g.emit("\tif %s.Imm.Int() >= -2147483648 && %s.Imm.Int() <= 2147483647 {", yVal.goVar, yVal.goVar)
				g.emit("\t\tctx.EmitCmpRegImm32(%s.Reg, int32(%s.Imm.Int()))", xVal.goVar, yVal.goVar)
				g.emit("\t} else {")
				g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", yVal.goVar)
				g.emit("\t\tctx.EmitCmpInt64(%s.Reg, ctx.ScratchReg)", xVal.goVar)
				g.emit("\t}")
				if flagsOnly {
					if lazyReturn {
						g.emit("\t%s = ctx.DeferBooleanFlags(%s, %s)", dv, flagsRegY, cc)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: %s}", dv, flagsRegY, cc)
					}
					g.emit("\tctx.BindReg(%s, &%s)", flagsRegY, dv)
				} else {
					rv := g.allocReg()
					g.emitAllocBooleanResultReg(rv, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg")
					g.emit("\tctx.EmitSetcc(%s, %s)", rv, cc)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, rv)
				}
				g.emit("} else if %s.Loc == LocImm {", xVal.goVar)
				// x is imm, y is reg → materialize x, CMP
				flagsRegX := ""
				if flagsOnly {
					flagsRegX = g.allocReg()
					g.emit("\t%s := ctx.AllocReg()", flagsRegX)
				}
				g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", xVal.goVar)
				g.emit("\tctx.EmitCmpInt64(ctx.ScratchReg, %s.Reg)", yVal.goVar)
				if flagsOnly {
					if lazyReturn {
						g.emit("\t%s = ctx.DeferBooleanFlags(%s, %s)", dv, flagsRegX, cc)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: %s}", dv, flagsRegX, cc)
					}
					g.emit("\tctx.BindReg(%s, &%s)", flagsRegX, dv)
				} else {
					rv2 := g.allocReg()
					g.emitAllocBooleanResultReg(rv2, resultTargetVar, "\t", directResultMarker, yVal.goVar+".Reg")
					g.emit("\tctx.EmitSetcc(%s, %s)", rv2, cc)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, rv2)
				}
				g.emit("} else {")
				flagsRegBoth := ""
				if flagsOnly {
					flagsRegBoth = g.allocReg()
					g.emitAllocRegExcept(flagsRegBoth, "\t", xMultiUse, xVal)
				}
				g.emit("\tctx.EmitCmpInt64(%s.Reg, %s.Reg)", xVal.goVar, yVal.goVar)
				if flagsOnly {
					if lazyReturn {
						g.emit("\t%s = ctx.DeferBooleanFlags(%s, %s)", dv, flagsRegBoth, cc)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocFlags, Type: tagBool, Reg: %s, Condition: %s}", dv, flagsRegBoth, cc)
					}
					g.emit("\tctx.BindReg(%s, &%s)", flagsRegBoth, dv)
				} else {
					// Protect xVal.Reg when multi-use: SETcc must not clobber it.
					rv3 := g.allocReg()
					g.emitAllocBooleanResultReg(rv3, resultTargetVar, "\t", directResultMarker, xVal.goVar+".Reg", yVal.goVar+".Reg")
					g.emit("\tctx.EmitSetcc(%s, %s)", rv3, cc)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagBool, Reg: %s}", dv, rv3)
				}
				g.emit("}")
			}
			marker := ""
			if flagsOnly {
				marker = "_flags"
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, resultTargetVar: resultTargetVar}
		} else if aluEmitFunc(v.Op) != "" {
			// Arithmetic BinOp: ADD, SUB, MUL
			dv := g.allocDesc()
			directIntResult := directResultMarker == "_newint"
			canonicalALU32 := narrowUnsigned && resBits == 32 && (v.Op == token.ADD || v.Op == token.SUB)
			intWidth := 64
			if canonicalALU32 {
				intWidth = 32
			}
			intOp := g.intAluEnum(v.Op)
			if c, ok := v.Y.(*ssa.Const); ok {
				cmpVal, ok := constInt64Value(c.Value)
				if !ok {
					panic(fmt.Sprintf("unsupported arithmetic const kind: %s", c))
				}
				if xVal.isDesc {
					g.emit("ctx.EnsureDesc(&%s)", xVal.goVar)
				}
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() %s %d)}", dv, xVal.goVar, goOpStr(v.Op), cmpVal)
				g.emit("} else {")
				if xMultiUse {
					// x is needed again → result must go into a fresh register
					if v.Op == token.SUB {
						// SUB is non-commutative: copy x, then subtract const
						g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directIntResult, plannedTarget, xVal.goVar+".Reg")
						g.emit("\tctx.EmitMovRegReg(scratch, %s.Reg)", xVal.goVar)
						g.emit("\tctx.EmitIntBinaryImm(%s, %d, scratch, %d)", intOp, intWidth, cmpVal)
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: scratch}", dv)
					} else {
						// ADD/MUL: commutative, order doesn't matter
						g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directIntResult, plannedTarget, xVal.goVar+".Reg")
						g.emit("\tctx.EmitMovRegReg(scratch, %s.Reg)", xVal.goVar)
						g.emit("\tctx.EmitIntBinaryImm(%s, %d, scratch, %d)", intOp, intWidth, cmpVal)
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: scratch}", dv)
					}
				} else {
					// x is consumed; prefer immediate-form ALU to avoid materializing constants in a temp register.
					g.emit("\tctx.EmitIntBinaryImm(%s, %d, %s.Reg, %d)", intOp, intWidth, xVal.goVar, cmpVal)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				if g.storageMode {
					// Storage emitters retain their established simultaneous-materialization
					// contract until their cross-block register homes are represented lazily.
					g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
				} else {
					g.emit("ctx.SyncDesc(&%s)", xVal.goVar)
					g.emit("ctx.SyncDesc(&%s)", yVal.goVar)
				}
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() %s %s.Imm.Int())}", dv, xVal.goVar, goOpStr(v.Op), yVal.goVar)
				// Identity optimizations: ADD/SUB 0 is no-op
				if v.Op == token.ADD || v.Op == token.SUB {
					// y is LocImm 0 → x + 0 = x, x - 0 = x
					g.emit("} else if %s.Loc == LocImm && %s.Imm.Int() == 0 {", yVal.goVar, yVal.goVar)
					g.emit("\tctx.EnsureDesc(&%s)", xVal.goVar)
					if xMultiUse {
						copyReg := g.allocReg()
						g.emitAllocResultAwareReg(copyReg, resultTargetVar, "\t", directIntResult, plannedTarget, xVal.goVar+".Reg")
						g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
					} else {
						g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
					}
				}
				if v.Op == token.ADD {
					// x is LocImm 0 → 0 + y = y (commutative)
					g.emit("} else if %s.Loc == LocImm && %s.Imm.Int() == 0 {", xVal.goVar, xVal.goVar)
					g.emit("\tctx.EnsureDesc(&%s)", yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, yVal.goVar)
				}
				g.emit("} else if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\tctx.EnsureDesc(&%s)", yVal.goVar)
				g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directIntResult, plannedTarget, yVal.goVar+".Reg")
				if v.Op == token.ADD || v.Op == token.MUL {
					// Commutative operations can retain x as an immediate operand.
					g.emit("\tctx.EmitMovRegReg(scratch, %s.Reg)", yVal.goVar)
					g.emit("\tctx.EmitIntBinaryImm(%s, %d, scratch, %s.Imm.Int())", intOp, intWidth, xVal.goVar)
				} else {
					g.emit("\tctx.EmitMovRegImm64(scratch, uint64(%s.Imm.Int()))", xVal.goVar)
					g.emit("\tctx.EmitIntBinary(%s, %d, scratch, &%s)", intOp, intWidth, yVal.goVar)
				}
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: scratch}", dv)
				g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
				g.emit("\tctx.EnsureDesc(&%s)", xVal.goVar)
				if xMultiUse {
					g.emitAllocResultAwareReg("scratch", resultTargetVar, "\t", directIntResult, plannedTarget, xVal.goVar+".Reg")
					g.emit("\tctx.EmitMovRegReg(scratch, %s.Reg)", xVal.goVar)
					g.emit("\tctx.EmitIntBinaryImm(%s, %d, scratch, %s.Imm.Int())", intOp, intWidth, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: scratch}", dv)
				} else {
					g.emit("\tctx.EmitIntBinaryImm(%s, %d, %s.Reg, %s.Imm.Int())", intOp, intWidth, xVal.goVar, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else {")
				g.emit("\tctx.EnsureDesc(&%s)", xVal.goVar)
				g.emit("\tctx.SyncDesc(&%s)", yVal.goVar)
				if xMultiUse {
					copyReg := g.allocReg()
					if g.storageMode {
						g.emitAllocResultAwareReg(copyReg, resultTargetVar, "\t", directIntResult, plannedTarget, xVal.goVar+".Reg", yVal.goVar+".Reg")
					} else {
						g.emitAllocResultAwareRegLazyOperand(copyReg, resultTargetVar, "\t", directIntResult, plannedTarget, yVal.goVar, xVal.goVar+".Reg")
					}
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tctx.EmitIntBinary(%s, %d, %s, &%s)", intOp, intWidth, copyReg, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tctx.EmitIntBinary(%s, %d, %s.Reg, &%s)", intOp, intWidth, xVal.goVar, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			}
			// Neutralize xVal if its register was transferred to the result (destructive ALU)
			if narrowUnsigned && !canonicalALU32 {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			if directIntResult {
				g.emit("if %s && %s.Loc == LocReg { ctx.BindReg(result.Reg2, &result) }", resultTargetVar, dv)
			}
			canonicalBits := 0
			if resBits == 64 || narrowUnsigned {
				// Unsigned narrow results were explicitly masked above; full-width
				// integer operations are canonical by construction. Preserve that
				// fact so a following SSA widening conversion aliases the value
				// instead of emitting a second normalization sequence.
				canonicalBits = resBits
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true, resultTargetVar: resultTargetVar,
				canonicalIntBits: canonicalBits, canonicalIntSigned: resSigned}
		} else if v.Op == token.QUO {
			// Integer division: uses SHR for power-of-2, IDIV otherwise
			dv := g.allocDesc()
			if c, ok := v.Y.(*ssa.Const); ok {
				divisor := c.Int64()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() / %d)}", dv, xVal.goVar, divisor)
				g.emit("} else {")
				if xMultiUse {
					// Copy to fresh register (xVal is needed again)
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					if divisor > 0 && (divisor&(divisor-1)) == 0 {
						shift := 0
						for d := divisor; d > 1; d >>= 1 {
							shift++
						}
						g.emit("\tctx.EmitShrRegImm8(%s, %d)", copyReg, shift)
					} else {
						g.emit("\tctx.EmitIdivRegImm(%s, %d)", copyReg, divisor)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					if divisor > 0 && (divisor&(divisor-1)) == 0 {
						shift := 0
						for d := divisor; d > 1; d >>= 1 {
							shift++
						}
						g.emit("\tctx.EmitShrRegImm8(%s.Reg, %d)", xVal.goVar, shift)
					} else {
						g.emit("\tctx.EmitIdivRegImm(%s.Reg, %d)", xVal.goVar, divisor)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() / %s.Imm.Int())}", dv, xVal.goVar, yVal.goVar)
				g.emit("} else {")
				g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(JITIntDiv), []JITValueDesc{%s, %s}, 1)", dv, xVal.goVar, yVal.goVar)
				g.emit("}")
			}
			// Neutralize xVal if its register was transferred to the result
			if narrowUnsigned {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.REM {
			// Integer modulo
			dv := g.allocDesc()
			if c, ok := v.Y.(*ssa.Const); ok {
				divisor := c.Int64()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() %% %d)}", dv, xVal.goVar, divisor)
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					if divisor > 0 && (divisor&(divisor-1)) == 0 {
						g.emit("\tctx.EmitAndRegImm32(%s, %d)", copyReg, divisor-1)
					} else {
						g.emit("\tctx.EmitIremRegImm(%s, %d)", copyReg, divisor)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					if divisor > 0 && (divisor&(divisor-1)) == 0 {
						g.emit("\tctx.EmitAndRegImm32(%s.Reg, %d)", xVal.goVar, divisor-1)
					} else {
						g.emit("\tctx.EmitIremRegImm(%s.Reg, %d)", xVal.goVar, divisor)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() %% %s.Imm.Int())}", dv, xVal.goVar, yVal.goVar)
				g.emit("} else {")
				g.emit("\t%s = ctx.EmitGoCallScalar(GoFuncAddr(JITIntRem), []JITValueDesc{%s, %s}, 1)", dv, xVal.goVar, yVal.goVar)
				g.emit("}")
			}
			// Neutralize xVal if its register was transferred to the result
			if narrowUnsigned {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.SHL || v.Op == token.SHR {
			// Shift operations
			dv := g.allocDesc()
			emitFn := "EmitShiftLeft"
			boundedShift := ssaUnsignedValueBelow(v.Y, 64)
			immFn := "EmitShlRegImm8"
			goShOp := "<<"
			if v.Op == token.SHR {
				emitFn = "EmitShiftRight"
				immFn = "EmitShrRegImm8"
				goShOp = ">>"
			}
			if c, ok := v.Y.(*ssa.Const); ok {
				shiftAmt := c.Int64()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(uint64(%s.Imm.Int()) %s %d))}", dv, xVal.goVar, goShOp, shiftAmt)
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tctx.%s(%s, %d)", immFn, copyReg, shiftAmt)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tctx.%s(%s.Reg, %d)", immFn, xVal.goVar, shiftAmt)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(uint64(%s.Imm.Int()) %s uint64(%s.Imm.Int())))}", dv, xVal.goVar, goShOp, yVal.goVar)
				g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
				// y (shift amount) is const
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tctx.%s(%s, uint8(%s.Imm.Int()))", immFn, copyReg, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tctx.%s(%s.Reg, uint8(%s.Imm.Int()))", immFn, xVal.goVar, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else {")
				g.emit("\tshiftSrc := %s.Reg", xVal.goVar)
				if xMultiUse {
					copyReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(%s.Reg, %s.Reg)", copyReg, xVal.goVar, yVal.goVar)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tshiftSrc = %s", copyReg)
				}
				g.emit("\tctx.%s(shiftSrc, %s.Reg, %t)", emitFn, yVal.goVar, boundedShift)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: shiftSrc}", dv)
				g.emit("}")
			}
			// Neutralize xVal if its register was transferred to the result
			if narrowUnsigned {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.AND {
			// Bitwise AND
			dv := g.allocDesc()
			if c, ok := v.Y.(*ssa.Const); ok {
				cmpVal := c.Int64()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() & %d)}", dv, xVal.goVar, cmpVal)
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					if fitsInt32(cmpVal) {
						g.emit("\tctx.EmitAndRegImm32(%s, int32(%d))", copyReg, cmpVal)
					} else {
						g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, 0x%x)", uint64(cmpVal))
						g.emit("\tctx.EmitAndInt64(%s, ctx.ScratchReg)", copyReg)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					if fitsInt32(cmpVal) {
						g.emit("\tctx.EmitAndRegImm32(%s.Reg, int32(%d))", xVal.goVar, cmpVal)
					} else {
						g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, 0x%x)", uint64(cmpVal))
						g.emit("\tctx.EmitAndInt64(%s.Reg, ctx.ScratchReg)", xVal.goVar)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() & %s.Imm.Int())}", dv, xVal.goVar, yVal.goVar)
				g.emit("} else if %s.Loc == LocImm {", xVal.goVar)
				g.emitAllocRegExcept("scratch", "\t", true, yVal)
				g.emit("\tctx.EmitMovRegImm64(scratch, uint64(%s.Imm.Int()))", xVal.goVar)
				g.emit("\tctx.EmitAndInt64(scratch, %s.Reg)", yVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: scratch}", dv)
				g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tif %s.Imm.Int() >= -2147483648 && %s.Imm.Int() <= 2147483647 {", yVal.goVar, yVal.goVar)
					g.emit("\t\tctx.EmitAndRegImm32(%s, int32(%s.Imm.Int()))", copyReg, yVal.goVar)
					g.emit("\t} else {")
					g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", yVal.goVar)
					g.emit("\t\tctx.EmitAndInt64(%s, ctx.ScratchReg)", copyReg)
					g.emit("\t}")
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tif %s.Imm.Int() >= -2147483648 && %s.Imm.Int() <= 2147483647 {", yVal.goVar, yVal.goVar)
					g.emit("\t\tctx.EmitAndRegImm32(%s.Reg, int32(%s.Imm.Int()))", xVal.goVar, yVal.goVar)
					g.emit("\t} else {")
					g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", yVal.goVar)
					g.emit("\t\tctx.EmitAndInt64(%s.Reg, ctx.ScratchReg)", xVal.goVar)
					g.emit("\t}")
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(%s.Reg, %s.Reg)", copyReg, xVal.goVar, yVal.goVar)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tctx.EmitAndInt64(%s, %s.Reg)", copyReg, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tctx.EmitAndInt64(%s.Reg, %s.Reg)", xVal.goVar, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			}
			if narrowUnsigned {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.XOR {
			// Copy the left operand so aliased and multiply-used inputs retain
			// their ownership. All backends already implement register XOR.
			yVal := g.resolveValue(v.Y)
			g.emit("ctx.EnsureDescsTogether(&%s, &%s)", xVal.goVar, yVal.goVar)
			dv := g.allocDesc()
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() ^ %s.Imm.Int())}", dv, xVal.goVar, yVal.goVar)
			g.emit("} else {")
			g.emit("\txorResult := ctx.AllocRegExcept(%s.Reg, %s.Reg)", xVal.goVar, yVal.goVar)
			g.emit("\tctx.EmitMovToReg(xorResult, %s)", xVal.goVar)
			g.emit("\tif %s.Loc == LocReg {", yVal.goVar)
			g.emit("\t\tctx.EmitXorInt64(xorResult, %s.Reg)", yVal.goVar)
			g.emit("\t} else {")
			g.emit("\t\txorOther := ctx.AllocRegExcept(xorResult)")
			g.emit("\t\tctx.EmitMovToReg(xorOther, %s)", yVal.goVar)
			g.emit("\t\tctx.EmitXorInt64(xorResult, xorOther)")
			g.emit("\t\tctx.FreeReg(xorOther)")
			g.emit("\t}")
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: xorResult}", dv)
			g.emit("}")
			if narrowUnsigned {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if v.Op == token.OR {
			// Bitwise OR
			dv := g.allocDesc()
			if c, ok := v.Y.(*ssa.Const); ok {
				cmpVal := c.Int64()
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s.Loc == LocImm {", xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() | %d)}", dv, xVal.goVar, cmpVal)
				g.emit("} else if %d == 0 {", cmpVal)
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					if fitsInt32(cmpVal) {
						g.emit("\tctx.EmitOrRegImm32(%s, int32(%d))", copyReg, cmpVal)
					} else {
						g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, 0x%x)", uint64(cmpVal))
						g.emit("\tctx.EmitOrInt64(%s, ctx.ScratchReg)", copyReg)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					if fitsInt32(cmpVal) {
						g.emit("\tctx.EmitOrRegImm32(%s.Reg, int32(%d))", xVal.goVar, cmpVal)
					} else {
						g.emit("\tctx.EmitMovRegImm64(ctx.ScratchReg, 0x%x)", uint64(cmpVal))
						g.emit("\tctx.EmitOrInt64(%s.Reg, ctx.ScratchReg)", xVal.goVar)
					}
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			} else {
				yVal := g.resolveValue(v.Y)
				g.emit("var %s JITValueDesc", dv)
				g.emit("if %s {", bothImmCond(xVal.goVar, yVal.goVar))
				g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() | %s.Imm.Int())}", dv, xVal.goVar, yVal.goVar)
				g.emit("} else if %s.Loc == LocImm && %s.Imm.Int() == 0 {", xVal.goVar, xVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, yVal.goVar)
				g.emit("} else if %s.Loc == LocImm && %s.Imm.Int() == 0 {", yVal.goVar, yVal.goVar)
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else if %s.Loc == LocImm {", xVal.goVar)
				g.emitAllocRegExcept("scratch", "\t", true, yVal)
				g.emit("\tctx.EmitMovRegImm64(scratch, uint64(%s.Imm.Int()))", xVal.goVar)
				g.emit("\tctx.EmitOrInt64(scratch, %s.Reg)", yVal.goVar)
				g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: scratch}", dv)
				g.emit("} else if %s.Loc == LocImm {", yVal.goVar)
				if xMultiUse {
					copyReg := g.allocReg()
					g.emitAllocRegExcept(copyReg, "\t", true, xVal)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tif %s.Imm.Int() >= -2147483648 && %s.Imm.Int() <= 2147483647 {", yVal.goVar, yVal.goVar)
					g.emit("\t\tctx.EmitOrRegImm32(%s, int32(%s.Imm.Int()))", copyReg, yVal.goVar)
					g.emit("\t} else {")
					g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", yVal.goVar)
					g.emit("\t\tctx.EmitOrInt64(%s, ctx.ScratchReg)", copyReg)
					g.emit("\t}")
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tif %s.Imm.Int() >= -2147483648 && %s.Imm.Int() <= 2147483647 {", yVal.goVar, yVal.goVar)
					g.emit("\t\tctx.EmitOrRegImm32(%s.Reg, int32(%s.Imm.Int()))", xVal.goVar, yVal.goVar)
					g.emit("\t} else {")
					g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", yVal.goVar)
					g.emit("\t\tctx.EmitOrInt64(%s.Reg, ctx.ScratchReg)", xVal.goVar)
					g.emit("\t}")
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("} else {")
				if xMultiUse {
					copyReg := g.allocReg()
					g.emit("\t%s := ctx.AllocRegExcept(%s.Reg, %s.Reg)", copyReg, xVal.goVar, yVal.goVar)
					g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", copyReg, xVal.goVar)
					g.emit("\tctx.EmitOrInt64(%s, %s.Reg)", copyReg, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, copyReg)
				} else {
					g.emit("\tctx.EmitOrInt64(%s.Reg, %s.Reg)", xVal.goVar, yVal.goVar)
					g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg}", dv, xVal.goVar)
				}
				g.emit("}")
			}
			// Neutralize xVal if its register was transferred to the result
			if narrowUnsigned {
				g.emitNormalizeUnsignedNarrow(dv, resBits)
			}
			g.emit("if %s.Loc == LocReg && %s.Loc == LocReg && %s.Reg == %s.Reg {", dv, xVal.goVar, dv, xVal.goVar)
			g.emit("\tctx.TransferReg(%s.Reg)", xVal.goVar)
			g.emit("\t%s.Loc = LocNone", xVal.goVar)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else {
			panic(fmt.Sprintf("unsupported BinOp %s", v.Op))
		}

	case *ssa.Return:
		if g.inlineEndLabel != "" {
			// Inlined multi-block function: MOV result to designated register, JMP to end
			g.emitInlineReturn(v)
		} else if g.multiBlock {
			g.emitReturnMultiBlock(v)
		} else {
			g.emitReturnSingleBlock(v)
		}

	case *ssa.Phi:
		// Phi output locations are fixed stack slots. Keep descriptors on stack
		// and materialize into registers only at use sites.
		if g.bbClosureMode {
			// In recursive BB-closure mode, phi descriptors are initialized at BB
			// entry via resetAllPhiDescsToStack()+initBlockPhiDescs.
			if gv, ok := g.vals[name]; ok && gv.isDesc {
				break
			}
		}
		if phiOff, ok := g.phiRegs[name]; ok {
			stackOff := "int32(" + phiOff + ")"
			if g.phiFrameFixup != "" {
				stackOff = "int32(" + g.phiFrameFixup + ")+" + stackOff
			}
			if g.phiTriple[name] {
				dv := g.allocDesc()
				g.emit("%s := JITValueDesc{Loc: LocStackTriple, Type: JITTypeUnknown, StackOff: %s}", dv, stackOff)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", pinAcrossBlock: true}
			} else if g.phiPair[name] {
				dv := g.allocDesc()
				g.emit("%s := JITValueDesc{Loc: LocStackPair, Type: JITTypeUnknown, StackOff: %s}", dv, stackOff)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
			} else {
				dv := g.allocDesc()
				g.emit("%s := JITValueDesc{Loc: LocStack, Type: JITTypeUnknown, StackOff: %s}", dv, stackOff)
				marker := ""
				if _, ok := v.Type().Underlying().(*types.Signature); ok {
					marker = "_gofunc"
				}
				gv := genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: marker != ""}
				if signed, bits, integer := intTypeInfo(v.Type()); integer {
					gv.canonicalIntBits = bits
					gv.canonicalIntSigned = signed
				}
				g.vals[name] = gv
			}
		} else {
			panic(fmt.Sprintf("phi %s has no allocated stack slot", name))
		}

	case *ssa.If:
		if g.bbClosureMode && !g.forceLegacyCFG {
			g.emitIfClosure(v)
			break
		}
		thenBB := v.Block().Succs[0].Index
		elseBB := v.Block().Succs[1].Index
		// SSA-constant condition: emit only taken edge and enqueue exactly one BB.
		if takenSuccPos, known := g.reachability.successor(v); known {
			takenBB := v.Block().Succs[takenSuccPos].Index
			g.emitEdgePhiMoves(takenBB, takenSuccPos)
			// Phase 2 pruning: only render the reachable branch.
			// If the target BB is not rendered yet, enqueue it next and fall through
			// without emitting an unconditional jump.
			// For already-rendered targets (backedge/cross-edge), emit a direct jump.
			if g.bbDone[g.scopedBBID(takenBB)] {
				if lbl, ok := g.bbLabels[g.scopedBBID(takenBB)]; ok {
					g.emit("ctx.EmitJmp(%s)", lbl)
				} else if posVar, ok := g.bbPosVars[g.scopedBBID(takenBB)]; ok {
					g.emit("ctx.EmitJmpToPos(%s)", posVar)
				} else {
					panic(fmt.Sprintf("jitgen: rendered BB%d requires jump label", takenBB))
				}
			} else {
				g.enqueueBBFront(takenBB)
			}
			break
		}
		cond := g.vals[v.Cond.Name()]
		if !cond.isDesc {
			panic(fmt.Sprintf("If: %s unimplemented for %s.Loc (descriptor missing: isDesc=false, goVar=%s, marker=%q; expected LocImm|LocReg)",
				v, v.Cond.Name(), cond.goVar, cond.marker))
		}
		// Materialize branch conditions before emitting cmp/jcc.
		// Phi-backed conditions may be LocStack at BB entry.
		condVar := g.allocDesc()
		g.emit("%s := %s", condVar, cond.goVar)
		if cond.marker == "_flags" {
			g.emit("ctx.SyncDesc(&%s)", condVar)
		} else {
			g.emit("ctx.EnsureDesc(&%s)", condVar)
		}
		if cond.marker == "_flags" {
			g.emit("if %s.Loc != LocImm && %s.Loc != LocFlags {", condVar, condVar)
			g.emit("\tpanic(\"jit: fused If condition is neither LocImm nor LocFlags\")")
		} else {
			g.emit("if %s.Loc != LocImm && %s.Loc != LocReg {", condVar, condVar)
			g.emit("\tpanic(\"jit: If condition is neither LocImm nor LocReg\")")
		}
		g.emit("}")
		// Ensure labels for both targets
		thenLbl := g.ensureBBLabel(thenBB)
		elseLbl := g.ensureBBLabel(elseBB)
		// Reserve edge-helper labels (both edges become explicit helper blocks)
		thenEdgeLbl := g.allocLabel()
		elseEdgeLbl := g.allocLabel()
		g.emit("%s := ctx.ReserveLabel()", thenEdgeLbl)
		g.emit("%s := ctx.ReserveLabel()", elseEdgeLbl)

		// Phase 3 step: JIT-time constant If pruning.
		// When condVar is LocImm during emitter execution, emit only the taken
		// edge helper and enqueue only one successor BB.
		g.emit("if %s.Loc == LocImm {", condVar)
		g.emit("\tif %s.Imm.Bool() {", condVar)
		g.emit("\t\tctx.MarkLabel(%s)", thenEdgeLbl)
		g.emitEdgePhiMoves(thenBB, 0)
		g.emit("\t\tctx.EmitJmp(%s)", thenLbl)
		g.emit("\t} else {")
		g.emit("\t\tctx.MarkLabel(%s)", elseEdgeLbl)
		g.emitEdgePhiMoves(elseBB, 1)
		g.emit("\t\tctx.EmitJmp(%s)", elseLbl)
		g.emit("\t}")
		g.emit("} else {")
		// Runtime: CMP + JNE to then-edge helper, otherwise else-edge helper.
		if cond.marker == "_flags" {
			g.emit("\tctx.EmitJump(%s.Condition, %s)", condVar, thenEdgeLbl)
		} else {
			g.emit("\tctx.EmitCmpRegImm32(%s.Reg, 0)", condVar)
			g.emit("\tctx.EmitJump(CondNotEqual, %s)", thenEdgeLbl)
		}
		g.emit("\tctx.EmitJmp(%s)", elseEdgeLbl)
		if cond.marker == "_flags" {
			g.emit("\tctx.FreeDesc(&%s)", cond.goVar)
		}
		// Dynamic condition: both helper edges are reachable.
		g.emit("\tctx.MarkLabel(%s)", thenEdgeLbl)
		g.emitEdgePhiMoves(thenBB, 0)
		g.emit("\tctx.EmitJmp(%s)", thenLbl)
		g.emit("\tctx.MarkLabel(%s)", elseEdgeLbl)
		g.emitEdgePhiMoves(elseBB, 1)
		g.emit("\tctx.EmitJmp(%s)", elseLbl)
		g.emit("}")
		// Generator scheduling mirrors the emitted pruning above.
		// For LocImm-only execution paths we enqueue a single successor; for
		// dynamic conditions we must keep both successors reachable while
		// preferring the more specialized successor as immediate fallthrough.
		if immCond, ok := v.Cond.(*ssa.Const); ok && immCond.Value != nil && immCond.Value.Kind() == constant.Bool {
			if constant.BoolVal(immCond.Value) {
				g.enqueueBBFront(thenBB)
			} else {
				g.enqueueBBFront(elseBB)
			}
		} else {
			if g.preferredIfFallthrough(thenBB, elseBB) == thenBB {
				g.enqueueBB(elseBB)
				g.enqueueBBFront(thenBB)
			} else {
				g.enqueueBB(thenBB)
				g.enqueueBBFront(elseBB)
			}
		}

	case *ssa.Jump:
		if g.bbClosureMode && !g.forceLegacyCFG {
			g.emitJumpClosure(v)
			break
		}
		targetBB := v.Block().Succs[0].Index
		g.emitEdgePhiMoves(targetBB, 0)
		// Phase 2 pruning: for forward/unrendered targets, render target next and
		// fall through without emitting an unconditional jump.
		// If target is already rendered (backedge/cross-edge), emit a direct jump.
		if g.bbDone[g.scopedBBID(targetBB)] {
			if lbl, ok := g.bbLabels[g.scopedBBID(targetBB)]; ok {
				g.emit("ctx.EmitJmp(%s)", lbl)
			} else if posVar, ok := g.bbPosVars[g.scopedBBID(targetBB)]; ok {
				g.emit("ctx.EmitJmpToPos(%s)", posVar)
			} else {
				panic(fmt.Sprintf("jitgen: rendered BB%d requires jump label", targetBB))
			}
		} else {
			g.enqueueBBFront(targetBB)
		}

	case *ssa.Convert:
		src := g.resolveValue(v.X)
		if src.isDesc {
			g.emit("ctx.EnsureDesc(&%s)", src.goVar)
		}
		dv := g.allocDesc()
		srcType := v.X.Type().Underlying()
		dstType := v.Type().Underlying()
		srcBasic, srcOk := srcType.(*types.Basic)
		dstBasic, dstOk := dstType.(*types.Basic)
		if isNoopPointerConvert(v.X.Type(), v.Type()) {
			srcName := v.X.Name()
			for {
				alias, ok := g.ssaAliases[srcName]
				if !ok {
					break
				}
				srcName = alias
			}
			if _, isConst := v.X.(*ssa.Const); !isConst {
				g.ssaAliases[name] = srcName
				// Merge convert result's uses into source's refcount
				g.refCounts[srcName] += g.refCounts[name]
				delete(g.refCounts, name)
			}
			g.vals[name] = src
			break
		}
		if srcOk && dstOk && isIntegerKind(srcBasic.Kind()) && isIntegerKind(dstBasic.Kind()) {
			srcSigned, srcBits, srcInfoOK := intTypeInfo(v.X.Type())
			dstSigned, dstBits, dstInfoOK := intTypeInfo(v.Type())
			if !srcInfoOK || !dstInfoOK {
				panic(fmt.Sprintf("unsupported integer Convert %s → %s", v.X.Type(), v.Type()))
			}
			if src.canonicalIntBits == srcBits && src.canonicalIntSigned == srcSigned &&
				canonicalIntegerConversionIsNoop(srcSigned, srcBits, dstSigned, dstBits) {
				srcName := v.X.Name()
				for {
					alias, ok := g.ssaAliases[srcName]
					if !ok {
						break
					}
					srcName = alias
				}
				if _, isConst := v.X.(*ssa.Const); !isConst {
					g.ssaAliases[name] = srcName
					g.refCounts[srcName] += g.refCounts[name]
					delete(g.refCounts, name)
				}
				src.canonicalIntBits = dstBits
				src.canonicalIntSigned = dstSigned
				g.vals[name] = src
				break
			}

			// Exact same integer representation: alias source.
			if srcSigned == dstSigned && srcBits == dstBits {
				srcName := v.X.Name()
				for {
					alias, ok := g.ssaAliases[srcName]
					if !ok {
						break
					}
					srcName = alias
				}
				if _, isConst := v.X.(*ssa.Const); !isConst {
					g.ssaAliases[name] = srcName
					// Merge convert result's uses into source's refcount
					g.refCounts[srcName] += g.refCounts[name]
					delete(g.refCounts, name)
				}
				g.vals[name] = src
				if !src.isDesc {
					// Bare register → wrap in JITValueDesc
					g.emit("%s := JITValueDesc{Loc: LocReg, Reg: %s}", dv, src.goVar)
					g.vals[name] = genVal{goVar: dv, isDesc: true}
				}
				break
			}

			srcTy := intTypeName(srcSigned, srcBits)
			dstTy := intTypeName(dstSigned, dstBits)
			if srcTy == "" || dstTy == "" {
				panic(fmt.Sprintf("unsupported integer Convert %s → %s", v.X.Type(), v.Type()))
			}

			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", src.goVar)
			// Materialize with explicit source+destination casts to preserve wrap/sign semantics.
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(%s(%s(%s.Imm.Int()))))}", dv, dstTy, srcTy, src.goVar)
			g.emit("} else {")
			tmpReg := g.allocReg()
			g.emit("\t%s := ctx.AllocReg()", tmpReg)
			g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", tmpReg, src.goVar)
			// Normalize source width/sign first.
			if srcBits > 0 && srcBits < 64 {
				shift := 64 - srcBits
				g.emit("\tctx.EmitShlRegImm8(%s, %d)", tmpReg, shift)
				if srcSigned {
					g.emit("\tctx.EmitSarRegImm8(%s, %d)", tmpReg, shift)
				} else {
					g.emit("\tctx.EmitShrRegImm8(%s, %d)", tmpReg, shift)
				}
			}
			// Then normalize destination width/sign for actual conversion target.
			if dstBits > 0 && dstBits < 64 {
				shift := 64 - dstBits
				g.emit("\tctx.EmitShlRegImm8(%s, %d)", tmpReg, shift)
				if dstSigned {
					g.emit("\tctx.EmitSarRegImm8(%s, %d)", tmpReg, shift)
				} else {
					g.emit("\tctx.EmitShrRegImm8(%s, %d)", tmpReg, shift)
				}
			}
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, tmpReg)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true,
				canonicalIntBits: dstBits, canonicalIntSigned: dstSigned}
		} else if srcOk && dstOk && isIntegerKind(srcBasic.Kind()) && dstBasic.Kind() == types.Float64 {
			// CVTSI2SD reads the integer before replacing the selected GPR with
			// IEEE-754 bits. A last-use source can therefore transfer its register
			// directly; only values live after this SSA instruction need a copy.
			reuseSource := g.ssaValueUsesRemaining(v.X.Name()) == 1 && !g.crossBlockValues[v.X.Name()] && !g.usedByOutgoingPhi(v.X.Name())
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", src.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(float64(%s.Imm.Int()))}", dv, src.goVar)
			g.emit("} else {")
			tmpReg := g.allocReg()
			g.emit("\tvar %s Reg", tmpReg)
			if reuseSource {
				g.emit("\t%s = %s.Reg", tmpReg, src.goVar)
				g.emit("\t%s.Loc = LocNone", src.goVar)
			} else {
				g.emit("\t%s = ctx.AllocRegExcept(%s.Reg)", tmpReg, src.goVar)
				g.emit("\tctx.EmitMovRegReg(%s, %s.Reg)", tmpReg, src.goVar)
			}
			g.emit("\tctx.EmitInt64ToFloatBits(%s)", tmpReg)
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagFloat, Reg: %s}", dv, tmpReg)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if srcOk && dstOk && srcBasic.Kind() == types.Float64 && isIntegerKind(dstBasic.Kind()) {
			// float64 → int: truncate toward zero (Go conversion semantics)
			g.emit("var %s JITValueDesc", dv)
			g.emit("if %s.Loc == LocImm {", src.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(%s.Imm.Float()))}", dv, src.goVar)
			g.emit("} else {")
			tmpReg := g.allocReg()
			g.emit("\t%s := ctx.AllocReg()", tmpReg)
			g.emit("\tctx.EmitCvtFloatBitsToInt64(%s, %s.Reg)", tmpReg, src.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", dv, tmpReg)
			g.emit("}")
			g.vals[name] = genVal{goVar: dv, isDesc: true}
		} else if srcBasic != nil && srcBasic.Kind() == types.String && isByteSliceType(dstType) {
			g.emit("ctx.EnsureDesc(&%s)", src.goVar)
			callResults := g.allocTemp("callResults")
			g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(jitStringToBytes), []JITValueDesc{%s})", callResults, src.goVar)
			g.emit("%s := %s[0]", dv, callResults)
			g.emit("%s.Type = tagSlice", dv)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", pinAcrossBlock: true}
		} else if isByteSliceType(srcType) && dstBasic != nil && dstBasic.Kind() == types.String {
			g.emit("ctx.EnsureDesc(&%s)", src.goVar)
			callResults := g.allocTemp("callResults")
			g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(jitBytesToString), []JITValueDesc{%s})", callResults, src.goVar)
			g.emit("%s := %s[0]", dv, callResults)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_gostring"}
		} else {
			panic(fmt.Sprintf("unsupported Convert %s → %s", v.X.Type(), v.Type()))
		}

	case *ssa.ChangeType:
		// ChangeType preserves the machine representation (for example
		// time.Month -> int); only the Go static type changes.
		src := g.resolveValue(v.X)
		srcName := v.X.Name()
		for {
			alias, ok := g.ssaAliases[srcName]
			if !ok {
				break
			}
			srcName = alias
		}
		if _, isConst := v.X.(*ssa.Const); !isConst {
			g.ssaAliases[name] = srcName
			g.refCounts[srcName] += g.refCounts[name]
			delete(g.refCounts, name)
		}
		g.vals[name] = src

	case *ssa.Alloc:
		if ptr, ok := v.Type().Underlying().(*types.Pointer); ok {
			if named, ok := ptr.Elem().(*types.Named); ok && named.Obj().Name() == "SerialProc" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "github.com/launix-de/memcp/scm" {
				// PrepareSerialProc is erased to a callable descriptor in native
				// code. Taking its address for Call must not allocate a Go struct
				// or lose the lambda template needed for callback inlining.
				g.vals[name] = genVal{marker: "_serial_cell"}
				break
			}
			if isScmerType(ptr.Elem()) {
				dataReg := g.allocReg()
				auxReg := g.allocReg()
				dv := g.allocDesc()
				g.emit("%s := ctx.AllocReg()", dataReg)
				g.emit("%s := ctx.AllocRegExcept(%s)", auxReg, dataReg)
				g.emit("ctx.EmitMovRegImm64(%s, 0)", dataReg)
				g.emit("ctx.EmitMovRegImm64(%s, 0)", auxReg)
				g.emit("%s := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: %s, Reg2: %s}", dv, dataReg, auxReg)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_scmer_struct", cellName: name, cellScope: g.bbScope}
				break
			}
			// Empty arrays need a real Go slice header across control flow;
			// nonempty callback arguments retain fixed-slot virtual lowering.
			if array, ok := ptr.Elem().Underlying().(*types.Array); ok && isScmerType(array.Elem()) && array.Len() > 0 {
				elemSize := targetSizes.Sizeof(array.Elem())
				stackBase := g.allocTemp("stackArray")
				g.emit("%s := ctx.AllocStack(int32(%d))", stackBase, elemSize*array.Len())
				g.emit("_ = %s", stackBase)
				g.vals[name] = genVal{
					goVar:  stackBase,
					marker: fmt.Sprintf("_stackarray:%d:%d", elemSize, array.Len()),
				}
				break
			}
			if _, ok := ptr.Elem().Underlying().(*types.Array); ok {
				dv := g.allocDesc()
				typeExpr := g.sourceTypeExpr(ptr.Elem())
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func() *%s { return new(%s) }), nil, 1)", dv, typeExpr, typeExpr)
				g.emit("%s.RelocatablePointer = true", dv)
				g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
				g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_goarrayptr", aggregateType: ptr.Elem(), pinAcrossBlock: true}
				break
			}
		}
		if ptr, ok := v.Type().Underlying().(*types.Pointer); ok && !allocIsClosureCell(v) {
			dv := g.allocDesc()
			typeExpr := g.sourceTypeExpr(ptr.Elem())
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func() *%s { return new(%s) }), nil, 1)", dv, typeExpr, typeExpr)
			g.emit("ctx.BindReg(%s.Reg, &%s)", dv, dv)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_goptr", pinAcrossBlock: true}
			break
		}
		// Non-array allocations are currently closure cells. Their value is
		// forwarded by Store and consumed by MakeClosure without runtime storage.
		g.vals[name] = genVal{marker: "_alloc", cellName: name, cellScope: g.bbScope}

	case *ssa.Store:
		dst := g.vals[v.Addr.Name()]
		if dst.marker == "_serial_cell" {
			src := g.resolveValue(v.Val)
			if src.marker != "_serial_callable" {
				panic(fmt.Sprintf("serial callback cell requires a prepared callback: %s", v))
			}
			// The receiver address, rather than the temporary preparation result,
			// is live across the loop backedge. Give its callable a stable home;
			// lambda templates and immediates remain compile-time-only values.
			g.emit("ctx.StabilizeDescForControlFlow(&%s)", src.goVar)
			src.pinAcrossBlock = true
			g.vals[v.Addr.Name()] = src
			break
		}
		if global, ok := v.Addr.(*ssa.Global); ok {
			expr, resolved := g.globalSourceExpr(global)
			if !resolved {
				panic(fmt.Sprintf("unresolved global Store: %s", v))
			}
			src := g.resolveValue(v.Val)
			valueType := g.sourceTypeExpr(v.Val.Type())
			g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(value %s) { %s = value }), []JITValueDesc{%s})", valueType, expr, src.goVar)
		} else if dst.marker == "_goarrayelem" {
			src := g.resolveValue(v.Val)
			arrayExpr := g.sourceTypeExpr(dst.aggregateType)
			elemExpr := g.sourceTypeExpr(dst.fieldType)
			if src.marker == "_aggregate_ptr" {
				g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(dst *%s, index int, src *%s) { dst[index] = *src }), []JITValueDesc{%s, %s, %s})", arrayExpr, elemExpr, dst.goVar, dst.argIdxVar, src.goVar)
			} else {
				g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(dst *%s, index int, value %s) { dst[index] = value }), []JITValueDesc{%s, %s, %s})", arrayExpr, elemExpr, dst.goVar, dst.argIdxVar, src.goVar)
			}
		} else if dst.marker == "_goarrayptr" {
			src := g.resolveValue(v.Val)
			valueType := g.sourceTypeExpr(v.Val.Type())
			if src.marker == "_aggregate_ptr" {
				g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(dst, src *%s) { *dst = *src }), []JITValueDesc{%s, %s})", valueType, dst.goVar, src.goVar)
			} else if src.marker == "_goarrayvalue" {
				g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(dst *%s, src %s) { *dst = src }), []JITValueDesc{%s, %s})", valueType, valueType, dst.goVar, src.goVar)
			} else {
				panic(fmt.Sprintf("unsupported Go array Store: %s", v))
			}
		} else if dst.marker == "_goptr" {
			src := g.resolveValue(v.Val)
			valueType := g.sourceTypeExpr(v.Val.Type())
			if src.marker == "_aggregate_ptr" {
				g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(dst, src *%s) { *dst = *src }), []JITValueDesc{%s, %s})", valueType, dst.goVar, src.goVar)
			} else {
				g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(dst *%s, value %s) { *dst = value }), []JITValueDesc{%s, %s})", valueType, valueType, dst.goVar, src.goVar)
			}
		} else if strings.HasPrefix(dst.marker, "_fieldaddrlocal:") && dst.fieldBaseType != nil && dst.fieldType != nil {
			src := g.resolveValue(v.Val)
			baseType := g.sourceTypeExpr(dst.fieldBaseType)
			fieldType := g.sourceTypeExpr(dst.fieldType)
			g.emit("ctx.EnsureDesc(&%s)", dst.goVar)
			g.emit("ctx.EnsureDesc(&%s)", src.goVar)
			g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(base *%s, value %s) { base.%s = value }), []JITValueDesc{%s, %s})", baseType, fieldType, dst.fieldName, dst.goVar, src.goVar)
		} else if strings.HasPrefix(dst.marker, "_descfield:") {
			parts := strings.SplitN(dst.marker, ":", 3)
			fieldName := parts[1]
			base := parts[2]
			src := g.resolveValue(v.Val)
			if src.goVar == "" || !src.isDesc {
				panic(fmt.Sprintf("descriptor field Store has unresolved source %s (marker=%q desc=%t)", v.Val, src.marker, src.isDesc))
			}
			g.emit("ctx.EnsureDescsTogether(&%s, &%s)", base, src.goVar)
			if fieldName == "ptr" {
				g.emit("ctx.EmitMovToReg(%s.Reg, %s)", base, src.goVar)
			} else {
				g.emit("ctx.EmitMovToReg(%s.Reg2, %s)", base, src.goVar)
			}
		} else if strings.HasPrefix(dst.marker, "_stackaddr:") {
			rewritten := g.rewriteSSAValue(v.Val)
			src, ok := g.vals[rewritten.Name()]
			if !ok {
				src = g.resolveValue(rewritten)
			} else if src.isDesc {
				// A full Scmer stack store accepts resident and stack-backed pairs.
				// Keep cross-block values in their stable homes instead of loading
				// them into registers that an inlined callback may subsequently use.
				g.emit("ctx.SyncDesc(&%s)", src.goVar)
			}
			if !isScmerType(v.Val.Type()) {
				panic(fmt.Sprintf("unsupported non-Scmer stack array Store: %s", v))
			}
			switch src.marker {
			case "_newbool":
				g.emit("ctx.EnsureDesc(&%s)", src.goVar)
				g.emit("ctx.EmitStoreTypedScmerToStack(%s, tagBool, %s)", src.goVar, dst.offsetExpr)
			case "_newint":
				g.emit("ctx.EnsureDesc(&%s)", src.goVar)
				g.emit("ctx.EmitStoreTypedScmerToStack(%s, tagInt, %s)", src.goVar, dst.offsetExpr)
			case "_newfloat":
				g.emit("ctx.EnsureDesc(&%s)", src.goVar)
				g.emit("ctx.EmitStoreTypedScmerToStack(%s, tagFloat, %s)", src.goVar, dst.offsetExpr)
			default:
				if src.marker == "_newargslice" {
					materialized := g.allocDesc()
					g.emit("%s := jitMaterializeVirtualSlice(ctx, %s, JITValueDesc{Loc: LocAny})", materialized, src.goVar)
					g.emit("ctx.EmitStoreScmerToStack(%s, %s)", materialized, dst.offsetExpr)
					g.emit("ctx.FreeDesc(&%s)", materialized)
				} else {
					g.emit("ctx.EmitStoreScmerToStack(%s, %s)", src.goVar, dst.offsetExpr)
				}
			}
		} else if dst.cellName != "" {
			// Storing to an allocation: just remember the stored value
			rewritten := g.rewriteSSAValue(v.Val)
			src, ok := g.vals[rewritten.Name()]
			if !ok {
				src = g.resolveValue(rewritten)
			} else if src.isDesc {
				// Aggregate producers such as append already have a stable stack
				// result. Keep that producer-selected location when it flows into a
				// captured cell; materializing it here would pin one loop iteration's
				// registers and disconnect subsequent writes to the same stack home.
				g.emit("ctx.SyncDesc(&%s)", src.goVar)
			}
			if isScmerType(v.Val.Type()) && (dst.marker == "_alloc" || dst.marker == "_scmer_cell") {
				stored := src
				materializedVar := ""
				if stored.marker == "_newargslice" {
					materialized := g.allocDesc()
					g.emit("%s := jitMaterializeVirtualSlice(ctx, %s, JITValueDesc{Loc: LocAny})", materialized, stored.goVar)
					stored = genVal{goVar: materialized, isDesc: true}
					materializedVar = materialized
				}
				if dst.marker == "_alloc" {
					pair := g.allocDesc()
					g.emit("%s := jitCopyScmerToPair(ctx, %s)", pair, stored.goVar)
					if materializedVar != "" {
						g.emit("ctx.FreeDesc(&%s)", materializedVar)
					}
					cellOff := g.allocTemp("scmerCellOff")
					cellDesc := g.allocDesc()
					g.emit("%s := ctx.AllocStack(16)", cellOff)
					g.emit("ctx.EmitStoreScmerToStack(%s, int32(%s))", pair, cellOff)
					g.emit("%s := JITValueDesc{Loc: LocStackPair, Type: %s.Type, StackOff: int32(%s)}", cellDesc, pair, cellOff)
					src = genVal{goVar: cellDesc, isDesc: true, marker: "_scmer_cell", cellName: dst.cellName, cellScope: dst.cellScope, pinAcrossBlock: true}
					g.emit("ctx.FreeDesc(&%s)", pair)
				} else {
					g.emit("ctx.EmitCopyScmerToDesc(&%s, &%s)", dst.goVar, stored.goVar)
					if materializedVar != "" {
						g.emit("ctx.FreeDesc(&%s)", materializedVar)
					}
					src = dst
				}
			} else if dst.isDesc && src.isDesc && dst.marker == "_slice" && src.marker == "_slice" {
				g.emit("ctx.SyncDesc(&%s)", dst.goVar)
				g.emit("if %s.Loc != LocStackTriple { panic(\"jit: captured slice requires a stable stack home\") }", dst.goVar)
				g.emit("ctx.EmitCopyDescWords(&%s, &%s, 3)", dst.goVar, src.goVar)
				src = dst
			}
			if src.isDesc && src.marker == "_slice" {
				g.emit("ctx.StabilizeDescForControlFlow(&%s)", src.goVar)
			}
			src.cellName = dst.cellName
			src.cellScope = dst.cellScope
			g.vals[v.Addr.Name()] = src
		} else if strings.HasPrefix(dst.marker, "_sliceaddr:") {
			parts := strings.SplitN(dst.marker, ":", 3)
			elemSize := parts[1]
			sliceDescVar := g.overlayDescVar(parts[2], dst.deferredBaseSSA)
			idxDescVar := g.overlayDescVar(dst.argIdxVar, dst.deferredIndexSSA)
			rewritten := g.rewriteSSAValue(v.Val)
			src, ok := g.vals[rewritten.Name()]
			if !ok {
				src = g.resolveValue(rewritten)
			} else if src.isDesc {
				// EmitStoreScmerAt protects the computed address before it
				// materializes the value. Preserve a cross-block value's stable
				// stack home here so address generation cannot spill a stale copy.
				g.emit("ctx.SyncDesc(&%s)", src.goVar)
			}
			// Address formation receives non-owning descriptor copies. If the
			// specialized value can be stored without a write barrier, the loop
			// carrier remains in its register home. Only the uncommon Go-call
			// path needs the durable spill required across a safepoint.
			// Refresh allocator spill metadata before borrowing a descriptor with
			// ID zero. Index arithmetic can evict the slice header after its load;
			// dropping the ID first would turn that stale register into authority.
			g.emit("ctx.SyncDesc(&%s)", sliceDescVar)
			g.emit("ctx.SyncDesc(&%s)", idxDescVar)
			sliceUse := g.allocDesc()
			indexUse := g.allocDesc()
			g.emit("%s := %s", sliceUse, sliceDescVar)
			g.emit("%s.ID = 0", sliceUse)
			g.emit("%s := %s", indexUse, idxDescVar)
			g.emit("%s.ID = 0", indexUse)
			if isScmerType(v.Val.Type()) {
				g.emit("if !ctx.TryEmitStoreScmerSliceElement(&%s, &%s, &%s, int32(%s)) {", sliceUse, indexUse, src.goVar, elemSize)
				if dst.deferredIndexSSA != "" {
					g.emit("\tctx.StabilizeDescAcrossNestedCall(&%s)", idxDescVar)
					g.emit("\t%s = %s", indexUse, idxDescVar)
					g.emit("\t%s.ID = 0", indexUse)
				}
				g.emit("\tctx.EmitStoreScmerSliceElement(&%s, &%s, &%s, int32(%s))", sliceUse, indexUse, src.goVar, elemSize)
				g.emit("}")
			} else {
				address := g.allocDesc()
				g.emit("%s := ctx.EmitSliceElementAddress(&%s, &%s, int32(%s))", address, sliceUse, indexUse, elemSize)
				width := targetSizes.Sizeof(v.Val.Type())
				if width != 1 && width != 2 && width != 4 && width != 8 {
					panic(fmt.Sprintf("unsupported slice element store width %d for %s", width, v.Val.Type()))
				}
				g.emit("ctx.EmitStoreScalarAt(&%s, &%s, %d)", address, src.goVar, width)
				g.emit("ctx.FreeDesc(&%s)", address)
			}
			g.emit("ctx.FreeDesc(&%s)", indexUse)
			if dst.deferredIndexSSA != "" {
				g.useOperand(dst.deferredIndexSSA)
			}
		} else {
			panic(fmt.Sprintf("unsupported Store: %s", v))
		}

	case *ssa.MakeClosure:
		closureFn, ok := v.Fn.(*ssa.Function)
		if !ok {
			panic(fmt.Sprintf("MakeClosure function is not static: %s", v))
		}
		bindings := make([]closureBinding, len(v.Bindings))
		for i, binding := range v.Bindings {
			captured, ok := g.vals[binding.Name()]
			if !ok {
				panic(fmt.Sprintf("MakeClosure unresolved binding %s", binding.Name()))
			}
			bindings[i] = closureBinding{outerName: binding.Name(), value: captured, scope: g.bbScope}
		}
		if len(bindings) == 1 && closureFn.Signature.Params().Len() == 1 && closureFn.Signature.Results().Len() == 0 && closureHasStaticCall(closureFn, "Apply") && bindings[0].value.isDesc {
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(JITBuildScmerCallback), []JITValueDesc{%s}, 1)", dv, bindings[0].value.goVar)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_gofunc", pinAcrossBlock: true}
			break
		}
		g.vals[name] = genVal{marker: "_go_closure", closureFn: closureFn, closureBindings: bindings}

	case *ssa.MakeInterface:
		inner := g.resolveValue(v.X)
		panicOnly := v.Referrers() != nil && len(*v.Referrers()) == 1
		if panicOnly {
			_, panicOnly = (*v.Referrers())[0].(*ssa.Panic)
		}
		if panicOnly {
			// Panic lowering keeps Scheme's existing panic conversion behavior.
			g.vals[name] = inner
			break
		}
		sourceType := g.sourceTypeExpr(v.X.Type())
		targetType := g.sourceTypeExpr(v.Type())
		dv := g.allocDesc()
		if inner.marker == "_aggregate_ptr" {
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(value *%s) %s { return *value }), []JITValueDesc{%s}, 2)", dv, sourceType, targetType, inner.goVar)
		} else {
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(value %s) %s { return value }), []JITValueDesc{%s}, 2)", dv, sourceType, targetType, inner.goVar)
		}
		g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_goiface", pinAcrossBlock: true}

	case *ssa.TypeAssert:
		src := g.resolveValue(v.X)
		if !v.CommaOk {
			dv := g.allocDesc()
			if isScmerType(v.AssertedType) {
				g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(jitAssertScmer), []JITValueDesc{%s}, 2)", dv, src.goVar)
				g.vals[name] = genVal{goVar: dv, isDesc: true}
				break
			}
			words := goCallWordCount(v.AssertedType)
			if words < 1 || words > 3 {
				panic(fmt.Sprintf("non-comma-ok TypeAssert has unsupported ABI shape: %s", v))
			}
			typeExpr := g.sourceTypeExpr(v.AssertedType)
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(value any) %s { return value.(%s) }), []JITValueDesc{%s}, %d)", dv, typeExpr, typeExpr, src.goVar, words)
			marker := ""
			switch v.AssertedType.Underlying().(type) {
			case *types.Interface:
				marker = "_goiface"
			case *types.Slice:
				marker = "_slice"
			case *types.Map:
				marker = "_gomap"
			case *types.Signature:
				marker = "_gofunc_variadic"
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: marker, pinAcrossBlock: words > 1}
			break
		}
		helper := ""

		switch asserted := v.AssertedType.Underlying().(type) {
		case *types.Basic:
			if asserted.Kind() == types.String {
				helper = "jitAssertString"
			}
		case *types.Interface:
			if types.TypeString(v.AssertedType, nil) == "io.Reader" {
				helper = "jitAssertReader"
			}
		case *types.Signature:
			if g.sourceTypeExpr(v.AssertedType) == "func(...Scmer) Scmer" {
				helper = "jitAssertScmerFunction"
			}
		}
		if helper == "" {
			panic(fmt.Sprintf("unsupported TypeAssert: %s", v))
		}
		callResults := g.allocTemp("callResults")
		valueDesc := g.allocDesc()
		okDesc := g.allocDesc()
		g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(%s), []JITValueDesc{%s})", callResults, helper, src.goVar)
		g.emit("%s := %s[0]", valueDesc, callResults)
		g.emit("%s := %s[1]", okDesc, callResults)
		g.emit("_ = %s", valueDesc)
		g.emit("_ = %s", okDesc)
		g.emit("ctx.EmitAndRegImm32(%s.Reg, 1)", okDesc)
		g.emit("%s.Type = tagBool", okDesc)
		valueMarker := ""
		if helper == "jitAssertString" {
			valueMarker = "_gostring"
		}
		g.vals[name] = genVal{tuple: []genVal{{goVar: valueDesc, isDesc: true, marker: valueMarker}, {goVar: okDesc, isDesc: true}}}

	case *ssa.ChangeInterface:
		src := g.resolveValue(v.X)
		if g.sourceTypeExpr(v.X.Type()) == "io.Reader" && g.sourceTypeExpr(v.Type()) == "any" {
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(jitReaderToAny), []JITValueDesc{%s}, 2)", dv, src.goVar)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_goiface"}
			break
		}
		targetType := g.sourceTypeExpr(v.Type())
		sourceType := g.sourceTypeExpr(v.X.Type())
		words := goCallWordCount(v.Type())
		if words < 1 || words > 3 {
			panic(fmt.Sprintf("unsupported ChangeInterface ABI shape: %s", v))
		}
		dv := g.allocDesc()
		g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(value %s) %s { return value }), []JITValueDesc{%s}, %d)", dv, sourceType, targetType, src.goVar, words)
		g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_goiface", pinAcrossBlock: words > 1}

	case *ssa.MakeMap:
		mapType := v.Type().Underlying().(*types.Map)
		reserve := "JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0), NoHeapPointer: true}"
		if v.Reserve != nil {
			reserve = g.resolveValue(v.Reserve).goVar
		}
		dv := g.allocDesc()
		g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(func(size int) %s { return make(%s, size) }), []JITValueDesc{%s}, 1)", dv, g.sourceTypeExpr(v.Type()), g.sourceTypeExpr(v.Type()), reserve)
		g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_gomap", pinAcrossBlock: true}
		_ = mapType

	case *ssa.MapUpdate:
		mapType := v.Map.Type().Underlying().(*types.Map)
		container := g.resolveValue(v.Map)
		key := g.resolveValue(v.Key)
		value := g.resolveValue(v.Value)
		g.emit("ctx.EmitGoCallVoid(GoFuncAddr(func(m %s, key %s, value %s) { m[key] = value }), []JITValueDesc{%s, %s, %s})", g.sourceTypeExpr(v.Map.Type()), g.sourceTypeExpr(mapType.Key()), g.sourceTypeExpr(mapType.Elem()), container.goVar, key.goVar, value.goVar)

	case *ssa.Panic:
		panicVal := g.resolveValue(v.X)
		if !panicVal.isDesc {
			panic(fmt.Sprintf("unsupported Panic payload: %s", v))
		}
		g.emit("ctx.EnsureDesc(&%s)", panicVal.goVar)
		g.emit("if %s.Loc == LocImm {", panicVal.goVar)
		g.emit("\ttmpPair := JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
		g.emit("\tif %s.Imm.GetTag() == tagBool {", panicVal.goVar)
		g.emit("\t\tctx.EmitMakeBool(tmpPair, %s)", panicVal.goVar)
		g.emit("\t} else if %s.Imm.GetTag() == tagInt {", panicVal.goVar)
		g.emit("\t\tctx.EmitMakeInt(tmpPair, %s)", panicVal.goVar)
		g.emit("\t} else if %s.Imm.GetTag() == tagFloat {", panicVal.goVar)
		g.emit("\t\tctx.EmitMakeFloat(tmpPair, %s)", panicVal.goVar)
		g.emit("\t} else if %s.Imm.GetTag() == tagNil {", panicVal.goVar)
		g.emit("\t\tctx.EmitMakeNil(tmpPair)")
		g.emit("\t} else {")
		g.emit("\t\tptrWord, auxWord := %s.Imm.RawWords()", panicVal.goVar)
		g.emit("\t\tctx.EmitMovRegImm64(tmpPair.Reg, uint64(ptrWord))")
		g.emit("\t\tctx.EmitMovRegImm64(tmpPair.Reg2, auxWord)")
		g.emit("\t}")
		g.emit("\t%s = tmpPair", panicVal.goVar)
		g.emit("} else if %s.Loc == LocReg {", panicVal.goVar)
		g.emit("\ttmpPair := JITValueDesc{Loc: LocRegPair, Type: %s.Type, Reg: ctx.AllocRegExcept(%s.Reg), Reg2: ctx.AllocRegExcept(%s.Reg)}", panicVal.goVar, panicVal.goVar, panicVal.goVar)
		g.emit("\tswitch %s.Type {", panicVal.goVar)
		g.emit("\tcase tagBool:")
		g.emit("\t\tctx.EmitMakeBool(tmpPair, %s)", panicVal.goVar)
		g.emit("\tcase tagInt:")
		g.emit("\t\tctx.EmitMakeInt(tmpPair, %s)", panicVal.goVar)
		g.emit("\tcase tagFloat:")
		g.emit("\t\tctx.EmitMakeFloat(tmpPair, %s)", panicVal.goVar)
		g.emit("\tdefault:")
		g.emit("\t\tpanic(\"jit: panic arg scalar type unknown for Scmer pair\")")
		g.emit("\t}")
		g.emit("\tctx.FreeDesc(&%s)", panicVal.goVar)
		g.emit("\t%s = tmpPair", panicVal.goVar)
		g.emit("}")
		g.emit("if %s.Loc != LocRegPair && %s.Loc != LocStackPair && %s.Loc != LocInputPair {", panicVal.goVar, panicVal.goVar, panicVal.goVar)
		g.emit("\tpanic(\"jit: panic arg expects Scmer pair\")")
		g.emit("}")
		if g.storageMode {
			g.emit("ctx.EmitGoCallVoid(GoFuncAddr(JITPanic), []JITValueDesc{%s})", panicVal.goVar)
		} else {
			g.emit("ctx.EmitGoCallVoid(GoFuncAddr(jitPanic), []JITValueDesc{%s})", panicVal.goVar)
		}

	case *ssa.Slice:
		// A variadic Go parameter is already represented by the emitter's args
		// descriptors. Keep constant subslices virtual so loops can index those
		// descriptors directly instead of allocating a temporary []Scmer header.
		variadic := g.vals[v.X.Name()]
		if variadic.marker == "_variadic_args" {
			bound := func(value ssa.Value) string {
				if value == nil {
					return ""
				}
				if literal, ok := value.(*ssa.Const); ok {
					return fmt.Sprint(constInt(literal))
				}
				resolved := g.resolveValue(value)
				if !resolved.isDesc {
					panic(fmt.Sprintf("variadic slice bound has no descriptor: %s", value))
				}
				g.emit("if %s.Loc != LocImm { panic(%q) }", resolved.goVar, "jit: variadic slice bound is not known during emission")
				return "int(" + resolved.goVar + ".Imm.Int())"
			}
			low, high, limit := bound(v.Low), bound(v.High), bound(v.Max)
			suffix := low + ":" + high
			if v.Max != nil {
				suffix += ":" + limit
			}
			view := g.allocTemp("virtualArgs")
			fmt.Fprintf(&g.wDecl, "\t\t\tvar %s []JITValueDesc\n", view)
			g.emit("%s = %s[%s]", view, variadicArgs(variadic), suffix)
			g.emit("_ = %s", view)
			g.vals[name] = genVal{marker: "_variadic_args", virtualArgs: view}
			break
		}
		if variadic.marker == "_goarrayptr" {
			array := v.X.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Array)
			bound := func(value ssa.Value, fallback int64) string {
				if value == nil {
					return strconv.FormatInt(fallback, 10)
				}
				constantValue, ok := value.(*ssa.Const)
				if !ok {
					panic(fmt.Sprintf("dynamic Slice bound on Go array: %s", v))
				}
				return strconv.FormatInt(constInt(constantValue), 10)
			}
			low := bound(v.Low, 0)
			high := bound(v.High, array.Len())
			max := bound(v.Max, array.Len())
			result := g.allocTemp("sliceResults")
			dv := g.allocDesc()
			arrayExpr := g.sourceTypeExpr(v.X.Type().Underlying().(*types.Pointer).Elem())
			elemExpr := g.sourceTypeExpr(array.Elem())
			g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(func(value *%s) []%s { return value[%s:%s:%s] }), []JITValueDesc{%s})", result, arrayExpr, elemExpr, low, high, max, variadic.goVar)
			g.emit("%s := %s[0]", dv, result)
			g.emit("_ = %s", dv)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", pinAcrossBlock: true}
			break
		}
		// Sub-slice: strings use ptr+len, Go slices use the complete ptr+len+cap ABI header.
		x := g.vals[v.X.Name()]
		if strings.HasPrefix(x.marker, "_stackarray:") {
			parts := strings.Split(x.marker, ":")
			if len(parts) != 3 {
				panic(fmt.Sprintf("malformed stack array marker: %q", x.marker))
			}
			arrayLen, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil {
				panic(fmt.Sprintf("malformed stack array length: %q", x.marker))
			}
			elemSize, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				panic(fmt.Sprintf("malformed stack array element size: %q", x.marker))
			}
			low := int64(0)
			high := arrayLen
			max := arrayLen
			if v.Low != nil {
				low = constInt(v.Low)
			}
			if v.High != nil {
				high = constInt(v.High)
			}
			if v.Max != nil {
				max = constInt(v.Max)
			}
			if low < 0 || low > high || high > max || max > arrayLen {
				panic(fmt.Sprintf("invalid local stack array Slice bounds: %s", v))
			}
			dv := g.allocDesc()
			g.emit("%s := JITValueDesc{Loc: LocVirtualSlice, Type: tagSlice, KnownSliceLen: int32(%d), KnownSliceCap: int32(%d), SliceSizeKnown: true}", dv, high-low, max-low)
			g.emit("_ = %s", dv)
			stackBase := x.goVar
			if low != 0 {
				stackBase = fmt.Sprintf("int32(%s)+int32(%d)", x.goVar, low*elemSize)
			}
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_stackslice", stackBase: stackBase, stackLen: int(high - low)}
			break
		}
		if x.marker == "_alloc" {
			ptr, ok := v.X.Type().Underlying().(*types.Pointer)
			if !ok {
				panic(fmt.Sprintf("Slice on unsupported allocation: %s", v))
			}
			array, ok := ptr.Elem().Underlying().(*types.Array)
			if !ok || array.Len() != 0 {
				panic(fmt.Sprintf("Slice on non-empty local allocation needs rooted stack storage: %s", v))
			}
			ptrReg := g.allocReg()
			lenReg := g.allocReg()
			capReg := g.allocReg()
			dv := g.allocDesc()
			g.emit("%s := ctx.AllocReg()", ptrReg)
			g.emit("%s := ctx.AllocRegExcept(%s)", lenReg, ptrReg)
			g.emit("%s := ctx.AllocRegExcept(%s, %s)", capReg, ptrReg, lenReg)
			g.emit("ctx.EmitMovRegImm64(%s, 0)", ptrReg)
			g.emit("ctx.EmitMovRegImm64(%s, 0)", lenReg)
			g.emit("ctx.EmitMovRegImm64(%s, 0)", capReg)
			g.emit("%s := JITValueDesc{Loc: LocRegTriple, Reg: %s, Reg2: %s, Reg3: %s}", dv, ptrReg, lenReg, capReg)
			g.vals[name] = genVal{goVar: dv, isDesc: true, marker: "_slice", pinAcrossBlock: true}
			break
		}
		sliceType, isGoSlice := v.X.Type().Underlying().(*types.Slice)
		elemSize := int64(1)
		if isGoSlice {
			elemSize = targetSizes.Sizeof(sliceType.Elem())
		}
		var low genVal
		if v.Low == nil {
			lowDesc := g.allocDesc()
			g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(0)}", lowDesc)
			low = genVal{goVar: lowDesc, isDesc: true}
		} else {
			low = g.resolveValue(v.Low)
		}
		var high genVal
		if v.High == nil {
			// Go slice syntax x[low:] => high defaults to len(x).
			// For descriptor-backed strings/slices, len is carried in Reg2.
			highDesc := g.allocDesc()
			g.emit("var %s JITValueDesc", highDesc)
			g.emit("ctx.EnsureDesc(&%s)", x.goVar)
			g.emit("if %s.Loc == LocRegPair || %s.Loc == LocRegTriple {", x.goVar, x.goVar)
			g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s.Reg2}", highDesc, x.goVar)
			g.emit("} else {")
			g.emit("\tpanic(\"Slice with omitted high requires descriptor with length in Reg2\")")
			g.emit("}")
			high = genVal{goVar: highDesc, isDesc: true}
		} else {
			high = g.resolveValue(v.High)
		}
		if x.isDesc {
			g.emit("ctx.EnsureDesc(&%s)", x.goVar)
		}
		if low.isDesc {
			g.emit("ctx.EnsureDesc(&%s)", low.goVar)
		}
		if high.isDesc {
			g.emit("ctx.EnsureDesc(&%s)", high.goVar)
		}
		dv := g.allocDesc()
		// Compute new length: high - low
		lenDesc := g.allocDesc()
		g.emit("var %s JITValueDesc", lenDesc)
		g.emit("ctx.EnsureDescsTogether(&%s, &%s)", high.goVar, low.goVar)
		g.emit("if %s.Loc == LocImm && %s.Loc == LocImm {", high.goVar, low.goVar)
		g.emit("\t%s = JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%s.Imm.Int() - %s.Imm.Int())}", lenDesc, high.goVar, low.goVar)
		g.emit("} else {")
		lenReg := g.allocReg()
		g.emit("\tctx.ProtectDescRegisters(&%s)", high.goVar)
		g.emit("\tctx.ProtectDescRegisters(&%s)", low.goVar)
		g.emit("\t%s := ctx.AllocReg()", lenReg)
		g.emit("\tif %s.Loc == LocImm {", high.goVar)
		g.emit("\t\tctx.EmitMovRegImm64(%s, uint64(%s.Imm.Int()))", lenReg, high.goVar)
		g.emit("\t} else {")
		g.emit("\t\tctx.EmitMovRegReg(%s, %s.Reg)", lenReg, high.goVar)
		g.emit("\t}")
		g.emit("\tif %s.Loc == LocImm {", low.goVar)
		g.emit("\t\tctx.EmitMovRegImm64(ctx.ScratchReg, uint64(%s.Imm.Int()))", low.goVar)
		g.emit("\t\tctx.EmitSubInt64(%s, ctx.ScratchReg)", lenReg)
		g.emit("\t} else {")
		g.emit("\t\tctx.EmitSubInt64(%s, %s.Reg)", lenReg, low.goVar)
		g.emit("\t}")
		g.emit("\tctx.UnprotectDescRegisters(&%s)", low.goVar)
		g.emit("\tctx.UnprotectDescRegisters(&%s)", high.goVar)
		g.emit("\t%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", lenDesc, lenReg)
		g.emit("}")
		// Compute new data pointer: x.ptr + low*element-size.
		ptrDesc := g.allocDesc()
		g.emit("var %s JITValueDesc", ptrDesc)
		if x.isDesc {
			ptrReg := g.allocReg()
			g.emit("%s := ctx.EmitSliceDataAfterLow(&%s, &%s, %d)", ptrReg, x.goVar, low.goVar, elemSize)
			g.emit("%s = JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s}", ptrDesc, ptrReg)
			g.emit("ctx.BindReg(%s, &%s)", ptrReg, ptrDesc)
		} else {
			panic(fmt.Sprintf("Slice on non-desc: %s", v))
		}
		// Combine into the ABI header expected by the value's Go type.
		dv2 := g.allocDesc()
		g.emit("var %s JITValueDesc", dv2)
		// Always materialize string/slice headers as register pairs. A single
		// LocImm Scmer cannot represent Go string header (ptr+len) correctly.
		finalPtr := g.allocReg()
		finalLen := g.allocReg()
		g.emit("var %s %s", finalPtr, g.regTypeName())
		g.emit("var %s %s", finalLen, g.regTypeName())
		g.emit("ctx.SyncDesc(&%s)", ptrDesc)
		g.emit("ctx.EnsureDesc(&%s)", ptrDesc)
		g.emit("if %s.Loc == LocImm {", ptrDesc)
		g.emit("\t%s = ctx.AllocReg()", finalPtr)
		g.emit("\tctx.EmitMovRegImm64(%s, uint64(%s.Imm.Int()))", finalPtr, ptrDesc)
		g.emit("} else {")
		g.emit("\t%s = %s.Reg", finalPtr, ptrDesc)
		g.emit("}")
		g.emit("ctx.ProtectReg(%s)", finalPtr)
		g.emit("ctx.SyncDesc(&%s)", lenDesc)
		g.emit("ctx.EnsureDesc(&%s)", lenDesc)
		g.emit("if %s.Loc == LocImm {", lenDesc)
		g.emit("\t%s = ctx.AllocReg()", finalLen)
		g.emit("\tctx.EmitMovRegImm64(%s, uint64(%s.Imm.Int()))", finalLen, lenDesc)
		g.emit("} else {")
		g.emit("\t%s = %s.Reg", finalLen, lenDesc)
		g.emit("}")
		g.emit("ctx.ProtectReg(%s)", finalLen)
		if isGoSlice {
			finalCap := g.allocReg()
			g.emit("%s := ctx.EmitSliceCapAfterLow(&%s, &%s, %s, %s)", finalCap, x.goVar, low.goVar, finalPtr, finalLen)
			g.emit("ctx.UnprotectReg(%s)", finalLen)
			g.emit("ctx.UnprotectReg(%s)", finalPtr)
			g.emit("%s = JITValueDesc{Loc: LocRegTriple, Reg: %s, Reg2: %s, Reg3: %s}", dv2, finalPtr, finalLen, finalCap)
			g.emit("ctx.BindReg(%s, &%s)", finalPtr, dv2)
			g.emit("ctx.BindReg(%s, &%s)", finalLen, dv2)
			g.emit("ctx.BindReg(%s, &%s)", finalCap, dv2)
		} else {
			g.emit("ctx.UnprotectReg(%s)", finalLen)
			g.emit("ctx.UnprotectReg(%s)", finalPtr)
			g.emit("%s = JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", dv2, finalPtr, finalLen)
			g.emit("ctx.BindReg(%s, &%s)", finalPtr, dv2)
			g.emit("ctx.BindReg(%s, &%s)", finalLen, dv2)
		}
		_ = dv
		marker := "_gostring"
		if isGoSlice {
			marker = "_slice"
		}
		g.vals[name] = genVal{goVar: dv2, isDesc: true, marker: marker}

	case *ssa.MakeSlice:
		elem := v.Type().Underlying().(*types.Slice).Elem()
		basic, scalarElem := elem.Underlying().(*types.Basic)
		if !isScmerType(elem) && !isByteType(elem) && (!scalarElem || (basic.Kind() != types.Uint32 && basic.Kind() != types.Uint64 && basic.Kind() != types.Int64 && basic.Kind() != types.Int && basic.Kind() != types.Bool)) {
			panic(fmt.Sprintf("MakeSlice of unsupported element type: %s", v))
		}
		length := g.resolveValue(v.Len)
		capacity := length
		if v.Cap != nil {
			capacity = g.resolveValue(v.Cap)
		}
		g.emit("ctx.ReclaimUntrackedRegs()")
		g.emit("ctx.EnsureDesc(&%s)", length.goVar)
		g.emit("ctx.EnsureDesc(&%s)", capacity.goVar)
		callResults := g.allocTemp("callResults")
		dv := g.allocDesc()
		helper := "jitMakeScmerSlice"
		if isByteType(elem) {
			helper = "jitMakeByteSlice"
		} else if scalarElem && basic.Kind() == types.Uint32 {
			helper = "JITMakeUint32Slice"
		} else if scalarElem && basic.Kind() == types.Uint64 {
			helper = "JITMakeUint64Slice"
		} else if scalarElem && basic.Kind() == types.Int64 {
			helper = "JITMakeInt64Slice"
		} else if scalarElem && basic.Kind() == types.Int {
			helper = "JITMakeIntSlice"
		} else if scalarElem && basic.Kind() == types.Bool {
			helper = "JITMakeBoolSlice"
		}
		if g.storageMode {
			switch {
			case isByteType(elem):
				helper = "scm.JITMakeByteSlice"
			case scalarElem && basic.Kind() == types.Uint32:
				helper = "scm.JITMakeUint32Slice"
			case scalarElem && basic.Kind() == types.Uint64:
				helper = "scm.JITMakeUint64Slice"
			case scalarElem && basic.Kind() == types.Int64:
				helper = "scm.JITMakeInt64Slice"
			case scalarElem && basic.Kind() == types.Int:
				helper = "scm.JITMakeIntSlice"
			case scalarElem && basic.Kind() == types.Bool:
				helper = "scm.JITMakeBoolSlice"
			default:
				helper = "scm.JITMakeScmerSlice"
			}
		}
		g.emit("%s := JITEmitGoCallResults(ctx, GoFuncAddr(%s), []JITValueDesc{%s, %s})", callResults, helper, length.goVar, capacity.goVar)
		g.emit("%s := %s[0]", dv, callResults)
		g.emit("%s.Type = tagSlice", dv)
		g.recordSliceResult(name, v, dv)

	default:
		panic(instrDesc(instr))
	}
}

// emitReturnSingleBlock handles Return for single-block functions (with constant propagation).
func (g *codeGen) emitReturnSingleBlock(v *ssa.Return) {
	if len(g.bbLabels) > 0 {
		g.emit("ctx.ResolveFixups()")
	}
	if len(v.Results) == 0 {
		g.emit("if result.Loc == LocAny { return JITValueDesc{Loc: LocImm, Imm: NewNil()} }")
		g.emit("ctx.EmitMakeNil(result)")
		g.emit("result.Type = tagNil")
		g.emit("return result")
		return
	}
	if g.rawReturn {
		res := g.resolveValue(v.Results[0])
		if !res.isDesc {
			panic(fmt.Sprintf("unsupported raw helper return for %s", v.Results[0]))
		}
		g.emit("if ctx.hasBooleanFlags(%s) { return %s }", res.goVar, res.goVar)
		g.emit("ctx.EnsureDesc(&%s)", res.goVar)
		g.emit("if result.Loc == LocAny { return %s }", res.goVar)
		if res.resultTargetVar != "" {
			// A scalar producer may already have selected result.Reg as its home.
			// Keep the final move structurally present only for paths where that
			// placement was impossible (for example because an operand was live).
			g.emit("if !%s { ctx.EmitMovToReg(result.Reg, %s) }", res.resultTargetVar, res.goVar)
		} else {
			g.emit("ctx.EmitMovToReg(result.Reg, %s)", res.goVar)
		}
		g.emit("result.Type = %s.Type", res.goVar)
		g.emit("return result")
		return
	}
	res := g.vals[v.Results[0].Name()]
	switch res.marker {
	case "_newargslice":
		g.emit("return jitMaterializeVirtualSlice(ctx, %s, result)", res.goVar)
	case "_newbool":
		if !g.storageMode {
			g.emit("if ctx.hasBooleanFlags(%s) { return %s }", res.goVar, res.goVar)
		}
		g.emit("if result.Loc == LocAny {")
		g.emit("\tresult = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
		g.emit("\tctx.BindReg(result.Reg, &result)")
		g.emit("\tctx.BindReg(result.Reg2, &result)")
		g.emit("}")
		g.emit("if %s.Loc == LocImm {", res.goVar)
		g.emit("\tctx.EmitMakeBool(result, %s)", res.goVar)
		g.emit("} else {")
		g.emit("\tctx.EmitMakeBool(result, %s)", res.goVar)
		if res.resultTargetVar != "" {
			g.emit("\tif !%s { ctx.FreeReg(%s.Reg) }", res.resultTargetVar, res.goVar)
		} else {
			g.emit("\tctx.FreeReg(%s.Reg)", res.goVar)
		}
		g.emit("}")
		g.emit("result.Type = tagBool")
		g.emit("return result")
	case "_newint":
		g.emit("if result.Loc == LocAny {")
		g.emit("\tresult = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
		g.emit("\tctx.BindReg(result.Reg, &result)")
		g.emit("\tctx.BindReg(result.Reg2, &result)")
		g.emit("}")
		g.emit("if %s.Loc == LocImm {", res.goVar)
		g.emit("\tctx.EmitMakeInt(result, %s)", res.goVar)
		g.emit("} else {")
		g.emit("\tctx.EmitMakeInt(result, %s)", res.goVar)
		if res.resultTargetVar != "" {
			g.emit("\tif !%s { ctx.FreeReg(%s.Reg) }", res.resultTargetVar, res.goVar)
		} else {
			g.emit("\tctx.FreeReg(%s.Reg)", res.goVar)
		}
		g.emit("}")
		g.emit("result.Type = tagInt")
		g.emit("return result")
	case "_newfloat":
		g.emit("if result.Loc == LocAny {")
		g.emit("\tresult = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
		g.emit("\tctx.BindReg(result.Reg, &result)")
		g.emit("\tctx.BindReg(result.Reg2, &result)")
		g.emit("}")
		g.emit("if %s.Loc == LocImm {", res.goVar)
		g.emit("\tctx.EmitMakeFloat(result, %s)", res.goVar)
		g.emit("} else {")
		g.emit("\tctx.EmitMakeFloat(result, %s)", res.goVar)
		if res.resultTargetVar != "" {
			g.emit("\tif !%s { ctx.FreeReg(%s.Reg) }", res.resultTargetVar, res.goVar)
		} else {
			g.emit("\tctx.FreeReg(%s.Reg)", res.goVar)
		}
		g.emit("}")
		g.emit("result.Type = tagFloat")
		g.emit("return result")
	case "_newnil":
		g.emit("if result.Loc == LocAny {")
		g.emit("\tresult = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
		g.emit("\tctx.BindReg(result.Reg, &result)")
		g.emit("\tctx.BindReg(result.Reg2, &result)")
		g.emit("}")
		g.emit("ctx.EmitMakeNil(result)")
		g.emit("result.Type = tagNil")
		g.emit("return result")
	case "_newstring":
		// NewString(s string) Scmer — arg is Go string {ptr, len} (2 words), result is Scmer (2 words)
		dv := g.allocDesc()
		g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(NewString), []JITValueDesc{%s}, 2)", dv, res.goVar)
		g.emit("if result.Loc == LocAny { return %s }", dv)
		g.emit("ctx.EmitMovPairToResult(&%s, &result)", dv)
		g.emit("result.Type = tagString")
		g.emit("return result")
	default:
		if res.isDesc {
			// Constant folding: LocImm values need no materialization.
			g.emit("if %s.Loc == LocImm {", res.goVar)
			g.emit("\tif result.Loc == LocAny { return %s }", res.goVar)
			g.emit("}")
			g.emit("if result.Loc == LocAny {")
			g.emit("\tresult = JITValueDesc{Loc: LocRegPair, Type: JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}")
			g.emit("\tctx.BindReg(result.Reg, &result)")
			g.emit("\tctx.BindReg(result.Reg2, &result)")
			g.emit("}")
			if g.storageMode && isScmerType(v.Results[0].Type()) {
				// Storage entry points already provide their Go ABI result pair as the
				// requested target. Materialize directly there: preparing a separate
				// Go argument pair first adds two registers and two moves precisely on
				// the per-row GetValue path.
				g.emit("ctx.EmitMovPairToResult(&%s, &result)", res.goVar)
				g.emit("result.Type = %s.Type", res.goVar)
				g.emit("return result")
				break
			}
			g.emit("ctx.SyncDesc(&%s)", res.goVar)
			g.emit("if %s.Loc == LocRegPair || %s.Loc == LocStackPair || %s.Loc == LocInputPair {", res.goVar, res.goVar, res.goVar)
			g.emit("\tctx.EmitMovPairToResult(&%s, &result)", res.goVar)
			g.emit("\tresult.Type = %s.Type", res.goVar)
			g.emit("} else {")
			g.emit("\tswitch %s.Type {", res.goVar)
			g.emit("\tcase tagBool:")
			g.emit("\t\tctx.EmitMakeBool(result, %s)", res.goVar)
			g.emit("\t\tresult.Type = tagBool")
			g.emit("\tcase tagInt:")
			g.emit("\t\tctx.EmitMakeInt(result, %s)", res.goVar)
			g.emit("\t\tresult.Type = tagInt")
			g.emit("\tcase tagFloat:")
			g.emit("\t\tctx.EmitMakeFloat(result, %s)", res.goVar)
			g.emit("\t\tresult.Type = tagFloat")
			g.emit("\tcase tagNil:")
			g.emit("\t\tctx.EmitMakeNil(result)")
			g.emit("\t\tresult.Type = tagNil")
			g.emit("\tdefault:")
			g.emit("\t\tpanic(\"jit: single-block scalar return with unknown type\")")
			g.emit("\t}")
			g.emit("}")
			g.emit("return result")
		} else {
			panic(fmt.Sprintf("unsupported return type for %s", v.Results[0]))
		}
	}
}

// emitReturnMultiBlock handles Return for multi-block functions.
// Emits machine code to construct the result + JMP to the shared epilogue.
func (g *codeGen) emitReturnMultiBlock(v *ssa.Return) {
	if g.rawReturn {
		if len(v.Results) != 1 {
			panic("raw helper must return exactly one value")
		}
		res := g.resolveValue(v.Results[0])
		if !res.isDesc {
			panic(fmt.Sprintf("unsupported raw helper return for %s", v.Results[0]))
		}
		g.emit("if ctx.branchSerial == branchSerial && ctx.hasBooleanFlags(%s) { return %s }", res.goVar, res.goVar)
		g.emit("ctx.EnsureDesc(&%s)", res.goVar)
		g.emit("ctx.EmitMovToReg(result.Reg, %s)", res.goVar)
		g.emit("result.Type = %s.Type", res.goVar)
		g.emit("ctx.EmitJmp(%s)", g.endLabel)
		return
	}
	if g.storageMode {
		if len(v.Results) == 0 {
			g.emit("ctx.EmitJmp(%s)", g.endLabel)
			return
		}
		retDesc := g.allocDesc()
		if g.returnPhiReg != "" && g.returnPhiReg2 != "" {
			g.emit("%s := JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", retDesc, g.returnPhiReg, g.returnPhiReg2)
		} else {
			// Every return arm is mutually exclusive at runtime. The caller-selected
			// result pair is protected for the complete CFG render, so each arm can
			// construct its value there directly; a second virtual return pair and
			// epilogue copy add pressure without representing a real phi lifetime.
			g.emit("%s := result", retDesc)
		}
		res := g.vals[v.Results[0].Name()]
		switch res.marker {
		case "_newbool":
			g.emit("ctx.EnsureDesc(&%s)", res.goVar)
			g.emit("ctx.EmitMakeBool(%s, %s)", retDesc, res.goVar)
			g.emit("if %s.Loc == LocReg { ctx.FreeReg(%s.Reg) }", res.goVar, res.goVar)
		case "_newint":
			g.emit("ctx.EnsureDesc(&%s)", res.goVar)
			g.emit("ctx.EmitMakeInt(%s, %s)", retDesc, res.goVar)
			g.emit("if %s.Loc == LocReg { ctx.FreeReg(%s.Reg) }", res.goVar, res.goVar)
		case "_newfloat":
			g.emit("ctx.EnsureDesc(&%s)", res.goVar)
			g.emit("ctx.EmitMakeFloat(%s, %s)", retDesc, res.goVar)
			g.emit("if %s.Loc == LocReg { ctx.FreeReg(%s.Reg) }", res.goVar, res.goVar)
		case "_newnil":
			g.emit("ctx.EmitMakeNil(%s)", retDesc)
		case "_newstring":
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(NewString), []JITValueDesc{%s}, 2)", dv, res.goVar)
			g.emit("ctx.EmitMovPairToResult(&%s, &%s)", dv, retDesc)
		default:
			if res.isDesc {
				g.emit("ctx.EnsureDesc(&%s)", res.goVar)
				g.emit("if %s.Loc == LocRegPair {", res.goVar)
				g.emit("\tctx.EmitMovPairToResult(&%s, &%s)", res.goVar, retDesc)
				g.emit("} else {")
				// Scalar descriptors carry only payload in one register/immediate.
				// EmitMake* reconstructs the Scmer ptr+aux layout (including sentinel ptr for int/float)
				// without requiring a separate runtime type register.
				g.emit("\tswitch %s.Type {", res.goVar)
				g.emit("\tcase tagBool:")
				g.emit("\t\tctx.EmitMakeBool(%s, %s)", retDesc, res.goVar)
				g.emit("\tcase tagInt:")
				g.emit("\t\tctx.EmitMakeInt(%s, %s)", retDesc, res.goVar)
				g.emit("\tcase tagFloat:")
				g.emit("\t\tctx.EmitMakeFloat(%s, %s)", retDesc, res.goVar)
				g.emit("\tcase tagNil:")
				g.emit("\t\tctx.EmitMakeNil(%s)", retDesc)
				g.emit("\tdefault:")
				g.emit("\t\tctx.EmitMovPairToResult(&%s, &%s)", res.goVar, retDesc)
				g.emit("\t}")
				g.emit("}")
			} else {
				panic(fmt.Sprintf("unsupported return type for %s", v.Results[0]))
			}
		}
		g.emit("ctx.EmitJmp(%s)", g.endLabel)
		return
	}

	if len(v.Results) == 0 {
		g.emit("ctx.EmitMakeNil(result)")
		g.emit("mergeReturnType(tagNil)")
		g.emit("ctx.EmitJmp(%s)", g.endLabel)
		return
	}
	res := g.vals[v.Results[0].Name()]
	switch res.marker {
	case "_newbool":
		g.emit("if ctx.branchSerial == branchSerial && ctx.hasBooleanFlags(%s) { return %s }", res.goVar, res.goVar)
		g.emitScalarReturnIntoResult(res, "Bool", "tagBool")
		g.emit("result.Type = tagBool")
	case "_newint":
		g.emitScalarReturnIntoResult(res, "Int", "tagInt")
		g.emit("result.Type = tagInt")
	case "_newfloat":
		g.emitScalarReturnIntoResult(res, "Float", "tagFloat")
		g.emit("result.Type = tagFloat")
	case "_newnil":
		g.emit("ctx.EmitMakeNil(result)")
		g.emit("result.Type = tagNil")
	case "_newstring":
		// NewString(s string) Scmer — arg is Go string {ptr, len} (2 words), result is Scmer (2 words)
		dv := g.allocDesc()
		g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(NewString), []JITValueDesc{%s}, 2)", dv, res.goVar)
		g.emit("ctx.EmitMovPairToResult(&%s, &result)", dv)
		g.emit("result.Type = tagString")
	default:
		// Already-materialized Scmer in LocRegPair — MOV to result registers
		if res.isDesc {
			g.emit("ctx.SyncDesc(&%s)", res.goVar)
			g.emit("if %s.Loc == LocRegPair || %s.Loc == LocStackPair || %s.Loc == LocInputPair {", res.goVar, res.goVar, res.goVar)
			g.emit("\tctx.EmitMovPairToResult(&%s, &result)", res.goVar)
			g.emit("\tresult.Type = %s.Type", res.goVar)
			g.emit("} else {")
			// Known scalar type => no additional tag register allocation.
			// The concrete Scmer pair is materialized directly into result registers.
			g.emit("\tswitch %s.Type {", res.goVar)
			g.emit("\tcase tagBool:")
			g.emit("\t\tctx.EmitMakeBool(result, %s)", res.goVar)
			g.emit("\t\tresult.Type = tagBool")
			g.emit("\tcase tagInt:")
			g.emit("\t\tctx.EmitMakeInt(result, %s)", res.goVar)
			g.emit("\t\tresult.Type = tagInt")
			g.emit("\tcase tagFloat:")
			g.emit("\t\tctx.EmitMakeFloat(result, %s)", res.goVar)
			g.emit("\t\tresult.Type = tagFloat")
			g.emit("\tcase tagNil:")
			g.emit("\t\tctx.EmitMakeNil(result)")
			g.emit("\t\tresult.Type = tagNil")
			g.emit("\tdefault:")
			g.emit("\t\tctx.EmitMovPairToResult(&%s, &result)", res.goVar)
			g.emit("\t\tresult.Type = %s.Type", res.goVar)
			g.emit("\t}")
			g.emit("}")
		} else {
			panic(fmt.Sprintf("unsupported return type for %s", v.Results[0]))
		}
	}
	g.emit("mergeReturnType(result.Type)")
	g.emit("ctx.EmitJmp(%s)", g.endLabel)
}
func (g *codeGen) emitScalarReturnIntoResult(res genVal, constructor, tag string) {
	payload := g.allocDesc()
	g.emit("if %s.Loc == LocImm {", res.goVar)
	g.emit("\tctx.EmitMake%s(result, %s)", constructor, res.goVar)
	g.emit("} else {")
	g.emit("\tctx.EmitMovToReg(result.Reg2, %s)", res.goVar)
	g.emit("\t%s := JITValueDesc{Loc: LocReg, Type: %s, Reg: result.Reg2, ID: 0}", payload, tag)
	g.emit("\tctx.EmitMake%s(result, %s)", constructor, payload)
	g.emit("\tif %s.Loc == LocReg && %s.Reg != result.Reg2 { ctx.FreeReg(%s.Reg) }", res.goVar, res.goVar, res.goVar)
	g.emit("}")
}

// emitInlineReturn handles Return inside an inlined function (multi-block).
// Moves the return value to the pre-allocated inline result register(s) and JMPs to end.
func (g *codeGen) emitInlineReturn(v *ssa.Return) {
	if len(v.Results) == 0 {
		// void return — shouldn't happen for inlined value-returning functions
		g.emit("ctx.EmitJmp(%s)", g.inlineEndLabel)
		return
	}
	if len(g.inlineReturnTuple) > 0 {
		if len(v.Results) != len(g.inlineReturnTuple) {
			panic(fmt.Sprintf("inline return result count %d does not match %d destinations", len(v.Results), len(g.inlineReturnTuple)))
		}
		for i, returned := range v.Results {
			res := g.resolveValue(returned)
			words := goCallWordCount(returned.Type())
			if words < 1 || words > 3 {
				panic(fmt.Sprintf("unsupported inline tuple result %s", returned))
			}
			if res.marker == fmt.Sprintf("_gozero:%d", words) {
				g.emit("ctx.EmitZeroDescWords(&%s, %d)", g.inlineReturnTuple[i].goVar, words)
				continue
			}
			if !res.isDesc {
				panic(fmt.Sprintf("unsupported inline tuple result %s", returned))
			}
			if isScmerType(returned.Type()) {
				switch res.marker {
				case "_newbool", "_newint", "_newfloat":
					tag := "tag" + strings.ToUpper(res.marker[4:5]) + res.marker[5:]
					g.emit("ctx.EmitStoreTypedScmerToStack(%s, %s, %s.StackOff)", res.goVar, tag, g.inlineReturnTuple[i].goVar)
				case "_newnil":
					g.emit("ctx.EmitZeroDescWords(&%s, 2)", g.inlineReturnTuple[i].goVar)
				case "_newstring":
					tmp := g.allocDesc()
					g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(NewString), []JITValueDesc{%s}, 2)", tmp, res.goVar)
					g.emit("ctx.EmitCopyScmerToDesc(&%s, &%s)", g.inlineReturnTuple[i].goVar, tmp)
				default:
					g.emit("ctx.EmitCopyScmerToDesc(&%s, &%s)", g.inlineReturnTuple[i].goVar, res.goVar)
				}
			} else {
				g.emit("ctx.EmitCopyDescWords(&%s, &%s, %d)", g.inlineReturnTuple[i].goVar, res.goVar, words)
			}
		}
		g.emit("ctx.EmitJmp(%s)", g.inlineEndLabel)
		return
	}
	if g.inlineReturnsScm {
		if g.inlineReturnRegVar == "" {
			g.inlineReturnRegVar = g.allocReg()
			g.emit("%s := ctx.AllocReg()", g.inlineReturnRegVar)
			g.inlineReturnReg2Var = g.allocReg()
			g.emit("%s := ctx.AllocRegExcept(%s)", g.inlineReturnReg2Var, g.inlineReturnRegVar)
		}
		// Scmer pair return: construct Scmer into the two pre-allocated registers
		res := g.vals[v.Results[0].Name()]
		irDesc := g.allocDesc()
		g.emit("%s := JITValueDesc{Loc: LocRegPair, Reg: %s, Reg2: %s}", irDesc, g.inlineReturnRegVar, g.inlineReturnReg2Var)
		switch res.marker {
		case "_newbool":
			g.emit("ctx.EmitMakeBool(%s, %s)", irDesc, res.goVar)
		case "_newint":
			g.emit("ctx.EmitMakeInt(%s, %s)", irDesc, res.goVar)
		case "_newfloat":
			g.emit("ctx.EmitMakeFloat(%s, %s)", irDesc, res.goVar)
		case "_newnil":
			g.emit("ctx.EmitMakeNil(%s)", irDesc)
		case "_newstring":
			dv := g.allocDesc()
			g.emit("%s := ctx.EmitGoCallScalar(GoFuncAddr(NewString), []JITValueDesc{%s}, 2)", dv, res.goVar)
			g.emit("ctx.EmitMovPairToResult(&%s, &%s)", dv, irDesc)
		default:
			if res.isDesc {
				g.emit("ctx.EmitMovPairToResult(&%s, &%s)", res.goVar, irDesc)
			} else {
				panic(fmt.Sprintf("unsupported inline Scmer return for %s (marker=%q)", v.Results[0], res.marker))
			}
		}
	} else {
		if g.inlineReturnRegVar == "" {
			g.inlineReturnRegVar = g.allocReg()
			g.emit("%s := ctx.AllocReg()", g.inlineReturnRegVar)
		}
		// Scalar return: move single value to result register
		res := g.resolveValue(v.Results[0])
		if res.isDesc {
			g.emit("ctx.EnsureDesc(&%s)", res.goVar)
			g.emit("if %s.Loc == LocRegPair {", res.goVar)
			g.emit("\tpanic(\"jit: scalar inline return has LocRegPair\")")
			g.emit("} else {")
			g.emit("\tctx.EmitMovToReg(%s, %s)", g.inlineReturnRegVar, res.goVar)
			g.emit("}")
		} else {
			g.emit("ctx.EmitMovRegReg(%s, %s)", g.inlineReturnRegVar, res.goVar)
		}
	}
	g.emit("ctx.EmitJmp(%s)", g.inlineEndLabel)
}

func (g *codeGen) lookup(v ssa.Value) genVal {
	v = g.rewriteSSAValue(v)
	if gv, ok := g.vals[v.Name()]; ok {
		if gv.isDesc {
			lazyConsumer := false
			switch consumer := g.currentInstr.(type) {
			case *ssa.UnOp:
				lazyConsumer = !g.storageMode && consumer.Op == token.NOT && g.ssaValueUsesRemaining(v.Name()) == 1
			case *ssa.Return:
				lazyConsumer = g.rawReturn
			case *ssa.Call:
				callee := consumer.Call.StaticCallee()
				lazyConsumer = !g.storageMode && callee != nil && callee.Name() == "NewBool"
			}
			if lazyConsumer {
				g.emit("ctx.SyncDesc(&%s)", gv.goVar)
			} else {
				g.emit("ctx.EnsureDesc(&%s)", gv.goVar)
			}
		}
		return gv
	}
	panic(fmt.Sprintf("unresolved SSA value: %s", v))
}

var (
	locRegAssignRe       = regexp.MustCompile(`^(\s*)([A-Za-z_][A-Za-z0-9_]*)\s*(?::=|=)\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?JITValueDesc\{Loc:\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?LocReg,\s*(?:Type:\s*[^,}]+,\s*)?Reg:\s*([^,}]+)`)
	locRegPairAssignRe   = regexp.MustCompile(`^(\s*)([A-Za-z_][A-Za-z0-9_]*)\s*(?::=|=)\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?JITValueDesc\{Loc:\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?LocRegPair,\s*(?:Type:\s*[^,}]+,\s*)?Reg:\s*([^,}]+),\s*Reg2:\s*([^,}]+)`)
	locRegTripleAssignRe = regexp.MustCompile(`^(\s*)([A-Za-z_][A-Za-z0-9_]*)\s*(?::=|=)\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?JITValueDesc\{Loc:\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?LocRegTriple,\s*(?:Type:\s*[^,}]+,\s*)?Reg:\s*([^,}]+),\s*Reg2:\s*([^,}]+),\s*Reg3:\s*([^,}]+)`)
	regExprRe            = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?$`)
)

func bindableRegExpr(expr string) bool {
	return regExprRe.MatchString(strings.TrimSpace(expr))
}

func injectBindRegCalls(code string) string {
	lines := strings.Split(code, "\n")
	out := make([]string, 0, len(lines)+len(lines)/3)
	for _, line := range lines {
		out = append(out, line)
		// ID 0 explicitly marks a borrowed register view. Its source descriptor
		// remains the spill/liveness owner; rebinding the register here would make
		// later consumers overwrite or free that source (for example a Go slice's
		// len register in a loop).
		if strings.Contains(line, "ID: 0") {
			continue
		}
		if m := locRegTripleAssignRe.FindStringSubmatch(line); m != nil {
			indent, descVar := m[1], m[2]
			for _, expr := range m[3:6] {
				expr = strings.TrimSpace(expr)
				if bindableRegExpr(expr) {
					out = append(out, fmt.Sprintf("%sctx.BindReg(%s, &%s)", indent, expr, descVar))
				}
			}
			continue
		}
		if m := locRegAssignRe.FindStringSubmatch(line); m != nil {
			indent, descVar, regExpr := m[1], m[2], strings.TrimSpace(m[3])
			if bindableRegExpr(regExpr) {
				out = append(out, fmt.Sprintf("%sctx.BindReg(%s, &%s)", indent, regExpr, descVar))
			}
			continue
		}
		if m := locRegPairAssignRe.FindStringSubmatch(line); m != nil {
			indent, descVar := m[1], m[2]
			regExpr1 := strings.TrimSpace(m[3])
			regExpr2 := strings.TrimSpace(m[4])
			if bindableRegExpr(regExpr1) {
				out = append(out, fmt.Sprintf("%sctx.BindReg(%s, &%s)", indent, regExpr1, descVar))
			}
			if bindableRegExpr(regExpr2) {
				out = append(out, fmt.Sprintf("%sctx.BindReg(%s, &%s)", indent, regExpr2, descVar))
			}
		}
	}
	return strings.Join(out, "\n")
}

// resolveValue resolves any SSA value to a genVal: constants become LocImm
// descriptors, everything else is looked up from g.vals (must be pre-computed).
func (g *codeGen) resolveValue(v ssa.Value) genVal {
	v = g.rewriteSSAValue(v)
	if global, ok := v.(*ssa.Global); ok {
		expr := global.Name()
		if global.Pkg != nil && global.Pkg.Pkg != nil && global.Pkg.Pkg.Path() != g.topLevelPkgPath {
			alias, imported := g.importedPkgAlias[global.Pkg.Pkg.Path()]
			if !imported || !token.IsExported(global.Name()) {
				panic(fmt.Sprintf("unresolved SSA value: %s", v))
			}
			expr = alias + "." + expr
		}
		dv := g.allocDesc()
		g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(int64(uintptr(unsafe.Pointer(&%s)))), NoHeapPointer: true, Rooted: true}", dv, expr)
		return genVal{goVar: dv, isDesc: true, marker: "_goptr"}
	}
	if c, ok := v.(*ssa.Const); ok {
		dv := g.allocDesc()
		if c.Value == nil {
			if words := goCallWordCount(c.Type()); words > 0 {
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}", dv)
				if !g.bbClosureMode {
					g.emit("_ = %s", dv)
				}
				return genVal{goVar: dv, isDesc: true, marker: fmt.Sprintf("_gozero:%d", words), constant: c}
			}
			g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagNil, Imm: NewNil()}", dv)
		} else {
			switch c.Value.Kind() {
			case constant.Int:
				ival := constWordValue(c.Value)
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagInt, Imm: NewInt(%d)}", dv, ival)
			case constant.Float:
				fval, _ := constant.Float64Val(c.Value)
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagFloat, Imm: NewFloat(%v)}", dv, fval)
			case constant.Bool:
				bval := constant.BoolVal(c.Value)
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagBool, Imm: NewBool(%v)}", dv, bval)
			case constant.String:
				sval := constant.StringVal(c.Value)
				g.emit("%s := JITValueDesc{Loc: LocImm, Type: tagString, Imm: NewString(%q)}", dv, sval)
			default:
				panic(fmt.Sprintf("unsupported constant kind: %s", c.Value.Kind()))
			}
		}
		// A callee can prove this argument unused after specialization.
		// Keep the generated Go descriptor valid without materializing a
		// machine register or retaining a dead helper path for its use.
		if !g.bbClosureMode {
			g.emit("_ = %s", dv)
		}
		return genVal{goVar: dv, isDesc: true, constant: c}
	}
	if existing, ok := g.vals[v.Name()]; ok && strings.HasPrefix(existing.marker, "_sliceaddr:") {
		parts := strings.SplitN(existing.marker, ":", 3)
		if len(parts) != 3 {
			panic(fmt.Sprintf("malformed slice address marker: %q", existing.marker))
		}
		idxDescVar := g.overlayDescVar(existing.argIdxVar, existing.deferredIndexSSA)
		baseDescVar := g.overlayDescVar(parts[2], existing.deferredBaseSSA)
		dv := g.allocDesc()
		g.emit("%s := ctx.EmitSliceElementAddress(&%s, &%s, int32(%s))", dv, baseDescVar, idxDescVar, parts[1])
		return genVal{goVar: dv, isDesc: true, marker: "_goptr"}
	}
	if existing, ok := g.vals[v.Name()]; ok && strings.HasPrefix(existing.marker, "_stackaddr:") {
		dv := g.allocDesc()
		reg := g.allocReg()
		g.emit("%s := ctx.AllocReg()", reg)
		g.emit("ctx.EmitLeaRegMem(%s, ctx.StackReg, %s)", reg, existing.offsetExpr)
		g.emit("%s := JITValueDesc{Loc: LocReg, Type: tagInt, Reg: %s, NoHeapPointer: true}", dv, reg)
		return genVal{goVar: dv, isDesc: true, marker: "_goptr"}
	}
	return g.lookup(v)
}

// resolveCallValue preserves an already materialized descriptor's current
// placement. Go-call lowering accepts stack words directly and performs the
// required ABI moves as one parallel move set; eagerly loading a stack pair or
// triple here both adds work and can exhaust the register bank before the call.
// Values which still require construction (constants, globals, and deferred
// addresses) retain resolveValue's normal behavior.
func (g *codeGen) resolveCallValue(v ssa.Value) genVal {
	rewritten := g.rewriteSSAValue(v)
	if _, ok := rewritten.(*ssa.Const); ok {
		return g.resolveValue(rewritten)
	}
	if _, ok := rewritten.(*ssa.Global); ok {
		return g.resolveValue(rewritten)
	}
	if existing, ok := g.vals[rewritten.Name()]; ok {
		if strings.HasPrefix(existing.marker, "_sliceaddr:") || strings.HasPrefix(existing.marker, "_stackaddr:") {
			return g.resolveValue(rewritten)
		}
		return existing
	}
	return g.resolveValue(rewritten)
}

// constInt extracts the int64 from a constant SSA value.
func constInt(v ssa.Value) int64 {
	c, ok := v.(*ssa.Const)
	if !ok {
		panic(fmt.Sprintf("expected constant, got %s", v))
	}
	val, ok := constInt64Value(c.Value)
	if !ok {
		panic(fmt.Sprintf("constant not int64: %s", c))
	}
	return val
}

// constWordValue lowers the bits of a typed Go integer to one machine word.
// Unsigned constants above MaxInt64 retain their upper bit; numeric index/range
// checks continue using constInt64Value, which deliberately rejects that range.
func constWordValue(value constant.Value) int64 {
	if signed, exact := constInt64Value(value); exact {
		return signed
	}
	if unsigned, exact := constant.Uint64Val(value); exact {
		return int64(unsigned)
	}
	panic(fmt.Sprintf("constant does not fit a machine word: %s", value))
}

func constInt64Value(v constant.Value) (val int64, ok bool) {
	defer func() {
		if recover() != nil {
			val = 0
			ok = false
		}
	}()
	return constant.Int64Val(v)
}

// ssaUnsignedValueBelow recognizes cheap range proofs which survive directly
// in SSA. It intentionally stays narrow: modulo and masking are sufficient for
// Go's common variable-shift lowering, and every accepted expression proves the
// strict bound without relying on profiles or storage-specific knowledge.
func ssaUnsignedValueBelow(value ssa.Value, limit uint64) bool {
	if limit == 0 {
		return false
	}
	if basic, ok := value.Type().Underlying().(*types.Basic); !ok || basic.Info()&types.IsUnsigned == 0 {
		return false
	}
	switch value := value.(type) {
	case *ssa.Const:
		constantValue, exact := constant.Uint64Val(value.Value)
		return exact && constantValue < limit
	case *ssa.Convert:
		return ssaUnsignedValueBelow(value.X, limit)
	case *ssa.ChangeType:
		return ssaUnsignedValueBelow(value.X, limit)
	case *ssa.BinOp:
		switch value.Op {
		case token.REM:
			divisor, ok := value.Y.(*ssa.Const)
			if !ok {
				return false
			}
			constantValue, exact := constant.Uint64Val(divisor.Value)
			return exact && constantValue > 0 && constantValue <= limit
		case token.AND:
			for _, operand := range []ssa.Value{value.X, value.Y} {
				mask, ok := operand.(*ssa.Const)
				if !ok {
					continue
				}
				constantValue, exact := constant.Uint64Val(mask.Value)
				if exact && constantValue < limit {
					return true
				}
			}
		}
	}
	return false
}

func constFloat64Value(v constant.Value) (val float64, ok bool) {
	defer func() {
		if recover() != nil {
			val = 0
			ok = false
		}
	}()
	return constant.Float64Val(v)
}

// opToCC maps a Go comparison token to the JIT condition code constant name.
func opToCC(op token.Token) string {
	switch op {
	case token.EQL:
		return "CondEqual"
	case token.NEQ:
		return "CondNotEqual"
	case token.LSS:
		return "CondSignedLess"
	case token.GTR:
		return "CondSignedGreater"
	case token.LEQ:
		return "CondSignedLessOrEqual"
	case token.GEQ:
		return "CondSignedGreaterOrEqual"
	default:
		return ""
	}
}

func opToCCUnsigned(op token.Token) string {
	switch op {
	case token.EQL:
		return "CondEqual"
	case token.NEQ:
		return "CondNotEqual"
	case token.LSS:
		return "CondUnsignedBelow"
	case token.GTR:
		return "CondUnsignedAbove"
	case token.LEQ:
		return "CondUnsignedBelowOrEqual"
	case token.GEQ:
		return "CondUnsignedAboveOrEqual"
	default:
		return ""
	}
}

// goOpStr maps a Go token to the Go operator string for codegen.
func goOpStr(op token.Token) string {
	switch op {
	case token.EQL:
		return "=="
	case token.NEQ:
		return "!="
	case token.LSS:
		return "<"
	case token.GTR:
		return ">"
	case token.LEQ:
		return "<="
	case token.GEQ:
		return ">="
	case token.ADD:
		return "+"
	case token.SUB:
		return "-"
	case token.MUL:
		return "*"
	case token.QUO:
		return "/"
	default:
		return ""
	}
}

// aluEmitFunc maps an arithmetic token to the JITContext emit method name for int64.
func aluEmitFunc(op token.Token) string {
	switch op {
	case token.ADD:
		return "EmitAddInt64"
	case token.SUB:
		return "EmitSubInt64"
	case token.MUL:
		return "EmitImulInt64"
	default:
		return ""
	}
}

func (g *codeGen) intAluEnum(op token.Token) string {
	prefix := ""
	if g.storageMode {
		prefix = "scm."
	}
	switch op {
	case token.ADD:
		return prefix + "JITIntAdd"
	case token.SUB:
		return prefix + "JITIntSub"
	case token.MUL:
		return prefix + "JITIntMul"
	case token.AND:
		return prefix + "JITIntAnd"
	case token.OR:
		return prefix + "JITIntOr"
	case token.XOR:
		return prefix + "JITIntXor"
	case token.GTR:
		return prefix + "JITIntGreater"
	case token.EQL:
		return prefix + "JITIntEqual"
	default:
		panic("unsupported integer ALU operation")
	}
}

func floatAluEmitFunc(op token.Token) string {
	switch op {
	case token.ADD:
		return "EmitAddFloat64"
	case token.SUB:
		return "EmitSubFloat64"
	case token.MUL:
		return "EmitMulFloat64"
	case token.QUO:
		return "EmitDivFloat64"
	default:
		return ""
	}
}

func floatAluEnum(op token.Token) string {
	switch op {
	case token.ADD:
		return "JITFloatAdd"
	case token.SUB:
		return "JITFloatSub"
	case token.MUL:
		return "JITFloatMul"
	case token.QUO:
		return "JITFloatDiv"
	default:
		return ""
	}
}

func isFloat64Type(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	return b.Kind() == types.Float64 || b.Kind() == types.UntypedFloat
}

func intTypeInfo(t types.Type) (signed bool, bits int, ok bool) {
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return false, 0, false
	}
	switch b.Kind() {
	case types.Int8:
		return true, 8, true
	case types.Int16:
		return true, 16, true
	case types.Int32:
		return true, 32, true
	case types.Int64:
		return true, 64, true
	case types.Int, types.UntypedInt:
		return true, 64, true
	case types.Uint8:
		return false, 8, true
	case types.Uint16:
		return false, 16, true
	case types.Uint32:
		return false, 32, true
	case types.Uint64:
		return false, 64, true
	case types.Uint, types.Uintptr:
		return false, 64, true
	default:
		return false, 0, false
	}
}

func isNoopPointerConvert(src types.Type, dst types.Type) bool {
	isPointerLike := func(t types.Type) bool {
		switch tt := t.Underlying().(type) {
		case *types.Pointer:
			return true
		case *types.Basic:
			return tt.Kind() == types.UnsafePointer || tt.Kind() == types.Uintptr
		default:
			return false
		}
	}
	return isPointerLike(src) && isPointerLike(dst)
}

func isPhiPairType(t types.Type) bool {
	switch tt := t.(type) {
	case *types.Named:
		if tt.Obj() != nil && tt.Obj().Name() == "Scmer" {
			return true
		}
		return isPhiPairType(tt.Underlying())
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() == types.String
	case *types.Struct:
		// Scmer-like two-word structs.
		return elemSizeOf(t) == 16
	default:
		return false
	}
}

func isPhiTripleType(t types.Type) bool {
	_, ok := t.Underlying().(*types.Slice)
	return ok
}

func intTypeName(signed bool, bits int) string {
	if signed {
		switch bits {
		case 8:
			return "int8"
		case 16:
			return "int16"
		case 32:
			return "int32"
		case 64:
			return "int64"
		}
		return ""
	}
	switch bits {
	case 8:
		return "uint8"
	case 16:
		return "uint16"
	case 32:
		return "uint32"
	case 64:
		return "uint64"
	}
	return ""
}

func normalizeIntConstForType(v int64, signed bool, bits int) int64 {
	if bits <= 0 || bits >= 64 {
		return v
	}
	mask := (uint64(1) << uint(bits)) - 1
	u := uint64(v) & mask
	if signed {
		signBit := uint64(1) << uint(bits-1)
		if (u & signBit) != 0 {
			u |= ^mask
		}
	}
	return int64(u)
}

// elemSizeOf returns the size in bytes of a Go type (for array/slice element sizing).
func elemSizeOf(t types.Type) int {
	switch tt := t.Underlying().(type) {
	case *types.Basic:
		switch tt.Kind() {
		case types.String:
			// Go string headers are 2 words: data pointer + length.
			return 16
		case types.Bool, types.Uint8, types.Int8:
			return 1
		case types.Uint16, types.Int16:
			return 2
		case types.Uint32, types.Int32, types.Float32:
			return 4
		case types.Uint64, types.Int64, types.Float64, types.Uint, types.Int, types.Uintptr:
			return 8
		}
	case *types.Struct:
		// For Scmer-like structs (2 pointers = 16 bytes)
		return 16
	case *types.Pointer:
		return 8
	}
	return 8 // default
}

// fieldVarsOf extracts the field variables from a struct type for use with types.Sizes.Offsetsof.
func fieldVarsOf(s *types.Struct) []*types.Var {
	vars := make([]*types.Var, s.NumFields())
	for i := 0; i < s.NumFields(); i++ {
		vars[i] = s.Field(i)
	}
	return vars
}

// isIntegerKind returns true for all integer basic kinds (signed, unsigned, uintptr).
func isIntegerKind(k types.BasicKind) bool {
	switch k {
	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
		types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64,
		types.Uintptr:
		return true
	}
	return false
}

func instrDesc(instr ssa.Instruction) string {
	if v, ok := instr.(*ssa.If); ok {
		return fmt.Sprintf("If: %s (cond=%s:%s; expected cond.Loc in {LocImm,LocReg})",
			v, v.Cond.Name(), v.Cond.Type())
	}
	typeName := fmt.Sprintf("%T", instr)
	typeName = strings.TrimPrefix(typeName, "*ssa.")
	return fmt.Sprintf("%s: %s", typeName, instr)
}

// --- patching ---

type patchEntry struct {
	startOff int
	endOff   int
	newText  string
	opName   string
}

func applyPatches(path string, patches []patchEntry) {
	src, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  error reading %s: %v\n", path, err)
		return
	}

	// Method discovery includes three emitters per storage and iterates maps.
	// Apply replacements by descending source offset so an earlier replacement
	// can never invalidate a later method's AST offsets.
	sort.Slice(patches, func(i, j int) bool { return patches[i].startOff > patches[j].startOff })
	for _, p := range patches {
		// Extend endOff past any trailing /* ... */ comment
		endOff := p.endOff
		rest := src[endOff:]
		j := 0
		for j < len(rest) && (rest[j] == ' ' || rest[j] == '\t') {
			j++
		}
		if j+1 < len(rest) && rest[j] == '/' && rest[j+1] == '*' {
			if k := strings.Index(string(rest[j:]), "*/"); k >= 0 {
				endOff += j + k + 2
			}
		}

		old := string(src[p.startOff:endOff])
		if old == p.newText {
			continue
		}
		src = append(src[:p.startOff], append([]byte(p.newText), src[endOff:]...)...)
		fmt.Printf("  %s: patched %s\n", path, p.opName)
	}

	// Auto-manage "unsafe" import based on whether generated code uses it
	src = manageUnsafeImport(src)
	src = prepareGoCalls(path, src)

	if err := os.WriteFile(path, src, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "  error writing %s: %v\n", path, err)
	}
}

// prepareGoCalls moves closed function expressions out of hot emitter bodies.
// Initialize through init, rather than variable initializers, because a helper
// may itself contain generated emitters referencing the prepared entry.
func prepareGoCalls(path string, src []byte) []byte {
	const marker = "// BEGIN jitgen prepared Go ABI entries\n"
	records := map[string]string{}
	if start := bytes.Index(src, []byte(marker)); start >= 0 {
		old := src[start+len(marker):]
		fs := token.NewFileSet()
		f, err := parser.ParseFile(fs, "prepared.go", append([]byte("package prepared\n"), old...), 0)
		if err != nil {
			panic(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			a, ok := n.(*ast.AssignStmt)
			if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
				return true
			}
			id, ok := a.Lhs[0].(*ast.Ident)
			if !ok || !strings.HasPrefix(id.Name, "jitGoABI_") {
				return true
			}
			begin, end := fs.Position(a.Rhs[0].Pos()).Offset-len("package prepared\n"), fs.Position(a.Rhs[0].End()).Offset-len("package prepared\n")
			records[id.Name] = string(old[begin:end])
			return false
		})
		src = src[:start]
	}
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, path, src, 0)
	if err != nil {
		panic(err)
	}
	type span struct{ start, end token.Pos }
	var scopes []span
	ast.Inspect(f, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			scopes = append(scopes, span{fn.Pos(), fn.End()})
		case *ast.FuncLit:
			scopes = append(scopes, span{fn.Pos(), fn.End()})
		}
		return true
	})
	var edits []patchEntry
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		name := ""
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			name = fn.Name
		case *ast.SelectorExpr:
			name = fn.Sel.Name
		}
		if name != "GoFuncAddr" {
			return true
		}
		arg := call.Args[0]
		closed := true
		ast.Inspect(arg, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || id.Obj == nil {
				return true
			}
			pos := id.Obj.Pos()
			if pos >= arg.Pos() && pos < arg.End() {
				return true
			}
			for _, scope := range scopes {
				if pos >= scope.start && pos < scope.end {
					closed = false
					return false
				}
			}
			return true
		})
		if !closed {
			return true
		}
		begin, end := fs.Position(call.Pos()).Offset, fs.Position(call.End()).Offset
		expression := string(src[begin:end])
		hash := sha256.Sum256([]byte(filepath.Base(path) + "\n" + expression))
		variable := fmt.Sprintf("jitGoABI_%x", hash[:8])
		records[variable] = expression
		edits = append(edits, patchEntry{startOff: begin, endOff: end, newText: variable})
		return false
	})
	sort.Slice(edits, func(i, j int) bool { return edits[i].startOff > edits[j].startOff })
	for _, e := range edits {
		src = append(append(append([]byte{}, src[:e.startOff]...), []byte(e.newText)...), src[e.endOff:]...)
	}
	// Retain only entries still referenced after regeneration (also -only mode).
	f, err = parser.ParseFile(token.NewFileSet(), path, src, 0)
	if err != nil {
		panic(err)
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if _, exists := records[id.Name]; exists {
				used[id.Name] = true
			}
		}
		return true
	})
	if len(used) == 0 {
		return src
	}
	names := make([]string, 0, len(used))
	for name := range used {
		names = append(names, name)
	}
	sort.Strings(names)
	var out bytes.Buffer
	out.Write(src)
	out.WriteString("\n" + marker)
	for _, name := range names {
		fmt.Fprintf(&out, "var %s uint64\n", name)
	}
	out.WriteString("\nfunc init() {\n")
	for _, name := range names {
		fmt.Fprintf(&out, "\t%s = %s\n", name, records[name])
	}
	out.WriteString("}\n")
	return out.Bytes()
}

// manageUnsafeImport adds or removes `import "unsafe"` based on whether the file uses `unsafe.`.
// needsUnsafeImport returns true if content uses unsafe. outside of comments.
func needsUnsafeImport(content string) bool {
	i := 0
	for i < len(content) {
		// Skip /* ... */ block comments
		if i+1 < len(content) && content[i] == '/' && content[i+1] == '*' {
			end := strings.Index(content[i+2:], "*/")
			if end >= 0 {
				i += end + 4
			} else {
				return false // unterminated comment
			}
			continue
		}
		// Skip // line comments
		if i+1 < len(content) && content[i] == '/' && content[i+1] == '/' {
			nl := strings.Index(content[i:], "\n")
			if nl >= 0 {
				i += nl + 1
			} else {
				return false
			}
			continue
		}
		// Skip string literals
		if content[i] == '"' {
			i++
			for i < len(content) && content[i] != '"' {
				if content[i] == '\\' {
					i++
				}
				i++
			}
			if i < len(content) {
				i++
			}
			continue
		}
		// Check for unsafe. in code
		if i+7 <= len(content) && content[i:i+7] == "unsafe." {
			return true
		}
		i++
	}
	return false
}

func manageUnsafeImport(src []byte) []byte {
	content := string(src)
	needsUnsafe := needsUnsafeImport(content)
	// Check both single-line and grouped import forms
	hasUnsafe := strings.Contains(content, `import "unsafe"`) ||
		strings.Contains(content, `"unsafe"`) && strings.Contains(content, "import (")

	if needsUnsafe && !hasUnsafe {
		// Add import "unsafe" after the last import line/block
		pkgIdx := strings.Index(content, "\npackage ")
		if pkgIdx < 0 {
			pkgIdx = strings.Index(content, "package ")
		} else {
			pkgIdx++
		}
		if pkgIdx >= 0 {
			eol := strings.Index(content[pkgIdx:], "\n")
			if eol >= 0 {
				insertPos := pkgIdx + eol + 1
				lastImportEnd := insertPos
				pos := insertPos
				for {
					nlIdx := strings.Index(content[pos:], "\n")
					if nlIdx < 0 {
						break
					}
					line := strings.TrimSpace(content[pos : pos+nlIdx])
					if strings.HasPrefix(line, `import "`) {
						lastImportEnd = pos + nlIdx + 1
					} else if strings.HasPrefix(line, `import (`) {
						closeIdx := strings.Index(content[pos:], "\n)\n")
						if closeIdx >= 0 {
							lastImportEnd = pos + closeIdx + 3
							pos = lastImportEnd
							continue
						}
					} else if line == "" || strings.HasPrefix(line, "//") {
						// blank or comment, keep scanning
					} else {
						break
					}
					pos = pos + nlIdx + 1
				}
				content = content[:lastImportEnd] + "import \"unsafe\"\n" + content[lastImportEnd:]
				fmt.Printf("  added import \"unsafe\"\n")
			}
		}
		return []byte(content)
	} else if !needsUnsafe && hasUnsafe {
		// Remove single-line import "unsafe"
		if strings.Contains(content, "import \"unsafe\"\n") {
			content = strings.Replace(content, "import \"unsafe\"\n", "", 1)
			fmt.Printf("  removed import \"unsafe\"\n")
		}
		// Also handle grouped import: remove "unsafe" line from import ( ... ) blocks
		// Match: \t"unsafe"\n or \n\t"unsafe"\n within import blocks
		if strings.Contains(content, "\t\"unsafe\"\n") {
			content = strings.Replace(content, "\t\"unsafe\"\n", "", 1)
			fmt.Printf("  removed \"unsafe\" from grouped import\n")
		}
		return []byte(content)
	}
	return src
}

// wipeFiles resets JITEmit bodies in the given files to fallback stubs.
// For storage files: replaces JITEmit method bodies with Go call fallback.
// For scm files: resets JIT emit closures to nil.
func wipeFiles(files []string) {
	const jitSig = ") JITEmit(ctx *scm.JITContext, thisptr scm.JITValueDesc, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc {"
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  error reading %s: %v\n", path, err)
			continue
		}
		content := string(src)
		changed := false
		searchFrom := 0

		for {
			idx := strings.Index(content[searchFrom:], jitSig)
			if idx < 0 {
				break
			}
			idx += searchFrom // absolute position

			// Find the type name from the receiver: look backwards for "func (s *"
			prefix := content[:idx]
			funcIdx := strings.LastIndex(prefix, "func (s *")
			if funcIdx < 0 {
				searchFrom = idx + len(jitSig)
				continue
			}
			typeName := prefix[funcIdx+len("func (s *"):]

			// Find opening brace
			braceIdx := idx + len(jitSig)
			// Find matching closing brace (handle nested braces)
			depth := 1
			pos := braceIdx
			for pos < len(content) && depth > 0 {
				if content[pos] == '{' {
					depth++
				} else if content[pos] == '}' {
					depth--
				}
				if depth > 0 {
					pos++
				}
			}
			if depth != 0 {
				fmt.Fprintf(os.Stderr, "  %s: unmatched braces in JITEmit for %s\n", path, typeName)
				break
			}

			// Replace body with fallback
			fallback := fmt.Sprintf("\n\tctx.TrackPointer(unsafe.Pointer(s))\n\treturn ctx.EmitGoCallScalar(scm.GoFuncAddr((*%s).GetValue), []scm.JITValueDesc{thisptr, idx}, 2)\n", typeName)
			content = content[:braceIdx] + fallback + content[pos:]
			fmt.Printf("  %s: wiped %s.JITEmit\n", path, typeName)
			changed = true
			searchFrom = braceIdx + len(fallback)
		}

		if changed {
			// Remove unsafe import if no longer needed
			result := manageUnsafeImport([]byte(content))
			if err := os.WriteFile(path, result, 0644); err != nil {
				fmt.Fprintf(os.Stderr, "  error writing %s: %v\n", path, err)
			}
		} else {
			fmt.Printf("  %s: no JITEmit methods found\n", path)
		}
	}
}
