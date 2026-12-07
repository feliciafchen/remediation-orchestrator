// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type {
    RawTest,
    SummaryState,
    LoadedSummary,
    ResultsDocument,
    V2Analysis,
    TestRecord,
    V2Group,
    V2Overview,
    V2Phase,
    V2Summary,
} from './screen_test_v2_types'

export type Verdict = {
    status: 'success' | 'danger' | 'unknown'
    text: string
}

// A group without hostnames, or a summary without a group, makes the hosts a
// floor.
export function participants(
    groups: V2Group[],
    summaries: V2Summary[]
): {
    hosts: string[]
    partial: boolean
} {
    return {
        hosts: [
            ...new Set(
                groups.flatMap((group) => {
                    return group.hostnames
                })
            ),
        ],
        partial:
            groups.some((group) => {
                return !group.hostnames.length
            }) ||
            summaries.some((summary) => {
                return summary.group_key === null
            }),
    }
}

export function reportVerdict(
    summaryCount: number,
    loaded: number,
    recordedAttention: boolean,
    hasEffectiveAttention: boolean
): Verdict {
    if (summaryCount === 0)
        return { status: 'unknown', text: 'NO RESULTS RECORDED' }
    if (hasEffectiveAttention || recordedAttention)
        return { status: 'danger', text: 'FAILED' }
    if (loaded === summaryCount)
        return { status: 'success', text: 'ALL PASSED' }
    return { status: 'unknown', text: 'RESULTS NOT LOADED' }
}

const FAILED_STATUSES = ['FAIL', 'ERROR', 'TIMEOUT', 'ABORTED']
const SETTLED_STATUSES = ['SKIPPED', 'PASS']

// Every value except PASS and SKIPPED needs attention, so a status this page
// does not know is never hidden.
function needsAttention(status: string): boolean {
    return !SETTLED_STATUSES.includes(status)
}

// Stored analysis uses pre-order, so association must keep the same order.
function flattenTests(tests: RawTest[]): RawTest[] {
    return tests.flatMap((test) => {
        return [test, ...flattenTests(test.subtests ?? [])]
    })
}

export function loadedSummary(
    results: ResultsDocument,
    analysis: V2Analysis
): LoadedSummary {
    const { tests } = results.results
    const flattened = flattenTests(tests)
    const { results: testAnalyses } = analysis
    const matched =
        testAnalyses.length === flattened.length &&
        flattened.every((test, position) => {
            return test.test_name === testAnalyses[position].test_name
        })
    const records = flattened.map((test, position): TestRecord => {
        if (!matched) return { status: test.status, analysis: null }
        const testAnalysis = testAnalyses[position]
        const { stored_status, overridden } = testAnalysis
        // Stored FAILED drops the producer's precise failure status, so the
        // page keeps the producer's status.
        const status =
            overridden && stored_status === 'PASSED' ? 'PASS' : test.status
        return { status, analysis: testAnalysis }
    })
    return { kind: 'loaded', results, analysis, matched, records }
}

export type HeaderFacts = {
    passed: number
    total: number
    summaryCount: number
    // Null when no group recorded a hostname, so the page never claims 0.
    nodeCount: number | null
    // True when some group or summary recorded no membership, or a phase of a
    // finished execution recorded no groups, so nodeCount is a floor.
    partialNodes: boolean
    schemas: string[]
    verdict: Verdict
    recordedAttention: boolean
    attentionByStatus: [status: string, count: number][]
    // Stored attention for unloaded, unavailable or unmatched summaries.
    storedAttention: number
    overriddenCount: number
    loaded: number
    unavailable: number
    failedPhases: number
}

export function headerFacts(
    overview: V2Overview,
    states: ReadonlyMap<number, SummaryState>
): HeaderFacts {
    const counts = new Map<string, number>()
    const { passed, total } = summaryFacts(overview.sources)
    const facts = {
        passed,
        total,
        storedAttention: 0,
        overriddenCount: 0,
        loaded: 0,
        unavailable: 0,
    }
    let recordedAttention = false
    const schemas = new Set<string>()
    for (const summary of overview.sources) {
        recordedAttention ||= hasStoredAttention(summary)
        schemas.add(summary.schema_version)
        const state = states.get(summary.summary_id)
        if (state?.kind !== 'loaded' || !state.matched) {
            facts.storedAttention += summary.flagged_results.length
            if (state?.kind === 'error' || state?.kind === 'loaded')
                facts.unavailable++
            continue
        }
        facts.loaded++
        for (const { status, analysis } of state.records) {
            if (analysis?.overridden) facts.overriddenCount++
            if (needsAttention(status))
                counts.set(status, (counts.get(status) ?? 0) + 1)
        }
    }
    const attentionByStatus = [...counts].sort(([a], [b]) => {
        const order = statusRank(a) - statusRank(b)
        if (order !== 0) return order
        if (a < b) return -1
        return a > b ? 1 : 0
    })
    const summaryCount = overview.sources.length
    const verdict = reportVerdict(
        summaryCount,
        facts.loaded,
        recordedAttention,
        attentionByStatus.length > 0
    )
    const members = participants(
        overview.phases.flatMap((phase) => {
            return phase.groups
        }),
        overview.sources
    )
    const pending = ['NOT_STARTED', 'RUNNING'].includes(overview.status)
    const failedPhases = phaseCards(overview).filter(({ phase, summaries }) => {
        return phase && phaseVerdict(summaries, states).status === 'danger'
    }).length
    return {
        ...facts,
        recordedAttention,
        summaryCount,
        nodeCount: members.hosts.length || null,
        partialNodes:
            members.partial ||
            (!pending &&
                overview.phases.some((phase) => {
                    return phase.groups.length === 0
                })),
        schemas: [...schemas].sort(),
        verdict,
        attentionByStatus,
        failedPhases,
    }
}

export function countLabel(count: number, noun: string): string {
    return `${count} ${window.maestro.pluralize(noun, count)}`
}

// Worst first: the failed statuses in order, then any other recorded value,
// then the settled ones.
function statusRank(status: string): number {
    const failed = FAILED_STATUSES.indexOf(status)
    if (failed >= 0) return failed
    const settled = SETTLED_STATUSES.indexOf(status)
    if (settled >= 0) return FAILED_STATUSES.length + 1 + settled
    return FAILED_STATUSES.length
}

function hasStoredAttention(summary: V2Summary): boolean {
    return !summary.overall_passed || summary.flagged_results.length > 0
}

export type PhaseCardData = { phase: V2Phase | null; summaries: V2Summary[] }

// Stored test counts and the sorted distinct test types.
export function summaryFacts(summaries: V2Summary[]): {
    passed: number
    total: number
    types: string[]
} {
    const facts = { passed: 0, total: 0 }
    const types = new Set<string>()
    for (const summary of summaries) {
        facts.passed += summary.passed_tests
        facts.total += summary.total_tests
        types.add(summary.test_type)
    }
    return { ...facts, types: [...types].sort() }
}

export function phaseCards(overview: V2Overview): PhaseCardData[] {
    const cards: PhaseCardData[] = overview.phases.map((phase) => {
        const summaries = overview.sources.filter((summary) => {
            return summary.phase_key === phase.key
        })
        return { phase, summaries }
    })
    const unassigned = overview.sources.filter((summary) => {
        return summary.phase_key === null
    })
    if (unassigned.length) cards.push({ phase: null, summaries: unassigned })
    return cards
}

// A summary whose analysis does not match its document counts as not loaded.
function matchedRecords(state: SummaryState | undefined): TestRecord[] | null {
    return state?.kind === 'loaded' && state.matched ? state.records : null
}

// The header verdict's rule, applied to one phase's summaries.
export function phaseVerdict(
    summaries: V2Summary[],
    states: ReadonlyMap<number, SummaryState>
): Verdict {
    let loaded = 0
    let failed = false
    for (const summary of summaries) {
        const records = matchedRecords(states.get(summary.summary_id))
        if (!records) continue
        loaded++
        failed ||= records.some(({ status }) => {
            return needsAttention(status)
        })
    }
    const verdict = reportVerdict(
        summaries.length,
        loaded,
        summaries.some(hasStoredAttention),
        failed
    )
    return verdict.status === 'success'
        ? { status: 'success', text: 'PASSED' }
        : verdict
}

export type PhaseCardView = {
    id: string
    title: string
    verdict: Verdict
    participants: string | null
    tests: { passed: number; total: number; types: string[] } | null
}

const UNASSIGNED_ANCHOR = 'unassigned-results'

function phaseTitle(phase: V2Phase | null): string {
    if (!phase) return 'Results without a recorded phase'
    return phase.name || `Phase ${phase.number}`
}

function participantText(phase: V2Phase, summaries: V2Summary[]): string {
    const members = participants(phase.groups, summaries)
    if (!members.hosts.length) return 'Participants not recorded'
    const label = countLabel(members.hosts.length, 'phase participant')
    return members.partial ? `At least ${label}` : label
}

export function phaseCardView(
    { phase, summaries }: PhaseCardData,
    states: ReadonlyMap<number, SummaryState>
): PhaseCardView {
    return {
        id: phase?.key ?? UNASSIGNED_ANCHOR,
        title: phaseTitle(phase),
        verdict: phaseVerdict(summaries, states),
        participants: phase && participantText(phase, summaries),
        tests: summaries.length > 0 ? summaryFacts(summaries) : null,
    }
}
