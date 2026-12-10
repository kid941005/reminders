import { describe, expect, it } from 'vitest'
import { withTimeout } from './async'

describe('withTimeout', () => {
  it('returns the resolved value before the deadline', async () => {
    await expect(withTimeout(Promise.resolve('ok'), 50, 'fallback')).resolves.toBe('ok')
  })

  it('falls back when the promise rejects', async () => {
    await expect(withTimeout(Promise.reject(new Error('boom')), 50, 'fallback')).resolves.toBe('fallback')
  })

  it('falls back when the deadline passes', async () => {
    const pending = new Promise<string>(() => {})
    await expect(withTimeout(pending, 5, 'fallback')).resolves.toBe('fallback')
  })
})
