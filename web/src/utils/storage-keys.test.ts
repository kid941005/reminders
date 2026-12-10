import { describe, expect, it } from 'vitest'
import { SK } from './storage-keys'

describe('storage keys', () => {
  it('prefixes every key so co-hosted apps cannot collide', () => {
    for (const key of Object.values(SK)) {
      expect(key.startsWith('reminders.')).toBe(true)
    }
  })

  it('keeps the keys unique', () => {
    expect(new Set(Object.values(SK)).size).toBe(Object.values(SK).length)
  })
})
