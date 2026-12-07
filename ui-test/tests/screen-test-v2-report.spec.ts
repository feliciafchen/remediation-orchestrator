// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { Page } from '@playwright/test'
import { expectPageHeader } from '@/utils/assertions'
import { withExpectedConsoleErrors } from '@/utils/expect-console-errors'
import { expect, takeScreenshot, test } from '@/utils/fixtures'

type ReportFixture = {
    WORKFLOW_ID: string
    RUN_ID: string
    SUMMARY_IDS: number[]
    PHASE_SUMMARY_IDS: Record<string, number[]>
    FAILED_SUMMARY_IDS: number[]
}

function seededReport(
    testData: Record<string, string>,
    variant: string
): ReportFixture {
    return {
        WORKFLOW_ID: testData[`${variant}_WORKFLOW_ID`],
        RUN_ID: testData[`${variant}_RUN_ID`],
        SUMMARY_IDS: JSON.parse(testData[`${variant}_SUMMARY_IDS`]) as number[],
        PHASE_SUMMARY_IDS: JSON.parse(
            testData[`${variant}_PHASE_SUMMARY_IDS`]
        ) as Record<string, number[]>,
        FAILED_SUMMARY_IDS: JSON.parse(
            testData[`${variant}_FAILED_SUMMARY_IDS`]
        ) as number[],
    }
}

function reportURL(report: ReportFixture, suffix = ''): string {
    return `/screen-test/report-v2/${report.WORKFLOW_ID}?runID=${report.RUN_ID}&tenant=default${suffix}`
}

async function openReport(
    page: Page,
    report: ReportFixture,
    suffix = ''
): Promise<void> {
    await page.goto(reportURL(report, suffix))
    await expectPageHeader(page)
}

function phaseCard(page: Page, title: string) {
    return page.getByRole('region', { name: title, exact: true })
}

function isOverview(report: ReportFixture): (url: URL) => boolean {
    return function isOverviewURL(url) {
        return (
            url.pathname ===
            `/api/v1/screen-test/runs/${report.WORKFLOW_ID}/report-overview`
        )
    }
}

// Steps alter the real response instead of seeding a fixture for each state.
async function alterJSON<T>(
    page: Page,
    match: (url: URL) => boolean,
    change: (body: T) => void
): Promise<void> {
    await page.route(match, async function changeResponse(route) {
        const response = await route.fetch()
        const body = (await response.json()) as T
        change(body)
        await route.fulfill({ response, json: body })
    })
}

function matchesURL(match: (url: URL) => boolean) {
    return function matchesRead(read: { url(): string }) {
        return match(new URL(read.url()))
    }
}

async function holdReads(
    page: Page,
    match: (url: URL) => boolean
): Promise<() => void> {
    const gate = Promise.withResolvers<void>()
    // Falling back lets a handler registered earlier, such as alterJSON's,
    // still change the held response.
    await page.route(match, async function holdUntilRelease(route) {
        await gate.promise
        await route.fallback()
    })
    return gate.resolve
}

async function alterOverview(
    page: Page,
    report: ReportFixture,
    change: (overview: Record<string, unknown>) => void
): Promise<void> {
    await alterJSON(page, isOverview(report), change)
}

const SOURCE_READS = {
    document: /^\/screen-test\/results\/(\d+)\/json$/,
    data: /^\/api\/v1\/screen-test\/summaries\/(\d+)\/report-data$/,
}

function isSourceRead(
    kind: keyof typeof SOURCE_READS,
    id?: number
): (url: URL) => boolean {
    return function isSourceReadURL(url) {
        const match = SOURCE_READS[kind].exec(url.pathname)
        return match !== null && (id === undefined || Number(match[1]) === id)
    }
}

// Resolves once each listed read of each summary has finished, body included.
async function sourceResponses(
    page: Page,
    ids: readonly number[],
    kinds: readonly (keyof typeof SOURCE_READS)[] = ['document', 'data']
): Promise<void> {
    await Promise.all(
        ids.flatMap((id) => {
            return kinds.map(async function finished(kind) {
                const response = await page.waitForResponse(
                    matchesURL(isSourceRead(kind, id))
                )
                const failure = await response.finished()
                if (failure) throw failure
            })
        })
    )
}

function recordSourceReads(page: Page): { reads: string[]; stop: () => void } {
    const reads: string[] = []
    function record(request: { url(): string }): void {
        const url = new URL(request.url())
        for (const kind of ['document', 'data'] as const) {
            const id = SOURCE_READS[kind].exec(url.pathname)?.[1]
            if (id !== undefined) reads.push(`${kind} ${id}`)
        }
    }
    page.on('request', record)
    return {
        reads,
        stop: function stop() {
            page.off('request', record)
        },
    }
}

function overviewSource(overview: Record<string, unknown>, summaryID: number) {
    const sources = overview.sources as {
        summary_id: number
        phase_key: string | null
        group_key: string | null
        overall_passed: boolean
        flagged_results: { position: number; test_name: string }[]
    }[]
    const source = sources.find((source) => {
        return source.summary_id === summaryID
    })
    if (!source)
        throw new Error(`Fixture summary ${summaryID} was not returned.`)
    return source
}

type ReportData = {
    results: {
        test_name: string
        stored_status: string
        overridden: boolean
    }[]
}

type SourceDocument = {
    result_summary: { overall_status: string }
    results: { tests: { status: string }[] }
}

test('v2 report shows the execution header and preserves section navigation', async ({
    page,
    context,
    testData,
}, testInfo) => {
    const mixed = seededReport(testData, 'MIXED')
    const summary = page.getByTestId('report-summary-card')
    const verdict = page.getByTestId('report-verdict')
    function fact(id: string) {
        return summary.getByTestId(id)
    }

    await test.step('opens the recorded execution', async () => {
        await openReport(page, mixed)
        await expect(summary).toContainText(
            `${mixed.WORKFLOW_ID} · ${mixed.RUN_ID}`
        )
        await expect
            .soft(fact('report-workflow-status'))
            .toContainText('COMPLETED')
    })

    await test.step('summarizes a mixed execution', async () => {
        await expect(verdict).toHaveText('FAILED')
        await expect.soft(summary).not.toContainText(/stored/i)
        await expect.soft(verdict).not.toContainText(/stored/i)
        await expect
            .soft(fact('report-summary-results'))
            .toHaveText(/^Report summary\s*506 \/ 511 tests passed$/)
        await expect
            .soft(fact('report-summary-phases'))
            .toHaveText(/^Phase results\s*3 phases\s*2 failed$/)
        await expect
            .soft(fact('report-summary-nodes'))
            .toHaveText(
                /^Participating nodes\s*36 nodes\s*Recorded group membership$/
            )
        await expect
            .soft(fact('report-workflow-status'))
            .toHaveText(
                /^Workflow status\s*COMPLETED\s*Started: 2026-10-20 08:30:00\s*Finished: 2026-10-20 09:10:00\s*Duration: 40m 0s\s*Schema 2\.1\.0$/,
                { useInnerText: true }
            )
    })

    await test.step('section links reach their sections', async () => {
        const navigation = page.getByRole('navigation', {
            name: 'Report sections',
        })
        const size = page.viewportSize()
        // Short enough that every section starts below the fold.
        await page.setViewportSize({ width: 1200, height: 300 })
        for (const [link, heading, fragment] of [
            ['Results', 'Results', /#results$/],
            ['Artifacts 66', 'Artifacts', /#artifacts$/],
            [
                'Workflow configuration',
                'Workflow configuration',
                /#configuration$/,
            ],
        ] as const) {
            const target = page.getByRole('heading', {
                level: 2,
                name: heading,
            })
            await openReport(page, mixed)
            await expect(target).toBeAttached()
            await expect(target).not.toBeInViewport()
            await navigation
                .getByRole('link', { name: link, exact: true })
                .click()
            await expect(page).toHaveURL(fragment)
            await expect(target).toBeInViewport()
        }
        await page.reload()
        await expect(
            page.getByRole('heading', {
                level: 2,
                name: 'Workflow configuration',
            })
        ).toBeInViewport()
        if (size !== null) {
            await page.setViewportSize(size)
        }
    })

    await takeScreenshot(page, testInfo, 'v2-report-header')

    await test.step('copies the report link', async () => {
        await context.grantPermissions(['clipboard-read', 'clipboard-write'])
        const url = page.url()
        await page.getByText('Copy report link', { exact: true }).click()
        await expect
            .poll(async () => {
                return page.evaluate(() => {
                    return navigator.clipboard.readText()
                })
            })
            .toBe(url)
    })

    await test.step('an execution with no stored results has no verdict', async () => {
        await openReport(page, seededReport(testData, 'NO_RESULTS'))
        await expect(verdict).toHaveText('NO RESULTS RECORDED')
        await expect
            .soft(fact('report-summary-results'))
            .toContainText('No results recorded')
        await expect
            .soft(fact('report-summary-nodes'))
            .toHaveText(/^Participating nodes\s*Not recorded$/)
        await expect
            .soft(fact('report-workflow-status'))
            .toContainText('Schema not recorded')
        await expect.soft(fact('report-summary-attention')).toHaveCount(0)
    })

    await test.step('a not-started execution shows its warnings, status and start', async () => {
        await alterOverview(page, mixed, (overview) => {
            overview.warnings = ['Recorded results may be partial.']
            overview.status = 'NOT_STARTED'
            overview.started_at = null
        })
        await openReport(page, mixed)
        await expect(summary.getByTestId('report-warning')).toHaveText([
            'Recorded results may be partial.',
        ])
        await expect
            .soft(fact('report-workflow-status'))
            .toContainText('PENDING')
        await expect
            .soft(fact('report-workflow-status'))
            .toContainText('Not recorded')
        await expect
            .soft(fact('report-workflow-status'))
            .toContainText('Not finished')
        await expect
            .soft(fact('report-workflow-status'))
            .not.toContainText('Duration:')
        await page.unrouteAll()
    })

    await test.step('a finished execution without timestamps has no duration', async () => {
        for (const missing of ['started_at', 'completed_at']) {
            await alterOverview(page, mixed, (overview) => {
                overview[missing] = null
            })
            await openReport(page, mixed)
            await expect(fact('report-workflow-status')).toContainText(
                'Duration: Not recorded'
            )
            await page.unrouteAll()
        }
    })

    await test.step('a source stored without a group makes the node total a floor', async () => {
        await openReport(page, seededReport(testData, 'UNGROUPED_SOURCE'))
        await expect(fact('report-summary-nodes')).toHaveText(
            /^Participating nodes\s*At least 18 nodes\s*Some membership was not recorded$/
        )
    })

    await test.step('a group without hosts makes the node total a floor', async () => {
        await alterOverview(page, mixed, (overview) => {
            const [phase] = overview.phases as {
                groups: { key: string; hostnames: string[] }[]
            }[]
            phase.groups.push({ key: 'unrecorded', hostnames: [] })
        })
        await openReport(page, mixed)
        await expect(fact('report-summary-nodes')).toHaveText(
            /^Participating nodes\s*At least 36 nodes\s*Some membership was not recorded$/
        )
        await expect
            .soft(phaseCard(page, 'Single node'))
            .toContainText('At least 36 phase participants')
        await page.unrouteAll()
    })

    await test.step('a phase without groups makes the node total a floor once the execution ends', async () => {
        const exact =
            /^Participating nodes\s*36 nodes\s*Recorded group membership$/
        const floor =
            /^Participating nodes\s*At least 36 nodes\s*Some membership was not recorded$/
        for (const [status, expected, timingCount] of [
            ['NOT_STARTED', exact, 0],
            ['RUNNING', exact, 0],
            ['FAILED', floor, 1],
            ['COMPLETED', floor, 1],
        ] as const) {
            await alterOverview(page, mixed, (overview) => {
                overview.status = status
                ;(overview.phases as { groups: unknown[] }[]).push({
                    groups: [],
                })
            })
            await openReport(page, mixed)
            await expect
                .soft(fact('report-summary-nodes'), status)
                .toHaveText(expected)
            for (const label of [/^Duration:/, /^Finished:/]) {
                await expect(
                    fact('report-workflow-status').getByText(label)
                ).toHaveCount(timingCount)
            }
            await page.unrouteAll()
        }
    })

    await test.step('shows the server message and retries a failed request', async () => {
        for (const [status, contentType, body, message] of [
            [404, 'text/plain', 'Run not found\n', 'Run not found'],
            [500, 'text/plain', '', 'Report request failed (500).'],
            [
                401,
                'application/json',
                '{"error":"unauthorized"}',
                'Report request failed (401).',
            ],
        ] as const) {
            await page.route(isOverview(mixed), async (route) => {
                await route.fulfill({ status, contentType, body })
            })
            await withExpectedConsoleErrors(
                page,
                async () => {
                    await openReport(page, mixed)
                    await expect(
                        page.getByTestId('report-error')
                    ).toContainText(
                        `Could not load the execution overview. ${message}`
                    )
                },
                { expectedErrors: [new RegExp(`status of ${status}`)] }
            )
            await page.unrouteAll()
        }
        await page.getByText('Retry', { exact: true }).click()
        await expect(summary).toBeVisible()
    })
})

test('v2 report loads each source with its stored analysis and counts what needs attention', async ({
    page,
    testData,
}) => {
    const mixed = seededReport(testData, 'MIXED')
    const passed = seededReport(testData, 'ALL_PASSED')
    const singleNode = mixed.PHASE_SUMMARY_IDS['Single node']
    const failedNodes = mixed.FAILED_SUMMARY_IDS.filter((id) => {
        return singleNode.includes(id)
    })
    const [single] = failedNodes
    const [workload] = mixed.PHASE_SUMMARY_IDS.Workload
    const attention = page.getByTestId('report-summary-attention')
    const verdict = page.getByTestId('report-verdict')
    const notice = page.getByTestId('report-source-notice')
    const phases = page.getByTestId('report-summary-phases')
    const firstPhase = phaseCard(page, 'Single node')
    const phaseVerdict = firstPhase.getByTestId('phase-verdict')
    const singleMissing =
        /^Failed tests\s*5 tests\s*4 FAIL · 1 of 41 summaries failed to load$/

    await test.step('reads each source once and counts statuses as they load', async () => {
        for (const testCase of [
            {
                name: 'both source reads run in parallel',
                report: passed,
                held: ['document', 'data'],
                holdsOneSource: false,
                whilePending: /^Failed tests\s*Not known$/,
                settled: /^Failed tests\s*None$/,
                changeOverview: null,
                beforeVerdict: 'RESULTS NOT LOADED',
                afterVerdict: 'ALL PASSED',
                phasesWhilePending: /^Phase results\s*3 phases$/,
                firstPhaseWhilePending: 'RESULTS NOT LOADED',
                firstPhaseSettled: 'PASSED',
            },
            {
                name: 'a document alone cannot settle its source',
                report: passed,
                held: ['data'],
                holdsOneSource: true,
                whilePending: /^Failed tests\s*Not known$/,
                settled: /^Failed tests\s*None$/,
                changeOverview: null,
                beforeVerdict: 'RESULTS NOT LOADED',
                afterVerdict: 'ALL PASSED',
                phasesWhilePending: /^Phase results\s*3 phases$/,
                firstPhaseWhilePending: 'RESULTS NOT LOADED',
                firstPhaseSettled: 'PASSED',
            },
            {
                name: 'a recorded summary failure remains visible',
                report: passed,
                held: ['data'],
                holdsOneSource: true,
                whilePending: /^Failed tests\s*Not known$/,
                settled: /^Failed tests\s*Reported failure$/,
                changeOverview: function failedSource(
                    overview: Record<string, unknown>
                ) {
                    overviewSource(
                        overview,
                        passed.SUMMARY_IDS[0]
                    ).overall_passed = false
                },
                beforeVerdict: 'FAILED',
                afterVerdict: 'FAILED',
                phasesWhilePending: /^Phase results\s*3 phases\s*1 failed$/,
                firstPhaseWhilePending: 'FAILED',
                firstPhaseSettled: 'FAILED',
            },
            {
                name: 'a flagged result remains visible while its document loads',
                report: passed,
                held: ['document'],
                holdsOneSource: true,
                whilePending: /^Failed tests\s*1 test$/,
                settled: /^Failed tests\s*Reported failure$/,
                changeOverview: function flaggedResult(
                    overview: Record<string, unknown>
                ) {
                    overviewSource(
                        overview,
                        passed.SUMMARY_IDS[0]
                    ).flagged_results.push({
                        position: 0,
                        test_name: 'flagged',
                    })
                },
                beforeVerdict: 'FAILED',
                afterVerdict: 'FAILED',
                phasesWhilePending: /^Phase results\s*3 phases\s*1 failed$/,
                firstPhaseWhilePending: 'FAILED',
                firstPhaseSettled: 'FAILED',
            },
        ] as const) {
            await test.step(testCase.name, async () => {
                const { report } = testCase
                const ids = report.SUMMARY_IDS
                if (testCase.changeOverview)
                    await alterOverview(page, report, testCase.changeOverview)
                const originalResponse = testCase.holdsOneSource
                    ? page.waitForResponse(
                          matchesURL(
                              isSourceRead(
                                  testCase.held[0] === 'data'
                                      ? 'document'
                                      : 'data',
                                  ids[0]
                              )
                          )
                      )
                    : null
                const { reads, stop } = recordSourceReads(page)
                const release = await holdReads(page, (url) => {
                    return testCase.held.some((kind) => {
                        return isSourceRead(
                            kind,
                            testCase.holdsOneSource ? ids[0] : undefined
                        )(url)
                    })
                })
                const arrived = Promise.all(
                    testCase.held.map((kind) => {
                        return page.waitForRequest(
                            matchesURL(isSourceRead(kind, ids[0]))
                        )
                    })
                )
                await openReport(page, report)
                await arrived
                if (originalResponse) await (await originalResponse).finished()
                await expect(attention).toHaveText(testCase.whilePending)
                await expect.soft(verdict).toHaveText(testCase.beforeVerdict)
                await expect
                    .soft(phases)
                    .toHaveText(testCase.phasesWhilePending)
                await expect
                    .soft(phaseVerdict)
                    .toHaveText(testCase.firstPhaseWhilePending)
                const settled = sourceResponses(
                    page,
                    testCase.holdsOneSource ? [ids[0]] : ids,
                    testCase.held
                )
                release()
                await settled
                await expect(attention).toHaveText(testCase.settled)
                await expect.soft(verdict).toHaveText(testCase.afterVerdict)
                await expect
                    .soft(phaseVerdict)
                    .toHaveText(testCase.firstPhaseSettled)
                await expect.soft(notice).toHaveCount(0)
                expect.soft(reads.toSorted()).toEqual(
                    ids
                        .flatMap((id) => {
                            return [`data ${id}`, `document ${id}`]
                        })
                        .toSorted()
                )
                stop()
                await page.unrouteAll()
            })
        }
    })

    await test.step('keeps recorded failure statuses and flags unknown statuses', async () => {
        await alterJSON<SourceDocument>(
            page,
            isSourceRead('document', single),
            (body) => {
                const tests = body.results.tests
                tests[1].status = 'ERROR'
                tests[2].status = 'TIMEOUT'
                tests[3].status = 'ABORTED'
                tests[4].status = 'SKIPPED'
            }
        )
        await openReport(page, mixed)
        await expect(attention).toHaveText(
            /^Failed tests\s*7 tests\s*4 FAIL · 1 ERROR · 1 TIMEOUT · 1 ABORTED$/
        )
        await page.unrouteAll()
        await alterJSON<SourceDocument>(
            page,
            isSourceRead('document', single),
            (body) => {
                body.results.tests[1].status = 'FUTURE_STATUS'
            }
        )
        await openReport(page, mixed)
        await expect(attention).toHaveText(
            /^Failed tests\s*5 tests\s*4 FAIL · 1 FUTURE_STATUS$/
        )
        await page.unrouteAll()
        for (const id of mixed.FAILED_SUMMARY_IDS)
            await alterJSON<SourceDocument>(
                page,
                isSourceRead('document', id),
                function timedOut(body) {
                    for (const result of body.results.tests)
                        if (result.status === 'FAIL') result.status = 'TIMEOUT'
                }
            )
        await openReport(page, mixed)
        await expect(attention).toHaveText(
            /^Failed tests\s*5 tests\s*5 TIMEOUT$/
        )
        await page.unrouteAll()
        await alterJSON<SourceDocument>(
            page,
            isSourceRead('document', passed.SUMMARY_IDS[0]),
            function erroredSummary(body) {
                body.result_summary.overall_status = 'ERROR'
            }
        )
        await openReport(page, passed)
        await expect(attention).toHaveText(/^Failed tests\s*None$/)
        await expect.soft(phases).toHaveText(/^Phase results\s*3 phases$/)
        await expect.soft(phaseVerdict).toHaveText('PASSED')
        await page.unrouteAll()
    })

    await test.step('only a false-positive override shows PASS, an overridden phase passes, and a classification keeps the producer status', async () => {
        await alterOverview(
            page,
            mixed,
            function overriddenSummaries(overview) {
                for (const id of failedNodes) {
                    const source = overviewSource(overview, id)
                    source.overall_passed = true
                    source.flagged_results = []
                }
            }
        )
        await alterJSON<SourceDocument>(
            page,
            isSourceRead('document', workload),
            (body) => {
                body.results.tests[1].status = 'TIMEOUT'
            }
        )
        for (const id of failedNodes)
            await alterJSON<ReportData>(
                page,
                isSourceRead('data', id),
                (body) => {
                    Object.assign(body.results[1], {
                        stored_status: 'PASSED',
                        overridden: true,
                    })
                }
            )
        await alterJSON<ReportData>(
            page,
            isSourceRead('data', workload),
            (body) => {
                body.results[1].overridden = true
            }
        )
        await openReport(page, mixed)
        await expect(attention).toHaveText(
            /^Failed tests\s*2 tests\s*1 FAIL · 1 TIMEOUT · 4 overridden results$/
        )
        await expect
            .soft(phases)
            .toHaveText(/^Phase results\s*3 phases\s*1 failed$/)
        await expect.soft(phaseVerdict).toHaveText('PASSED')
        await page.unrouteAll()
    })

    await test.step('an unmatched summary fails to load without a retry action', async () => {
        for (const change of [
            function changedTestName(body: ReportData) {
                body.results[0].test_name = 'changed producer test'
            },
            function missingStoredResult(body: ReportData) {
                body.results.pop()
            },
            function extraStoredResult(body: ReportData) {
                body.results.push({ ...body.results[0] })
            },
        ]) {
            await alterJSON<ReportData>(
                page,
                isSourceRead('data', single),
                change
            )
            await openReport(page, mixed)
            await expect(notice).toHaveText(
                `Could not load summary #${single}: its result document doesn't match the results parsed from it.`
            )
            await expect.soft(attention).toHaveText(singleMissing)
            for (const action of ['Retry', 'Reload report'])
                await expect
                    .soft(notice.getByText(action, { exact: true }))
                    .toHaveCount(0)
            await expect
                .soft(phases)
                .toHaveText(/^Phase results\s*3 phases\s*2 failed$/)
            await page.unrouteAll()
        }
    })

    await test.step('a failed read names its source and offers what can help', async () => {
        for (const [kind, status, body, action] of [
            [
                'document',
                404,
                'no result JSON available for this summary',
                'Reload report',
            ],
            ['data', 422, 'Report data is unavailable for this request.', ''],
            ['data', 502, 'Source document is unavailable.', 'Retry'],
            ['data', 0, 'Failed to fetch', 'Retry'],
        ] as const) {
            await page.unrouteAll()
            await page.route(isSourceRead(kind, single), async (route) => {
                if (status === 0) {
                    await route.abort('failed')
                    return
                }
                await route.fulfill({
                    status,
                    contentType: 'text/plain',
                    body: `${body}\n`,
                })
            })
            await withExpectedConsoleErrors(
                page,
                async () => {
                    await openReport(page, mixed)
                    await expect(notice).toHaveText(
                        `Could not load summary #${single}. ${body}${action}`
                    )
                },
                {
                    expectedErrors:
                        status === 0
                            ? [/net::ERR_FAILED/]
                            : [new RegExp(`status of ${status}`)],
                }
            )
            await expect.soft(attention).toHaveText(singleMissing)
            await expect.soft(verdict).toHaveText('FAILED')
            await expect
                .soft(phases)
                .toHaveText(/^Phase results\s*3 phases\s*2 failed$/)
            await expect.soft(phaseVerdict).toHaveText('FAILED')
            if (action === 'Retry') {
                await page.unrouteAll()
                // Only the retried document has a TIMEOUT, so the counts
                // below appear once that source has loaded.
                await alterJSON<SourceDocument>(
                    page,
                    isSourceRead('document', single),
                    function timedOut(body) {
                        body.results.tests[1].status = 'TIMEOUT'
                    }
                )
                const { reads, stop } = recordSourceReads(page)
                const release = await holdReads(
                    page,
                    isSourceRead('data', single)
                )
                const arrived = page.waitForRequest(
                    matchesURL(isSourceRead('data', single))
                )
                const retry = notice.getByText('Retry', { exact: true })
                const resultsHeading = page.getByRole('heading', {
                    name: 'Results',
                    exact: true,
                })
                await retry.focus()
                await retry.press('Enter')
                await arrived
                await expect(resultsHeading).toBeFocused()
                const focusTarget =
                    status === 0
                        ? page.getByText('Copy report link', { exact: true })
                        : resultsHeading
                if (status === 0) await focusTarget.focus()
                release()
                await expect(attention).toHaveText(
                    /^Failed tests\s*5 tests\s*4 FAIL · 1 TIMEOUT$/
                )
                await expect.soft(notice).toHaveCount(0)
                await expect.soft(focusTarget).toBeFocused()
                expect
                    .soft(reads.toSorted())
                    .toEqual([`data ${single}`, `document ${single}`])
                stop()
            }
        }
        await page.unrouteAll()
    })
})

test('v2 report groups sources into phase cards and restores shared report links', async ({
    page,
    testData,
}, testInfo) => {
    const mixed = seededReport(testData, 'MIXED')
    const [multiNode] = mixed.PHASE_SUMMARY_IDS['Multi node']
    const [workload] = mixed.PHASE_SUMMARY_IDS.Workload
    const size = page.viewportSize()
    await page.setViewportSize({ width: 1200, height: 300 })
    const singleCard = phaseCard(page, 'Single node')
    const workloadCard = phaseCard(page, 'Workload')
    const workloadVerdict = workloadCard.getByTestId('phase-verdict')
    const rejected = page.getByTestId('report-link-rejected')
    // null leaves a field out of the link.
    function selectedLink(overrides: Record<string, string | null> = {}) {
        const params = new URLSearchParams({
            report_source: String(workload),
            report_path: '/results/tests/0',
            report_test: 'nccl',
            report_configuration: '1',
            report_expanded: '1',
            report_reasoning: '1',
        })
        for (const [key, value] of Object.entries(overrides)) {
            if (value === null) params.delete(key)
            else params.set(key, value)
        }
        return `&${params.toString()}`
    }

    await test.step('every source loads when the report opens, off-screen phase cards included', async () => {
        const { reads, stop } = recordSourceReads(page)
        await openReport(page, mixed)
        await expect
            .poll(() => {
                return reads.toSorted()
            })
            .toEqual(
                mixed.SUMMARY_IDS.flatMap((id) => {
                    return [`data ${id}`, `document ${id}`]
                }).toSorted()
            )
        await expect.soft(workloadCard).not.toBeInViewport()
        stop()
    })

    await test.step('phase cards show recorded participants and counts, empty phases and an execution without phases', async () => {
        await openReport(page, mixed)
        // Single node: 33 passing documents of 14 tests and 3 failing
        // documents of 13 / 14. Multi node: 4 documents of 1 test.
        for (const [title, verdict, members, counts, type] of [
            ['Single node', 'FAILED', 36, '501 / 504', 'SNST'],
            ['Multi node', 'PASSED', 33, '4 / 4', 'MNST'],
            ['Workload', 'FAILED', 33, '1 / 3', 'WLST'],
        ] as const) {
            const card = phaseCard(page, title)
            await expect
                .soft(card.getByTestId('phase-verdict'))
                .toHaveText(verdict)
            await expect
                .soft(
                    card.getByText(`${members} phase participants`, {
                        exact: true,
                    })
                )
                .toBeVisible()
            await expect
                .soft(card.getByTestId('phase-meta'))
                .toHaveText(
                    new RegExp(`^${counts} tests passed\\s*Type ${type}$`)
                )
        }
        const empty = seededReport(testData, 'NO_RESULTS')
        await openReport(page, empty)
        await expect(singleCard).toContainText('Participants not recorded')
        await expect
            .soft(singleCard.getByTestId('phase-verdict'))
            .toHaveText('NO RESULTS RECORDED')
        await alterOverview(page, empty, function noPhases(overview) {
            overview.phases = []
        })
        await openReport(page, empty)
        await expect(
            page.getByRole('region', { name: 'Results', exact: true })
        ).toContainText('No results recorded for this execution.')
        await page.unrouteAll({ behavior: 'wait' })
    })

    await test.step('stored failures fail the phase while their documents load', async () => {
        const failing = mixed.FAILED_SUMMARY_IDS.filter((id) => {
            return mixed.PHASE_SUMMARY_IDS['Single node'].includes(id)
        })
        const release = await holdReads(page, (url) => {
            return failing.some((id) => {
                return isSourceRead('document', id)(url)
            })
        })
        const arrived = Promise.all(
            failing.map((id) => {
                return page.waitForRequest(
                    matchesURL(isSourceRead('document', id))
                )
            })
        )
        await openReport(page, mixed)
        await arrived
        const phaseVerdict = singleCard.getByTestId('phase-verdict')
        await expect(phaseVerdict).toHaveText('FAILED')
        // The next step opens the report again, so the held reads finish
        // first.
        const loaded = sourceResponses(page, failing, ['document'])
        release()
        await loaded
        await page.unrouteAll({ behavior: 'wait' })
    })

    await test.step('sources without a recorded phase get their own card', async () => {
        await alterOverview(page, mixed, function unassignedWorkload(overview) {
            const source = overviewSource(overview, workload)
            source.phase_key = null
            source.group_key = null
        })
        await openReport(page, mixed)
        await expect(
            phaseCard(page, 'Results without a recorded phase').getByTestId(
                'phase-meta'
            )
        ).toHaveText(/^1 \/ 3 tests passed\s*Type WLST$/)
        await expect.soft(workloadCard).toBeVisible()
        await expect.soft(workloadCard.getByTestId('phase-meta')).toHaveCount(0)
        await page.unrouteAll({ behavior: 'wait' })
    })

    await test.step('rejected selections keep the report and independent valid state', async () => {
        for (const [link, message = 'Invalid report link (selection).'] of [
            [
                `${selectedLink({ report_source: '999999999' })}&report_metric_page=0`,
                'Invalid report link (metric_page, source).',
            ],
            [
                '&report_expanded=1&report_reasoning=1&report_test=nccl&report_configuration=1',
            ],
            [
                selectedLink({
                    report_path: null,
                    report_expanded: null,
                    report_reasoning: null,
                }),
            ],
            [
                selectedLink({
                    report_source: null,
                    report_expanded: null,
                    report_reasoning: null,
                }),
            ],
            [
                `${selectedLink()}&report_source=${workload}`,
                'Invalid report link (source, selection).',
            ],
            [
                selectedLink({ report_path: '/results/tests/01' }),
                'Invalid report link (path).',
            ],
            [
                selectedLink({
                    report_scope: '/results/tests/1/per_host_results/0',
                }),
                'Invalid report link (scope).',
            ],
        ]) {
            await openReport(page, mixed, link)
            await expect(rejected).toHaveText(message)
            await expect.soft(page.getByTestId('phase-card')).toHaveCount(3)
            await expect.soft(workloadVerdict).toHaveText('FAILED')
            await expect
                .soft(page)
                .toHaveURL(
                    reportURL(mixed, '&report_test=nccl&report_configuration=1')
                )
            for (const name of ['Artifacts', 'Workflow configuration'])
                await expect
                    .soft(page.getByRole('region', { name, exact: true }))
                    .toBeVisible()
        }
        await rejected.getByLabel('close', { exact: true }).click()
        await expect(rejected).toHaveCount(0)
        await page.unrouteAll({ behavior: 'wait' })
    })

    await test.step('an invalid independent field does not discard a valid selection', async () => {
        const kept = { report_expanded: '0' }
        for (const [key, value] of [
            ['metric_page', '0'],
            ['artifact', 'x1'],
            ['nodes', 'foo'],
            ['expanded', '2'],
        ]) {
            const rejectedKey = `report_${key}`
            await openReport(
                page,
                mixed,
                selectedLink({
                    ...kept,
                    report_nodes: 'failed',
                    [rejectedKey]: value,
                })
            )
            await expect(rejected).toHaveText(`Invalid report link (${key}).`)
            await expect.soft(workloadVerdict).toHaveText('FAILED')
            await expect.soft(page).toHaveURL(
                reportURL(
                    mixed,
                    selectedLink({
                        report_expanded: null,
                        report_nodes: null,
                        [rejectedKey]: null,
                    })
                )
            )
        }
        const hostSelection = {
            report_source: String(multiNode),
            report_path: '/results/tests/0',
            report_scope: '/results/tests/0/per_host_results/0',
        }
        await openReport(
            page,
            mixed,
            selectedLink({ ...kept, ...hostSelection })
        )
        await expect(page).toHaveURL(
            reportURL(
                mixed,
                selectedLink({
                    ...hostSelection,
                    report_expanded: null,
                })
            )
        )
        await expect.soft(rejected).toHaveCount(0)
        await page.unrouteAll({ behavior: 'wait' })
    })

    await test.step('a rejected-link notice survives fragment navigation', async () => {
        await page.goto('about:blank')
        await openReport(page, mixed, '&report_metric_page=0')
        await expect(rejected).toHaveText('Invalid report link (metric_page).')
        await page
            .getByRole('navigation', { name: 'Report sections' })
            .getByRole('link', { name: 'Results', exact: true })
            .click()
        await expect(page).toHaveURL(/#results$/)
        await expect
            .soft(rejected)
            .toHaveText('Invalid report link (metric_page).')
        const id = await workloadCard.getAttribute('id')
        await page.goto('about:blank')
        await openReport(page, mixed, `&report_metric_page=0#${id}`)
        await expect(workloadCard).toBeInViewport()
        await expect
            .soft(rejected)
            .toHaveText('Invalid report link (metric_page).')
    })

    if (size) await page.setViewportSize(size)
    await takeScreenshot(page, testInfo, 'v2-report-phases')
})
