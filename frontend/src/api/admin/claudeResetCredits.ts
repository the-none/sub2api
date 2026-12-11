import { apiClient } from '../client'

export interface ClaudeResetCredit {
  label: string
  resets_left: number
  starts_at?: string
  expires_at?: string
  clears: string[]
  percent_used: Record<string, number>
  blocking: string[]
  use_requires_limit: boolean
  redeemable: boolean
}

export interface ClaudeResetCredits {
  eligible: boolean
  available_count: number
  credits: ClaudeResetCredit[]
  cooldown_until?: string
  weekly_resets_at?: string
  fetched_at: string
}

export async function getClaudeResetCredits(id: number): Promise<ClaudeResetCredits> {
  const { data } = await apiClient.get<ClaudeResetCredits>(`/admin/accounts/${id}/claude/reset-credits`)
  return data
}

export type ClaudeResetOutcomeKind = 'reset' | 'already_used' | 'not_limited' | 'cooldown' | 'ineligible' | 'unknown'

export interface ClaudeResetOutcome {
  outcome: ClaudeResetOutcomeKind
  reason?: string
  cleared?: string[]
  cooldown_until?: string
  credits?: ClaudeResetCredits
  replayed: boolean
}

// Consumes one reset credit (irreversible). The server picks the grant; the key
// identifies one operator confirmation and must be reused when retrying it.
export async function redeemClaudeResetCredit(id: number, idempotencyKey: string): Promise<ClaudeResetOutcome> {
  const { data } = await apiClient.post<ClaudeResetOutcome>(`/admin/accounts/${id}/claude/reset-credits/redeem`, undefined, {
    headers: { 'Idempotency-Key': idempotencyKey }
  })
  return data
}

export interface ClaudeResetReservation {
  id: string
  status: 'pending' | 'resetting' | 'unknown' | 'consumed' | 'completed' | 'cancelled' | 'expired' | 'unavailable' | 'invalidated' | 'unconfirmed'
  expires_at: string
  execute_at: string
  created_at: string
  updated_at: string
  attempted_at?: string
  consumed_at?: string
  error_code?: string
}

type PendingResetReservationLookup = {
  id: number
  resolve: (value: ClaudeResetReservation | null) => void
  reject: (reason?: unknown) => void
}

let pendingResetReservationQueue: PendingResetReservationLookup[] = []
let resetReservationFlushScheduled = false

async function flushResetReservationQueue() {
  resetReservationFlushScheduled = false
  const batch = pendingResetReservationQueue
  pendingResetReservationQueue = []
  if (batch.length === 0) return

  const byId = new Map<number, PendingResetReservationLookup[]>()
  for (const item of batch) {
    const waiters = byId.get(item.id)
    if (waiters) waiters.push(item)
    else byId.set(item.id, [item])
  }
  const uniqueIds = Array.from(byId.keys())
  if (uniqueIds.length === 1) {
    const id = uniqueIds[0]!
    try {
      const { data } = await apiClient.get<ClaudeResetReservation | null>(`/admin/accounts/${id}/claude/reset-reservation`)
      for (const waiter of byId.get(id) ?? []) {
        waiter.resolve(data)
      }
    } catch (error) {
      for (const waiter of byId.get(id) ?? []) {
        waiter.reject(error)
      }
    }
    return
  }

  const chunkSize = 200
  for (let i = 0; i < uniqueIds.length; i += chunkSize) {
    const chunk = uniqueIds.slice(i, i + chunkSize)
    try {
      const { data } = await apiClient.post<Record<string, ClaudeResetReservation | null>>(
        '/admin/accounts/claude/reset-reservations/batch',
        { account_ids: chunk }
      )
      for (const id of chunk) {
        const value = data?.[String(id)] ?? null
        for (const waiter of byId.get(id) ?? []) {
          waiter.resolve(value)
        }
      }
    } catch (error) {
      for (const id of chunk) {
        for (const waiter of byId.get(id) ?? []) {
          waiter.reject(error)
        }
      }
    }
  }
}

export function getClaudeResetReservation(id: number): Promise<ClaudeResetReservation | null> {
  return new Promise((resolve, reject) => {
    pendingResetReservationQueue.push({ id, resolve, reject })
    if (!resetReservationFlushScheduled) {
      resetReservationFlushScheduled = true
      queueMicrotask(() => {
        void flushResetReservationQueue()
      })
    }
  })
}

export async function createClaudeResetReservation(id: number, leadMinutes: number): Promise<ClaudeResetReservation> {
  const { data } = await apiClient.post<ClaudeResetReservation>(
    `/admin/accounts/${id}/claude/reset-reservation`, { lead_minutes: leadMinutes }, { timeout: 60_000 }
  )
  return data
}

export async function cancelClaudeResetReservation(id: number, reservationID: string): Promise<ClaudeResetReservation> {
  const { data } = await apiClient.delete<ClaudeResetReservation>(
    `/admin/accounts/${id}/claude/reset-reservation`, { data: { id: reservationID } }
  )
  return data
}
