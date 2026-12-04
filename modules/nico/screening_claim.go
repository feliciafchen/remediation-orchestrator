// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"errors"
	"fmt"

	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
)

// Workflow-side Go entry points for the screentest claim workflow. The nico
// module stays a raw instance source: each method routes the hall and runs the
// already-registered activity, exactly like its Starlark binding, so claim
// semantics stay with the caller.

// CreateRepairInstance allocates an instance on a machine through the named
// data hall; see CreateRepairInstanceActivity for the idempotent-adoption
// contract.
func (m *Module) CreateRepairInstance(ctx workflow.Context, args CreateRepairInstanceArgs) (*CreateRepairInstanceResult, error) {
	dataHall, err := m.routeDataHall(ctx, args.DataHall)
	if err != nil {
		return nil, err
	}
	args.DataHall = dataHall
	result, err := m.createRepairInstanceActFn(ctx, args).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("create_repair_instance activity failed: %w", err)
	}
	return result, nil
}

// GetInstance fetches one NICo instance through the named data hall.
func (m *Module) GetInstance(ctx workflow.Context, args GetInstanceArgs) (*GetInstanceResult, error) {
	dataHall, err := m.routeDataHall(ctx, args.DataHall)
	if err != nil {
		return nil, err
	}
	args.DataHall = dataHall
	result, err := m.getInstanceActFn(ctx, args).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("get_instance activity failed: %w", err)
	}
	return result, nil
}

// EnsureTenantOperationsVPC ensures the deterministic break-fix VPC for a
// site exists. The returned VPC carries the NICo tenant ID, which is not in
// module config, so callers read it off this result.
func (m *Module) EnsureTenantOperationsVPC(ctx workflow.Context, args EnsureTenantOperationsVPCArgs) (*EnsureTenantOperationsVPCResult, error) {
	dataHall, err := m.routeDataHall(ctx, args.DataHall)
	if err != nil {
		return nil, err
	}
	args.DataHall = dataHall
	result, err := m.ensureTenantOperationsVPCActFn(ctx, args).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("ensure_tenant_operations_vpc activity failed: %w", err)
	}
	return result, nil
}

// ResolveScreeningOperatingSystem returns the hall's current screening
// operating system definition. Old image generations stay registered and
// active beside the current one, so a prefix match cannot pick a winner; the
// current definition is the one whose content-addressed name the current
// manifest and SSH CA key hash to, derived here exactly the way the
// reconciler derives it (same renderers, same name function), then looked up
// in the hall and gated on Ready+active. Config is snapshotted through a
// side effect so a replay keeps the inputs the original run resolved.
func (m *Module) ResolveScreeningOperatingSystem(ctx workflow.Context, dataHall string) (*OperatingSystem, error) {
	var image ScreeningImageConfig
	if err := workflow.SideEffect(ctx, func(workflow.Context) interface{} {
		return m.config.ScreeningImage
	}).Get(&image); err != nil {
		return nil, fmt.Errorf("decode screening image config: %w", err)
	}
	if !image.configured() {
		return nil, errors.New("no screening image is configured ([modules.nico.screening_image])")
	}
	dataHall, err := m.routeDataHall(ctx, dataHall)
	if err != nil {
		return nil, err
	}
	ca, err := m.fetchSSHUserCAPublicKeyActFn(ctx, FetchSSHUserCAPublicKeyArgs{},
		temporalutil.WithActivityStartToCloseTimeout(screeningStepTimeout.StartToClose),
		temporalutil.WithActivityScheduleToCloseTimeout(screeningStepTimeout.ScheduleToClose),
	).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("read screening ca public key: %w", err)
	}
	manifest, err := m.fetchScreeningManifestActFn(ctx, fetchScreeningImageManifestArgs{ManifestURL: image.ManifestURL}).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch screening image manifest: %w", err)
	}
	bootScript, err := renderScreeningBootScript(manifest)
	if err != nil {
		return nil, fmt.Errorf("render screening boot script: %w", err)
	}
	userData, err := renderScreeningUserData(ca.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("render screening user data: %w", err)
	}
	name := screeningOSName(image.osNamePrefix(), manifest.ISOSha256, bootScript, userData)
	definition, err := m.lookupScreeningOS(ctx, dataHall, name)
	if err != nil {
		return nil, err
	}
	if definition == nil {
		return nil, fmt.Errorf("data hall %q has no screening operating system %q; the reconciler has not registered the current image there yet", dataHall, name)
	}
	if err := screeningDefinitionUsable(name, definition); err != nil {
		return nil, err
	}
	return definition, nil
}
