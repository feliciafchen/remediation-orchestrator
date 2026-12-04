// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

const invalidRepairArgumentErrorType = "InvalidArgument"

// RepairInstanceCreateRequest is the NICo REST payload for allocating a repair instance.
type RepairInstanceCreateRequest struct {
	Name                  string                    `json:"name"`
	TenantID              string                    `json:"tenantId"`
	VPCID                 string                    `json:"vpcId"`
	MachineID             string                    `json:"machineId"`
	OperatingSystemID     string                    `json:"operatingSystemId,omitempty"`
	IPXEScript            string                    `json:"ipxeScript,omitempty"`
	Interfaces            []RepairInstanceInterface `json:"interfaces"`
	Labels                map[string]string         `json:"labels,omitempty"`
	AllowUnhealthyMachine bool                      `json:"allowUnhealthyMachine"`
}

// RepairInstanceInterface selects the network attached to the repair instance.
type RepairInstanceInterface struct {
	SubnetID    string `json:"subnetId,omitempty"`
	VPCPrefixID string `json:"vpcPrefixId,omitempty"`
}

// MachineLabelsUpdateRequest is the NICo REST payload for replacing machine labels.
type MachineLabelsUpdateRequest struct {
	Labels map[string]string `json:"labels,omitempty"`
}

// RepairInstanceDeleteRequest identifies the deleted instance as repair-tenant owned.
type RepairInstanceDeleteRequest struct {
	IsRepairTenant bool `json:"isRepairTenant"`
}

type CreateRepairInstanceArgs struct {
	MachineID string `json:"machine_id"`
	TenantID  string `json:"tenant_id"`
	VPCID     string `json:"vpc_id"`
	// Name overrides the instance name. Empty keeps the repair default of
	// "maestro-repair-<machine_id>"; the screening claim workflow passes its
	// own prefix so claims and repairs stay tellable apart in NICo.
	Name              string            `json:"name,omitempty"`
	OperatingSystemID string            `json:"operating_system_id,omitempty"`
	IPXEScript        string            `json:"ipxe_script,omitempty"`
	SubnetID          string            `json:"subnet_id,omitempty"`
	VPCPrefixID       string            `json:"vpc_prefix_id,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	DataHall          string            `json:"data_hall,omitempty"`
}

type CreateRepairInstanceResult struct {
	Success  bool      `json:"success"`
	Error    string    `json:"error,omitempty"`
	Cluster  string    `json:"cluster,omitempty"`
	Instance *Instance `json:"instance,omitempty"`
}

func (r *CreateRepairInstanceResult) Attrs() scriptrt.StarDict {
	return scriptrt.StarDict{
		"success":  scriptrt.MakeStarValue("Whether the call succeeded", r.Success),
		"error":    scriptrt.MakeStarValue("Error message if failed", r.Error),
		"cluster":  scriptrt.MakeStarValue("Source data hall label", r.Cluster),
		"instance": scriptrt.MakeStarValue("Created NICo repair instance", r.Instance),
	}
}

type SetRepairOutcomeLabelsArgs struct {
	MachineID string            `json:"machine_id"`
	Labels    map[string]string `json:"labels"`
	DataHall  string            `json:"data_hall,omitempty"`
}

type UpdateMachineResult struct {
	Success bool     `json:"success"`
	Error   string   `json:"error,omitempty"`
	Cluster string   `json:"cluster,omitempty"`
	Machine *Machine `json:"machine,omitempty"`
}

func (r *UpdateMachineResult) Attrs() scriptrt.StarDict {
	return scriptrt.StarDict{
		"success": scriptrt.MakeStarValue("Whether the call succeeded", r.Success),
		"error":   scriptrt.MakeStarValue("Error message if failed", r.Error),
		"cluster": scriptrt.MakeStarValue("Source data hall label", r.Cluster),
		"machine": scriptrt.MakeStarValue("Updated NICo machine", r.Machine),
	}
}

type ReleaseRepairInstanceArgs struct {
	InstanceID string `json:"instance_id"`
	DataHall   string `json:"data_hall,omitempty"`
}

type ReleaseRepairInstanceResult struct {
	Success    bool   `json:"success"`
	Error      string `json:"error,omitempty"`
	Cluster    string `json:"cluster,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
}

func (r *ReleaseRepairInstanceResult) Attrs() scriptrt.StarDict {
	return scriptrt.StarDict{
		"success":     scriptrt.MakeStarValue("Whether the call succeeded", r.Success),
		"error":       scriptrt.MakeStarValue("Error message if failed", r.Error),
		"cluster":     scriptrt.MakeStarValue("Source data hall label", r.Cluster),
		"instance_id": scriptrt.MakeStarValue("Released NICo repair instance ID", r.InstanceID),
	}
}

func (m *Module) registerRepairActivities(w worker.Worker) {
	const moduleName = "nico"
	m.createRepairInstanceActFn = temporalutil.RegisterActivity(w, moduleName, "create_repair_instance", m.activities.CreateRepairInstanceActivity, temporalutil.DefaultSlowTimeout,
		temporalutil.WithActivityScheduleToCloseTimeout(15*time.Minute))
	m.setRepairOutcomeLabelsActFn = temporalutil.RegisterActivity(w, moduleName, "set_repair_outcome_labels", m.activities.SetRepairOutcomeLabelsActivity, temporalutil.DefaultFastTimeout)
	m.releaseRepairInstanceActFn = temporalutil.RegisterActivity(w, moduleName, "release_repair_instance", m.activities.ReleaseRepairInstanceActivity, temporalutil.DefaultFastTimeout)
}

func (a *activities) CreateRepairInstanceActivity(ctx context.Context, args CreateRepairInstanceArgs) (*CreateRepairInstanceResult, error) {
	if err := validateCreateRepairInstanceArgs(args); err != nil {
		return nil, invalidRepairArgumentError(err)
	}
	entry, machine, err := a.routeMachine(ctx, args.DataHall, args.MachineID)
	if err != nil {
		return repairInstanceCreateError(err)
	}
	request := RepairInstanceCreateRequest{
		Name:                  repairInstanceName(args),
		TenantID:              args.TenantID,
		VPCID:                 args.VPCID,
		MachineID:             args.MachineID,
		OperatingSystemID:     args.OperatingSystemID,
		IPXEScript:            args.IPXEScript,
		Interfaces:            []RepairInstanceInterface{{SubnetID: args.SubnetID, VPCPrefixID: args.VPCPrefixID}},
		Labels:                args.Labels,
		AllowUnhealthyMachine: true,
	}
	if instance := matchingRepairInstance(machine, request); instance != nil {
		return repairInstanceCreateSuccess(entry, instance), nil
	}

	instance, err := entry.client.CreateRepairInstance(ctx, request)
	if err != nil {
		machine, reconcileErr := entry.client.GetMachine(ctx, args.MachineID)
		if reconcileErr == nil {
			if existing := matchingRepairInstance(machine, request); existing != nil {
				return repairInstanceCreateSuccess(entry, existing), nil
			}
		} else if !errors.As(reconcileErr, new(*notFoundError)) {
			return &CreateRepairInstanceResult{Error: err.Error(), Cluster: entry.cluster}, errors.Join(err, fmt.Errorf("reconcile repair instance create: %w", reconcileErr))
		}
		return &CreateRepairInstanceResult{Error: err.Error(), Cluster: entry.cluster}, err
	}
	activity.GetLogger(ctx).Info("nico.create_repair_instance: ok", "cluster", entry.cluster, "machine_id", args.MachineID, "instance_id", instance.ID)
	return repairInstanceCreateSuccess(entry, instance), nil
}

// repairInstanceName applies the repair default; adoption matching keys on
// the name, so both create and reconcile must derive it the same way.
func repairInstanceName(args CreateRepairInstanceArgs) string {
	if args.Name != "" {
		return args.Name
	}
	return "maestro-repair-" + args.MachineID
}

func matchingRepairInstance(machine *Machine, request RepairInstanceCreateRequest) *Instance {
	if machine == nil || machine.Instance == nil {
		return nil
	}
	instance := machine.Instance
	if instance.ID == "" || instance.Name != request.Name || instance.MachineID != request.MachineID ||
		instance.TenantID != request.TenantID || instance.VPCID != request.VPCID ||
		instance.OperatingSystemID != request.OperatingSystemID {
		return nil
	}
	for _, existingInterface := range instance.Interfaces {
		for _, requestedInterface := range request.Interfaces {
			if existingInterface.SubnetID == requestedInterface.SubnetID && existingInterface.VPCPrefixID == requestedInterface.VPCPrefixID {
				return instance
			}
		}
	}
	return nil
}

func repairInstanceCreateSuccess(entry *dataHallEntry, instance *Instance) *CreateRepairInstanceResult {
	return &CreateRepairInstanceResult{Success: true, Cluster: entry.cluster, Instance: instance}
}

func validateCreateRepairInstanceArgs(args CreateRepairInstanceArgs) error {
	required := []struct {
		name  string
		value string
	}{
		{name: "machine_id", value: args.MachineID},
		{name: "tenant_id", value: args.TenantID},
		{name: "vpc_id", value: args.VPCID},
	}
	for _, field := range required {
		if field.value == "" {
			return fmt.Errorf("%s is required", field.name)
		}
	}
	if (args.OperatingSystemID == "") == (args.IPXEScript == "") {
		return errors.New("exactly one of operating_system_id or ipxe_script is required")
	}
	if (args.SubnetID == "") == (args.VPCPrefixID == "") {
		return errors.New("exactly one of subnet_id or vpc_prefix_id is required")
	}
	return nil
}

func repairInstanceCreateError(err error) (*CreateRepairInstanceResult, error) {
	if errors.As(err, new(*notFoundError)) {
		return &CreateRepairInstanceResult{Error: err.Error()}, nil
	}
	return nil, err
}

func (a *activities) SetRepairOutcomeLabelsActivity(ctx context.Context, args SetRepairOutcomeLabelsArgs) (*UpdateMachineResult, error) {
	if args.MachineID == "" {
		return nil, invalidRepairArgumentError(errors.New("machine_id is required"))
	}
	if len(args.Labels) == 0 {
		return nil, invalidRepairArgumentError(errors.New("labels are required"))
	}
	entry, machine, err := a.routeMachine(ctx, args.DataHall, args.MachineID)
	if err != nil {
		if errors.As(err, new(*notFoundError)) {
			return &UpdateMachineResult{Error: err.Error()}, nil
		}
		return nil, err
	}
	labels := make(map[string]string, len(machine.Labels)+len(args.Labels))
	for key, value := range machine.Labels {
		labels[key] = value
	}
	for key, value := range args.Labels {
		labels[key] = value
	}
	machine, err = entry.client.UpdateMachineLabels(ctx, args.MachineID, MachineLabelsUpdateRequest{Labels: labels})
	if err != nil {
		return &UpdateMachineResult{Error: err.Error(), Cluster: entry.cluster}, err
	}
	machine.DataHall = entry.cluster
	activity.GetLogger(ctx).Info("nico.update_machine_labels: ok", "cluster", entry.cluster, "machine_id", args.MachineID)
	return &UpdateMachineResult{Success: true, Cluster: entry.cluster, Machine: machine}, nil
}

func (a *activities) ReleaseRepairInstanceActivity(ctx context.Context, args ReleaseRepairInstanceArgs) (*ReleaseRepairInstanceResult, error) {
	if args.InstanceID == "" {
		return nil, invalidRepairArgumentError(errors.New("instance_id is required"))
	}
	entry, err := a.routeEntry(args.DataHall)
	if err != nil {
		return nil, err
	}
	restClient, err := entry.restClient()
	if err != nil {
		return nil, err
	}
	if _, err := restClient.GetInstance(ctx, args.InstanceID); err != nil {
		if errors.As(err, new(*notFoundError)) {
			if activity.IsActivity(ctx) {
				activity.GetLogger(ctx).Warn(
					"nico.release_repair_instance: instance already absent",
					"instance_id", args.InstanceID,
					"data_hall", args.DataHall,
				)
			}
			return &ReleaseRepairInstanceResult{Success: true, InstanceID: args.InstanceID}, nil
		}
		return nil, err
	}
	if err := entry.client.DeleteRepairInstance(ctx, args.InstanceID, RepairInstanceDeleteRequest{IsRepairTenant: true}); err != nil {
		if errors.As(err, new(*notFoundError)) {
			if activity.IsActivity(ctx) {
				activity.GetLogger(ctx).Warn(
					"nico.release_repair_instance: instance disappeared during release",
					"cluster", entry.cluster,
					"instance_id", args.InstanceID,
				)
			}
			return &ReleaseRepairInstanceResult{Success: true, Cluster: entry.cluster, InstanceID: args.InstanceID}, nil
		}
		return &ReleaseRepairInstanceResult{Error: err.Error(), Cluster: entry.cluster, InstanceID: args.InstanceID}, err
	}
	activity.GetLogger(ctx).Info("nico.release_repair_instance: ok", "cluster", entry.cluster, "instance_id", args.InstanceID)
	return &ReleaseRepairInstanceResult{Success: true, Cluster: entry.cluster, InstanceID: args.InstanceID}, nil
}

func invalidRepairArgumentError(err error) error {
	return temporal.NewNonRetryableApplicationError(err.Error(), invalidRepairArgumentErrorType, err)
}
