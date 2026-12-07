// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import {
    afterEach,
    beforeEach,
    describe,
    expect,
    jest,
    test,
} from '@jest/globals'
import {
    headerFacts,
    loadedSummary,
    participants,
    phaseCards,
    phaseCardView,
    summaryFacts,
    phaseVerdict,
    reportVerdict,
} from './screen_test_v2_adapter.js'
import { failureAction, readOverview } from './screen_test_v2_api.js'
import type {
    ResultsDocument,
    SummaryState,
    V2Analysis,
    V2Overview,
    V2Summary,
} from './screen_test_v2_types.js'

const document: ResultsDocument = {
    results: {
        tests: [
            {
                test_name: 'suite',
                status: 'FAIL',
                subtests: [
                    { test_name: 'repeat', status: 'PASS' },
                    { test_name: 'repeat', status: 'ERROR' },
                ],
            },
            { test_name: 'finish', status: 'SKIPPED' },
        ],
    },
}
const analysis: V2Analysis = {
    results: [
        { test_name: 'suite', stored_status: 'FAILED', overridden: false },
        { test_name: 'repeat', stored_status: 'PASSED', overridden: false },
        { test_name: 'repeat', stored_status: 'FAILED', overridden: false },
        { test_name: 'finish', stored_status: 'SKIPPED', overridden: false },
    ],
}
const summary: V2Summary = {
    summary_id: 1,
    phase_key: 'phase-1',
    test_type: 'SNST',
    schema_version: '2.1.0',
    overall_passed: false,
    total_tests: 4,
    passed_tests: 1,
    group_key: 'group',
    flagged_results: [{ position: 0 }, { position: 2 }],
}
const overview: V2Overview = {
    workflow_id: 'workflow',
    run_id: 'run',
    status: 'COMPLETED',
    started_at: null,
    completed_at: null,
    warnings: [],
    phases: [
        {
            key: 'phase-1',
            name: 'Phase 1',
            number: 1,
            groups: [{ hostnames: ['node-1', 'node-2', 'node-1'] }],
        },
    ],
    sources: [summary],
    artifacts: [],
}

describe('loadedSummary', () => {
    test.each([
        ['as recorded', false, 'FAILED', 'ERROR'],
        ['false positive', true, 'PASSED', 'PASS'],
        ['classification only', true, 'FAILED', 'ERROR'],
    ] as const)(
        '%s keeps nested duplicate tests in order',
        (_name, overridden, stored_status, expected) => {
            const data = structuredClone(analysis)
            Object.assign(data.results[2], { overridden, stored_status })
            const loaded = loadedSummary(document, data)
            expect(loaded.matched).toBe(true)
            expect(
                loaded.records.map((r) => {
                    return r.status
                })
            ).toEqual(['FAIL', 'PASS', expected, 'SKIPPED'])
        }
    )

    test.each(['name', 'missing', 'extra'])(
        'a %s mismatch cannot attach analysis',
        (mismatch) => {
            const data = structuredClone(analysis)
            if (mismatch === 'name') data.results[0].test_name = 'different'
            if (mismatch === 'missing') data.results.pop()
            if (mismatch === 'extra') data.results.push({ ...data.results[0] })
            const loaded = loadedSummary(document, data)
            expect(loaded.matched).toBe(false)
            expect(
                loaded.records.map((r) => {
                    return [r.status, r.analysis]
                })
            ).toEqual([
                ['FAIL', null],
                ['PASS', null],
                ['ERROR', null],
                ['SKIPPED', null],
            ])
        }
    )

    test('an empty summary loads without a failure', () => {
        const loaded = loadedSummary(
            {
                results: { tests: [] },
            },
            { ...analysis, results: [] }
        )
        expect(loaded).toMatchObject({ matched: true, records: [] })
    })

    test.each([undefined, null])(
        'a missing tests list fails to load (%s)',
        (tests) => {
            const malformed = {
                results: { tests },
            } as unknown as ResultsDocument
            expect(() => {
                loadedSummary(malformed, analysis)
            }).toThrow(TypeError)
            try {
                loadedSummary(malformed, analysis)
            } catch (error) {
                expect(failureAction(error)).toBe('retry')
            }
        }
    )
})

describe('headerFacts', () => {
    test('counts failed loads without hiding tests whose evidence is pending', () => {
        const sources = [1, 2, 3, 4, 5].map((summary_id) => {
            return { ...summary, summary_id }
        })
        const states: ReadonlyMap<number, SummaryState> = new Map<
            number,
            SummaryState
        >([
            [2, { kind: 'loading' }],
            [3, { kind: 'error', message: 'unavailable', action: 'retry' }],
            [4, loadedSummary(document, { ...analysis, results: [] })],
            [5, loadedSummary(document, analysis)],
        ])
        const facts = headerFacts({ ...overview, sources }, states)
        expect(facts).toMatchObject({
            passed: 5,
            total: 20,
            summaryCount: 5,
            nodeCount: 2,
            loaded: 1,
            unavailable: 2,
            storedAttention: 8,
            attentionByStatus: [
                ['FAIL', 1],
                ['ERROR', 1],
            ],
        })
    })

    test('orders all failure statuses and counts overrides without losing unknown statuses', () => {
        const statuses = [
            'FUTURE_STATUS',
            'ABORTED',
            'ERROR',
            'FAIL',
            'TIMEOUT',
            'PASS',
            'SKIPPED',
        ]
        const results = {
            results: {
                tests: statuses.map((status) => {
                    return { test_name: status, status }
                }),
            },
        }
        const data = {
            ...analysis,
            results: statuses.map((test_name) => {
                return {
                    test_name,
                    stored_status: 'FAILED',
                    overridden: test_name === 'ERROR',
                }
            }),
        }
        const facts = headerFacts(
            { ...overview, sources: [{ ...summary, total_tests: 7 }] },
            new Map([[1, loadedSummary(results, data)]])
        )
        expect(facts.attentionByStatus).toEqual([
            ['FAIL', 1],
            ['ERROR', 1],
            ['TIMEOUT', 1],
            ['ABORTED', 1],
            ['FUTURE_STATUS', 1],
        ])
        expect(facts.overriddenCount).toBe(1)
    })
})

describe('reportVerdict', () => {
    test.each([
        [0, 0, false, false, 'unknown', 'NO RESULTS RECORDED'],
        [1, 0, false, false, 'unknown', 'RESULTS NOT LOADED'],
        [1, 1, false, false, 'success', 'ALL PASSED'],
        [1, 0, true, false, 'danger', 'FAILED'],
        [1, 1, true, false, 'danger', 'FAILED'],
        [2, 1, false, true, 'danger', 'FAILED'],
    ] as const)(
        '%i summaries, %i loaded, recorded failure %s, effective failure %s',
        (count, loaded, recorded, effective, status, text) => {
            expect(reportVerdict(count, loaded, recorded, effective)).toEqual({
                status,
                text,
            })
        }
    )
})

describe('participants', () => {
    test('lists each host once', () => {
        expect(participants(overview.phases[0].groups, [summary])).toEqual({
            hosts: ['node-1', 'node-2'],
            partial: false,
        })
    })

    test.each([
        [
            'a group without hostnames',
            [{ hostnames: ['node-1'] }, { hostnames: [] }],
            [summary],
        ],
        [
            'a summary without a group',
            [{ hostnames: ['node-1'] }],
            [summary, { ...summary, summary_id: 2, group_key: null }],
        ],
    ])('%s makes the hosts a floor', (_name, groups, summaries) => {
        expect(participants(groups, summaries)).toEqual({
            hosts: ['node-1'],
            partial: true,
        })
    })

    test('no groups record no hosts', () => {
        expect(participants([], [])).toEqual({ hosts: [], partial: false })
    })
})

describe('phaseCards', () => {
    const phases = [
        { ...overview.phases[0], key: 'phase-a' },
        { ...overview.phases[0], key: 'phase-b', number: 2 },
    ]

    test('groups summaries by phase in phase order, unassigned last', () => {
        const sources = [
            { ...summary, summary_id: 1, phase_key: 'phase-b' },
            { ...summary, summary_id: 2, phase_key: null },
            { ...summary, summary_id: 3, phase_key: 'phase-a' },
            { ...summary, summary_id: 4, phase_key: 'phase-b' },
        ]
        expect(
            phaseCards({ ...overview, phases, sources }).map((card) => {
                return [
                    card.phase?.key ?? null,
                    card.summaries.map((source) => {
                        return source.summary_id
                    }),
                ]
            })
        ).toEqual([
            ['phase-a', [3]],
            ['phase-b', [1, 4]],
            [null, [2]],
        ])
    })

    test('a phase without summaries keeps its card', () => {
        expect(phaseCards({ ...overview, phases, sources: [] })).toEqual([
            { phase: phases[0], summaries: [] },
            { phase: phases[1], summaries: [] },
        ])
    })
})

describe('summaryFacts', () => {
    test('adds up stored counts and lists each test type once, in order', () => {
        const sources = [
            {
                ...summary,
                test_type: 'SNST',
                passed_tests: 13,
                total_tests: 14,
            },
            { ...summary, test_type: 'MNST', passed_tests: 1, total_tests: 1 },
            {
                ...summary,
                test_type: 'SNST',
                passed_tests: 14,
                total_tests: 14,
            },
        ]
        expect(summaryFacts(sources)).toEqual({
            passed: 28,
            total: 29,
            types: ['MNST', 'SNST'],
        })
    })

    test('no summaries have no counts or types', () => {
        expect(summaryFacts([])).toEqual({
            passed: 0,
            total: 0,
            types: [],
        })
    })
})

describe('phaseVerdict', () => {
    const passing = {
        ...summary,
        overall_passed: true,
        passed_tests: 4,
        flagged_results: [],
    }
    const passed = loadedSummary(
        {
            ...document,
            results: { tests: [{ test_name: 'a', status: 'PASS' }] },
        },
        {
            ...analysis,
            results: [
                { test_name: 'a', stored_status: 'PASSED', overridden: false },
            ],
        }
    )
    const overridden = loadedSummary(
        {
            ...document,
            results: { tests: [{ test_name: 'a', status: 'FAIL' }] },
        },
        {
            ...analysis,
            results: [
                { test_name: 'a', stored_status: 'PASSED', overridden: true },
            ],
        }
    )
    const unmatched = loadedSummary(document, { ...analysis, results: [] })

    test.each([
        ['not requested', passing, undefined, 'unknown', 'RESULTS NOT LOADED'],
        [
            'loading',
            passing,
            { kind: 'loading' },
            'unknown',
            'RESULTS NOT LOADED',
        ],
        [
            'unavailable',
            passing,
            { kind: 'error', message: 'unavailable', action: 'retry' },
            'unknown',
            'RESULTS NOT LOADED',
        ],
        ['unmatched', passing, unmatched, 'unknown', 'RESULTS NOT LOADED'],
        ['stored as failed', summary, undefined, 'danger', 'FAILED'],
        ['passed', passing, passed, 'success', 'PASSED'],
        ['passed by override', passing, overridden, 'success', 'PASSED'],
        [
            'failed by the producer',
            passing,
            loadedSummary(document, analysis),
            'danger',
            'FAILED',
        ],
    ] as const)(
        'a phase whose summary is %s',
        (_name, source, state, status, text) => {
            const states = new Map<number, SummaryState>()
            if (state) states.set(source.summary_id, state)
            expect(phaseVerdict([source], states)).toEqual({ status, text })
        }
    )

    test('every summary must load before a phase passes', () => {
        const second = { ...passing, summary_id: 2 }
        const states = new Map([[1, passed]])
        expect(phaseVerdict([passing, second], states).text).toBe(
            'RESULTS NOT LOADED'
        )
        states.set(2, passed)
        expect(phaseVerdict([passing, second], states).text).toBe('PASSED')
    })

    test('a phase without summaries records no results', () => {
        expect(phaseVerdict([], new Map())).toEqual({
            status: 'unknown',
            text: 'NO RESULTS RECORDED',
        })
    })

    test('the header counts only recorded phases that failed', () => {
        const phases = [
            { ...overview.phases[0], key: 'phase-a' },
            { ...overview.phases[0], key: 'phase-b' },
            { ...overview.phases[0], key: 'phase-c' },
        ]
        const sources = [
            { ...summary, summary_id: 1, phase_key: 'phase-a' },
            { ...passing, summary_id: 2, phase_key: 'phase-b' },
            { ...summary, summary_id: 3, phase_key: null },
        ]
        const facts = headerFacts({ ...overview, phases, sources }, new Map())
        expect(facts.failedPhases).toBe(1)
    })
})

describe('phaseCardView', () => {
    const phase = overview.phases[0]
    const previous = Object.getOwnPropertyDescriptor(globalThis, 'window')
    beforeEach(() => {
        Object.defineProperty(globalThis, 'window', {
            configurable: true,
            value: {
                maestro: {
                    pluralize: function pluralize(noun: string, count: number) {
                        return count === 1 ? noun : `${noun}s`
                    },
                },
            },
        })
    })
    afterEach(() => {
        if (previous) Object.defineProperty(globalThis, 'window', previous)
        else Reflect.deleteProperty(globalThis, 'window')
    })

    test('a recorded phase shows its participants and stored counts', () => {
        expect(
            phaseCardView({ phase, summaries: [summary] }, new Map())
        ).toEqual({
            id: 'phase-1',
            title: 'Phase 1',
            verdict: { status: 'danger', text: 'FAILED' },
            participants: '2 phase participants',
            tests: { passed: 1, total: 4, types: ['SNST'] },
        })
    })

    test('a phase without a name is titled by its number', () => {
        const unnamed = { ...phase, name: '', number: 2 }
        expect(
            phaseCardView({ phase: unnamed, summaries: [summary] }, new Map())
                .title
        ).toBe('Phase 2')
    })

    test.each([
        ['no recorded hosts', [{ hostnames: [] }], 'Participants not recorded'],
        [
            'a group without hostnames',
            [{ hostnames: ['node-1'] }, { hostnames: [] }],
            'At least 1 phase participant',
        ],
    ])('%s', (_name, groups, text) => {
        expect(
            phaseCardView(
                { phase: { ...phase, groups }, summaries: [summary] },
                new Map()
            ).participants
        ).toBe(text)
    })

    test('results without a phase share one anchor and record no participants', () => {
        const view = phaseCardView(
            { phase: null, summaries: [summary] },
            new Map()
        )
        expect(view).toMatchObject({
            id: 'unassigned-results',
            title: 'Results without a recorded phase',
            participants: null,
        })
    })

    test('a phase without summaries has no test counts', () => {
        expect(
            phaseCardView({ phase, summaries: [] }, new Map())
        ).toMatchObject({
            verdict: { status: 'unknown', text: 'NO RESULTS RECORDED' },
            tests: null,
        })
    })
})

describe('failureAction', () => {
    const fetchReport = jest.fn<typeof fetch>()
    const previous = Object.getOwnPropertyDescriptor(globalThis, 'window')
    beforeEach(() => {
        fetchReport.mockReset()
        Object.defineProperty(globalThis, 'window', {
            configurable: true,
            value: { maestro: { fetch: fetchReport } },
        })
    })
    afterEach(() => {
        if (previous) Object.defineProperty(globalThis, 'window', previous)
        else Reflect.deleteProperty(globalThis, 'window')
    })

    test.each([
        [403, null],
        [404, 'reload'],
        [422, null],
        [502, 'retry'],
    ] as const)('HTTP %i offers %s', async (status, action) => {
        fetchReport.mockResolvedValue(
            new Response('Request failed', { status })
        )
        await expect(
            readOverview(overview, new AbortController().signal).catch(
                failureAction
            )
        ).resolves.toBe(action)
    })

    test('network failures remain retryable', () => {
        expect(failureAction(new Error('network failure'))).toBe('retry')
    })
})
