import { describe, expect, it } from 'vitest'
import {
  hardwareStatus,
  hasOsDeviceNames,
  isBelowOsDiskMin,
  isOsDeviceName,
  Machine,
  MIN_OS_DISK_BYTES,
  unassignableReason,
} from '../machine'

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
    expect(hardwareStatus(base)).toMatchObject({
      ok: false,
      text: 'Hardware not read yet — press Fetch',
      label: 'Not read yet',
    })
    expect(unassignableReason(base)).toMatch(/press Fetch/)
  })

  it('shows a running and a failed fetch', () => {
    // Normal progress: not the error kind.
    expect(hardwareStatus({ ...base, fetchState: 'fetching' })).toMatchObject({
      text: 'Reading hardware…',
      kind: 'neutral',
    })
    const failed = { ...base, fetchState: 'error' as const, fetchError: 'BMC timeout' }
    expect(hardwareStatus(failed).text).toBe(
      'Hardware fetch failed: BMC timeout — press Fetch to retry',
    )
    expect(hardwareStatus(failed)).toMatchObject({
      label: 'Fetch failed',
      kind: 'error',
      detail: 'BMC timeout. Press Fetch to retry.',
    })
    expect(unassignableReason(failed)).toMatch(/BMC timeout/)
  })

  it('flags a password the key cannot decrypt, also with an inventory', () => {
    const m = { ...base, fetchState: 'ok' as const, inventory, passwordUnreadable: true }
    expect(hardwareStatus(m)).toMatchObject({
      ok: false,
      text: 'BMC password unreadable — edit the server and enter it again',
      kind: 'error',
    })
    // It still has an inventory, so it can be assigned; deploy asks for the password.
    expect(unassignableReason(m)).toBeUndefined()
  })

  it('is ready with an inventory', () => {
    const m = { ...base, fetchState: 'ok' as const, inventory }
    expect(hardwareStatus(m)).toMatchObject({ ok: true, text: 'Ready', kind: 'ok' })
    expect(unassignableReason(m)).toBeUndefined()
  })
})

describe('isBelowOsDiskMin', () => {
  it('flags a sized disk under 32 GiB and passes an unsized one', () => {
    expect(MIN_OS_DISK_BYTES).toBe(32 * 1024 ** 3)
    expect(isBelowOsDiskMin({ name: 'sda', sizeBytes: MIN_OS_DISK_BYTES - 1 })).toBe(true)
    expect(isBelowOsDiskMin({ name: 'sdb', sizeBytes: MIN_OS_DISK_BYTES })).toBe(false)
    expect(isBelowOsDiskMin({ name: 'sdc' })).toBe(false)
  })
})

describe('hasOsDeviceNames', () => {
  it('tells an Inspect disk list from a BMC one', () => {
    for (const n of ['/dev/sda', 'sda', 'nvme0n1', 'vdb', 'md126']) expect(isOsDeviceName(n)).toBe(true)
    for (const n of ['', 'Solid State Disk 0:1:0', 'Virtual Disk 0', 'dom']) expect(isOsDeviceName(n)).toBe(false)
    const inv = (names: string[]) => ({ fetchedAt: '', source: 'x', disks: names.map((name) => ({ name })) })
    expect(hasOsDeviceNames(inv(['/dev/sda', '/dev/sdb']))).toBe(true)
    expect(hasOsDeviceNames(inv(['Solid State Disk 0:1:0', 'Physical Disk 0:1:3']))).toBe(false)
    expect(hasOsDeviceNames(undefined)).toBe(false)
  })
})
