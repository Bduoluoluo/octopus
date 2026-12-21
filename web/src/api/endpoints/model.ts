import { useQuery } from '@tanstack/react-query';
import { apiClient } from '../client';

export interface LLMChannel {
    name: string;
    enabled: boolean;
    channel_id: number;
    channel_name: string;
    site_id?: number | null;
    site_account_id?: number | null;
    site_group_key?: string;
    site_group_name?: string;
    site_name?: string;
    site_account_name?: string;
    endpoint_type?: string;
}

export function useModelChannelList() {
    return useQuery({
        queryKey: ['models', 'channel'],
        queryFn: async () => {
            return apiClient.get<LLMChannel[]>('/api/v1/model/channel');
        },
        refetchInterval: 30000,
    });
}
