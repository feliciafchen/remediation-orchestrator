// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useRef } from 'react'
import { useUrlSyncedState } from './components/useUrlSyncedState'
import type { V2Overview } from './screen_test_v2_types'

// A choice lists its default first.
type Field = 'text' | 'flag' | 'page' | 'id' | readonly [string, string]

const FIELDS = {
    test: 'text',
    node: 'text',
    status: 'text',
    // The summary ID (shared as source) and test pointer are one shareable
    // selection.
    source: 'id',
    path: 'text',
    // A per-host entry pointer under path. Empty means the whole result.
    scope: 'text',
    nodes: ['failed', 'all'],
    expanded: 'flag',
    reasoning: 'flag',
    metric_query: 'text',
    metric_mode: ['criteria', 'all'],
    metric_page: 'page',
    artifact: 'text',
    configuration: 'flag',
    settings: 'flag',
} as const satisfies Record<string, Field>

type Decoded<F extends Field> = F extends 'text'
    ? string
    : F extends 'flag'
      ? boolean
      : F extends 'page' | 'id'
        ? number
        : F[number]

export type ReportView = {
    -readonly [K in keyof typeof FIELDS]: Decoded<(typeof FIELDS)[K]>
} & { rejection?: string }

const TEST_POINTER =
    /^\/results\/tests\/(0|[1-9]\d*)(\/subtests\/(0|[1-9]\d*))*$/
const HOST_ENTRY = /^\/per_host_results\/(0|[1-9]\d*)$/

function isPositiveSafeInteger(value: string): boolean {
    return /^[1-9]\d*$/.test(value) && Number.isSafeInteger(Number(value))
}

function isValidValue(field: Field, value: string): boolean {
    if (value === '') return true
    if (field === 'text') return value.length <= 4096
    if (field === 'flag') return value === '0' || value === '1'
    if (field === 'page' || field === 'id') return isPositiveSafeInteger(value)
    return field.includes(value)
}

function decode(field: Field, value: string): string | boolean | number {
    if (field === 'text') return value
    if (field === 'flag') return value === '1'
    if (field === 'page') return Number(value || 1)
    if (field === 'id') return Number(value || 0)
    return value || field[0]
}

function encode(field: Field, value: string | boolean | number): string {
    if (field === 'flag') return value ? '1' : ''
    if (field === 'page') return value === 1 ? '' : String(value)
    if (field === 'id') return value === 0 ? '' : String(value)
    if (field === 'text') return String(value)
    return value === field[1] ? field[1] : ''
}

// Rejected selection fields cannot activate a different result. Other valid
// view fields survive, so an invalid link still opens a usable report.
function clearSelection(view: ReportView, rejection: string): ReportView {
    return {
        ...view,
        source: 0,
        path: '',
        scope: '',
        expanded: false,
        reasoning: false,
        rejection,
    }
}

export function readReportView(url: URL, overview: V2Overview): ReportView {
    const rejectedKeys = new Set<string>()
    const decoded: Record<string, string | boolean | number> = {}
    for (const [key, field] of Object.entries(FIELDS)) {
        const values = url.searchParams.getAll(`report_${key}`)
        const value = values[0] ?? ''
        const valid = values.length <= 1 && isValidValue(field, value)
        if (!valid) rejectedKeys.add(key)
        decoded[key] = decode(field, valid ? value : '')
    }
    const view = decoded as Omit<ReportView, 'rejection'>
    if (view.path && !TEST_POINTER.test(view.path)) rejectedKeys.add('path')
    const underPath = view.path !== '' && view.scope.startsWith(view.path)
    const entry = view.scope.slice(view.path.length)
    if (view.scope && !(underPath && HOST_ENTRY.test(entry)))
        rejectedKeys.add('scope')
    if (
        view.source &&
        !overview.sources.some((summary) => {
            return summary.summary_id === view.source
        })
    )
        rejectedKeys.add('source')
    if (!!view.source !== !!view.path) rejectedKeys.add('selection')
    if (!view.source && (view.expanded || view.reasoning))
        rejectedKeys.add('selection')
    // An artifact pointer is s<summary ID> for a source document or
    // a<artifact ID> for an execution artifact.
    if (
        view.artifact &&
        (!/^[as]/.test(view.artifact) ||
            !isPositiveSafeInteger(view.artifact.slice(1)))
    ) {
        rejectedKeys.add('artifact')
        view.artifact = ''
    }
    const rejected = rejectedKeys.size
        ? `Invalid report link (${[...rejectedKeys].join(', ')}).`
        : ''
    const selectionRejected = ['source', 'path', 'scope', 'selection'].some(
        (key) => {
            return rejectedKeys.has(key)
        }
    )
    if (selectionRejected) return clearSelection(view, rejected)
    return rejected ? { ...view, rejection: rejected } : view
}

export function reportURL(url: URL, view: ReportView): URL {
    const next = new URL(url)
    for (const [key, field] of Object.entries(FIELDS)) {
        const value = encode(field, view[key as keyof typeof FIELDS])
        if (value) next.searchParams.set(`report_${key}`, value)
        else next.searchParams.delete(`report_${key}`)
    }
    return next
}

// Opening a link drops an empty value or a default such as page 1, so the
// history entry is replaced. The rewritten URL no longer holds the rejected
// fields, so a later read, such as a fragment navigation, keeps the rejection.
export function useReportView(overview: V2Overview): ReportView {
    const rejection = useRef<string | undefined>(undefined)
    const [view] = useUrlSyncedState(
        function readURL() {
            const next = readReportView(new URL(window.location.href), overview)
            return { ...next, rejection: next.rejection ?? rejection.current }
        },
        function replaceURL(next: ReportView) {
            const current = new URL(window.location.href)
            const url = reportURL(current, next)
            if (url.href !== current.href)
                window.history.replaceState(null, '', url)
        }
    )
    rejection.current = view.rejection
    return view
}
