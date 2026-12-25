// @vitest-environment jsdom
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { Machine } from '../../../../model/machine'
import { ha3 } from '../../../../testing/fixtures'
import { AssignServerFlow } from '../AssignServerFlow'

const GiB = 1024 ** 3
const machine: Machine = {
  id: 'm1',
  label: 'srv-small',
  bmc: { address: '192.0.2.61', username: 'admin' },
  hasPassword: true,
  fetchState: 'ok',
  inventory: {
    fetchedAt: '',
    source: 'inspect',
    serial: 'SN-SMALL',
    disks: [
      { name: '/dev/sda', sizeBytes: 4 * GiB, osEligible: true },
      { name: '/dev/sdb', sizeBytes: 480 * GiB, osEligible: true },
    ],
    nics: [{ name: 'eth0', mac: 'aa:01' }],
  },
}

const open = (onFinish: () => Promise<void>, m: Machine = machine) =>
  render(
    <AssignServerFlow
      isOpen
      node={ha3.nodeData[0]}
      machines={[m]}
      currentMachineId="m1"
      onCancel={vi.fn()}
      onFinish={onFinish}
    />,
  )

describe('AssignServerFlow install disk', () => {
  it('states the 32 GiB minimum and disables a smaller disk', async () => {
    const user = userEvent.setup()
    open(vi.fn())
    await user.click(screen.getByRole('button', { name: 'Next' }))
    expect(screen.getByText('The install disk must be at least 32 GiB.')).toBeTruthy()
    const radios = screen.getAllByRole('radio')
    expect(radios[0].hasAttribute('disabled')).toBe(true)
    expect(screen.getByText('Too small: below the 32 GiB minimum')).toBeTruthy()
    // The first disk large enough is preselected.
    expect((radios[1] as HTMLInputElement).checked).toBe(true)
  })

  it('keeps the dialog and the choices when the driver refuses', async () => {
    const user = userEvent.setup()
    const onFinish = vi
      .fn()
      .mockRejectedValue(new Error('node cube-1: install disk "/dev/sdb" is not in the inventory'))
    open(onFinish)
    await user.click(screen.getByRole('button', { name: 'Next' }))
    await user.click(screen.getByRole('button', { name: 'Next' }))
    await user.click(screen.getByRole('button', { name: 'Assign' }))
    await waitFor(() => expect(screen.getByText('Assignment refused')).toBeTruthy())
    expect(screen.getByText(/is not in the inventory/)).toBeTruthy()
    expect(onFinish).toHaveBeenCalledWith(
      expect.objectContaining({ machineId: 'm1', osDisk: '/dev/sdb' }),
    )
    expect(screen.getByRole('button', { name: 'Assign' })).toBeTruthy()
  })

  // A Redfish inventory with no Inspect: the driver cannot map these names to
  // a device path, so nothing is disabled and the page says what will happen.
  it('does not apply the minimum to disks listed by BMC name', async () => {
    const user = userEvent.setup()
    const bmc: Machine = {
      ...machine,
      inventory: {
        ...machine.inventory!,
        source: 'redfish',
        disks: [
          { name: 'Solid State Disk 0:1:0', sizeBytes: 4 * GiB },
          { name: 'Physical Disk 0:1:3', sizeBytes: 4000 * GiB },
        ],
      },
    }
    open(vi.fn(), bmc)
    await user.click(screen.getByRole('button', { name: 'Next' }))
    expect(screen.getByText('Disks listed by BMC name')).toBeTruthy()
    expect(screen.getByText(/installs on the first eligible local disk/)).toBeTruthy()
    expect(screen.queryByText(/Too small/)).toBeNull()
    expect(screen.getAllByRole('radio').every((r) => !r.hasAttribute('disabled'))).toBe(true)
  })
})
