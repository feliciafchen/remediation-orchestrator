// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package screentest

import (
	"strings"
	"sync"
	"testing"

	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/nico"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/workflowexec"
)

// claimFakeNico scripts the four NICo calls the claim workflow makes. The
// instance progresses through the scripted statuses on successive GetInstance
// calls, the last repeating.
type claimFakeNico struct {
	mu          sync.Mutex
	statuses    []string
	getCalls    int
	gotCreate   *nico.CreateRepairInstanceArgs
	vpcErr      string
	tenantID    string
	osErr       error
	createErr   string
	instanceID  string
	overlayAddr string
	// existingLabels stands for an instance an earlier run made
	existingLabels map[string]string
}

func newClaimFakeNico() *claimFakeNico {
	return &claimFakeNico{
		statuses:    []string{nico.InstanceStatusProvisioning, nico.InstanceStatusReady},
		tenantID:    "tenant-1",
		instanceID:  "inst-1",
		overlayAddr: "10.0.0.5",
	}
}

func (f *claimFakeNico) provider() *mockNicoProvider {
	return &mockNicoProvider{
		halls: []*nico.DataHallContext{{Name: "dh1", SiteID: "72771e6a-6f5e-4de4-a5b9-1266c4197811"}},
		claim: mockNicoClaimCalls{
			ensureVPC: func(args nico.EnsureTenantOperationsVPCArgs) (*nico.EnsureTenantOperationsVPCResult, error) {
				if f.vpcErr != "" {
					return &nico.EnsureTenantOperationsVPCResult{Error: f.vpcErr}, nil
				}
				return &nico.EnsureTenantOperationsVPCResult{
					Success: true,
					Cluster: args.DataHall,
					VPC:     &nico.VPC{ID: "vpc-1", SiteID: args.SiteID, TenantID: f.tenantID, Status: "Ready"},
				}, nil
			},
			resolveOS: func(string) (*nico.OperatingSystem, error) {
				if f.osErr != nil {
					return nil, f.osErr
				}
				return &nico.OperatingSystem{ID: "os-1", Name: "maestro-screening-aaaaaaaa-bbbbbbbb"}, nil
			},
			create: func(args nico.CreateRepairInstanceArgs) (*nico.CreateRepairInstanceResult, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.gotCreate = &args
				if f.createErr != "" {
					return &nico.CreateRepairInstanceResult{Error: f.createErr, Cluster: args.DataHall}, nil
				}
				return &nico.CreateRepairInstanceResult{
					Success:  true,
					Cluster:  args.DataHall,
					Instance: f.instance(f.statuses[0]),
				}, nil
			},
			get: func(args nico.GetInstanceArgs) (*nico.GetInstanceResult, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.getCalls++
				status := f.statuses[min(f.getCalls, len(f.statuses)-1)]
				return &nico.GetInstanceResult{Success: true, Instance: f.instance(status)}, nil
			},
		},
	}
}

// instance answers with the labels the create sent, as NICo does, unless the
// test set existingLabels to stand for an instance an earlier run made.
func (f *claimFakeNico) instance(status string) *nico.Instance {
	labels := f.existingLabels
	if labels == nil && f.gotCreate != nil {
		labels = f.gotCreate.Labels
	}
	return &nico.Instance{
		ID:         f.instanceID,
		Status:     status,
		Labels:     labels,
		VPCID:      "vpc-1",
		Interfaces: []nico.InstanceInterface{{VPCID: "vpc-1", IPAddresses: []string{f.overlayAddr}}},
	}
}

func claimArgs() ClaimNodeWorkflowArgs {
	return ClaimNodeWorkflowArgs{
		DataHall:    "dh1",
		MachineID:   "fm1",
		VPCPrefixID: "prefix-1",
	}
}

func runClaimWorkflow(t *testing.T, fake *claimFakeNico, args ClaimNodeWorkflowArgs) (*ClaimNodeWorkflowResult, error) {
	t.Helper()
	m := &Module{nicoProvider: fake.provider()}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(m.ClaimNodeWorkflow, args)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		return nil, err
	}
	var result ClaimNodeWorkflowResult
	if err := env.GetWorkflowResult(&result); err != nil {
		t.Fatalf("decode workflow result: %v", err)
	}
	return &result, nil
}

func TestClaimNodeWorkflowClaimsAMachine(t *testing.T) {
	fake := newClaimFakeNico()
	result, err := runClaimWorkflow(t, fake, claimArgs())
	if err != nil {
		t.Fatalf("claim workflow returned error: %v", err)
	}
	if result.InstanceID != "inst-1" || result.Status != nico.InstanceStatusReady || result.OverlayIP != "10.0.0.5" {
		t.Fatalf("claim result = %+v, want inst-1 Ready at 10.0.0.5", result)
	}

	create := fake.gotCreate
	if create == nil {
		t.Fatal("the workflow never created an instance")
	}
	if create.Name != "maestro-screening-fm1" {
		t.Fatalf("instance name = %q, want maestro-screening-fm1", create.Name)
	}
	if create.TenantID != "tenant-1" || create.VPCID != "vpc-1" || create.OperatingSystemID != "os-1" || create.VPCPrefixID != "prefix-1" {
		t.Fatalf("create args = %+v, want the resolved tenant, VPC, OS and prefix", create)
	}
	claimID := create.Labels[ClaimLabelScreeningClaimID]
	if claimID == "" || len(create.Labels) != 1 {
		t.Fatalf("claim labels = %v, want only a screening claim ID for a manual claim", create.Labels)
	}
	if result.ClaimID != claimID {
		t.Fatalf("result claim ID = %q, want the label on the instance %q", result.ClaimID, claimID)
	}
}

func TestClaimNodeWorkflowStampsHoldLabelsWhenGiven(t *testing.T) {
	fake := newClaimFakeNico()
	args := claimArgs()
	args.RequestID, args.HoldID = "req-1", "hold-1"
	if _, err := runClaimWorkflow(t, fake, args); err != nil {
		t.Fatalf("claim workflow returned error: %v", err)
	}
	labels := fake.gotCreate.Labels
	if labels[ClaimLabelScreeningClaimID] == "" || labels[ClaimLabelExternalValidationRequestID] != "req-1" || labels[ClaimLabelExternalValidationHoldID] != "hold-1" {
		t.Fatalf("claim labels = %v, want a claim ID plus both hold labels", labels)
	}
}

func TestClaimNodeWorkflowReportsTheClaimIDOfAReusedInstance(t *testing.T) {
	fake := newClaimFakeNico()
	fake.existingLabels = map[string]string{ClaimLabelScreeningClaimID: "claim-earlier"}
	result, err := runClaimWorkflow(t, fake, claimArgs())
	if err != nil {
		t.Fatalf("claim workflow returned error: %v", err)
	}
	if result.ClaimID != "claim-earlier" {
		t.Fatalf("result claim ID = %q, want the earlier run's claim-earlier", result.ClaimID)
	}
}

func TestClaimNodeWorkflowRefusesAnInstanceWithNoClaimID(t *testing.T) {
	fake := newClaimFakeNico()
	fake.existingLabels = map[string]string{"purpose": "repair"}
	_, err := runClaimWorkflow(t, fake, claimArgs())
	if err == nil || !strings.Contains(err.Error(), "has no screening_claim_id label") {
		t.Fatalf("claim workflow error = %v, want a refusal naming the missing label", err)
	}
}

func TestClaimNodeWorkflowValidatesArgs(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ClaimNodeWorkflowArgs)
		want   string
	}{
		{name: "no machine", mutate: func(a *ClaimNodeWorkflowArgs) { a.MachineID = "" }, want: "machine_id is required"},
		{name: "no hall", mutate: func(a *ClaimNodeWorkflowArgs) { a.DataHall = "" }, want: "data_hall is required"},
		{name: "no interface", mutate: func(a *ClaimNodeWorkflowArgs) { a.VPCPrefixID = "" }, want: "exactly one of subnet_id or vpc_prefix_id"},
		{name: "both interfaces", mutate: func(a *ClaimNodeWorkflowArgs) { a.SubnetID = "subnet-1" }, want: "exactly one of subnet_id or vpc_prefix_id"},
		{name: "request without hold", mutate: func(a *ClaimNodeWorkflowArgs) { a.RequestID = "req-1" }, want: "must be set together"},
		{name: "hold without request", mutate: func(a *ClaimNodeWorkflowArgs) { a.HoldID = "hold-1" }, want: "must be set together"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := claimArgs()
			tt.mutate(&args)
			if _, err := runClaimWorkflow(t, newClaimFakeNico(), args); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("claim error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestClaimNodeWorkflowRejectsAnUnknownHall(t *testing.T) {
	args := claimArgs()
	args.DataHall = "no-such-hall"
	if _, err := runClaimWorkflow(t, newClaimFakeNico(), args); err == nil || !strings.Contains(err.Error(), "not configured with a site_id") {
		t.Fatalf("claim error = %v, want the unconfigured-hall refusal", err)
	}
}

func TestClaimNodeWorkflowFailsOnInstanceError(t *testing.T) {
	fake := newClaimFakeNico()
	fake.statuses = []string{nico.InstanceStatusProvisioning, nico.InstanceStatusError}
	if _, err := runClaimWorkflow(t, fake, claimArgs()); err == nil || !strings.Contains(err.Error(), "entered status Error") {
		t.Fatalf("claim error = %v, want the terminal Error report", err)
	}
}

func TestClaimNodeWorkflowFailsWhenProvisioningStalls(t *testing.T) {
	fake := newClaimFakeNico()
	fake.statuses = []string{nico.InstanceStatusProvisioning}
	if _, err := runClaimWorkflow(t, fake, claimArgs()); err == nil || !strings.Contains(err.Error(), "no observable progress") {
		t.Fatalf("claim error = %v, want the inactivity report", err)
	}
}

func TestClaimNodeWorkflowReportsAFailedVPCEnsure(t *testing.T) {
	fake := newClaimFakeNico()
	fake.vpcErr = "boom"
	if _, err := runClaimWorkflow(t, fake, claimArgs()); err == nil || !strings.Contains(err.Error(), "ensure break-fix VPC") {
		t.Fatalf("claim error = %v, want the VPC ensure failure", err)
	}
}

func TestClaimNodeWorkflowRequiresATenantOnTheVPC(t *testing.T) {
	fake := newClaimFakeNico()
	fake.tenantID = ""
	if _, err := runClaimWorkflow(t, fake, claimArgs()); err == nil || !strings.Contains(err.Error(), "carries no tenant ID") {
		t.Fatalf("claim error = %v, want the missing-tenant refusal", err)
	}
}

// claimModule builds a module able to dispatch claim children: the claim
// workflow registered by name, a single-tenant executor, and the fake NICo.
func claimModule(fake *claimFakeNico) *Module {
	return &Module{
		nicoProvider:           fake.provider(),
		tenantWorkflowExecutor: workflowexec.NewTenantExecutor(workflowexec.ModeSingle),
		Worker:                 worker.NewMockWorker(),
	}
}

func runClaimNodes(t *testing.T, m *Module, machineIDs []string, subnetID, vpcPrefixID string, wait bool) (*ClaimNodesResult, error) {
	t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(m.ClaimNodeWorkflow, workflow.RegisterOptions{Name: ClaimNodeWorkflowName})
	env.ExecuteWorkflow(m.claimNodes, machineIDs, "dh1", subnetID, vpcPrefixID, wait)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		return nil, err
	}
	var result ClaimNodesResult
	if err := env.GetWorkflowResult(&result); err != nil {
		t.Fatalf("decode workflow result: %v", err)
	}
	return &result, nil
}

func TestClaimNodesClaimsEveryMachine(t *testing.T) {
	fake := newClaimFakeNico()
	result, err := runClaimNodes(t, claimModule(fake), []string{"fm1", "fm2"}, "", "prefix-1", true)
	if err != nil {
		t.Fatalf("claim_nodes returned error: %v", err)
	}
	if result.Succeeded != 2 || result.Failed != 0 || len(result.Nodes) != 2 {
		t.Fatalf("claim_nodes result = %+v, want two claimed machines", result)
	}
	for i, machineID := range []string{"fm1", "fm2"} {
		outcome := result.Nodes[i]
		if outcome.MachineID != machineID || outcome.Status != "claimed" || outcome.InstanceID != "inst-1" {
			t.Fatalf("outcome[%d] = %+v, want %s claimed on inst-1", i, outcome, machineID)
		}
		if outcome.WorkflowID != claimWorkflowIDPrefix+machineID {
			t.Fatalf("outcome[%d].workflow_id = %q, want the deterministic %q", i, outcome.WorkflowID, claimWorkflowIDPrefix+machineID)
		}
	}
}

func TestClaimNodesFailsForwardPerMachine(t *testing.T) {
	fake := newClaimFakeNico()
	fake.createErr = "machine is not Ready"
	result, err := runClaimNodes(t, claimModule(fake), []string{"fm1"}, "", "prefix-1", true)
	if err != nil {
		t.Fatalf("claim_nodes returned error: %v", err)
	}
	if result.Failed != 1 || result.Succeeded != 0 {
		t.Fatalf("claim_nodes result = %+v, want the one machine failed", result)
	}
	if outcome := result.Nodes[0]; outcome.Status != "failed" || !strings.Contains(outcome.Error, "machine is not Ready") {
		t.Fatalf("outcome = %+v, want failed with the create error", outcome)
	}
}

func TestClaimNodesLaunchesDetachedWithoutWaiting(t *testing.T) {
	fake := newClaimFakeNico()
	result, err := runClaimNodes(t, claimModule(fake), []string{"fm1"}, "", "prefix-1", false)
	if err != nil {
		t.Fatalf("claim_nodes returned error: %v", err)
	}
	outcome := result.Nodes[0]
	if outcome.Status != "launched" || outcome.WorkflowID == "" || outcome.InstanceID != "" {
		t.Fatalf("outcome = %+v, want launched with a workflow ID and no instance yet", outcome)
	}
}

func TestClaimNodesValidatesInput(t *testing.T) {
	fake := newClaimFakeNico()
	tests := []struct {
		name        string
		machineIDs  []string
		subnetID    string
		vpcPrefixID string
		want        string
	}{
		{name: "empty list", machineIDs: nil, vpcPrefixID: "prefix-1", want: "must not be empty"},
		{name: "duplicates", machineIDs: []string{"fm1", "fm1"}, vpcPrefixID: "prefix-1", want: "must not contain duplicates"},
		{name: "no interface", machineIDs: []string{"fm1"}, want: "exactly one of subnet_id or vpc_prefix_id"},
		{name: "both interfaces", machineIDs: []string{"fm1"}, subnetID: "subnet-1", vpcPrefixID: "prefix-1", want: "exactly one of subnet_id or vpc_prefix_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runClaimNodes(t, claimModule(fake), tt.machineIDs, tt.subnetID, tt.vpcPrefixID, true)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("claim_nodes error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestClaimNodesRequiresTheNicoModule(t *testing.T) {
	m := &Module{tenantWorkflowExecutor: workflowexec.NewTenantExecutor(workflowexec.ModeSingle), Worker: worker.NewMockWorker()}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(m.claimNodes, []string{"fm1"}, "dh1", "", "prefix-1", true)
	if err := env.GetWorkflowError(); err == nil || !strings.Contains(err.Error(), "requires the nico module") {
		t.Fatalf("claim_nodes error = %v, want the missing-nico refusal", err)
	}
}

// Keep the fake honest: a scripted status sequence must never index past its
// end, whatever the poll count.
func TestClaimFakeStatusSequenceRepeatsItsLastEntry(t *testing.T) {
	fake := newClaimFakeNico()
	provider := fake.provider()
	for i := 0; i < 5; i++ {
		result, err := provider.claim.get(nico.GetInstanceArgs{InstanceID: "inst-1"})
		if err != nil {
			t.Fatalf("get returned error: %v", err)
		}
		if i >= 1 && result.Instance.Status != nico.InstanceStatusReady {
			t.Fatalf("poll %d status = %q, want the last scripted status to repeat", i, result.Instance.Status)
		}
	}
}
