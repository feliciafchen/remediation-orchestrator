// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scriptrt

import (
	"container/list"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"weak"

	"golang.org/x/sync/singleflight"

	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/starlark"
	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/syntax"
)

const defaultProgramCacheBuckets = 128

// sharedPrograms shares compiled *starlark.Program instances across LoadScript
// root and dependency sessions so concurrent runs reuse immutable bytecode.
var sharedPrograms = newProgramCache(defaultProgramCacheBuckets)

type programCacheKey struct {
	name     string
	contents string
}

type compiledProgram struct {
	program    *starlark.Program
	boundTrue  []string
	boundFalse []string
}

func (cp *compiledProgram) matches(predeclared starlark.StringDict) bool {
	for _, name := range cp.boundTrue {
		if !predeclared.Has(name) {
			return false
		}
	}
	for _, name := range cp.boundFalse {
		if predeclared.Has(name) {
			return false
		}
	}
	return true
}

type programLRUEntry struct {
	key      programCacheKey
	variants []*compiledProgram
}

type programCleanupArg struct {
	cache weak.Pointer[programCache]
	key   programCacheKey
	wp    weak.Pointer[compiledProgram]
}

type scriptParseError struct {
	err error
}

func (e *scriptParseError) Error() string { return e.err.Error() }
func (e *scriptParseError) Unwrap() error { return e.err }

type programCache struct {
	mu         sync.Mutex
	maxBuckets int
	weakIndex  map[programCacheKey][]weak.Pointer[compiledProgram]
	lruEntries map[programCacheKey]*list.Element
	lru        list.List
	sf         singleflight.Group
	compileFn  func(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error)
}

func newProgramCache(maxBuckets int) *programCache {
	return &programCache{
		maxBuckets: maxBuckets,
		weakIndex:  make(map[programCacheKey][]weak.Pointer[compiledProgram]),
		lruEntries: make(map[programCacheKey]*list.Element),
		compileFn:  compileProgram,
	}
}

func (c *programCache) getOrCompile(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
	key := programCacheKey{name: name, contents: contents}
	var sfKey string

	for {
		if cp := c.lookup(key, predeclared); cp != nil {
			return cp, nil
		}
		if sfKey == "" {
			sfKey = strconv.Itoa(len(name)) + ":" + name + contents
		}

		ran := false
		//workflowcheck:ignore singleflight deduplicates pure deterministic Starlark compilation across goroutines
		res, err, _ := c.sf.Do(sfKey, func() (any, error) {
			ran = true
			if cp := c.lookup(key, predeclared); cp != nil {
				return cp, nil
			}
			cp, err := c.compileFn(name, contents, predeclared)
			if err != nil {
				return nil, err
			}
			return c.store(key, cp, predeclared), nil
		})
		if err != nil {
			var parseErr *scriptParseError
			if ran || errors.As(err, &parseErr) {
				return nil, err
			}
			// Resolution depends on predeclared bindings; retry under ours so a
			// peer's missing module does not fail a valid caller.
			continue
		}

		cp := res.(*compiledProgram)
		if ran || cp.matches(predeclared) {
			return cp, nil
		}
	}
}

func (c *programCache) lookup(key programCacheKey, predeclared starlark.StringDict) *compiledProgram {
	c.mu.Lock()
	defer c.mu.Unlock()

	wps := c.weakIndex[key]
	if len(wps) == 0 {
		return nil
	}

	var match *compiledProgram
	n := 0
	for _, wp := range wps {
		cp := wp.Value()
		if cp == nil {
			continue
		}
		wps[n] = wp
		n++
		if match == nil && cp.matches(predeclared) {
			match = cp
		}
	}
	if n == 0 {
		delete(c.weakIndex, key)
		return nil
	}
	if n < len(wps) {
		clear(wps[n:])
		c.weakIndex[key] = wps[:n]
	}
	if match != nil {
		c.touchLocked(key, match)
	}
	return match
}

func (c *programCache) store(key programCacheKey, cp *compiledProgram, predeclared starlark.StringDict) *compiledProgram {
	c.mu.Lock()
	defer c.mu.Unlock()

	wps := c.weakIndex[key]
	n := 0
	var existing *compiledProgram
	for _, wp := range wps {
		v := wp.Value()
		if v == nil {
			continue
		}
		wps[n] = wp
		n++
		if existing == nil && v.matches(predeclared) {
			existing = v
		}
	}
	if existing != nil {
		if n < len(wps) {
			clear(wps[n:])
			c.weakIndex[key] = wps[:n]
		}
		c.touchLocked(key, existing)
		return existing
	}

	storedKey := programCacheKey{
		name:     internCacheString(key.name),
		contents: internCacheString(key.contents),
	}
	wp := weak.Make(cp)
	if n < len(wps) {
		clear(wps[n:])
		wps = wps[:n]
	}
	c.weakIndex[storedKey] = append(wps, wp)
	runtime.AddCleanup(cp, cleanupProgramVariant, programCleanupArg{
		cache: weak.Make(c),
		key:   storedKey,
		wp:    wp,
	})
	c.touchLocked(storedKey, cp)
	return cp
}

func (c *programCache) touchLocked(key programCacheKey, cp *compiledProgram) {
	if c.maxBuckets <= 0 {
		return
	}
	if elem, ok := c.lruEntries[key]; ok {
		entry := elem.Value.(*programLRUEntry)
		if !slices.Contains(entry.variants, cp) {
			entry.variants = append(entry.variants, cp)
		}
		c.lru.MoveToFront(elem)
		return
	}

	storedKey := programCacheKey{
		name:     internCacheString(key.name),
		contents: internCacheString(key.contents),
	}
	entry := &programLRUEntry{
		key:      storedKey,
		variants: []*compiledProgram{cp},
	}
	c.lruEntries[storedKey] = c.lru.PushFront(entry)
	for c.lru.Len() > c.maxBuckets {
		oldest := c.lru.Back()
		evicted := oldest.Value.(*programLRUEntry)
		delete(c.lruEntries, evicted.key)
		c.lru.Remove(oldest)
	}
}

func (c *programCache) hasWeakEntry(name, contents string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.weakIndex[programCacheKey{name: name, contents: contents}]
	return ok
}

func cleanupProgramVariant(arg programCleanupArg) {
	c := arg.cache.Value()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	wps := c.weakIndex[arg.key]
	if len(wps) == 0 {
		return
	}
	n := 0
	for _, wp := range wps {
		if wp == arg.wp || wp.Value() == nil {
			continue
		}
		wps[n] = wp
		n++
	}
	if n == 0 {
		delete(c.weakIndex, arg.key)
		return
	}
	clear(wps[n:])
	c.weakIndex[arg.key] = wps[:n]
}

func internCacheString(s string) string {
	interned := sharedTexts.intern(s)
	if len(interned) > sharedTexts.maxBytes {
		return strings.Clone(interned)
	}
	return interned
}

func compileProgram(name, contents string, predeclared starlark.StringDict) (*compiledProgram, error) {
	f, err := fileOptions.Parse(name, contents, 0)
	if err != nil {
		return nil, &scriptParseError{err: err}
	}

	seen := make(map[string]bool)
	var boundTrue, boundFalse []string
	// Recording both true and false results prevents reusing a universe-bound
	// variant when a later session shadows a universal name in predeclared.
	isPredeclared := func(id string) bool {
		if v, ok := seen[id]; ok {
			return v
		}
		v := predeclared.Has(id)
		seen[id] = v
		if v {
			boundTrue = append(boundTrue, id)
		} else {
			boundFalse = append(boundFalse, id)
		}
		return v
	}

	prog, err := starlark.FileProgram(f, isPredeclared)
	if err != nil {
		return nil, err
	}

	return &compiledProgram{
		program:    prog,
		boundTrue:  boundTrue,
		boundFalse: boundFalse,
	}, nil
}

func formatParseError(contents string, err error) error {
	var pErr syntax.Error
	if errors.As(err, &pErr) {
		splitScript := strings.Split(contents, "\n")
		if pErr.Pos.Line >= 1 && int(pErr.Pos.Line) <= len(splitScript) {
			return fmt.Errorf("error parsing script on line %d : %q, %w", pErr.Pos.Line, splitScript[pErr.Pos.Line-1], pErr)
		}
	}
	return fmt.Errorf("error parsing script: %w", err)
}
