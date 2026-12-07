// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, test } from '@jest/globals'
import { readReportView, reportURL } from './screen_test_v2_state.js'
import type { V2Overview, V2Phase, V2Summary } from './screen_test_v2_types.js'

const PAGE = 'https://maestro.test/screentest/report/workflow/run'

function summary(
    summary_id: number,
    phase_key: string | null,
    test_type: string
): V2Summary {
    return {
        summary_id,
        phase_key,
        test_type,
        schema_version: '2.1.0',
        overall_passed: true,
        total_tests: 1,
        passed_tests: 1,
        group_key: 'group',
        flagged_results: [],
    }
}

function phase(key: string, name: string, number: number): V2Phase {
    return { key, name, number, groups: [{ hostnames: ['node-1'] }] }
}

const overview: V2Overview = {
    workflow_id: 'workflow',
    run_id: 'run',
    status: 'COMPLETED',
    started_at: null,
    completed_at: null,
    warnings: [],
    phases: [
        phase('phase-racks', 'racks', 1),
        phase('phase-2', '', 2),
        phase('phase-nodes', 'nodes', 3),
    ],
    sources: [
        summary(7, 'phase-racks', 'MNST'),
        summary(8, 'phase-2', 'SNST'),
        summary(9, 'phase-nodes', 'SNST'),
    ],
    artifacts: [],
}

function read(query: string) {
    return readReportView(new URL(`${PAGE}?${query}`), overview)
}

const SELECTION = 'report_source=7&report_path=/results/tests/0'

describe('readReportView', () => {
    test('an empty query opens the defaults without a rejection', () => {
        expect(read('')).toEqual({
            test: '',
            node: '',
            status: '',
            source: 0,
            path: '',
            scope: '',
            nodes: 'failed',
            expanded: false,
            reasoning: false,
            metric_query: '',
            metric_mode: 'criteria',
            metric_page: 1,
            artifact: '',
            configuration: false,
            settings: false,
        })
    })

    test('decodes every field kind', () => {
        const view = read(
            'report_test=suite&report_nodes=all&report_metric_mode=all&report_metric_page=3&report_configuration=1'
        )
        expect(view).toMatchObject({
            test: 'suite',
            nodes: 'all',
            metric_mode: 'all',
            metric_page: 3,
            configuration: true,
        })
        expect(view.rejection).toBeUndefined()
    })

    test.each([
        ['an unknown choice', 'report_nodes=attention', 'nodes'],
        ['a repeated field', 'report_test=a&report_test=b', 'test'],
        ['an overlong text', `report_test=${'x'.repeat(4097)}`, 'test'],
        ['a non-binary flag', 'report_settings=true', 'settings'],
        ['page zero', 'report_metric_page=0', 'metric_page'],
        [
            'an unsafe page',
            'report_metric_page=9007199254740992',
            'metric_page',
        ],
        ['a malformed artifact', 'report_artifact=x1', 'artifact'],
        ['an artifact without an ID', 'report_artifact=s0', 'artifact'],
    ])('%s falls back to its default', (_name, query, key) => {
        const view = read(query)
        expect(view.rejection).toBe(`Invalid report link (${key}).`)
        expect(view).toMatchObject({
            test: '',
            nodes: 'failed',
            metric_page: 1,
            settings: false,
            artifact: '',
        })
    })

    test.each(['s9', 'a12'])('keeps the artifact pointer %s', (artifact) => {
        const view = read(`report_artifact=${artifact}`)
        expect(view.artifact).toBe(artifact)
        expect(view.rejection).toBeUndefined()
    })

    test('keeps a selection of a current result and its host entry', () => {
        const view = read(
            `${SELECTION}/subtests/1&report_scope=/results/tests/0/subtests/1/per_host_results/2&report_expanded=1`
        )
        expect(view).toMatchObject({
            source: 7,
            path: '/results/tests/0/subtests/1',
            scope: '/results/tests/0/subtests/1/per_host_results/2',
            expanded: true,
        })
        expect(view.rejection).toBeUndefined()
    })

    test.each([
        ['a malformed path', `${SELECTION}/x`, 'path'],
        [
            'a scope outside the path',
            `${SELECTION}&report_scope=/results/tests/1/per_host_results/0`,
            'scope',
        ],
        [
            'a scope that is not a host entry',
            `${SELECTION}&report_scope=/results/tests/0/subtests/0`,
            'scope',
        ],
        ['a source without a path', 'report_source=7', 'selection'],
        ['an expansion without a source', 'report_expanded=1', 'selection'],
        ['reasoning without a source', 'report_reasoning=1', 'selection'],
        ['a zero source', 'report_source=0', 'source'],
    ])('%s clears the selection', (_name, query, key) => {
        const view = read(`${query}&report_nodes=all`)
        expect(view).toMatchObject({
            source: 0,
            path: '',
            scope: '',
            expanded: false,
            reasoning: false,
            nodes: 'all',
            rejection: `Invalid report link (${key}).`,
        })
    })

    test('a summary outside this execution clears the selection and reports other invalid fields', () => {
        const query = SELECTION.replace('source=7', 'source=70')
        expect(read(`${query}&report_expanded=1&report_nodes=x`)).toMatchObject(
            {
                source: 0,
                path: '',
                expanded: false,
                nodes: 'failed',
                rejection: 'Invalid report link (nodes, source).',
            }
        )
    })
})

describe('reportURL', () => {
    test('writes only values that differ from their defaults', () => {
        const view = read('')
        const url = reportURL(new URL(`${PAGE}?keep=1#phase-2`), {
            ...view,
            test: 'suite',
            nodes: 'all',
            metric_page: 2,
            expanded: false,
            configuration: true,
        })
        expect(url.search).toBe(
            '?keep=1&report_test=suite&report_nodes=all&report_metric_page=2&report_configuration=1'
        )
        expect(url.hash).toBe('#phase-2')
    })

    test('removes fields that return to their defaults', () => {
        const url = reportURL(
            new URL(
                `${PAGE}?report_nodes=all&report_metric_page=2&report_source=7`
            ),
            read('')
        )
        expect(url.search).toBe('')
    })

    test('a written view reads back unchanged', () => {
        const view = read(
            `${SELECTION}&report_reasoning=1&report_metric_mode=all&report_artifact=s7`
        )
        expect(
            readReportView(reportURL(new URL(PAGE), view), overview)
        ).toEqual(view)
    })
})
