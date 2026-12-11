import { beforeEach, describe, expect, it, vi } from 'vitest'

const { getMock, postMock } = vi.hoisted(() => ({
  getMock: vi.fn(),
  postMock: vi.fn()
}))

vi.mock('../../client', () => ({
  apiClient: {
    get: getMock,
    post: postMock,
    delete: vi.fn()
  }
}))

import { getClaudeResetReservation } from '../claudeResetCredits'

describe('getClaudeResetReservation microtask batching', () => {
  beforeEach(() => {
    getMock.mockReset()
    postMock.mockReset()
  })

  it('uses single GET when only one unique account is queried', async () => {
    getMock.mockResolvedValueOnce({ data: { id: 'r-1', status: 'pending' } })
    const result = await getClaudeResetReservation(1)
    expect(getMock).toHaveBeenCalledWith('/admin/accounts/1/claude/reset-reservation')
    expect(postMock).not.toHaveBeenCalled()
    expect(result?.id).toBe('r-1')
  })

  it('coalesces concurrent row queries in one microtask into batch POST', async () => {
    postMock.mockResolvedValueOnce({
      data: {
        '10': { id: 'r-10', status: 'pending' },
        '11': null
      }
    })
    const [a, b] = await Promise.all([
      getClaudeResetReservation(10),
      getClaudeResetReservation(11)
    ])
    expect(getMock).not.toHaveBeenCalled()
    expect(postMock).toHaveBeenCalledWith('/admin/accounts/claude/reset-reservations/batch', {
      account_ids: [10, 11]
    })
    expect(a?.id).toBe('r-10')
    expect(b).toBeNull()
  })

  it('settles duplicate waiters and isolates a failed 200-ID chunk', async () => {
    postMock.mockRejectedValueOnce(new Error('batch failed')).mockResolvedValueOnce({ data: {} })
    const ids = [...Array.from({ length: 201 }, (_, i) => i + 1), 201]
    const results = await Promise.allSettled(ids.map(getClaudeResetReservation))
    expect(postMock).toHaveBeenCalledTimes(2)
    expect(results.filter(r => r.status === 'rejected')).toHaveLength(200)
    expect(results.slice(200)).toEqual(Array(2).fill({ status: 'fulfilled', value: null }))
  })
})
