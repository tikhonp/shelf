import { defineStore } from 'pinia'
import { persisted } from '../lib/async'

export type NoticeLevel = 'off' | 'failures' | 'all'
export type Density = 'comfortable' | 'compact'
const pick = <T extends string>(allowed: T[], fallback: T) => (raw: string) => allowed.find((a) => a === raw) ?? fallback

export const useSettings = defineStore('settings', () => ({
  notices: persisted<NoticeLevel>('shelf.notices', 'failures', pick(['off', 'failures', 'all'], 'failures'), String),
  density: persisted<Density>('shelf.density', 'comfortable', pick(['comfortable', 'compact'], 'comfortable'), String),
}))
