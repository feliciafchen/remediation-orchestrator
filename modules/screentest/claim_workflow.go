// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package screentest

import (
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	temporal_enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/nico"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/workflowexec"
)

// ClaimNodeWorkflowName is the registered Temporal workflow type for one
// machine's claim.
const ClaimNodeWorkflowName = "screentest_claim_node"

// claimWorkflowIDPrefix plus the machine ID is the claim's deterministic
// workflow ID, so re-running the bulk binding reclaims the same executions
// instead of racing duplicates onto one machine.
const claimWorkflowIDPrefix = "screentest-claim-"

// claimInstanceNamePrefix names claim instances apart from break-fix repair
// instances ("maestro-repair-") in NICo.
const claimInstanceNamePrefix = "maestro-screening-"

const (
	claimInstanceReadyPollInterval = 30 * time.Second
	// claimInstanceReadyInactivityTimeout bounds how long the claim waits with
	// no observable instance progress. Provisioning installs an OS image, so
	// the bound is on stalling, not total duration, mirroring the
	// tenant-operations VPC wait in the nico module.
	claimInstanceReadyInactivityTimeout = 30 * time.Minute
)

// ClaimNodeWorkflowArgs claims one NICo machine for screening: a targeted
// instance in the hall's break-fix VPC booting the screening OS, labeled so
// the claimed-node projection picks it up.
type ClaimNodeWorkflowArgs struct {
	DataHall  string `json:"data_hall"`
	MachineID string `json:"machine_id"`
	// Exactly one of SubnetID and VPCPrefixID selects the instance's network
	// inside the break-fix VPC; nothing resolves one automatically, so the
	// caller supplies it.
	SubnetID    string `json:"subnet_id,omitempty"`
	VPCPrefixID string `json:"vpc_prefix_id,omitempty"`
	// RequestID and HoldID name the NICo external-validation hold the claim
	// was opened under. A manual claim leaves both empty. They are set
	// together or not at all.
	RequestID string `json:"request_id,omitempty"`
	HoldID    string `json:"hold_id,omitempty"`
}

func (a ClaimNodeWorkflowArgs) validate() error {
	if a.DataHall == "" {
		return fmt.Errorf("data_hall is required")
	}
	if a.MachineID == "" {
		return fmt.Errorf("machine_id is required")
	}
	if (a.SubnetID == "") == (a.VPCPrefixID == "") {
		return fmt.Errorf("exactly one of subnet_id or vpc_prefix_id is required")
	}
	if (a.RequestID == "") != (a.HoldID == "") {
		return fmt.Errorf("request_id and hold_id must be set together or both left empty")
	}
	return nil
}

// ClaimNodeWorkflowResult reports the claimed instance. Hostname is absent on
// purpose: the pipeline resolves hostnames from the node registry.
type ClaimNodeWorkflowResult struct {
	MachineID  string `json:"machine_id"`
	InstanceID string `json:"instance_id"`
	// ClaimID is the screening claim label read back from the instance.
	ClaimID   string `json:"claim_id"`
	OverlayIP string `json:"overlay_ip,omitempty"`
	Status    string `json:"status"`
	DataHall  string `json:"data_hall"`
}

// ClaimNodeWorkflow provisions one machine for screening. Steps: resolve the
// hall's site, ensure the deterministic break-fix VPC (its TenantID is the
// NICo tenant, which lives in no config), resolve the current screening OS,
// create the labeled targeted instance, and wait for it to reach Ready. On a
// failed wait the instance is left in place for the operator; the release
// contract is not wired yet, so nothing can safely hand the claim back.
func (m *Module) ClaimNodeWorkflow(ctx workflow.Context, args ClaimNodeWorkflowArgs) (*ClaimNodeWorkflowResult, error) {
	if err := args.validate(); err != nil {
		return nil, err
	}
	if m.nicoProvider == nil {
		return nil, fmt.Errorf("claiming nodes requires the nico module, which is not loaded in this deployment")
	}

	siteID, err := m.claimSiteID(ctx, args.DataHall)
	if err != nil {
		return nil, err
	}

	vpcResult, err := m.nicoProvider.EnsureTenantOperationsVPC(ctx, nico.EnsureTenantOperationsVPCArgs{SiteID: siteID, DataHall: args.DataHall})
	if err != nil {
		return nil, err
	}
	if !vpcResult.Success || vpcResult.VPC == nil {
		return nil, fmt.Errorf("ensure break-fix VPC for site %q: %s", siteID, vpcResult.Error)
	}
	if vpcResult.VPC.TenantID == "" {
		return nil, fmt.Errorf("break-fix VPC %q carries no tenant ID; cannot target the create", vpcResult.VPC.ID)
	}

	operatingSystem, err := m.nicoProvider.ResolveScreeningOperatingSystem(ctx, args.DataHall)
	if err != nil {
		return nil, err
	}

	newClaimID, err := mintClaimID(ctx)
	if err != nil {
		return nil, err
	}
	createResult, err := m.nicoProvider.CreateRepairInstance(ctx, nico.CreateRepairInstanceArgs{
		MachineID:         args.MachineID,
		TenantID:          vpcResult.VPC.TenantID,
		VPCID:             vpcResult.VPC.ID,
		Name:              claimInstanceNamePrefix + args.MachineID,
		OperatingSystemID: operatingSystem.ID,
		SubnetID:          args.SubnetID,
		VPCPrefixID:       args.VPCPrefixID,
		Labels:            claimLabels(newClaimID, args),
		DataHall:          args.DataHall,
	})
	if err != nil {
		return nil, err
	}
	if !createResult.Success || createResult.Instance == nil {
		return nil, fmt.Errorf("create screening instance on machine %q: %s", args.MachineID, createResult.Error)
	}

	// The create reuses an instance an earlier run made for this machine, so
	// the claim ID is read from the instance, not taken from this run.
	claimID := createResult.Instance.Labels[ClaimLabelScreeningClaimID]
	if claimID == "" {
		return nil, fmt.Errorf("instance %q on machine %q has no %s label; it was not created by a screening claim",
			createResult.Instance.ID, args.MachineID, ClaimLabelScreeningClaimID)
	}

	instance, err := m.waitForClaimInstanceReady(ctx, args.DataHall, createResult.Instance)
	if err != nil {
		return nil, err
	}

	result := &ClaimNodeWorkflowResult{
		MachineID:  args.MachineID,
		InstanceID: instance.ID,
		ClaimID:    claimID,
		Status:     instance.Status,
		DataHall:   args.DataHall,
	}
	if overlayIP := instanceOverlayIP(instance); overlayIP.IsValid() {
		result.OverlayIP = overlayIP.String()
	}
	return result, nil
}

// claimLabels builds the instance labels for a claim. The hold labels are
// written only when the claim was opened under a NICo hold.
func claimLabels(claimID string, args ClaimNodeWorkflowArgs) map[string]string {
	labels := map[string]string{ClaimLabelScreeningClaimID: claimID}
	if args.RequestID != "" {
		labels[ClaimLabelExternalValidationRequestID] = args.RequestID
		labels[ClaimLabelExternalValidationHoldID] = args.HoldID
	}
	return labels
}

// claimSiteID resolves the hall's configured NICo site through a side effect,
// so a replay keeps the site the original run resolved even if config changed.
func (m *Module) claimSiteID(ctx workflow.Context, dataHall string) (string, error) {
	var siteID string
	err := workflow.SideEffect(ctx, func(workflow.Context) interface{} {
		for _, hall := range m.nicoProvider.DataHallContexts() {
			if hall.Name == dataHall {
				return hall.SiteID
			}
		}
		return ""
	}).Get(&siteID)
	if err != nil {
		return "", fmt.Errorf("decode site for data hall %q: %w", dataHall, err)
	}
	if siteID == "" {
		return "", fmt.Errorf("data hall %q is not configured with a site_id", dataHall)
	}
	return siteID, nil
}

// waitForClaimInstanceReady polls the instance until Ready, failing on the
// terminal Error status or when no observable progress happens for the
// inactivity timeout. Progress is a status change, the same rule the nico
// module's VPC readiness wait uses.
func (m *Module) waitForClaimInstanceReady(ctx workflow.Context, dataHall string, instance *nico.Instance) (*nico.Instance, error) {
	current := instance
	lastProgressAt := workflow.Now(ctx)
	for {
		if current == nil || current.ID == "" {
			return nil, fmt.Errorf("instance lookup returned an empty instance")
		}
		switch current.Status {
		case nico.InstanceStatusReady:
			return current, nil
		case nico.InstanceStatusError:
			return nil, fmt.Errorf("instance %q entered status Error while provisioning; it is left in place for the operator", current.ID)
		}
		if workflow.Now(ctx).Sub(lastProgressAt) >= claimInstanceReadyInactivityTimeout {
			return nil, fmt.Errorf("instance %q made no observable progress for %s (last status %q); it is left in place for the operator",
				current.ID, claimInstanceReadyInactivityTimeout, current.Status)
		}
		if err := workflow.Sleep(ctx, claimInstanceReadyPollInterval); err != nil {
			return nil, fmt.Errorf("wait to poll instance %q: %w", current.ID, err)
		}
		lookup, err := m.nicoProvider.GetInstance(ctx, nico.GetInstanceArgs{InstanceID: current.ID, DataHall: dataHall})
		if err != nil {
			return nil, err
		}
		if !lookup.Success || lookup.Instance == nil {
			return nil, fmt.Errorf("get instance %q: %s", current.ID, lookup.Error)
		}
		if lookup.Instance.Status != current.Status {
			lastProgressAt = workflow.Now(ctx)
		}
		current = lookup.Instance
	}
}

// ClaimNodeOutcome is one machine's row in the bulk claim result.
type ClaimNodeOutcome struct {
	MachineID  string `json:"machine_id"`
	WorkflowID string `json:"workflow_id,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	ClaimID    string `json:"claim_id,omitempty"`
	OverlayIP  string `json:"overlay_ip,omitempty"`
	// Status is "claimed" (Ready, wait=True), "launched" (started, wait=False)
	// or "failed".
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

func (o *ClaimNodeOutcome) Attrs() scriptrt.StarDict {
	return scriptrt.StarDict{
		"machine_id":  scriptrt.MakeStarValue("NICo machine ID", o.MachineID),
		"workflow_id": scriptrt.MakeStarValue("Claim workflow ID (deterministic per machine)", o.WorkflowID),
		"run_id":      scriptrt.MakeStarValue("Claim workflow run ID", o.RunID),
		"instance_id": scriptrt.MakeStarValue("Claimed NICo instance ID (set once Ready)", o.InstanceID),
		"claim_id":    scriptrt.MakeStarValue("Screening claim ID on the instance (set once Ready)", o.ClaimID),
		"overlay_ip":  scriptrt.MakeStarValue("Overlay IP the machine is reachable on while claimed", o.OverlayIP),
		"status":      scriptrt.MakeStarValue("claimed, launched, or failed", o.Status),
		"error":       scriptrt.MakeStarValue("Failure reason when status is failed", o.Error),
	}
}

// ClaimNodesResult is the bulk claim outcome: fail-forward, one row per
// machine, successes stand while failures carry their reason.
type ClaimNodesResult struct {
	Nodes     []*ClaimNodeOutcome `json:"nodes"`
	Succeeded int                 `json:"succeeded"`
	Failed    int                 `json:"failed"`
}

func (r *ClaimNodesResult) Attrs() scriptrt.StarDict {
	nodes := make([]interface{}, len(r.Nodes))
	for i := range r.Nodes {
		nodes[i] = r.Nodes[i]
	}
	return scriptrt.StarDict{
		"nodes":     scriptrt.MakeStarValue("Per-machine claim outcomes, in input order", nodes),
		"succeeded": scriptrt.MakeStarValue("Machines claimed (or launched when wait=False)", r.Succeeded),
		"failed":    scriptrt.MakeStarValue("Machines whose claim failed", r.Failed),
	}
}

// claimChildFuture pairs a dispatched claim child with the machine it claims
// so the FIFO drain can bucket the result.
type claimChildFuture struct {
	outcome *ClaimNodeOutcome
	future  workflow.ChildWorkflowFuture
}

// claimNodes launches one ClaimNodeWorkflow child per machine ID with bounded
// FIFO concurrency, deterministic per-machine workflow IDs, and fail-forward
// per-machine outcomes.
func (m *Module) claimNodes(ctx workflow.Context, machineIDs []string, dataHall, subnetID, vpcPrefixID string, wait bool) (*ClaimNodesResult, error) {
	if m.nicoProvider == nil {
		return nil, fmt.Errorf("claim_nodes requires the nico module, which is not loaded in this deployment")
	}
	if len(machineIDs) == 0 {
		return nil, fmt.Errorf("machine_ids must not be empty")
	}
	if len(slices.Compact(slices.Sorted(slices.Values(machineIDs)))) != len(machineIDs) {
		return nil, fmt.Errorf("machine_ids must not contain duplicates")
	}
	if (subnetID == "") == (vpcPrefixID == "") {
		return nil, fmt.Errorf("exactly one of subnet_id or vpc_prefix_id is required")
	}

	// Children outlive the launching REPL cell when not awaited: the script
	// runner cancels its execution context during normal cleanup, which would
	// reach a child before PARENT_CLOSE_POLICY_ABANDON matters.
	childParentCtx := ctx
	if !wait {
		childParentCtx, _ = workflow.NewDisconnectedContext(ctx)
	}

	result := &ClaimNodesResult{Nodes: make([]*ClaimNodeOutcome, 0, len(machineIDs))}
	maxParallel := resolveFanOutConcurrency(0, len(machineIDs))
	inFlight := make([]claimChildFuture, 0, maxParallel)

	drainOne := func() {
		cf := inFlight[0]
		inFlight = inFlight[1:]
		var childResult ClaimNodeWorkflowResult
		if err := cf.future.Get(ctx, &childResult); err != nil {
			cf.outcome.Status = "failed"
			cf.outcome.Error = err.Error()
			return
		}
		cf.outcome.Status = "claimed"
		cf.outcome.InstanceID = childResult.InstanceID
		cf.outcome.ClaimID = childResult.ClaimID
		cf.outcome.OverlayIP = childResult.OverlayIP
	}

	for _, machineID := range machineIDs {
		outcome := &ClaimNodeOutcome{MachineID: machineID, Status: "launched"}
		result.Nodes = append(result.Nodes, outcome)

		future, err := m.tenantWorkflowExecutor.ExecuteChild(childParentCtx, workflowexec.TenantChildRequest{
			ID: workflowexec.LogicalID(claimWorkflowIDPrefix + machineID),
			Options: workflow.ChildWorkflowOptions{
				TaskQueue:         m.Worker.TaskQueue(),
				ParentClosePolicy: temporal_enums.PARENT_CLOSE_POLICY_ABANDON,
			},
		}, ClaimNodeWorkflowName, ClaimNodeWorkflowArgs{
			DataHall:    dataHall,
			MachineID:   machineID,
			SubnetID:    subnetID,
			VPCPrefixID: vpcPrefixID,
		})
		if err != nil {
			outcome.Status = "failed"
			outcome.Error = err.Error()
			continue
		}
		var execution workflow.Execution
		if err := future.GetChildWorkflowExecution().Get(childParentCtx, &execution); err != nil {
			outcome.Status = "failed"
			outcome.Error = err.Error()
			continue
		}
		outcome.WorkflowID = execution.ID
		outcome.RunID = execution.RunID
		if !wait {
			continue
		}
		inFlight = append(inFlight, claimChildFuture{outcome: outcome, future: future})
		if len(inFlight) >= maxParallel {
			drainOne()
		}
	}
	for len(inFlight) > 0 {
		drainOne()
	}

	for _, outcome := range result.Nodes {
		if outcome.Status == "failed" {
			result.Failed++
		} else {
			result.Succeeded++
		}
	}
	return result, nil
}

// mintClaimID makes a new claim ID through a side effect so a replay keeps
// the recorded value.
func mintClaimID(ctx workflow.Context) (string, error) {
	var claimID string
	encoded := workflow.SideEffect(ctx, func(workflow.Context) interface{} {
		return uuid.NewString()
	})
	if err := encoded.Get(&claimID); err != nil {
		return "", fmt.Errorf("decode claim id: %w", err)
	}
	return claimID, nil
}

// addClaimBindings adds the screentest.claim_nodes binding.
func (m *Module) addClaimBindings(dict scriptrt.StarDict) {
	dict["claim_nodes"] = scriptrt.MakeStarFn(
		"Claim NICo machines for screening: one screentest_claim_node workflow per machine ID, "+
			"each creating a targeted instance in the hall's break-fix VPC booting the current "+
			"screening OS, labeled so screentest.list_claimed_nodes picks the node up once its "+
			"registry row exists. Workflow IDs are deterministic (screentest-claim-<machine_id>), "+
			"so re-running the call never claims a machine twice. Fail-forward: per-machine "+
			"failures come back in the result while successes stand, with no rollback. "+
			"Example: r = screentest.claim_nodes([\"fm100...\"], \"redstone-dev1-dh2\", vpc_prefix_id=\"...\")",
		[]scriptrt.Param{
			{Name: "machine_ids", Doc: "NICo machine IDs to claim; a machine may appear only once."},
			{Name: "data_hall", Doc: "Data hall whose break-fix VPC the machines are claimed into."},
			{Name: "subnet_id", Doc: "Subnet inside the break-fix VPC; mutually exclusive with vpc_prefix_id.", Optional: true, Default: ""},
			{Name: "vpc_prefix_id", Doc: "VPC prefix inside the break-fix VPC; mutually exclusive with subnet_id.", Optional: true, Default: ""},
			{Name: "wait", Doc: "Wait for every instance to reach Ready. False returns after launch with workflow IDs; the claims keep running detached.", Optional: true, Default: true},
		},
		[]scriptrt.Return{{Name: "result", Doc: "ClaimNodesResult with per-machine outcomes and counts."}},
		m.claimNodes,
	)
}
