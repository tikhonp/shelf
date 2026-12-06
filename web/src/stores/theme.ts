import { defineStore } from 'pinia'
import { persisted } from '../lib/async'

export const useTheme = defineStore('theme', () => ({
  day: persisted('shelf.theme', false, (v) => v === 'day', (v) => (v ? 'day' : 'night')),
}))
