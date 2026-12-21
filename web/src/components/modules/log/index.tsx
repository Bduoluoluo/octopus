'use client';

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useLogs, type LogKeywordMode, type LogKeywordScope } from '@/api/endpoints/log';
import { LogCard } from './Item';
import { Switch } from '@/components/ui/switch';
import { Loader2 } from 'lucide-react';
import { useTranslations } from 'next-intl';
import { VirtualizedGrid } from '@/components/common/VirtualizedGrid';
import { useSearchStore } from '@/components/modules/toolbar';
import { useToolbarViewOptionsStore } from '@/components/modules/toolbar/view-options-store';
import { useLogUIStore } from './ui-store';
import { cn } from '@/lib/utils';

type LogFilters = {
    keyword: string;
    keywordMode: LogKeywordMode;
    keywordScope: LogKeywordScope;
    channelIds: number[];
    startTime?: number;
    endTime?: number;
    status: 'all' | 'success' | 'error';
};

const LOG_PAGE_SIZE = 10;

function useDebouncedValue<T>(value: T, delay = 200) {
    const [debounced, setDebounced] = useState(value);
    useEffect(() => {
        const handle = setTimeout(() => setDebounced(value), delay);
        return () => clearTimeout(handle);
    }, [value, delay]);
    return debounced;
}

function filtersActive(filters: LogFilters) {
    return (
        !!filters.keyword.trim() ||
        filters.channelIds.length > 0 ||
        !!filters.startTime ||
        !!filters.endTime ||
        filters.status !== 'all'
    );
}

export function Log() {
    const t = useTranslations('log');
    const pageKey = 'log' as const;
    const searchTerm = useSearchStore((s) => s.getSearchTerm(pageKey));
    const refreshRequestId = useLogUIStore((s) => s.refreshRequestId);
    const setRefreshing = useLogUIStore((s) => s.setRefreshing);
    const lastHandledRefreshRequestIdRef = useRef(refreshRequestId);
    const logDateRange = useToolbarViewOptionsStore((s) => s.logDateRange);
    const logChannelIds = useToolbarViewOptionsStore((s) => s.logChannelIds);
    const logKeywordMode = useToolbarViewOptionsStore((s) => s.logKeywordMode);
    const logKeywordScope = useToolbarViewOptionsStore((s) => s.logKeywordScope);
    const logStatus = useToolbarViewOptionsStore((s) => s.logStatus);
    const setLogStatus = useToolbarViewOptionsStore((s) => s.setLogStatus);
    const filters = useMemo<LogFilters>(() => ({
        keyword: searchTerm,
        keywordMode: logKeywordMode,
        keywordScope: logKeywordScope,
        channelIds: logChannelIds,
        startTime: logDateRange.start,
        endTime: logDateRange.end,
        status: logStatus,
    }), [logDateRange.end, logDateRange.start, logChannelIds, searchTerm, logKeywordMode, logKeywordScope, logStatus]);
    const debouncedFilters = useDebouncedValue(filters, 200);
    const [live, setLive] = useState(false);
    const filterMode = filtersActive(debouncedFilters);
    const logFilters = useMemo(() => ({
        keyword: debouncedFilters.keyword.trim() || undefined,
        keyword_mode: debouncedFilters.keyword.trim() ? debouncedFilters.keywordMode : undefined,
        keyword_scope: debouncedFilters.keyword.trim() ? debouncedFilters.keywordScope : undefined,
        channel_ids: debouncedFilters.channelIds.length > 0 ? debouncedFilters.channelIds : undefined,
        start_time: debouncedFilters.startTime,
        end_time: debouncedFilters.endTime,
        status: debouncedFilters.status !== 'all' ? debouncedFilters.status : undefined,
    }), [debouncedFilters]);
    const logsQuery = useLogs({ pageSize: LOG_PAGE_SIZE, filters: logFilters, mode: live && !filterMode ? 'stream' : 'paged' });
    const logs = logsQuery.logs;
    const hasMore = logsQuery.hasMore;
    const isLoading = logsQuery.isLoading;
    const isLoadingMore = logsQuery.isLoadingMore;
    const loadMore = logsQuery.loadMore;
    const warning = logsQuery.warning;

    const canLoadMore = hasMore && !isLoading && !isLoadingMore && logs.length > 0;
    const handleReachEnd = useCallback(() => {
        if (!canLoadMore) return;
        void loadMore();
    }, [canLoadMore, loadMore]);

    const refreshIdRef = useRef(0);
    const handleRefresh = useCallback(async () => {
        refreshIdRef.current += 1;
        const myId = refreshIdRef.current;
        setRefreshing(true);
        const startedAt = Date.now();
        try {
            await logsQuery.refetch();
        } finally {
            const elapsed = Date.now() - startedAt;
            const remaining = Math.max(0, 500 - elapsed);
            setTimeout(() => {
                if (refreshIdRef.current === myId) setRefreshing(false);
            }, remaining);
        }
    }, [logsQuery, setRefreshing]);

    useEffect(() => {
        if (refreshRequestId === lastHandledRefreshRequestIdRef.current) return;
        lastHandledRefreshRequestIdRef.current = refreshRequestId;
        void handleRefresh();
    }, [handleRefresh, refreshRequestId]);

    const footer = useMemo(() => {
        if (hasMore) {
            return (
                <div className="flex justify-center py-4">
                    <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
                </div>
            );
        }
        if (logs.length > 0) {
            return (
                <div className="flex justify-center py-4">
                    <span className="text-sm text-muted-foreground">{t('list.noMore')}</span>
                </div>
            );
        }
        return null;
    }, [hasMore, logs.length, t]);

    return (
        <div className="flex h-full min-h-0 flex-col gap-3">
            <div className="flex flex-none flex-wrap items-center gap-2 px-1">
                {([
                    { id: 'all' as const, label: t('statusFilter.all') },
                    { id: 'error' as const, label: t('statusFilter.error') },
                    { id: 'success' as const, label: t('statusFilter.success') },
                ]).map((item) => (
                    <button
                        key={item.id}
                        type="button"
                        onClick={() => setLogStatus(item.id)}
                        className={cn(
                            'rounded-full border px-3 py-1 text-xs font-medium transition',
                            logStatus === item.id
                                ? item.id === 'error'
                                    ? 'border-destructive/40 bg-destructive/10 text-destructive'
                                    : 'border-primary/40 bg-primary/10 text-primary'
                                : 'border-border/70 bg-background/70 text-muted-foreground hover:bg-muted/50',
                        )}
                    >
                        {item.label}
                    </button>
                ))}
                <div className="ml-auto flex items-center gap-2 text-xs">
                    {logsQuery.hasUpdates && (
                        <button type="button" className="text-primary hover:underline" onClick={handleRefresh}>
                            {t('refreshLatest')}
                        </button>
                    )}
                    <label className="flex items-center gap-1.5 text-muted-foreground" title={filterMode ? t('liveFiltered') : undefined}>
                        {live && !filterMode && (
                            <span className={cn('size-1.5 rounded-full', logsQuery.isConnected ? 'bg-emerald-500' : 'bg-amber-500')} />
                        )}
                        {t('live')}
                        <Switch
                            checked={live && !filterMode}
                            disabled={filterMode}
                            onCheckedChange={setLive}
                            aria-label={t('live')}
                        />
                    </label>
                </div>
            </div>
            {warning ? (
                <div className="rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">
                    {warning}
                </div>
            ) : null}
            <div className="relative min-h-0 flex-1">
                <VirtualizedGrid
                    items={logs}
                    layout="list"
                    columns={{ default: 1 }}
                    estimateItemHeight={80}
                    overscan={8}
                    getItemKey={(log) => `log-${log.id}`}
                    renderItem={(log) => <LogCard log={log} />}
                    footer={footer}
                    onReachEnd={handleReachEnd}
                    reachEndEnabled={canLoadMore}
                    reachEndOffset={2}
                />
            </div>
        </div>
    );
}
