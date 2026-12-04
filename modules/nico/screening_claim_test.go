// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"strings"
	"testing"

	"go.temporal.io/sdk/testsuite"
)

// resolverModule builds a module with just the pieces
// ResolveScreeningOperatingSystem touches: the screening image config, one
// routable hall, and the three activity stubs the resolver dispatches.
func resolverModule(t *testing.T) *Module {
	t.Helper()
	cfg := &ModuleConfig{
		Org:          "test",
		SSATokenURL:  "https://token.example.com/token",
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		ScreeningImage: ScreeningImageConfig{
			ManifestURL: testScreeningManifestURL,
		},
		DataHalls: []DataHallConfig{{
			Cluster:     "dh1",
			RESTBaseURL: "https://nico.example.com",
			SiteID:      "site-1",
		}},
	}
	acts, err := newActivities(cfg)
	if err != nil {
		t.Fatalf("newActivities returned error: %v", err)
	}
	m := reconcilerModule()
	m.config = cfg
	m.activities = acts
	return m
}

func runResolver(t *testing.T, fake *fakeScreeningNICo, dataHall string) (*OperatingSystem, error) {
	t.Helper()
	env := newReconcilerEnv(fake)
	env.ExecuteWorkflow(resolverModule(t).ResolveScreeningOperatingSystem, dataHall)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		return nil, err
	}
	var definition OperatingSystem
	if err := env.GetWorkflowResult(&definition); err != nil {
		t.Fatalf("decode workflow result: %v", err)
	}
	return &definition, nil
}

func TestResolveScreeningOperatingSystemReturnsTheCurrentDefinition(t *testing.T) {
	fake := newFakeScreeningNICo()
	fake.lookups["dh1"] = []lookupAnswer{osReady()}
	definition, err := runResolver(t, fake, "dh1")
	if err != nil {
		t.Fatalf("resolver returned error: %v", err)
	}
	if definition.ID != "os-1" || definition.Name != testScreeningOSName {
		t.Fatalf("resolver returned %q (%s), want os-1 named %q", definition.ID, definition.Name, testScreeningOSName)
	}
}

// An older image generation stays active under its own name; only the name
// the current manifest and CA key derive is the current definition.
func TestResolveScreeningOperatingSystemIgnoresOtherGenerations(t *testing.T) {
	stale := &OperatingSystem{
		ID:       "os-stale",
		Name:     "maestro-screening-deadbeef-deadbeef",
		Type:     OperatingSystemTypeIPXE,
		IsActive: true,
		Status:   OperatingSystemStatusReady,
	}
	fake := newFakeScreeningNICo()
	fake.lookups["dh1"] = []lookupAnswer{{stale, osRow(OperatingSystemStatusReady)}}
	definition, err := runResolver(t, fake, "dh1")
	if err != nil {
		t.Fatalf("resolver returned error: %v", err)
	}
	if definition.ID != "os-1" {
		t.Fatalf("resolver returned %q, want the current generation os-1", definition.ID)
	}
}

func TestResolveScreeningOperatingSystemErrors(t *testing.T) {
	tests := []struct {
		name    string
		answers []lookupAnswer
		want    string
	}{
		{name: "not registered", answers: []lookupAnswer{osMissing()}, want: "has no screening operating system"},
		{name: "not ready", answers: []lookupAnswer{osPending()}, want: "nothing safe to recreate"},
		{name: "errored", answers: []lookupAnswer{osErrored()}, want: "nothing safe to recreate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeScreeningNICo()
			fake.lookups["dh1"] = tt.answers
			if _, err := runResolver(t, fake, "dh1"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("resolver error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestResolveScreeningOperatingSystemRejectsUnknownHall(t *testing.T) {
	fake := newFakeScreeningNICo()
	if _, err := runResolver(t, fake, "no-such-hall"); err == nil {
		t.Fatal("resolver accepted an unconfigured data hall")
	}
}

func TestResolveScreeningOperatingSystemRequiresAConfiguredImage(t *testing.T) {
	m := resolverModule(t)
	m.config.ScreeningImage = ScreeningImageConfig{}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(m.ResolveScreeningOperatingSystem, "dh1")
	if err := env.GetWorkflowError(); err == nil || !strings.Contains(err.Error(), "no screening image is configured") {
		t.Fatalf("resolver error = %v, want the unconfigured-image refusal", err)
	}
}

func TestRepairInstanceNameDefaultsAndOverrides(t *testing.T) {
	if name := repairInstanceName(CreateRepairInstanceArgs{MachineID: "fm1"}); name != "maestro-repair-fm1" {
		t.Fatalf("default name = %q, want maestro-repair-fm1", name)
	}
	if name := repairInstanceName(CreateRepairInstanceArgs{MachineID: "fm1", Name: "maestro-screening-fm1"}); name != "maestro-screening-fm1" {
		t.Fatalf("override name = %q, want maestro-screening-fm1", name)
	}
}
