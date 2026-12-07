// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package screentest

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/nico"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/noderegistry"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
)

// Instance labels the claim workflow writes when it creates a NICo instance
// for screening. The claim ID is always set. Screening shares its VPC with
// break-fix, and this label is how it tells its own instances apart. The
// request and hold IDs are set together, and only when NICo opened an
// external-validation hold for the machine. The release workflow uses them to
// close that hold. A manual claim has neither. Hostnames are not labels.
// Screening reads them from the node registry by NICo machine ID.
const (
	ClaimLabelScreeningClaimID            = "screening_claim_id"
	ClaimLabelExternalValidationRequestID = "external_validation_request_id"
	ClaimLabelExternalValidationHoldID    = "external_validation_hold_id"
)

// nicoIdentifierSystemName is the system name under which the node-registry
// populators record a node's NICo machine ID. The registry row is the identity
// source for a claim, and its nico identifier is the join key to the live
// instance, so a machine ID join can never suffer the serial-flavor mismatch a
// serial join could (NICo reports several serials per machine and the
// populator picks one).
const nicoIdentifierSystemName = "nico"

// ClaimedNode is screening's view of one NICo instance the claim workflow
// created. The claim labels become typed fields. The hostname and serial come
// from the node registry by NICo machine ID. Other labels are dropped.
type ClaimedNode struct {
	Serial     string `json:"serial"`
	MachineID  string `json:"machine_id,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	// OverlayIP is the zero Addr until the instance has an overlay address.
	OverlayIP netip.Addr `json:"overlay_ip,omitzero"`
	Status    string     `json:"status,omitempty"`
	Hostname  string     `json:"hostname,omitempty"`
	ClaimID   string     `json:"claim_id,omitempty"`
	// The request and hold IDs are both empty for a manual claim.
	ExternalValidationRequestID string `json:"external_validation_request_id,omitempty"`
	ExternalValidationHoldID    string `json:"external_validation_hold_id,omitempty"`
	DataHall                    string `json:"data_hall,omitempty"`
}

// unusableReason reports why screening must not use this node, or "" when the
// whole projection is valid. NICo marks every response field optional, so
// this is the only guarantee consumers get. requireReady adds the checks that
// only hold for provisioned capacity: Ready status and a dialable overlay IP
// (a converging instance legitimately has neither).
func (n ClaimedNode) unusableReason(requireReady bool) string {
	switch {
	case n.MachineID == "":
		return "no machine ID"
	case n.InstanceID == "":
		return "no instance ID"
	case requireReady && !n.OverlayIP.IsValid():
		return "no usable overlay IP"
	case requireReady && n.Status != nico.InstanceStatusReady:
		return "instance is not Ready"
	case n.ClaimID == "":
		return "no " + ClaimLabelScreeningClaimID + " label"
	case n.ExternalValidationRequestID == "" && n.ExternalValidationHoldID != "":
		return "a " + ClaimLabelExternalValidationHoldID + " label with no " + ClaimLabelExternalValidationRequestID + " label"
	case n.ExternalValidationRequestID != "" && n.ExternalValidationHoldID == "":
		return "a " + ClaimLabelExternalValidationRequestID + " label with no " + ClaimLabelExternalValidationHoldID + " label"
	case n.DataHall == "":
		return "no data hall"
	}
	return ""
}

// instanceOverlayIP returns the instance's address in its own (break-fix)
// VPC, or the zero Addr when it has none yet. An interface that names another
// VPC is never used. An interface that names the instance's VPC wins; one
// with no VPCID (NICo leaves it empty when the caller picked the network
// explicitly) is kept as a fallback.
func instanceOverlayIP(instance *nico.Instance) netip.Addr {
	var fallback netip.Addr
	for _, instanceInterface := range instance.Interfaces {
		if instanceInterface.VPCID != "" && instanceInterface.VPCID != instance.VPCID {
			continue
		}
		address := firstParseableAddr(instanceInterface.IPAddresses)
		if !address.IsValid() {
			continue
		}
		if instanceInterface.VPCID != "" {
			return address
		}
		if !fallback.IsValid() {
			fallback = address
		}
	}
	return fallback
}

func firstParseableAddr(candidates []string) netip.Addr {
	for _, candidate := range candidates {
		if parsed, err := netip.ParseAddr(candidate); err == nil {
			return parsed
		}
	}
	return netip.Addr{}
}

// projectClaimedNode copies the fields screening needs from one NICo instance.
// It does not set the hostname or the serial. A later step fills those from
// the node registry, because the serial NICo reports may differ from the
// registry's serial. A field NICo did not return stays empty, and
// unusableReason rejects the claim later. A label that is only spaces counts
// as missing.
func projectClaimedNode(instance *nico.Instance, dataHall string) ClaimedNode {
	node := ClaimedNode{
		InstanceID:                  instance.ID,
		OverlayIP:                   instanceOverlayIP(instance),
		Status:                      instance.Status,
		ClaimID:                     strings.TrimSpace(instance.Labels[ClaimLabelScreeningClaimID]),
		ExternalValidationRequestID: strings.TrimSpace(instance.Labels[ClaimLabelExternalValidationRequestID]),
		ExternalValidationHoldID:    strings.TrimSpace(instance.Labels[ClaimLabelExternalValidationHoldID]),
		DataHall:                    dataHall,
	}
	if instance.Machine != nil {
		node.MachineID = instance.Machine.ID
	}
	return node
}

// getClaimedNodes lists the claimed nodes screening may use. dataHall names one
// hall; empty sweeps every configured hall. status narrows the listing
// server-side; nico.InstanceStatusReady additionally requires a dialable
// overlay IP, while empty keeps every status so a consumer can classify nodes
// mid-repair or still converging. Instances with an incomplete projection are
// logged and omitted.
func (m *Module) getClaimedNodes(ctx context.Context, dataHall, status string) ([]ClaimedNode, error) {
	if !m.claimScoped() {
		return nil, invalidNodeSelectionError("claimed-node selection requires claim_scoped_selection_enabled in the screentest module config (and the nico module)")
	}
	halls := []string{dataHall}
	if dataHall == "" {
		halls = m.availableDataHalls()
	}
	requireReady := status == nico.InstanceStatusReady
	var claimed []ClaimedNode
	for _, hall := range halls {
		// The provider classifies its own errors; wrap, never re-classify.
		instances, err := m.nicoProvider.ListInstancesCtx(ctx, hall, status)
		if err != nil {
			return nil, fmt.Errorf("list claimed nodes for data hall %q: %w", hall, err)
		}
		for _, instance := range instances {
			if instance == nil {
				m.logger.Warn("screentest: skipped a null instance in the NICo listing", "data_hall", hall)
				continue
			}
			claim := projectClaimedNode(instance, hall)
			// No claim labels at all means the instance is not screening's
			// (e.g. an ordinary break-fix repair instance in the same VPC):
			// skip quietly. Partial labels mean a broken claim and stay loud.
			if claim.ClaimID == "" && claim.ExternalValidationRequestID == "" && claim.ExternalValidationHoldID == "" {
				m.logger.Debug("screentest: ignored a claimed instance with no claim labels",
					"data_hall", hall, "instance_id", claim.InstanceID, "machine_id", claim.MachineID)
				continue
			}
			if reason := claim.unusableReason(requireReady); reason != "" {
				m.logger.Warn("screentest: skipped a claimed instance screening cannot use",
					"reason", reason, "data_hall", hall, "instance_id", claim.InstanceID, "machine_id", claim.MachineID)
				continue
			}
			claimed = append(claimed, claim)
		}
	}
	resolved, err := m.resolveClaimedNodeIdentity(ctx, claimed)
	if err != nil {
		return nil, err
	}
	return m.dropDuplicateClaims(resolved), nil
}

// resolveClaimedNodeIdentity joins each claim to the node registry by NICo
// machine ID and fills Hostname and Serial from the registry row — the
// registry is the only identity source. A machine ID with no current row is
// dropped with a warning. Two current rows carrying one machine ID make that
// machine's identity ambiguous, so its claims are dropped with a warning and
// the rest of the listing survives, matching dropDuplicateClaims. The listing
// only fails when the page cannot hold every matched row, because then an
// ambiguity could hide past the cut.
func (m *Module) resolveClaimedNodeIdentity(ctx context.Context, claims []ClaimedNode) ([]ClaimedNode, error) {
	if m.nodeRegistryProvider == nil {
		return nil, invalidNodeSelectionError("claimed-node selection requires the node registry, which is not available in this deployment")
	}
	if len(claims) == 0 {
		return claims, nil
	}
	machineIDSet := make(map[string]struct{}, len(claims))
	machineIDs := make([]string, 0, len(claims))
	for _, claim := range claims {
		if _, ok := machineIDSet[claim.MachineID]; ok {
			continue
		}
		machineIDSet[claim.MachineID] = struct{}{}
		machineIDs = append(machineIDs, claim.MachineID)
	}
	listRows := func(pageSize int) (*noderegistry.ListNodesWithFiltersResult, error) {
		return m.nodeRegistryProvider.ListNodesWithFiltersCtx(ctx, noderegistry.ListNodesWithFiltersArgs{
			SystemIdentifierFilter: noderegistry.SystemIdentifierFilter{
				SystemName:         nicoIdentifierSystemName,
				ExactSystemNodeIDs: machineIDs,
			},
			SyncStatus: noderegistry.SyncStatusCurrent,
			Page:       1,
			PageSize:   pageSize,
		})
	}
	// The populators record one nico identifier per machine, so one row per
	// machine ID is the normal case. Total counts every matched row. When it
	// is larger than the page, some machine has a second row, so read again
	// with room for all of them. Every duplicate must be seen to drop it.
	result, err := listRows(len(machineIDs))
	if err == nil && result.Total > len(result.Nodes) {
		result, err = listRows(result.Total)
	}
	if err != nil {
		return nil, fmt.Errorf("resolve claimed-node identity from the node registry: %w", err)
	}
	if result.Total > len(result.Nodes) {
		return nil, fmt.Errorf("node registry matched %d current rows but returned %d; refusing to resolve identity from a partial read", result.Total, len(result.Nodes))
	}
	rowByMachineID := make(map[string]*noderegistry.DatacenterNode, len(result.Nodes))
	ambiguous := make(map[string]struct{})
	for _, row := range result.Nodes {
		identifier := row.Identifiers[nicoIdentifierSystemName]
		if identifier == nil {
			// Unreachable with a correct store filter; refuse rather than
			// guess which machine the row describes.
			return nil, fmt.Errorf("node registry row %q matched the nico identifier filter without a nico identifier", row.DatacenterNodeID)
		}
		if other, ok := rowByMachineID[identifier.SystemNodeID]; ok {
			m.logger.Warn("screentest: node registry rows share one NICo machine ID; dropping its claims as ambiguous",
				"machine_id", identifier.SystemNodeID, "datacenter_node_id", row.DatacenterNodeID, "other_datacenter_node_id", other.DatacenterNodeID)
			ambiguous[identifier.SystemNodeID] = struct{}{}
			continue
		}
		rowByMachineID[identifier.SystemNodeID] = row
	}
	resolved := make([]ClaimedNode, 0, len(claims))
	for _, claim := range claims {
		if _, ok := ambiguous[claim.MachineID]; ok {
			m.logger.Warn("screentest: skipped a claimed instance whose NICo machine ID maps to two current node registry rows",
				"machine_id", claim.MachineID, "instance_id", claim.InstanceID, "data_hall", claim.DataHall)
			continue
		}
		row, ok := rowByMachineID[claim.MachineID]
		if !ok {
			m.logger.Warn("screentest: skipped a claimed instance whose NICo machine ID has no current node registry row",
				"machine_id", claim.MachineID, "instance_id", claim.InstanceID, "data_hall", claim.DataHall)
			continue
		}
		if row.Hostname == "" {
			m.logger.Warn("screentest: skipped a claimed instance whose node registry row has no hostname",
				"machine_id", claim.MachineID, "instance_id", claim.InstanceID, "data_hall", claim.DataHall)
			continue
		}
		claim.Hostname = row.Hostname
		claim.Serial = row.DatacenterNodeID
		resolved = append(resolved, claim)
	}
	return resolved, nil
}

// dropDuplicateClaims removes every claim behind a hostname or machine ID that
// two claims share, warning with all parties. Hostnames come from the
// registry, so a shared hostname means the registry maps two current rows to
// one name (e.g. around a hardware swap); a shared machine ID means NICo
// reports two instances on one machine. Either way the identity is ambiguous
// and launching by it could test, or record results against, the wrong
// machine, so no consumer of the listing ever sees it.
func (m *Module) dropDuplicateClaims(claims []ClaimedNode) []ClaimedNode {
	byHostname := make(map[string]int, len(claims))
	byMachineID := make(map[string]int, len(claims))
	for _, claim := range claims {
		byHostname[claim.Hostname]++
		byMachineID[claim.MachineID]++
	}
	unique := make([]ClaimedNode, 0, len(claims))
	for _, claim := range claims {
		switch {
		case byHostname[claim.Hostname] > 1:
			m.logger.Warn("screentest: dropped a claimed instance sharing its registry hostname with another; the name is ambiguous to launch by",
				"hostname", claim.Hostname, "machine_id", claim.MachineID, "instance_id", claim.InstanceID)
		case byMachineID[claim.MachineID] > 1:
			m.logger.Warn("screentest: dropped a claimed instance sharing its NICo machine ID with another; one machine runs one claimed instance",
				"hostname", claim.Hostname, "machine_id", claim.MachineID, "instance_id", claim.InstanceID)
		default:
			unique = append(unique, claim)
		}
	}
	return unique
}

// fetchCandidateNodesByDataHall selects every node currently claimed into
// the hall, hostnames resolved from the node registry by NICo machine ID.
func (sta *screentestActivities) fetchCandidateNodesByDataHall(ctx context.Context, nodeSelection *NodeSelectionConfig) (*fetchCandidateNodesResult, error) {
	claimed, err := sta.module.getClaimedNodes(ctx, nodeSelection.DataHall, nico.InstanceStatusReady)
	if err != nil {
		return nil, err
	}
	if len(claimed) > nodeSelectionPageSize {
		return nil, invalidNodeSelectionError("data hall %q has %d claimed nodes, more than the maximum of %d",
			nodeSelection.DataHall, len(claimed), nodeSelectionPageSize)
	}
	hostnames := make([]string, 0, len(claimed))
	for _, claim := range claimed {
		hostnames = append(hostnames, claim.Hostname)
	}
	sta.module.logger.Info("screentest: selected a data hall's claimed nodes",
		"data_hall", nodeSelection.DataHall, "selected", len(hostnames))
	return &fetchCandidateNodesResult{Nodes: hostnames}, nil
}

// resolveExplicitNodesFromClaims matches named hostnames against the claimed
// set across every hall. Each name resolves through the node registry first —
// the registry owns hostnames — and its row's NICo machine ID must belong to a
// claimed instance. Any name the registry does not know, maps ambiguously, or
// that is not claimed fails the whole selection rather than silently testing a
// subset.
func (sta *screentestActivities) resolveExplicitNodesFromClaims(ctx context.Context, nodeSelection *NodeSelectionConfig) (*fetchCandidateNodesResult, error) {
	module := sta.module
	if module.nodeRegistryProvider == nil {
		return nil, invalidNodeSelectionError("claimed-node selection requires the node registry, which is not available in this deployment")
	}
	requested := make([]string, 0, len(nodeSelection.ExplicitNodes))
	seen := make(map[string]struct{}, len(nodeSelection.ExplicitNodes))
	for _, hostname := range nodeSelection.ExplicitNodes {
		if _, ok := seen[hostname]; ok {
			continue
		}
		seen[hostname] = struct{}{}
		requested = append(requested, hostname)
	}
	if len(requested) == 0 {
		return &fetchCandidateNodesResult{}, nil
	}
	// One row past the input count, to notice a hostname with two current rows
	// instead of silently truncating the lookup.
	rows, err := module.nodeRegistryProvider.ListNodesWithFiltersCtx(ctx, noderegistry.ListNodesWithFiltersArgs{
		ExactHostnamesFilter: requested,
		SyncStatus:           noderegistry.SyncStatusCurrent,
		Page:                 1,
		PageSize:             len(requested) + 1,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve explicit nodes from the node registry: %w", err)
	}
	// A truncated page could hide a hostname's second current row, so refuse
	// to attribute identities from it.
	if rows.Total > len(rows.Nodes) {
		return nil, invalidNodeSelectionError("node registry returned %d current rows for %d requested hostnames; at least one name is ambiguous", rows.Total, len(requested))
	}
	rowsByHostname := make(map[string]int, len(rows.Nodes))
	machineIDByHostname := make(map[string]string, len(rows.Nodes))
	for _, row := range rows.Nodes {
		rowsByHostname[row.Hostname]++
		if identifier := row.Identifiers[nicoIdentifierSystemName]; identifier != nil {
			machineIDByHostname[row.Hostname] = identifier.SystemNodeID
		}
	}
	claimed, err := module.getClaimedNodes(ctx, "", nico.InstanceStatusReady)
	if err != nil {
		return nil, err
	}
	claimedHostnameByMachineID := make(map[string]string, len(claimed))
	for _, claim := range claimed {
		claimedHostnameByMachineID[claim.MachineID] = claim.Hostname
	}
	hostnames := make([]string, 0, len(requested))
	var missing []string
	for _, hostname := range requested {
		machineID, known := machineIDByHostname[hostname]
		if !known || rowsByHostname[hostname] > 1 {
			missing = append(missing, hostname)
			continue
		}
		// The claim must name this hostname too. A registry sync between the
		// two reads can move the hostname to a machine that is not claimed.
		if claimedHostnameByMachineID[machineID] != hostname {
			missing = append(missing, hostname)
			continue
		}
		hostnames = append(hostnames, hostname)
	}
	if len(missing) > 0 {
		return nil, invalidNodeSelectionError("node selection contains nodes not in the validated claimed set for screening (unknown to the node registry, missing a NICo identifier, ambiguous, or never claimed; details in service warnings): %s", formatHostnameList(missing))
	}
	module.logger.Info("screentest: resolved explicit nodes from the claimed set",
		"claimed", len(claimed), "selected", len(hostnames))
	return &fetchCandidateNodesResult{Nodes: hostnames}, nil
}

// ListClaimedNodesArgs names the data hall whose claimed nodes to list; empty
// sweeps every configured hall. Status narrows the listing: Ready also
// requires a dialable overlay IP, empty keeps every status for consumers that
// classify nodes mid-repair or still converging.
type ListClaimedNodesArgs struct {
	DataHall string `json:"data_hall,omitempty"`
	Status   string `json:"status,omitempty"`
}

// ListClaimedNodesResult carries the claimed nodes screening may use.
type ListClaimedNodesResult struct {
	Nodes []ClaimedNode `json:"nodes,omitempty"`
	Count int           `json:"count"`
}

func (n *ClaimedNode) Attrs() scriptrt.StarDict {
	overlayIP := ""
	if n.OverlayIP.IsValid() {
		overlayIP = n.OverlayIP.String()
	}
	return scriptrt.StarDict{
		"serial":                         scriptrt.MakeStarValue("Merge serial from the node registry row (its datacenter_node_id)", n.Serial),
		"machine_id":                     scriptrt.MakeStarValue("NICo machine ID (node registry join key)", n.MachineID),
		"instance_id":                    scriptrt.MakeStarValue("NICo instance UUID", n.InstanceID),
		"overlay_ip":                     scriptrt.MakeStarValue("Overlay IP the machine is reachable on while claimed", overlayIP),
		"status":                         scriptrt.MakeStarValue("NICo instance status (Ready unless the listing was called with an empty status filter)", n.Status),
		"hostname":                       scriptrt.MakeStarValue("Hostname from the node registry row for this machine", n.Hostname),
		"claim_id":                       scriptrt.MakeStarValue("Screening claim ID from the claim workflow's label", n.ClaimID),
		"external_validation_request_id": scriptrt.MakeStarValue("External-validation request ID from the claim workflow's label; empty for a manual claim", n.ExternalValidationRequestID),
		"external_validation_hold_id":    scriptrt.MakeStarValue("External-validation hold ID from the claim workflow's label; empty for a manual claim", n.ExternalValidationHoldID),
		"data_hall":                      scriptrt.MakeStarValue("Source data hall label", n.DataHall),
	}
}

func (r *ListClaimedNodesResult) Attrs() scriptrt.StarDict {
	nodes := make([]interface{}, len(r.Nodes))
	for i := range r.Nodes {
		nodes[i] = &r.Nodes[i]
	}
	return scriptrt.StarDict{
		"nodes": scriptrt.MakeStarValue("Claimed nodes screening may use (validated, registry-resolved hostnames; Ready only under the default status filter)", nodes),
		"count": scriptrt.MakeStarValue("Number of claimed nodes returned", r.Count),
	}
}

// listClaimedNodes backs the screentest.list_claimed_nodes binding: the
// validated claimed-node listing, for the screening pipeline to map selected
// hostnames to overlay IPs (and serials) at connect time.
func (sta *screentestActivities) listClaimedNodes(ctx context.Context, args ListClaimedNodesArgs) (*ListClaimedNodesResult, error) {
	nodes, err := sta.module.getClaimedNodes(ctx, args.DataHall, args.Status)
	if err != nil {
		return nil, err
	}
	return &ListClaimedNodesResult{Nodes: nodes, Count: len(nodes)}, nil
}

// ListClaimedNodes is the workflow-side entry to the validated claimed-node
// listing, for Go consumers (e.g. the touchless pipeline's NICo wrappers). It
// runs the same activity as the Starlark binding.
func (m *Module) ListClaimedNodes(ctx workflow.Context, dataHall, status string) ([]ClaimedNode, error) {
	result, err := m.listClaimedNodesFn(ctx, ListClaimedNodesArgs{DataHall: dataHall, Status: status}).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("list_claimed_nodes activity failed: %w", err)
	}
	return result.Nodes, nil
}
