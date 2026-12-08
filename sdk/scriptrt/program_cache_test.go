// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scriptrt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/neilotoole/slogt"

	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/starlark"
	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/syntax"
)

func TestProgramCache_UniversalShadowingCreatesDistinctVariant(t *testing.T) {
	cache := newProgramCache(defaultProgramCacheBuckets)
	var compiles atomic.Int32
	cache.compileFn = func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
		compiles.Add(1)
		return compileProgram(name, contents, predeclared)
	}

	const scriptName = "shadow.star"
	const scriptContents = `
def measure(xs):
    return len(xs)

result_val = measure([1, 2, 3])
`

	// First compile with no predeclared "len" binds len to starlark.Universe.
	plainPredeclared := starlark.StringDict{}
	cp1, err := cache.getOrCompile(scriptName, scriptContents, plainPredeclared)
	if err != nil {
		t.Fatalf("first getOrCompile failed: %v", err)
	}
	g1, err := cp1.program.Init(&starlark.Thread{Name: "plain"}, plainPredeclared)
	if err != nil {
		t.Fatalf("plain Init failed: %v", err)
	}
	if got := g1["result_val"].String(); got != "3" {
		t.Fatalf("plain result_val = %s, want 3", got)
	}

	// Second compile with a predeclared "len" shadowing starlark.Universe must NOT
	// reuse cp1; it must compile and cache a distinct variant.
	customLen := starlark.NewBuiltin("len", func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
		return starlark.MakeInt(999), nil
	})
	shadowedPredeclared := starlark.StringDict{"len": customLen}
	cp2, err := cache.getOrCompile(scriptName, scriptContents, shadowedPredeclared)
	if err != nil {
		t.Fatalf("shadowed getOrCompile failed: %v", err)
	}
	if cp2 == cp1 {
		t.Fatal("shadowed predeclared bindings reused universe-bound variant")
	}
	g2, err := cp2.program.Init(&starlark.Thread{Name: "shadowed"}, shadowedPredeclared)
	if err != nil {
		t.Fatalf("shadowed Init failed: %v", err)
	}
	if got := g2["result_val"].String(); got != "999" {
		t.Fatalf("shadowed result_val = %s, want 999", got)
	}

	// Subsequent lookups for either binding profile must hit their cached variants.
	cp1Again, err := cache.getOrCompile(scriptName, scriptContents, plainPredeclared)
	if err != nil || cp1Again != cp1 {
		t.Fatalf("plain second lookup = (%p, %v), want %p", cp1Again, err, cp1)
	}
	cp2Again, err := cache.getOrCompile(scriptName, scriptContents, shadowedPredeclared)
	if err != nil || cp2Again != cp2 {
		t.Fatalf("shadowed second lookup = (%p, %v), want %p", cp2Again, err, cp2)
	}
	if got := compiles.Load(); got != 2 {
		t.Fatalf("compile count = %d, want 2", got)
	}
}

func TestProgramCache_ConcurrentVersionsDoNotThrash(t *testing.T) {
	cache := newProgramCache(defaultProgramCacheBuckets)
	var compiles atomic.Int32
	cache.compileFn = func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
		compiles.Add(1)
		return compileProgram(name, contents, predeclared)
	}

	const scriptName = "workflow.star"
	v1 := "VERSION = 1\n"
	v2 := "VERSION = 2\n"
	predeclared := starlark.StringDict{}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 32 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			cp, err := cache.getOrCompile(scriptName, v1, predeclared)
			if err != nil {
				errs <- err
				return
			}
			g, err := cp.program.Init(&starlark.Thread{Name: "v1"}, predeclared)
			if err != nil || g["VERSION"].String() != "1" {
				errs <- fmt.Errorf("v1 got (%v, %v)", g["VERSION"], err)
			}
		}()
		go func(idx int) {
			defer wg.Done()
			cp, err := cache.getOrCompile(scriptName, v2, predeclared)
			if err != nil {
				errs <- err
				return
			}
			g, err := cp.program.Init(&starlark.Thread{Name: "v2"}, predeclared)
			if err != nil || g["VERSION"].String() != "2" {
				errs <- fmt.Errorf("v2[%d] got (%v, %v)", idx, g["VERSION"], err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if got := compiles.Load(); got != 2 {
		t.Fatalf("compile count across interleaved versions = %d, want 2", got)
	}
}

func TestProgramCache_WeakRetentionAndGC(t *testing.T) {
	cache := newProgramCache(1)
	var compiles atomic.Int32
	cache.compileFn = func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
		compiles.Add(1)
		return compileProgram(name, contents, predeclared)
	}

	rt := NewRuntimeWithModules(slogt.New(t), NewModules())
	rt.programCache = cache

	dep := &Script{
		Name:     "dep.star",
		Contents: "CONST_VAL = 42\n",
	}
	root := &Script{
		Name: "root.star",
		Contents: `
load("dep.star", "CONST_VAL")
ANSWER = CONST_VAL
`,
	}

	// Load root + dep into session1.
	session1, err := rt.LoadScript(root, WithDependencyScripts(map[string]*Script{"dep.star": dep}))
	if err != nil {
		t.Fatalf("LoadScript(root) failed: %v", err)
	}
	rootWP := weak.Make(session1.program)
	depWP := weak.Make(session1.depScriptLoader.programs["dep.star"])
	if rootWP.Value() == nil || depWP.Value() == nil {
		t.Fatal("expected session and dependencyScriptLoader to retain compiled programs")
	}

	// Evict both root and dep from the 1-bucket strong LRU with another script.
	evictor := &Script{Name: "evict.star", Contents: "E = 1\n"}
	if _, evictErr := rt.LoadScript(evictor); evictErr != nil {
		t.Fatalf("LoadScript(evictor) failed: %v", evictErr)
	}
	for range 5 {
		runtime.GC()
	}

	// Because session1 is still alive, both root and dep stay reachable in the weak index.
	session2, err := rt.LoadScript(root, WithDependencyScripts(map[string]*Script{"dep.star": dep}))
	if err != nil {
		t.Fatalf("second LoadScript(root) failed: %v", err)
	}
	if session2.program != session1.program {
		t.Fatal("root program was not reused from weak index while session1 remained alive")
	}
	if session2.depScriptLoader.programs["dep.star"] != session1.depScriptLoader.programs["dep.star"] {
		t.Fatal("dependency program was not reused from weak index while session1 remained alive")
	}
	if got := compiles.Load(); got != 3 {
		t.Fatalf("compile count = %d, want 3 (root, dep, evictor)", got)
	}

	// Drop all sessions and evict from strong LRU so both root and dep become GC-eligible.
	runtime.KeepAlive(session1)
	runtime.KeepAlive(session2)
	session1 = nil
	session2 = nil
	if _, evictErr := rt.LoadScript(&Script{Name: "evict2.star", Contents: "E2 = 2\n"}); evictErr != nil {
		t.Fatalf("LoadScript(evict2) failed: %v", evictErr)
	}

	collected := false
	for range 500 {
		runtime.GC()
		runtime.Gosched()
		if rootWP.Value() == nil && depWP.Value() == nil && !cache.hasWeakEntry(root.Name, root.Contents) && !cache.hasWeakEntry(dep.Name, dep.Contents) {
			collected = true
			break
		}
	}
	if !collected {
		t.Fatalf("evicted programs were not collected and cleaned from weak index (rootLive=%v depLive=%v rootInMap=%v depInMap=%v)",
			rootWP.Value() != nil, depWP.Value() != nil,
			cache.hasWeakEntry(root.Name, root.Contents), cache.hasWeakEntry(dep.Name, dep.Contents))
	}
}

func TestProgramCache_SingleflightColdCompile(t *testing.T) {
	cache := newProgramCache(defaultProgramCacheBuckets)
	var compiles atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var closeStarted sync.Once

	cache.compileFn = func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
		compiles.Add(1)
		closeStarted.Do(func() { close(started) })
		<-release
		return compileProgram(name, contents, predeclared)
	}

	const workers = 16
	const scriptName = "cold.star"
	const scriptContents = "X = 7\n"
	predeclared := starlark.StringDict{}

	results := make([]*compiledProgram, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.getOrCompile(scriptName, scriptContents, predeclared)
		}(i)
	}

	<-started
	close(release)
	wg.Wait()

	if got := compiles.Load(); got != 1 {
		t.Fatalf("cold compile count = %d, want 1", got)
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d error: %v", i, errs[i])
		}
		if results[i] == nil || results[i] != results[0] {
			t.Fatalf("worker %d got %p, want shared %p", i, results[i], results[0])
		}
	}
}

func TestProgramCache_SingleflightIsolatesResolveErrorsAcrossBindings(t *testing.T) {
	cache := newProgramCache(defaultProgramCacheBuckets)
	started := make(chan struct{})
	release := make(chan struct{})
	var first sync.Once

	cache.compileFn = func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
		first.Do(func() {
			close(started)
			<-release
		})
		return compileProgram(name, contents, predeclared)
	}

	const scriptName = "needs_mod.star"
	const scriptContents = "X = custom_mod\n"

	var wg sync.WaitGroup
	var errBad, errGood error
	var cpGood *compiledProgram

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errBad = cache.getOrCompile(scriptName, scriptContents, starlark.StringDict{})
	}()

	<-started

	wg.Add(1)
	go func() {
		defer wg.Done()
		cpGood, errGood = cache.getOrCompile(scriptName, scriptContents, starlark.StringDict{"custom_mod": starlark.MakeInt(1)})
	}()

	close(release)
	wg.Wait()

	if errBad == nil {
		t.Fatal("expected resolve error for caller without custom_mod")
	}
	if errGood != nil || cpGood == nil {
		t.Fatalf("caller with custom_mod failed due to peer resolve error: (%p, %v)", cpGood, errGood)
	}
}

func TestProgramCache_ErrorFormattingPreserved(t *testing.T) {
	rt := NewRuntimeWithModules(slogt.New(t), NewModules())
	cache := newProgramCache(defaultProgramCacheBuckets)
	var compiles atomic.Int32
	cache.compileFn = func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
		compiles.Add(1)
		return compileProgram(name, contents, predeclared)
	}
	rt.programCache = cache

	// 1. Syntax error in LoadScript preserves exact line formatting and syntax.Error unwrap.
	syntaxScript := &Script{
		Name:     "bad_syntax.star",
		Contents: "x = 1\ndef broken(): = 2\n",
	}
	_, err := rt.LoadScript(syntaxScript)
	if err == nil {
		t.Fatal("expected syntax error, got nil")
	}
	wantPrefix := `error loading script: error parsing script on line 2 : "def broken(): = 2",`
	if !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("syntax error = %q, want prefix %q", err.Error(), wantPrefix)
	}
	var pErr syntax.Error
	if !errors.As(err, &pErr) {
		t.Fatalf("expected syntax.Error in unwrap chain, got %T: %v", err, err)
	}

	// 2. Runtime eval error preserves "error executing script: couldn't exec file: ...".
	failScript := &Script{
		Name:     "fail.star",
		Contents: `fail("this is a test")`,
	}
	_, err = rt.LoadScript(failScript)
	if err == nil {
		t.Fatal("expected eval error, got nil")
	}
	if got, want := err.Error(), `error executing script: couldn't exec file: fail: this is a test`; got != want {
		t.Fatalf("eval error = %q, want %q", got, want)
	}

	// 3. Valid script skips redundant parse/compile on cache hit.
	validScript := &Script{
		Name:     "ok.star",
		Contents: "OK = True\n",
	}
	if _, loadErr := rt.LoadScript(validScript); loadErr != nil {
		t.Fatalf("first valid LoadScript failed: %v", loadErr)
	}
	beforeSecond := compiles.Load()
	if _, loadErr := rt.LoadScript(validScript); loadErr != nil {
		t.Fatalf("second valid LoadScript failed: %v", loadErr)
	}
	if got := compiles.Load(); got != beforeSecond {
		t.Fatalf("cache hit recompiled script: compiles went %d -> %d", beforeSecond, got)
	}

	// 4. Resolve error in dependency via load() keeps couldn't exec file formatting.
	_, err = rt.LoadScript(
		&Script{Name: "loader.star", Contents: `load("bad_dep.star", "X")`},
		WithScriptSource(func(context.Context, string) (*Script, error) {
			return &Script{Name: "bad_dep.star", Contents: "X = missing_symbol\n"}, nil
		}),
	)
	if err == nil || !strings.Contains(err.Error(), "error executing script: couldn't exec file:") {
		t.Fatalf("dep resolve error = %v, want wrapped exec error", err)
	}
}

func TestProgramCache_ConcurrentLoadScriptDoesNotMutateRuntime(t *testing.T) {
	rt := NewRuntimeWithModules(slogt.New(t), NewModules(
		WithModule("mod", ModuleFunc("test module", func(*Session, *slog.Logger) StarDict {
			return StarDict{"v": MakeStarValue("v", 1)}
		})),
	))
	script := &Script{Name: "concurrent.star", Contents: "X = mod.v\n"}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := rt.LoadScript(script)
			if err != nil {
				errs <- err
				return
			}
			val, err := s.GetGlobal("X")
			if err != nil || val.String() != "1" {
				errs <- fmt.Errorf("got (%v, %v)", val, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
