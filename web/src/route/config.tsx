import { lazyWithPreload } from './lazy-with-preload';
import { lazy, ComponentType } from 'react';
import type { LucideIcon } from 'lucide-react';
import {
    Activity,
    Home,
    Radio,
    Settings,
    Waypoints,
} from 'lucide-react';
import type { NavItem } from '@/components/modules/navbar/nav-store';
import { NAV_ORDER } from '@/components/modules/navbar/nav-store';

export type LazyComponent = ReturnType<typeof lazy> & {
    preload: () => Promise<{ default: ComponentType<Record<string, never>> }>
};

export interface RouteConfig {
    id: NavItem;
    /** i18n key under navbar.* */
    labelKey: string;
    icon: LucideIcon;
    component: LazyComponent;
}

const Home_Module = lazyWithPreload(() => import('@/components/modules/home').then(m => ({ default: m.Home })));
const Channel_Module = lazyWithPreload(() => import('@/components/modules/channel').then(m => ({ default: m.Channel })));

const Group_Module = lazyWithPreload(() => import('@/components/modules/group').then(m => ({ default: m.Group })));
const Log_Module = lazyWithPreload(() => import('@/components/modules/log').then(m => ({ default: m.Log })));
const Setting_Module = lazyWithPreload(() => import('@/components/modules/setting').then(m => ({ default: m.Setting })));

const ROUTE_BY_ID: Record<Exclude<NavItem, 'site'>, RouteConfig> = {
    home: { id: 'home', labelKey: 'home', icon: Home, component: Home_Module },
    group: { id: 'group', labelKey: 'route', icon: Waypoints, component: Group_Module },
    log: { id: 'log', labelKey: 'traffic', icon: Activity, component: Log_Module },
    setting: { id: 'setting', labelKey: 'setting', icon: Settings, component: Setting_Module },
    channel: { id: 'channel', labelKey: 'channel', icon: Radio, component: Channel_Module },
};

export const ROUTES = NAV_ORDER.map((id) => ROUTE_BY_ID[id as Exclude<NavItem, 'site'>]);

export const CONTENT_MAP = ROUTES.reduce((acc, route) => {
    acc[route.id] = route.component;
    return acc;
}, {} as Record<string, LazyComponent>);
