// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useMemo } from 'react'
import { phaseCards, phaseCardView } from './screen_test_v2_adapter'
import type { PhaseCardView, Verdict } from './screen_test_v2_adapter'
import type { SummaryState, V2Overview } from './screen_test_v2_types'

function PhaseMeta({ tests }: { tests: NonNullable<PhaseCardView['tests']> }) {
    return (
        <div nve-layout="column gap:xs align:right" data-testid="phase-meta">
            <span nve-text="body sm">
                {tests.passed} / {tests.total} tests passed
            </span>
            <span nve-text="body sm muted">Type {tests.types.join(', ')}</span>
        </div>
    )
}

function PhaseHeading({
    id,
    title,
    verdict,
}: {
    id: string
    title: string
    verdict: Verdict
}) {
    return (
        <div nve-layout="row gap:sm align:vertical-center align:wrap">
            <h3 id={`${id}-heading`} nve-text="heading sm">
                {title}
            </h3>
            <nve-badge
                data-testid="phase-verdict"
                status={verdict.status}
                prominence="emphasis"
            >
                {verdict.text}
            </nve-badge>
        </div>
    )
}

function PhaseCard({ view }: { view: PhaseCardView }) {
    return (
        <section
            id={view.id}
            aria-labelledby={`${view.id}-heading`}
            data-testid="phase-card"
            nve-layout="column"
        >
            <nve-card>
                <nve-card-header>
                    <PhaseHeading
                        id={view.id}
                        title={view.title}
                        verdict={view.verdict}
                    />
                </nve-card-header>
                <nve-card-content>
                    <div nve-layout="row gap:md align:top align:space-between align:wrap">
                        {view.participants && (
                            <span nve-text="body sm">{view.participants}</span>
                        )}
                        {view.tests && <PhaseMeta tests={view.tests} />}
                    </div>
                </nve-card-content>
            </nve-card>
        </section>
    )
}

export function ReportResults({
    overview,
    states,
}: {
    overview: V2Overview
    states: ReadonlyMap<number, SummaryState>
}) {
    const views = useMemo(() => {
        return phaseCards(overview).map((card) => {
            return phaseCardView(card, states)
        })
    }, [overview, states])
    if (!views.length)
        return <p nve-text="body">No results recorded for this execution.</p>
    return (
        <div nve-layout="column gap:md">
            {views.map((view) => {
                return <PhaseCard key={view.id} view={view} />
            })}
        </div>
    )
}
