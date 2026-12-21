import { create } from 'zustand'
import { persist } from 'zustand/middleware'

export type NavItem = 'home' | 'site' | 'channel' | 'group' | 'log' | 'setting'

export const NAV_ORDER: NavItem[] = ['home', 'channel', 'group', 'log', 'setting']

interface NavState {
    activeItem: NavItem
    prevItem: NavItem | null
    direction: number
    setActiveItem: (item: NavItem) => void
}

export const useNavStore = create<NavState>()(
    persist(
        (set, get) => ({
            activeItem: 'home',
            prevItem: null,
            direction: 0,
            setActiveItem: (item) => {
                const { activeItem } = get()
                if (activeItem === item) return
                const currentIndex = NAV_ORDER.indexOf(activeItem)
                const newIndex = NAV_ORDER.indexOf(item)
                const direction = newIndex >= 0 && currentIndex >= 0
                    ? (newIndex > currentIndex ? 1 : -1)
                    : 1

                set({
                    activeItem: item,
                    prevItem: activeItem,
                    direction,
                })
            },
        }),
        {
            name: 'nav-storage',
            // Migrate unknown persisted values
            merge: (persisted, current) => {
                const p = (persisted || {}) as Partial<NavState>
                const active = p.activeItem
                const valid = active && NAV_ORDER.includes(active)
                    ? active
                    : current.activeItem
                return {
                    ...current,
                    activeItem: valid,
                }
            },
        },
    ),
)
