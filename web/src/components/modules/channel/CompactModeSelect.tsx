import { useId } from 'react';
import { useTranslations } from 'next-intl';
import type { ChannelCompactMode } from '@/api/endpoints/channel';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';

type Props = {
    value?: ChannelCompactMode;
    onChange: (mode: ChannelCompactMode) => void;
    disabled?: boolean;
};

export function CompactModeSelect({ value = 'auto', onChange, disabled }: Props) {
    const id = useId();
    const t = useTranslations('channel.form.compact');
    return (
        <div className="space-y-2">
            <label htmlFor={id} className="text-sm font-medium text-card-foreground">{t('label')}</label>
            <Select value={value} onValueChange={(next) => onChange(next as ChannelCompactMode)} disabled={disabled}>
                <SelectTrigger id={id} className="w-full rounded-xl">
                    <SelectValue />
                </SelectTrigger>
                <SelectContent className="rounded-xl">
                    {(['auto', 'native', 'compatible'] as const).map((mode) => (
                        <SelectItem key={mode} value={mode}>{t(`mode.${mode}`)}</SelectItem>
                    ))}
                </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">{t(`hint.${value}`)}</p>
        </div>
    );
}
