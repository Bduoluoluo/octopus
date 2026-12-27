import { useLayoutEffect, useMemo, useRef, useState } from 'react';
import { Play, ChevronDown } from 'lucide-react';
import { useTranslations } from 'next-intl';
import {
    ChannelType,
    useTestChannelModel,
    type Channel,
    type CreateChannelRequest,
    type TestModelMode,
    type TestModelRequest,
    type TestModelResult,
    isSupportedChannelType,
} from '@/api/endpoints/channel';
import type { ChannelFormData } from './Form';
import { Badge } from '@/components/ui/badge';
import { cn } from '@/lib/utils';
import { toast } from '@/components/common/Toast';

type TestStatus = 'idle' | 'testing' | 'ok' | 'client_error' | 'server_error' | 'network_error';

const compactModes = ['compact_direct', 'compact_compatible'] as const;
const testModes = ['normal', ...compactModes] as const;

type ModelTestState = Partial<TestModelResult> & {
    status: TestStatus;
};

type ModelResults = Partial<Record<TestModelMode, ModelTestState>>;

interface TestPanelProps {
    // 优先测试已保存渠道，否则使用当前表单中的配置。
    channel?: Channel;
    formData?: ChannelFormData;
}

export function TestPanel({ channel, formData }: TestPanelProps) {
    const t = useTranslations('channel.test');
    const testModel = useTestChannelModel();

    const [normalTimeout, setNormalTimeout] = useState(10);
    const [compactTimeout, setCompactTimeout] = useState(60);
    const [keyIndex, setKeyIndex] = useState<number>(0);
    const [selectedMode, setSelectedMode] = useState<TestModelMode>('normal');
    const [selected, setSelected] = useState<Set<string>>(new Set());
    const [results, setResults] = useState<Map<string, ModelResults>>(new Map());
    const [isBatch, setIsBatch] = useState(false);

    const modelStr = channel ? channel.model : (formData?.model ?? '');
    const customModelStr = channel ? channel.custom_model : (formData?.custom_model ?? '');
    const modelInfo = useMemo(() => {
        const split = (s?: string) =>
            (s ?? '').split(',').map((x) => x.trim()).filter(Boolean);
        const fromSync = split(modelStr);
        const fromCustom = split(customModelStr);
        const all = Array.from(new Set([...fromSync, ...fromCustom]));
        return { syncCount: fromSync.length, customCount: fromCustom.length, all };
    }, [modelStr, customModelStr]);

    const formKeys = formData?.keys;
    const channelKeys = channel?.keys;
    const keys = useMemo(() => {
        if (channelKeys) return channelKeys;
        return (formKeys ?? []) as Array<{
            id?: number;
            channel_key: string;
            remark?: string;
            enabled?: boolean;
        }>;
    }, [channelKeys, formKeys]);

    const channelType = channel?.type ?? formData?.type;
    const isUnsupported = channelType === undefined || !isSupportedChannelType(channelType);
    const supportsCompact = channelType === ChannelType.OpenAIResponse;
    const mode = supportsCompact ? selectedMode : 'normal';
    const timeoutSec = mode === 'normal' ? normalTimeout : compactTimeout;
    const setTimeoutSec = mode === 'normal' ? setNormalTimeout : setCompactTimeout;

    const effectiveKeyIndex = Math.min(Math.max(0, keyIndex), Math.max(0, keys.length - 1));
    const hasValidKey = Boolean(keys[effectiveKeyIndex]?.channel_key.trim());
    const hasBaseURL = (channel?.base_urls ?? formData?.base_urls ?? []).some((base) => base.url.trim());
    const isBusy = isBatch || testModel.isPending;
    const selectedModels = modelInfo.all.filter((model) => selected.has(model));

    // Compare the two probes only for the same upstream. Exclude usage counters
    // and the selected test mode, and keep credentials out of React/DOM keys.
    const source = channel ?? formData;
    const config = JSON.stringify([
        channel?.id, channelType, modelStr, customModelStr, source?.base_urls,
        effectiveKeyIndex, keys.map((k) => [k.id, k.enabled, k.channel_key]),
        source?.proxy_mode, source?.proxy_config_id, source?.custom_header,
        source?.param_override, source?.prompt_suffix, normalTimeout, compactTimeout,
    ]);
    const [previousConfig, setPreviousConfig] = useState(config);
    if (previousConfig !== config) {
        setPreviousConfig(config);
        setResults(new Map());
    }
    // Ignore late completions even after changing a field and changing it back.
    const revision = useRef(0);
    useLayoutEffect(() => () => { revision.current += 1; }, [config]);

    const buildRequest = (model: string): TestModelRequest => {
        const base = {
            model,
            mode,
            key_index: effectiveKeyIndex,
            timeout_ms: timeoutSec * 1000,
        };
        if (channel) {
            return { ...base, channel_id: channel.id };
        }
        if (formData) {
            const tempChannel: CreateChannelRequest = {
                name: formData.name,
                type: formData.type,
                enabled: formData.enabled,
                base_urls: (formData.base_urls ?? []).filter((u) => u.url.trim()).map((u) => ({
                    url: u.url.trim(),
                    delay: Number(u.delay || 0),
                })),
                keys: (formData.keys ?? []).map((k) => ({
                    enabled: k.enabled ?? true,
                    channel_key: k.channel_key.trim(),
                    remark: k.remark ?? '',
                })),
                model: formData.model,
                custom_model: formData.custom_model,
                proxy_mode: formData.proxy_mode,
                proxy_config_id: formData.proxy_mode === 'pool' ? formData.proxy_config_id : null,
                auto_sync: formData.auto_sync ?? false,
                auto_group: formData.auto_group,
                custom_header: formData.custom_header ?? [],
                param_override: formData.param_override ?? null,
                prompt_suffix: formData.prompt_suffix ?? null,
                match_regex: formData.match_regex ?? null,
            };
            return { ...base, channel: tempChannel };
        }
        return base;
    };

    const updateResult = (model: string, next: ModelTestState) => {
        setResults((prev) => {
            const m = new Map(prev);
            m.set(model, { ...prev.get(model), [mode]: next });
            return m;
        });
    };

    const toState = (r: TestModelResult): ModelTestState => {
        let status: TestStatus;
        const success = r.status_code >= 200 && r.status_code < 300 && !r.error;
        // Do not count a normal model test or native pass-through as a successful compatibility test.
        const expected = mode === 'compact_direct' ? 'native' : 'summary';
        if (success && mode !== 'normal' && r.compact_path !== expected) {
            return { status: 'client_error', error: t('missingPath'), status_code: r.status_code, delay_ms: r.delay_ms };
        }
        if (success) status = 'ok';
        else if (r.status_code === 0) status = 'network_error';
        else if (r.status_code >= 500) status = 'server_error';
        else status = 'client_error';
        return { ...r, status };
    };

    const notifyFailure = (model: string, state: ModelTestState) => {
        const detail = state.error?.trim();
        if (detail) {
            toast.error(detail, { description: model });
        }
    };

    const runOne = async (model: string) => {
        const startedAtRevision = revision.current;
        const req = buildRequest(model);
        updateResult(model, { status: 'testing' });
        try {
            const r = await testModel.mutateAsync(req);
            if (revision.current !== startedAtRevision) return;
            const next = toState(r);
            updateResult(model, next);
            if (next.status === 'ok') {
                const message = next.compact_path ? t(`path.${next.compact_path}`) : next.output || t('successNoOutput');
                toast.success(message, { description: model });
            } else {
                notifyFailure(model, next);
            }
        } catch (e) {
            if (revision.current !== startedAtRevision) return;
            const next: ModelTestState = {
                status: 'client_error',
                error: (e as { message?: string })?.message ?? 'request failed',
            };
            updateResult(model, next);
            notifyFailure(model, next);
        }
    };

    const runBatch = async () => {
        if (isBusy || selectedModels.length === 0) return;
        const startedAtRevision = revision.current;
        setIsBatch(true);
        try {
            for (const model of selectedModels) {
                await runOne(model);
                if (revision.current !== startedAtRevision) break;
            }
        } finally {
            setIsBatch(false);
        }
    };

    const toggleSelect = (model: string) => {
        setSelected((prev) => {
            const next = new Set(prev);
            if (next.has(model)) next.delete(model);
            else next.add(model);
            return next;
        });
    };

    const toggleSelectAll = () => {
        setSelected((prev) => (prev.size === modelInfo.all.length ? new Set() : new Set(modelInfo.all)));
    };

    const renderDot = (state?: ModelTestState) => {
        if (!state || state.status === 'idle') {
            return <span className="inline-block size-2 rounded-full bg-gray-300" />;
        }
        if (state.status === 'testing') {
            return <span className="inline-block size-2 rounded-full bg-amber-500 animate-pulse" />;
        }
        if (state.status === 'ok') {
            return <span className="inline-block size-2 rounded-full bg-emerald-500" />;
        }
        if (state.status === 'server_error') {
            return <span className="inline-block size-2 rounded-full bg-amber-500" />;
        }
        return <span className="inline-block size-2 rounded-full bg-red-500" />;
    };

    const renderStatusChip = (state?: ModelTestState) => {
        if (!state || state.status === 'idle' || state.status === 'testing') return null;
        if (state.status_code === undefined) return null;
        if (state.status === 'network_error') {
            return (
                <Badge variant="secondary" className="h-5 px-1.5 text-[10px] font-mono bg-red-500/15 text-red-700 dark:text-red-400">
                    {t('statusNetwork')}
                </Badge>
            );
        }
        const cls = state.status === 'ok'
            ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'
            : state.status === 'server_error'
                ? 'bg-amber-500/15 text-amber-700 dark:text-amber-400'
                : 'bg-red-500/15 text-red-700 dark:text-red-400';
        return (
            <Badge variant="secondary" className={cn('h-5 px-1.5 text-[10px] font-mono', cls)} title={state.error || state.output}>
                {state.status_code}
            </Badge>
        );
    };

    const renderDelay = (state?: ModelTestState) => {
        if (!state || state.status === 'idle') return <span className="text-[10px] text-muted-foreground">{t('statusUntested')}</span>;
        if (state.status === 'testing') return <span className="text-[10px] text-muted-foreground">...</span>;
        if (typeof state.delay_ms !== 'number') return null;
        return (
            <span className="text-[10px] font-mono text-muted-foreground">
                {state.delay_ms < 1000 ? `${state.delay_ms}ms` : `${(state.delay_ms / 1000).toFixed(1)}s`}
            </span>
        );
    };

    const renderCompactResult = (testMode: typeof compactModes[number], state?: ModelTestState) => {
        if (!state) return null;
        return (
            <div key={testMode} className="min-w-0 basis-full space-y-1 border-t border-border/50 py-1 text-xs">
                <div className="flex flex-wrap items-center gap-1.5">
                    {renderDot(state)}
                    <span className="font-medium">{t(`mode.${testMode}`)}</span>
                    {state.status === 'ok' && <span className="text-emerald-700 dark:text-emerald-400">{t('verified')}</span>}
                    <div className="ml-auto flex items-center gap-1.5">
                        {renderStatusChip(state)}
                        {renderDelay(state)}
                    </div>
                </div>
                {state.error && <p className="text-destructive wrap-anywhere">{state.error}</p>}
                {state.output && <pre className="max-h-24 overflow-y-auto whitespace-pre-wrap wrap-anywhere">{state.output}</pre>}
            </div>
        );
    };

    return (
        <aside className="w-full min-w-0 rounded-xl border border-border bg-card/50 p-4 flex flex-col gap-3">
            <header className="flex flex-wrap items-end justify-between gap-2 pb-2 border-b border-border">
                <h3 className="text-sm font-semibold text-card-foreground">{t('title')}</h3>
                <label className="flex items-center gap-1 text-xs text-muted-foreground">
                    {t('timeoutLabel')}
                    <input
                        type="number"
                        min={1}
                        max={300}
                        value={timeoutSec}
                        onChange={(e) => setTimeoutSec(Math.max(1, Math.min(300, Number(e.target.value) || 10)))}
                        className="w-12 px-1 py-0.5 text-xs bg-background border border-border rounded-md text-right"
                        disabled={isUnsupported || isBusy}
                    />
                    <span>s</span>
                </label>
            </header>
            <p className="text-xs text-muted-foreground">{t(isUnsupported ? 'unsupported' : 'hint')}</p>

            {supportsCompact && (
                <div className="space-y-1.5 text-xs">
                    <div role="group" aria-label={t('modeLabel')} className="flex flex-wrap gap-1 rounded-lg bg-muted p-1">
                        {testModes.map((item) => (
                            <button
                                key={item}
                                type="button"
                                aria-pressed={item === mode}
                                disabled={isBusy}
                                onClick={() => setSelectedMode(item)}
                                className={cn(
                                    'flex-1 rounded-md px-2 py-1.5 whitespace-nowrap disabled:opacity-60',
                                    item === mode ? 'bg-background text-foreground shadow-sm' : 'text-muted-foreground hover:text-foreground'
                                )}
                            >
                                {t(`mode.${item}`)}
                            </button>
                        ))}
                    </div>
                    {mode !== 'normal' && (
                        <p className="text-muted-foreground">
                            {t(`hintMode.${mode}`)} {t('verifyHint')}
                            {mode === 'compact_direct' && channel && <> {t('cacheHint')}</>}
                        </p>
                    )}
                </div>
            )}

            <div className="text-xs text-muted-foreground">
                {t('modelCount', { total: modelInfo.all.length, sync: modelInfo.syncCount, custom: modelInfo.customCount })}
            </div>

            <div className="text-xs space-y-1">
                <div className="text-muted-foreground">{t('keyLabel')}</div>
                <div className="relative">
                    <select
                        value={effectiveKeyIndex}
                        onChange={(e) => setKeyIndex(Number(e.target.value))}
                        disabled={isUnsupported || isBusy || keys.length === 0}
                        aria-label={t('keyLabel')}
                        className="w-full appearance-none bg-background border border-border rounded-md px-2 py-1 text-xs font-mono pr-6 truncate"
                    >
                        {keys.length === 0 && <option value={0}>{t('noKeys')}</option>}
                        {keys.map((k, idx) => {
                            const label = k.id ? `Key #${k.id}` : `Key ${idx + 1}`;
                            const remark = k.remark?.trim();
                            return <option key={idx} value={idx}>{remark ? `${label} · ${truncate(remark, 10)}` : label}</option>;
                        })}
                    </select>
                    <ChevronDown className="absolute right-1.5 top-1/2 -translate-y-1/2 size-3 pointer-events-none text-muted-foreground" />
                </div>
            </div>

            <div className="space-y-1 max-h-72 overflow-y-auto">
                {modelInfo.all.length === 0 ? (
                    <div className="text-xs text-muted-foreground text-center py-6">{t('noModels')}</div>
                ) : (
                    modelInfo.all.map((m) => {
                        const modelResults = results.get(m);
                        const state = modelResults?.[mode];
                        const checked = selected.has(m);
                        return (
                            <div
                                key={m}
                                className="flex flex-wrap items-center gap-1.5 px-2 py-1 rounded-md bg-background/50 border border-border/50 hover:bg-background transition-colors group"
                            >
                                <input
                                    type="checkbox"
                                    checked={checked}
                                    onChange={() => toggleSelect(m)}
                                    disabled={isUnsupported || isBusy}
                                    aria-label={m}
                                    className="size-3.5 accent-primary cursor-pointer shrink-0"
                                />
                                <span
                                    className="flex-1 min-w-0 truncate text-xs font-mono text-card-foreground"
                                    title={state?.error || state?.output || m}
                                >
                                    {m}
                                </span>
                                <button
                                    type="button"
                                    onClick={() => runOne(m)}
                                    disabled={isUnsupported || !hasValidKey || !hasBaseURL || isBusy}
                                    className="p-1 rounded-md hover:bg-accent disabled:opacity-40 disabled:cursor-not-allowed shrink-0 transition-colors"
                                    title={t('testButtonTitle')}
                                >
                                    <Play className="size-3 text-foreground" />
                                </button>
                                {(mode === 'normal' || !state) && (
                                    <>
                                        {renderDot(state)}
                                        {renderDelay(state)}
                                        {renderStatusChip(state)}
                                    </>
                                )}
                                {mode !== 'normal' && compactModes.map((item) => renderCompactResult(item, modelResults?.[item]))}
                            </div>
                        );
                    })
                )}
            </div>

            <footer className="flex flex-wrap items-center justify-between gap-2 pt-2 border-t border-border text-xs">
                <span className="text-muted-foreground">
                    {t('selectedCount', { selected: selectedModels.length, total: modelInfo.all.length })}
                </span>
                <div className="flex items-center gap-1">
                    <button
                        type="button"
                        onClick={toggleSelectAll}
                        disabled={isUnsupported || isBusy || modelInfo.all.length === 0}
                        className="px-2 py-1 rounded-md border border-border bg-background hover:bg-accent disabled:opacity-40 transition-colors"
                    >
                        {selected.size === modelInfo.all.length ? t('deselectAll') : t('selectAll')}
                    </button>
                    <button
                        type="button"
                        onClick={runBatch}
                        disabled={isUnsupported || !hasValidKey || !hasBaseURL || isBusy || selectedModels.length === 0}
                        className="px-2 py-1 rounded-md bg-primary text-primary-foreground hover:bg-primary/90 disabled:opacity-40 transition-colors"
                    >
                        {isBatch ? t('testing') : t('batchTest')}
                    </button>
                </div>
            </footer>
        </aside>
    );
}

function truncate(s: string, n: number): string {
    if (s.length <= n) return s;
    return s.slice(0, n) + '...';
}
