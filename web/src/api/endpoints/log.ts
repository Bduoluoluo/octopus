import type { InfiniteData } from '@tanstack/react-query';
import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient, API_BASE_URL } from '../client';
import { logger } from '@/lib/logger';
import { useCallback, useEffect, useMemo, useState } from 'react';

/**
 * 尝试状态
 */
export type AttemptStatus = 'success' | 'failed' | 'circuit_break' | 'skipped';

export type RelayLogWSMode = 'fresh' | 'continuation' | 'replay';

export type RelayLogWSExecMode = 'passthrough' | 'transform';

export type RelayLogWSRecovery = 'reconnect' | 'replay' | 'downgrade';

/**
 * 单次渠道尝试信息
 */
export interface ChannelAttempt {
    channel_id: number;
    channel_key_id?: number;
    channel_name: string;
    model_name: string;
    attempt_num: number;    // 第几次尝试
    status: AttemptStatus;
    duration: number;       // 耗时(毫秒)
    sticky?: boolean;
    /** Why this candidate was selected/visited (mode, order, priority/weight, sticky). */
    reason?: string;
    msg?: string;
}

/**
 * 日志数据
 */
export interface LogSiteActionTarget {
    site_id: number;
    site_name: string;
    account_id: number;
    account_name: string;
    group_key: string;
    group_name: string;
    model_name: string;
    model_disabled: boolean;
    can_disable_model: boolean;
    channel_id: number;
    channel_name: string;
}

export interface LogSiteActionTargets {
    attempt_targets: Array<LogSiteActionTarget | null>;
    legacy_error_target?: LogSiteActionTarget | null;
}

export interface CompactUpstreamCall {
    path: 'native' | 'summary';
    reason?: 'configured' | 'cached_unsupported' | 'unsupported' | 'no_compaction';
    status?: number;
    started_ms: number;
    headers_ms?: number;
    first_output_ms?: number;
    completed_ms?: number;
}

export interface RelayLogCompact {
    v2: boolean;
    transport: 'http_sse' | 'http_json' | 'websocket';
    calls: CompactUpstreamCall[];
    stage: string;
    failure?: string;
    heartbeat_count: number;
    first_heartbeat_ms?: number;
    write_started: boolean;
    downstream_first_output_ms?: number;
    write_succeeded: boolean;
}

export interface RelayLog {
    id: number;
    time: number;                // 时间戳
    request_model_name: string;  // 请求模型名称
    model_mismatch?: boolean;
    billing_model?: string;
    billing_tier?: string;
    long_context?: boolean;
    upstream_request_model?: string;
    upstream_response_model?: string;
    request_api_key_name?: string; // 请求使用的 API Key 名称
    client_ip?: string;          // 调用方 IP
    channel: number;             // 实际使用的渠道ID
    channel_name: string;        // 渠道名称
    actual_model_name: string;   // 实际使用模型名称
    input_tokens: number;        // 输入Token
    transport_input_tokens?: number | null; // 实际发送到上游请求体的 Token 估算
    bill_input_tokens?: number | null; // 按常规输入价格计费的 Token
    cache_read_tokens?: number | null; // 从缓存读取的 Token
    cache_write_tokens?: number | null; // 写入缓存的 Token
    output_tokens: number;       // 输出Token
    ftut: number;                // 首字时间(毫秒)
    compact?: RelayLogCompact | null;
    use_time: number;            // 总用时(毫秒)
    cost: number;                // 消耗费用
    request_content: string;     // 请求内容
    response_content: string;    // 响应内容
    error: string;               // 错误信息
    attempts?: ChannelAttempt[]; // 所有尝试记录
    total_attempts?: number;     // 总尝试次数
    used_ws?: boolean;           // 是否使用了上游WebSocket
    ws_mode?: RelayLogWSMode | null; // 上游 WebSocket 会话模式
    ws_exec_mode?: RelayLogWSExecMode | null; // 上游 WebSocket 事件处理方式
    ws_recovery?: RelayLogWSRecovery | null; // 本次请求触发的恢复动作
}

export type LogStatusFilter = 'all' | 'success' | 'error';

/**
 * 日志列表查询参数
 */
export type LogKeywordScope = 'default' | 'content';
export type LogKeywordMode = 'default' | 'prefix' | 'exact' | 'contains';
export type LogPaginationMode = 'cursor' | 'page';

export interface LogCursor {
    time: number;
    id: number;
}

export interface LogListParams {
    page?: number;
    page_size?: number;
    limit?: number;
    before_time?: number;
    before_id?: number;
    start_time?: number;
    end_time?: number;
    channel_ids?: number[];
    status?: LogStatusFilter;
    keyword?: string;
    keyword_scope?: LogKeywordScope;
    keyword_mode?: LogKeywordMode;
    pagination?: LogPaginationMode;
    include_content?: boolean;
    with_total?: boolean;
    enabled?: boolean;
}

export interface UseLogsOptions {
    pageSize?: number;
    filters?: Omit<LogListParams, 'page' | 'page_size'>;
    mode?: 'stream' | 'paged';
}

const logFiltersKey = (filters?: UseLogsOptions['filters']) => ({
    start_time: filters?.start_time ?? null,
    end_time: filters?.end_time ?? null,
    channel_ids: filters?.channel_ids?.filter((id) => id > 0).sort((a, b) => a - b) ?? [],
    status: filters?.status && filters.status !== 'all' ? filters.status : 'all',
    keyword: filters?.keyword?.trim() ?? '',
    keyword_scope: filters?.keyword_scope ?? 'default',
    keyword_mode: filters?.keyword_mode ?? 'default',
});

function appendLogListParams(params: URLSearchParams, filters?: UseLogsOptions['filters']) {
    if (filters?.start_time) params.set('start_time', String(filters.start_time));
    if (filters?.end_time) params.set('end_time', String(filters.end_time));
    const channelIds = filters?.channel_ids?.filter((id) => id > 0) ?? [];
    if (channelIds.length > 0) params.set('channel_ids', channelIds.join(','));
    if (filters?.status && filters.status !== 'all') params.set('status', filters.status);
    const keyword = filters?.keyword?.trim();
    if (keyword) params.set('keyword', keyword);
    if (filters?.keyword_scope && filters.keyword_scope !== 'default') params.set('keyword_scope', filters.keyword_scope);
    if (filters?.keyword_mode && filters.keyword_mode !== 'default') params.set('keyword_mode', filters.keyword_mode);
}

export interface LogPageResponse {
    logs: RelayLog[];
    total: number;
    has_more?: boolean;
    next_cursor?: LogCursor | null;
    search_mode?: string;
    warning?: string;
}

export function useLogPage(params: LogListParams) {
    const page = params.page ?? 1;
    const pageSize = params.page_size ?? 20;
    const filters = logFiltersKey(params);

    return useQuery({
        queryKey: ['logs', 'page', pageSize, page, filters],
        queryFn: async (): Promise<LogPageResponse> => {
            const search = new URLSearchParams();
            search.set('page', String(page));
            search.set('page_size', String(pageSize));
            search.set('include_content', String(params.include_content ?? false));
            search.set('with_total', String(params.with_total ?? true));
            appendLogListParams(search, params);
            const result = await apiClient.get<{ logs: RelayLog[] | null; total: number; has_more?: boolean; next_cursor?: LogCursor | null; warning?: string; search_mode?: string } | null>(
                `/api/v1/log/list?${search.toString()}`,
            );
            return {
                logs: result?.logs ?? [],
                total: result?.total ?? 0,
                has_more: result?.has_more ?? false,
                next_cursor: result?.next_cursor ?? null,
                warning: result?.warning,
                search_mode: result?.search_mode,
            };
        },
        placeholderData: keepPreviousData,
        staleTime: 0,
        refetchOnMount: 'always',
        refetchOnWindowFocus: false,
        enabled: params.enabled ?? true,
    });
}

export async function getLogDetail(id: number): Promise<RelayLog> {
    return apiClient.get<RelayLog>(`/api/v1/log/${id}`);
}

export async function getLogSiteActionTargets(id: number) {
    const targets = await apiClient.get<Record<number, LogSiteActionTargets>>(
        `/api/v1/log/site-action-targets?ids=${id}`,
    );
    return targets[id] ?? null;
}

export function useClearLogs() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async () => {
            return apiClient.delete<null>('/api/v1/log/clear');
        },
        onSuccess: () => {
            logger.log('日志清空成功');
            void queryClient.resetQueries({ queryKey: ['logs'] });
        },
        onError: (error) => {
            logger.error('日志清空失败:', error);
        },
    });
}

const logsInfiniteQueryKey = (pageSize: number, filters?: UseLogsOptions['filters']) => ['logs', 'infinite', pageSize, logFiltersKey(filters)] as const;

type CursorPage = Omit<LogPageResponse, 'total'>;
type LogPages = InfiniteData<CursorPage, LogCursor | null>;

function newestFirst(a: RelayLog, b: RelayLog) {
    return b.time - a.time || b.id - a.id;
}

export function useLogs(options: UseLogsOptions = {}) {
    const { pageSize = 20, filters, mode = 'paged' } = options;
    const streamEnabled = mode === 'stream';
    const [visible, setVisible] = useState(true);
    const [isConnected, setIsConnected] = useState(false);
    const [hasUpdates, setHasUpdates] = useState(false);
    const [error, setError] = useState<Error | null>(null);
    const queryClient = useQueryClient();
    const queryKey = useMemo(() => logsInfiniteQueryKey(pageSize, filters), [pageSize, filters]);

    const logsQuery = useInfiniteQuery({
        queryKey,
        initialPageParam: null as LogCursor | null,
        queryFn: async ({ pageParam }) => {
            const params = new URLSearchParams();
            params.set('limit', String(pageSize));
            params.set('with_total', 'false');
            params.set('include_content', 'false');
            params.set('pagination', 'cursor');
            if (pageParam?.time && pageParam?.id) {
                params.set('before_time', String(pageParam.time));
                params.set('before_id', String(pageParam.id));
            }
            appendLogListParams(params, filters);
            const result = await apiClient.get<{ logs: RelayLog[] | null; has_more?: boolean; next_cursor?: LogCursor | null; warning?: string; search_mode?: string } | null>(
                `/api/v1/log/list?${params.toString()}`,
            );
            return {
                logs: result?.logs ?? [],
                has_more: result?.has_more ?? false,
                next_cursor: result?.next_cursor ?? null,
                warning: result?.warning,
                search_mode: result?.search_mode,
            } satisfies CursorPage;
        },
        getNextPageParam: (lastPage) => {
            if (!lastPage?.has_more) return undefined;
            return lastPage.next_cursor ?? undefined;
        },
        staleTime: 0,
        refetchOnMount: 'always',
        refetchOnWindowFocus: false,
        refetchOnReconnect: false,
        gcTime: 0,
    });

    const logs = useMemo(() => {
        const pages = logsQuery.data?.pages ?? [];
        const seen = new Set<number>();
        const merged: RelayLog[] = [];

        for (const page of pages) {
            for (const log of page.logs) {
                if (seen.has(log.id)) continue;
                seen.add(log.id);
                merged.push(log);
            }
        }

        merged.sort(newestFirst);
        return merged;
    }, [logsQuery.data]);

    const loadMore = useCallback(async () => {
        if (!logsQuery.hasNextPage) return;
        if (logsQuery.isFetchingNextPage) return;

        try {
            await logsQuery.fetchNextPage();
        } catch (e) {
            logger.error('加载更多日志失败:', e);
        }
    }, [logsQuery]);

    // A manual refresh starts over at the newest page. Refetching an infinite
    // query in place would replay every cursor the user has scrolled through.
    const refetch = useCallback(() => {
        setHasUpdates(false);
        return queryClient.resetQueries({ queryKey, exact: true });
    }, [queryClient, queryKey]);

    useEffect(() => {
        if (!streamEnabled) return;
        const updateVisibility = () => setVisible(!document.hidden);
        updateVisibility();
        document.addEventListener('visibilitychange', updateVisibility);
        return () => document.removeEventListener('visibilitychange', updateVisibility);
    }, [streamEnabled]);

    useEffect(() => {
        if (!streamEnabled || !visible || document.hidden) return;

        let cancelled = false;
        let source: EventSource | null = null;
        let retryTimer: ReturnType<typeof setTimeout> | null = null;
        let flushTimer: ReturnType<typeof setTimeout> | null = null;
        let retryAttempt = 0;
        const batch = new Map<number, RelayLog>();
        let overflow = false;

        const flush = () => {
            flushTimer = null;
            const data = queryClient.getQueryData<LogPages>(queryKey);
            if (!data || data.pages.length !== 1 || queryClient.isFetching({ queryKey, exact: true })) {
                // Keep older pages and their cursors stable while reading history.
                setHasUpdates(true);
            } else {
                const first = data.pages[0];
                for (const entry of first.logs) batch.set(entry.id, entry);
                const newest = [...batch.values()].sort(newestFirst);
                const logs = newest.slice(0, pageSize);
                const last = logs[logs.length - 1];
                const hasMore = first.has_more || overflow || newest.length > pageSize;
                const page = {
                    ...first,
                    logs,
                    has_more: hasMore,
                    next_cursor: hasMore ? { time: last.time, id: last.id } : null,
                };
                queryClient.setQueryData<LogPages>(queryKey, { ...data, pages: [page] });
            }
            batch.clear();
            overflow = false;
        };

        const scheduleReconnect = () => {
            if (cancelled) return;
            const delay = Math.min(30000, 1000 * 2 ** retryAttempt);
            retryAttempt += 1;
            retryTimer = setTimeout(() => {
                retryTimer = null;
                connect(true);
            }, delay);
        };

        const connect = async (isReconnect = false) => {
            try {
                const { token } = await apiClient.get<{ token: string }>('/api/v1/log/stream-token');
                if (cancelled) return;

                const eventSource = new EventSource(`${API_BASE_URL}/api/v1/log/stream?token=${token}&include_content=false`);
                source = eventSource;

                eventSource.onopen = () => {
                    if (cancelled || source !== eventSource) return;
                    retryAttempt = 0;
                    setIsConnected(true);
                    setError(null);
                    // Closing the tab or changing filters can leave a gap.
                    // Catch up only the newest page on a fresh connection.
                    const cached = queryClient.getQueryData<LogPages>(queryKey);
                    if (cached?.pages.length === 1 && !queryClient.isFetching({ queryKey, exact: true })) {
                        setHasUpdates(false);
                        void queryClient.refetchQueries({ queryKey, exact: true, type: 'active' });
                    } else if (isReconnect || (cached?.pages.length ?? 0) > 1) {
                        setHasUpdates(true);
                    }
                };

                eventSource.onmessage = (event) => {
                    if (cancelled || source !== eventSource) return;
                    try {
                        const log: RelayLog = JSON.parse(event.data);
                        batch.set(log.id, log);
                        if (batch.size > pageSize) {
                            // Requests can finish out of order. Evict by the same
                            // timestamp/id order used by the server's cursor.
                            let oldest = log;
                            for (const entry of batch.values()) {
                                if (newestFirst(entry, oldest) > 0) oldest = entry;
                            }
                            batch.delete(oldest.id);
                            overflow = true;
                        }
                        if (!flushTimer) flushTimer = setTimeout(flush, 300);
                    } catch (e) {
                        logger.error('解析日志数据失败:', e);
                    }
                };

                eventSource.onerror = () => {
                    if (cancelled || source !== eventSource) return;
                    setIsConnected(false);
                    setError(new Error('SSE 连接断开'));
                    eventSource.close();
                    source = null;
                    scheduleReconnect();
                };
            } catch (e) {
                if (cancelled) return;
                setError(e instanceof Error ? e : new Error('获取 stream token 失败'));
                logger.error('获取 stream token 失败:', e);
                scheduleReconnect();
            }
        };

        connect(false);

        return () => {
            cancelled = true;
            if (retryTimer) clearTimeout(retryTimer);
            if (flushTimer) clearTimeout(flushTimer);
            source?.close();
            setIsConnected(false);
        };
    }, [pageSize, queryKey, queryClient, streamEnabled, visible]);

    const clear = useCallback(() => {
        queryClient.removeQueries({ queryKey, exact: true });
    }, [queryKey, queryClient]);

    return {
        logs,
        isConnected: streamEnabled && isConnected,
        error: streamEnabled ? error : null,
        hasMore: !!logsQuery.hasNextPage,
        isLoading: logsQuery.isLoading,
        isLoadingMore: logsQuery.isFetchingNextPage,
        refetch,
        hasUpdates: streamEnabled && hasUpdates,
        isRefetching: logsQuery.isRefetching,
        loadMore,
        clear,
        warning: logsQuery.data?.pages?.[0]?.warning ?? null,
        searchMode: logsQuery.data?.pages?.[0]?.search_mode ?? null,
    };
}
