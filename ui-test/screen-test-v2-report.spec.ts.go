// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package uitest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/google/uuid"

	"github.com/dsx-ai-factory/remediation-orchestrator/integration"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/screentest"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/screentest/results"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/screentest/results/parser/factory"
	v2 "github.com/dsx-ai-factory/remediation-orchestrator/modules/screentest/results/parser/v2"
)

const v2Bucket = "maestro"

const v2Examples = "nv_maestro/validation/schemas/2.1.0/examples/"

// A source document built from a schema example. A non-nil hosts list
// replaces the example's participants. An ungrouped source is stored without
// a node group.
type v2ReportSource struct {
	example   string
	hosts     []string
	ungrouped bool
}

type v2ReportPhase struct {
	name    string
	sources []v2ReportSource
}

// Two racks of 18 synthetic hosts. The failing nodes leave the later phases.
var (
	v2RackA         = v2Hosts("rack-a", 18)
	v2RackB         = v2Hosts("rack-b", 18)
	v2FailingNodes  = []string{"rack-a-01", "rack-a-10", "rack-b-05"}
	v2MixedRackA    = v2Without(v2RackA, v2FailingNodes)
	v2MixedRackB    = v2Without(v2RackB, v2FailingNodes)
	v2MixedWorkload = slices.Concat(v2MixedRackA, v2MixedRackB)
)

// Each execution records one single-node document per node, multi-node
// documents for partial rack groups and one workload document.
var v2ReportVariants = map[string][]v2ReportPhase{
	"MIXED": {
		{name: "Single node", sources: v2SingleNodeSources(v2FailingNodes)},
		{name: "Multi node", sources: []v2ReportSource{
			{example: "mnst/multi_node_pass.json", hosts: v2MixedRackA[:8]},
			{example: "mnst/multi_node_pass.json", hosts: v2MixedRackA[8:]},
			{example: "mnst/multi_node_pass.json", hosts: v2MixedRackB[:9]},
			{example: "mnst/multi_node_pass.json", hosts: v2MixedRackB[9:]},
		}},
		{name: "Workload", sources: []v2ReportSource{{example: "wlst/workload_fail.json", hosts: v2MixedWorkload}}},
	},
	"ALL_PASSED": {
		{name: "Single node", sources: v2SingleNodeSources(nil)},
		{name: "Multi node", sources: []v2ReportSource{
			{example: "mnst/multi_node_pass.json", hosts: v2RackA[:9]},
			{example: "mnst/multi_node_pass.json", hosts: v2RackA[9:]},
			{example: "mnst/multi_node_pass.json", hosts: v2RackB[:9]},
			{example: "mnst/multi_node_pass.json", hosts: v2RackB[9:]},
		}},
		{name: "Workload", sources: []v2ReportSource{{example: "wlst/workload_pass.json", hosts: slices.Concat(v2RackA, v2RackB)}}},
	},
	"NO_RESULTS": {{name: "Single node"}},
	// The phase also has a grouped source, so only the real overview's
	// group_key: null makes the node total a floor. Renaming that JSON field in
	// Go fails the browser test.
	"UNGROUPED_SOURCE": {
		{name: "Single node", sources: []v2ReportSource{
			{example: "snst/single_node_fail.json", ungrouped: true},
			{example: "snst/single_node_pass.json"},
		}},
		{name: "Multi node", sources: []v2ReportSource{{example: "mnst/multi_node_network_failure.json"}}},
	},
}

func v2Hosts(rack string, count int) []string {
	hosts := make([]string, count)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("%s-%02d", rack, i+1)
	}
	return hosts
}

func v2Without(hosts, removed []string) []string {
	return slices.DeleteFunc(slices.Clone(hosts), func(host string) bool {
		return slices.Contains(removed, host)
	})
}

func v2SingleNodeSources(failing []string) []v2ReportSource {
	var sources []v2ReportSource
	for _, host := range slices.Concat(v2RackA, v2RackB) {
		example := "snst/single_node_pass.json"
		if slices.Contains(failing, host) {
			example = "snst/single_node_fail.json"
		}
		sources = append(sources, v2ReportSource{example: example, hosts: []string{host}})
	}
	return sources
}

// v2WithHosts gives an example document the hosts of one source. The example
// hosts map onto the new ones in order. An example host without a new one is
// dropped with its host results, and hosts past the example's count are only
// listed as participants. Counts of all example hosts follow the new count.
func v2WithHosts(raw []byte, hosts []string) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("decode example: %w", err)
	}
	environment, ok := document["environment"].(map[string]any)
	if !ok {
		return nil, errors.New("example has no environment")
	}
	examples, ok := environment["hosts"].([]any)
	if !ok {
		return nil, errors.New("example has no environment hosts")
	}
	renamed := map[string]string{}
	dropped := map[string]bool{}
	for i, entry := range examples {
		fields, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("example host %d is not an object", i)
		}
		host, ok := fields["hostname"].(string)
		if !ok {
			return nil, fmt.Errorf("example host %d has no hostname", i)
		}
		if i < len(hosts) {
			renamed[host] = hosts[i]
		} else {
			dropped[host] = true
		}
	}
	listed := make([]any, len(hosts))
	for i, host := range hosts {
		listed[i] = map[string]any{"hostname": host}
	}
	environment["hosts"] = listed
	for _, path := range [][2]string{
		{"result_summary", "hosts_passed"},
		{"result_summary", "hosts_failed"},
		{"execution_summary", "hosts_targeted"},
		{"execution_summary", "hosts_tested"},
	} {
		section, ok := document[path[0]].(map[string]any)
		if ok && section[path[1]] == json.Number(fmt.Sprint(len(examples))) {
			section[path[1]] = len(hosts)
		}
	}
	rewritten, err := json.Marshal(v2RenameHosts(document, renamed, dropped))
	if err != nil {
		return nil, fmt.Errorf("encode document: %w", err)
	}
	return rewritten, nil
}

// v2RenameHosts renames every string that is an example host, and removes
// host entries of dropped hosts from every list.
func v2RenameHosts(value any, renamed map[string]string, dropped map[string]bool) any {
	switch value := value.(type) {
	case string:
		if host, ok := renamed[value]; ok {
			return host
		}
		return value
	case []any:
		kept := []any{}
		for _, item := range value {
			entry, ok := item.(map[string]any)
			if ok && dropped[fmt.Sprint(entry["hostname"])] {
				continue
			}
			kept = append(kept, v2RenameHosts(item, renamed, dropped))
		}
		return kept
	case map[string]any:
		for key, item := range value {
			value[key] = v2RenameHosts(item, renamed, dropped)
		}
		return value
	default:
		return value
	}
}

type v2SeededSource struct {
	row       screentest.NodeGroupRunRow
	summaryID int64
	passed    bool
}

// Path-style /<bucket>/<key> reads map to seeded files, so this fixture
// needs neither S3 authentication nor a containerized S3 service.
type v2ObjectStore struct{ http.Handler }

// AdditionalModuleConfig points the objectstore module at this simulator and
// its seeded bucket.
func (v2ObjectStore) AdditionalModuleConfig(address string) (string, string) {
	return "objectstore", fmt.Sprintf(`base_endpoint = "http://%s"
bucket_name = %q
access_key_id = "ui-test"
secret_access_key = "ui-test"`, address, v2Bucket)
}

func init() {
	var objectRoot string
	RegisterBeforeEnvStartedSetup("screen-test-v2-report.spec.ts", func() []integration.TestOption {
		return []integration.TestOption{
			integration.WithModuleConfig("screentest", `max_parallel_tests = 2
validation_timeout = "180s"`),
			func(env *integration.TestEnvironment) {
				objectRoot = env.T.TempDir()
				store := v2ObjectStore{http.FileServer(http.Dir(objectRoot))}
				integration.WithSimulator("objectstore", store)(env)
			},
		}
	})
	RegisterAfterEnvStartedSetup("screen-test-v2-report.spec.ts", func(env *integration.TestEnvironment) {
		data := map[string]string{}
		for variant, phases := range v2ReportVariants {
			fixture, err := seedV2Report(env.T.Context(), env, objectRoot, variant, phases)
			if err != nil {
				env.T.Fatalf("seed v2 report variant %s: %v", variant, err)
			}
			for key, value := range fixture {
				data[variant+"_"+key] = value
			}
		}
		PassDataToPlaywrightTest(env.T, "screen-test-v2-report.spec.ts", data)
	})
}

// The fixture lists summary IDs in phase order, each phase's IDs by phase
// name and the IDs of failed summaries.
func seedV2Report(ctx context.Context, env *integration.TestEnvironment, objectRoot, variant string, phases []v2ReportPhase) (map[string]string, error) {
	files, err := runfiles.New()
	if err != nil {
		return nil, fmt.Errorf("open runfiles: %w", err)
	}
	workflowID, runID := "v2-report-"+variant, uuid.NewString()
	started := time.Date(2026, 10, 20, 8, 30, 0, 0, time.UTC)
	ended := started.Add(40 * time.Minute)
	completed := screentest.ScreenTestRunStatusCompleted
	err = screentest.Insert(ctx, env.Pool, &screentest.ScreenTestRun{
		WorkflowID: workflowID, RunID: runID, ScriptName: "v2-report.star", EntrypointName: "v2_report",
		NodeSelection: &screentest.NodeSelectionConfig{SlurmReservation: "v2-report"}, MaxParallelTests: 2,
		RequestedBy: "ui-test", CreatedAt: started, UpdatedAt: started,
	})
	if err != nil {
		return nil, fmt.Errorf("record run %s of variant %s: %w", workflowID, variant, err)
	}
	err = screentest.UpdateScreentestRun(ctx, env.Pool, screentest.UpdateScreentestRunArgs{
		RunID: runID, Status: &completed, StartedAt: &started, CompletedAt: &ended,
	})
	if err != nil {
		return nil, fmt.Errorf("complete run %s of variant %s: %w", workflowID, variant, err)
	}
	summaryIDs, failedIDs := []int64{}, []int64{}
	phaseIDs := map[string][]int64{}
	for i, phase := range phases {
		seeded, err := seedV2Phase(ctx, env, files, objectRoot, phase, i+1, runID, workflowID, started, ended)
		if err != nil {
			return nil, fmt.Errorf("phase %s: %w", phase.name, err)
		}
		phaseIDs[phase.name] = []int64{}
		for _, source := range seeded {
			summaryIDs = append(summaryIDs, source.summaryID)
			phaseIDs[phase.name] = append(phaseIDs[phase.name], source.summaryID)
			if !source.passed {
				failedIDs = append(failedIDs, source.summaryID)
			}
		}
	}
	fixture := map[string]string{"WORKFLOW_ID": workflowID, "RUN_ID": runID}
	for key, ids := range map[string]any{"SUMMARY_IDS": summaryIDs, "PHASE_SUMMARY_IDS": phaseIDs, "FAILED_SUMMARY_IDS": failedIDs} {
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", key, err)
		}
		fixture[key] = string(encoded)
	}
	return fixture, nil
}

func seedV2Phase(ctx context.Context, env *integration.TestEnvironment, files *runfiles.Runfiles, objectRoot string, phase v2ReportPhase, number int, runID, workflowID string, started, ended time.Time) ([]v2SeededSource, error) {
	phaseWorkflow := fmt.Sprintf("phase-%d-%s", number, runID)
	phaseID, err := screentest.InsertPhaseRun(ctx, env.Pool, screentest.InsertPhaseRunArgs{
		ScreenTestRunID: runID, WorkflowID: phaseWorkflow, RunID: uuid.NewString(),
		PhaseNumber: number, PhaseName: phase.name, StartedAt: started, Input: []byte("{}"),
	})
	if err != nil {
		return nil, fmt.Errorf("record phase: %w", err)
	}
	err = screentest.UpdatePhaseRun(ctx, env.Pool, screentest.UpdatePhaseRunArgs{
		ID: phaseID, Status: screentest.ScreenTestRunStatusCompleted, CompletedAt: ended,
	})
	if err != nil {
		return nil, fmt.Errorf("complete phase: %w", err)
	}
	seeded := make([]v2SeededSource, len(phase.sources))
	rows := make([]screentest.NodeGroupRunRow, len(phase.sources))
	for i, source := range phase.sources {
		childRunID := fmt.Sprintf("%s-%d-%d", workflowID, number, i+1)
		seeded[i], err = seedV2Source(ctx, env, files, objectRoot, source, childRunID)
		if err != nil {
			return nil, err
		}
		rows[i] = seeded[i].row
	}
	_, err = screentest.InsertNodeGroupRunsBatch(ctx, env.Pool, screentest.InsertNodeGroupRunsBatchArgs{
		PhaseRunID: phaseWorkflow, Rows: rows,
	})
	if err != nil {
		return nil, fmt.Errorf("record node groups: %w", err)
	}
	return seeded, nil
}

// Production gives the summary and the node group row the same child run ID.
func seedV2Source(ctx context.Context, env *integration.TestEnvironment, files *runfiles.Runfiles, objectRoot string, source v2ReportSource, childRunID string) (v2SeededSource, error) {
	row := screentest.NodeGroupRunRow{
		WorkflowID: "group-" + childRunID, RunID: childRunID, GroupID: childRunID, GroupType: "fixture",
		Status: screentest.ScreenTestRunStatusCompleted, TestStatus: screentest.HostStatusPassed,
	}
	if source.ungrouped {
		row.GroupID = ""
	}
	path, err := files.Rlocation(v2Examples + source.example)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("locate %s: %w", source.example, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("read %s: %w", source.example, err)
	}
	if source.hosts != nil {
		raw, err = v2WithHosts(raw, source.hosts)
		if err != nil {
			return v2SeededSource{}, fmt.Errorf("rewrite hosts of %s: %w", source.example, err)
		}
	}
	var recorded v2.RawResult
	err = json.Unmarshal(raw, &recorded)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("read hosts of %s: %w", source.example, err)
	}
	for _, host := range recorded.Environment.Hosts {
		row.NodeHostnames = append(row.NodeHostnames, host.Hostname)
	}
	parsed, err := factory.Parse(ctx, raw, childRunID)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("parse %s: %w", source.example, err)
	}
	if !parsed.Summary.OverallPassed {
		row.TestStatus = screentest.HostStatusFailed
	}
	key := "v2-report/" + childRunID + "/screen_test_results.json"
	objectPath := filepath.Join(objectRoot, v2Bucket, key)
	err = os.MkdirAll(filepath.Dir(objectPath), 0o755)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("create object storage path for %s: %w", source.example, err)
	}
	err = os.WriteFile(objectPath, raw, 0o600)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("write %s to object storage: %w", source.example, err)
	}
	parsed.Summary.ResultPath = "s3://" + v2Bucket + "/" + key
	summaryID, err := results.NewStore(env.Pool, nil).StoreResult(ctx, parsed)
	if err != nil {
		return v2SeededSource{}, fmt.Errorf("store %s: %w", source.example, err)
	}
	return v2SeededSource{row: row, summaryID: summaryID, passed: parsed.Summary.OverallPassed}, nil
}
