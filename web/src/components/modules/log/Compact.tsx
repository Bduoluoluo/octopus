'use client';

import { useTranslations } from 'next-intl';
import type { RelayLogCompact } from '@/api/endpoints/log';
import { Badge } from '@/components/ui/badge';

// Do not round late events to whole seconds. In particular, completion and
// the first downstream write may be only a few milliseconds apart.
function elapsed(ms?: number) {
    if (ms == null) return '—';
    return ms < 1000 ? `${ms}ms` : `${(ms / 1000).toFixed(3)}s`;
}

function CompactResult({ trace }: { trace: RelayLogCompact }) {
    const t = useTranslations('log.compact');
    const last = trace.calls.at(-1);
    return (
        <>
            <Badge variant="secondary" className="text-xs font-medium">
                {t('title')}{trace.v2 ? ' V2' : ''} · {t(`transport.${trace.transport}`)}
                {last && ` · ${t(`path.${last.path}`)}`}
            </Badge>
            {last?.reason && <span>{t(`reason.${last.reason}`)}</span>}
            {trace.failure && (
                <span className="font-medium text-destructive">
                    {t(`failure.${trace.failure}`)} · {t(`stage.${trace.stage}`)}
                </span>
            )}
        </>
    );
}

export function CompactSummary({ trace }: { trace: RelayLogCompact }) {
    const t = useTranslations('log.compact');
    return (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs tabular-nums text-muted-foreground">
            <CompactResult trace={trace} />
            <span>{t('firstOutput')} {elapsed(trace.calls.at(-1)?.first_output_ms)}</span>
            <span>{t('downstream')} {elapsed(trace.downstream_first_output_ms)}</span>
            {trace.transport === 'http_sse' && <span>{t('heartbeats', { count: trace.heartbeat_count })}</span>}
        </div>
    );
}

export function CompactTimeline({ trace }: { trace: RelayLogCompact }) {
    const t = useTranslations('log.compact');
    const write = trace.write_succeeded ? 'written' : trace.write_started ? 'writeFailed' : 'notWritten';
    return (
        <section className="max-h-[35%] shrink-0 space-y-2 overflow-auto rounded-2xl border bg-muted/20 p-3 text-xs tabular-nums">
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <CompactResult trace={trace} />
                <span className="text-muted-foreground">{t('timingHint')}</span>
            </div>
            {trace.calls.length > 0 && (
                <div className="overflow-x-auto">
                    <table className="w-full whitespace-nowrap text-right [&_th]:font-medium [&_th]:text-muted-foreground [&_td]:py-1 [&_th]:pl-4 [&_td]:pl-4">
                        <thead>
                            <tr>
                                <th className="text-left">{t('call')}</th>
                                <th>HTTP</th>
                                <th>{t('start')}</th>
                                <th>{t('headers')}</th>
                                <th>{t('firstOutput')}</th>
                                <th>{t('completed')}</th>
                            </tr>
                        </thead>
                        <tbody>
                            {trace.calls.map((call, index) => (
                                <tr key={index}>
                                    <td className="text-left">#{index + 1} {t(`path.${call.path}`)}</td>
                                    <td>{call.status ?? '—'}</td>
                                    <td>{elapsed(call.started_ms)}</td>
                                    <td>{elapsed(call.headers_ms)}</td>
                                    <td>{elapsed(call.first_output_ms)}</td>
                                    <td>{elapsed(call.completed_ms)}</td>
                                </tr>
                            ))}
                        </tbody>
                    </table>
                </div>
            )}
            <div className="flex flex-wrap gap-x-4 gap-y-1 border-t pt-2">
                <span>{t('downstream')} {elapsed(trace.downstream_first_output_ms)}</span>
                <span>{t(write)}</span>
                {trace.transport === 'http_sse' && (
                    <>
                        <span>{t('heartbeats', { count: trace.heartbeat_count })}</span>
                        <span>{t('firstHeartbeat')} {elapsed(trace.first_heartbeat_ms)}</span>
                    </>
                )}
            </div>
        </section>
    );
}
