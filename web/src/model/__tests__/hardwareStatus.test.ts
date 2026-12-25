import { describe, expect, it } from 'vitest'
import { hardwareStatus, Machine, unassignableReason } from '../machine'

const base: Machine = {
  id: 'm1',
  label: 'imp-1',
  bmc: { address: '192.0.2.21', username: 'admin' },
  hasPassword: true,
  fetchState: 'idle',
}
const inventory = { fetchedAt: '', source: 'redfish', serial: 'SN' }

describe('hardwareStatus', () => {
  it('says an imported server with no inventory needs Fetch', () => {
    expect(hardwareStatus(base)).toEqual({
      ok: false,
      text: 'Hardware not read yet — press Fetch',
    })
    expect(unassignableReason(base)).toMatch(/press Fetch/)
  })

  it('shows a running and a failed fetch', () => {
    expect(hardwareStatus({ ...base, fetchState: 'fetching' }).text).toBe(
      'Reading hardware…',
    )
    const failed = { ...base, fetchState: 'error' as const, fetchError: 'BMC timeout' }
    expect(hardwareStatus(failed).text).toBe(
      'Hardware fetch failed: BMC timeout — press Fetch to retry',
    )
    expect(unassignableReason(failed)).toMatch(/BMC timeout/)
  })

  it('flags a password the key cannot decrypt, also with an inventory', () => {
    const m = { ...base, fetchState: 'ok' as const, inventory, passwordUnreadable: true }
    expect(hardwareStatus(m)).toEqual({
      ok: false,
      text: 'BMC password unreadable — edit the server and enter it again',
    })
    // It still has an inventory, so it can be assigned; deploy asks for the password.
    expect(unassignableReason(m)).toBeUndefined()
  })

  it('is ready with an inventory', () => {
    const m = { ...base, fetchState: 'ok' as const, inventory }
    expect(hardwareStatus(m)).toEqual({ ok: true, text: 'Ready' })
    expect(unassignableReason(m)).toBeUndefined()
  })
})
