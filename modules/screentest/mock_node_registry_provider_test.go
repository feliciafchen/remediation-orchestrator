// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package screentest

import (
	"context"
	"sort"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/noderegistry"
)

// mockNodeRegistryProvider is a test implementation of NodeRegistryProvider (not thread-safe).
type mockNodeRegistryProvider struct {
	nodes            map[string]*noderegistry.DatacenterNode // key: "clusterID/hostname/datacenterNodeID"
	nodesOrderedKeys []string                                // sorted keys for deterministic workflow iteration
	listErr          error
}

func newMockNodeRegistryProvider() *mockNodeRegistryProvider {
	return &mockNodeRegistryProvider{nodes: make(map[string]*noderegistry.DatacenterNode)}
}

func (m *mockNodeRegistryProvider) AddNode(clusterID, hostname, datacenterNodeID string) *mockNodeRegistryProvider {
	return m.AddNodeWithSync(clusterID, hostname, datacenterNodeID, noderegistry.SyncStatusCurrent)
}

// AddNodeWithCategories seeds a node with categories into the mock registry,
// carrying the "m-<datacenterNodeID>" nico identifier claimedInstance stamps on
// its machines, so claim fixtures join by machine ID without extra wiring.
func (m *mockNodeRegistryProvider) AddNodeWithCategories(hostname, datacenterNodeID string, categories []string) *mockNodeRegistryProvider {
	return m.AddNodeWithIdentifier(hostname, datacenterNodeID, "m-"+datacenterNodeID, categories)
}

// AddNodeWithIdentifier seeds a node whose nico identifier is machineID; an
// empty machineID seeds a row with no nico identifier at all.
func (m *mockNodeRegistryProvider) AddNodeWithIdentifier(hostname, datacenterNodeID, machineID string, categories []string) *mockNodeRegistryProvider {
	key := "/" + hostname + "/" + datacenterNodeID
	node := &noderegistry.DatacenterNode{
		DatacenterNodeID: datacenterNodeID,
		Hostname:         hostname,
		Categories:       categories,
		Sync:             noderegistry.SyncInfo{Status: noderegistry.SyncStatusCurrent},
	}
	if machineID != "" {
		node.Identifiers = map[string]*noderegistry.SystemNodeIdentifier{
			nicoIdentifierSystemName: {
				DatacenterNodeID: datacenterNodeID,
				SystemName:       nicoIdentifierSystemName,
				SystemNodeID:     machineID,
			},
		}
	}
	m.nodes[key] = node
	m.nodesOrderedKeys = append(m.nodesOrderedKeys, key)
	sort.Strings(m.nodesOrderedKeys)
	return m
}

// AddNodeWithSync allows seeding multiple registry rows for the same (clusterID, hostname)
// pair distinguished by datacenterNodeID and sync status — exercises the production case
// where a hostname has both a current and one or more stale rows after hardware swaps.
func (m *mockNodeRegistryProvider) AddNodeWithSync(clusterID, hostname, datacenterNodeID string, sync noderegistry.SyncStatus) *mockNodeRegistryProvider {
	key := clusterID + "/" + hostname + "/" + datacenterNodeID
	m.nodes[key] = &noderegistry.DatacenterNode{
		DatacenterNodeID: datacenterNodeID,
		ClusterID:        clusterID,
		Hostname:         hostname,
		Sync:             noderegistry.SyncInfo{Status: sync},
	}
	// Keep ordered keys for deterministic ListNodesWithFilters(workflow.Context).
	m.nodesOrderedKeys = append(m.nodesOrderedKeys, key)
	sort.Strings(m.nodesOrderedKeys)
	return m
}

func (m *mockNodeRegistryProvider) ListNodesWithFilters(ctx workflow.Context, args noderegistry.ListNodesWithFiltersArgs) (*noderegistry.ListNodesWithFiltersResult, error) {
	// Deterministic: iterate only over nodesOrderedKeys (no map range).
	if m.listErr != nil {
		return nil, m.listErr
	}
	clusterIDSet := make(map[string]struct{})
	for _, cid := range args.ClusterIDs {
		clusterIDSet[cid] = struct{}{}
	}
	hostnameSet := make(map[string]struct{})
	for _, h := range args.ExactHostnamesFilter {
		hostnameSet[h] = struct{}{}
	}
	var nodes []*noderegistry.DatacenterNode
	for _, k := range m.nodesOrderedKeys {
		node := m.nodes[k]
		if node == nil {
			continue
		}
		if len(clusterIDSet) > 0 {
			if _, ok := clusterIDSet[node.ClusterID]; !ok {
				continue
			}
		}
		if len(hostnameSet) > 0 {
			if _, ok := hostnameSet[node.Hostname]; !ok {
				continue
			}
		}
		if args.SyncStatus != "" && node.Sync.Status != args.SyncStatus {
			continue
		}
		nodes = append(nodes, node)
	}
	total := len(nodes)
	page, pageSize := args.Page, args.PageSize
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = total
	}
	start := (page - 1) * pageSize
	if start >= total {
		return &noderegistry.ListNodesWithFiltersResult{Nodes: nil, Total: total}, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return &noderegistry.ListNodesWithFiltersResult{
		Nodes: nodes[start:end],
		Total: total,
	}, nil
}

func (m *mockNodeRegistryProvider) ListNodesWithFiltersCtx(ctx context.Context, args noderegistry.ListNodesWithFiltersArgs) (*noderegistry.ListNodesWithFiltersResult, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	clusterIDSet := make(map[string]struct{})
	for _, cid := range args.ClusterIDs {
		clusterIDSet[cid] = struct{}{}
	}
	hostnameSet := make(map[string]struct{})
	for _, h := range args.ExactHostnamesFilter {
		hostnameSet[h] = struct{}{}
	}
	categorySet := make(map[string]struct{})
	for _, c := range args.Categories {
		categorySet[c] = struct{}{}
	}
	nodeIDSet := make(map[string]struct{})
	for _, id := range args.ExactDatacenterNodeIDsFilter {
		nodeIDSet[id] = struct{}{}
	}
	systemNodeIDSet := make(map[string]struct{})
	for _, id := range args.SystemIdentifierFilter.ExactSystemNodeIDs {
		systemNodeIDSet[id] = struct{}{}
	}
	keys := make([]string, 0, len(m.nodes))
	for k := range m.nodes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var nodes []*noderegistry.DatacenterNode
	for _, k := range keys {
		node := m.nodes[k]
		if len(clusterIDSet) > 0 {
			if _, ok := clusterIDSet[node.ClusterID]; !ok {
				continue
			}
		}
		if len(hostnameSet) > 0 {
			if _, ok := hostnameSet[node.Hostname]; !ok {
				continue
			}
		}
		if len(nodeIDSet) > 0 {
			if _, ok := nodeIDSet[node.DatacenterNodeID]; !ok {
				continue
			}
		}
		if !args.SystemIdentifierFilter.Empty() {
			identifier := node.Identifiers[args.SystemIdentifierFilter.SystemName]
			if identifier == nil {
				continue
			}
			if _, ok := systemNodeIDSet[identifier.SystemNodeID]; !ok {
				continue
			}
		}
		if len(categorySet) > 0 {
			matched := false
			for _, cat := range node.Categories {
				if _, ok := categorySet[cat]; ok {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if args.SyncStatus != "" && node.Sync.Status != args.SyncStatus {
			continue
		}
		nodes = append(nodes, node)
	}
	total := len(nodes)
	page, pageSize := args.Page, args.PageSize
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = total
	}
	start := (page - 1) * pageSize
	if start >= total {
		return &noderegistry.ListNodesWithFiltersResult{Nodes: nil, Total: total}, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return &noderegistry.ListNodesWithFiltersResult{
		Nodes: nodes[start:end],
		Total: total,
	}, nil
}

func (m *mockNodeRegistryProvider) GetNodeByHostnameCtx(ctx context.Context, clusterID, hostname string) (*noderegistry.DatacenterNode, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	// Iterate in sorted-key order so the lookup is deterministic when multiple
	// rows exist for the same (clusterID, hostname) pair. Prefer current rows.
	var fallback *noderegistry.DatacenterNode
	for _, k := range m.nodesOrderedKeys {
		node := m.nodes[k]
		if node == nil || node.ClusterID != clusterID || node.Hostname != hostname {
			continue
		}
		if node.Sync.Status == noderegistry.SyncStatusCurrent {
			return node, nil
		}
		if fallback == nil {
			fallback = node
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	return nil, pgx.ErrNoRows
}

func (m *mockNodeRegistryProvider) WaitForNodeRegistryUpdate(ctx workflow.Context) error {
	return nil
}

func (m *mockNodeRegistryProvider) ListCategoryNamesCtx(ctx context.Context) ([]string, error) {
	seen := make(map[string]struct{})
	for _, node := range m.nodes {
		for _, cat := range node.Categories {
			seen[cat] = struct{}{}
		}
	}
	names := make([]string, 0, len(seen))
	for cat := range seen {
		names = append(names, cat)
	}
	sort.Strings(names)
	return names, nil
}
