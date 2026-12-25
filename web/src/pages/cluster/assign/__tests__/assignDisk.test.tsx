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

  const bmcMachine = (osDisk?: string): Machine => ({
    ...machine,
    assignment: osDisk ? { clusterId: 'c1', hostname: 'cube-1', osDisk } : undefined,
    inventory: {
      ...machine.inventory!,
      source: 'redfish',
      disks: [
        { name: 'Solid State Disk 0:1:0', type: 'SSD', sizeBytes: 480 * GiB },
        { name: 'Physical Disk 0:1:3', type: 'HDD', sizeBytes: 4000 * GiB },
      ],
    },
  })

  // A Redfish inventory with no Inspect: the installer ignores a BMC disk
  // name, so none can be picked and the wizard cannot go on.
  it('offers no disk when they are listed by BMC name', async () => {
    const user = userEvent.setup()
    open(vi.fn(), bmcMachine())
    await user.click(screen.getByRole('button', { name: 'Next' }))
    expect(screen.getByText('Inspect needed to pick the install disk')).toBeTruthy()
    expect(
      screen.getByText(
        /can be picked only after Inspect has read this server's device names.*On the Hardware page, tick the server and press Inspect selected\./,
      ),
    ).toBeTruthy()
    expect(screen.queryByText(/first eligible local disk/)).toBeNull()
    expect(screen.queryAllByRole('radio')).toHaveLength(0)
    // The BMC's disks are shown as information.
    expect(screen.getByText('Solid State Disk 0:1:0 · SSD · 480 GiB')).toBeTruthy()
    expect(screen.getByText('Physical Disk 0:1:3 · HDD · 3.9 TiB')).toBeTruthy()
    expect(screen.queryByText(/Current install disk/)).toBeNull()
    expect(screen.getByRole('button', { name: 'Next' }).hasAttribute('disabled')).toBe(true)
  })

  it('does not keep a BMC name stored as the install disk', async () => {
    const user = userEvent.setup()
    open(vi.fn(), bmcMachine('Solid State Disk 0:1:0'))
    await user.click(screen.getByRole('button', { name: 'Next' }))
    expect(screen.queryByText(/Current install disk/)).toBeNull()
    expect(screen.getByRole('button', { name: 'Next' }).hasAttribute('disabled')).toBe(true)
  })

  it('keeps a stored device path when the disks are listed by BMC name', async () => {
    const user = userEvent.setup()
    const onFinish = vi.fn().mockResolvedValue(undefined)
    open(onFinish, bmcMachine('/dev/sda'))
    await user.click(screen.getByRole('button', { name: 'Next' }))
    expect(screen.getByText('Inspect needed to pick the install disk')).toBeTruthy()
    expect(screen.getByText('Current install disk: /dev/sda. It is kept.')).toBeTruthy()
    expect(screen.queryAllByRole('radio')).toHaveLength(0)
    await user.click(screen.getByRole('button', { name: 'Next' }))
    await user.click(screen.getByRole('button', { name: 'Assign' }))
    await waitFor(() =>
      expect(onFinish).toHaveBeenCalledWith(
        expect.objectContaining({ machineId: 'm1', osDisk: '/dev/sda' }),
      ),
    )
  })

  it('offers only device-named disks after an Inspect', async () => {
    const user = userEvent.setup()
    const mixed: Machine = {
      ...machine,
      inventory: {
        ...machine.inventory!,
        disks: [
          { name: '/dev/sdb', sizeBytes: 480 * GiB, osEligible: true },
          { name: 'Virtual Disk 0', sizeBytes: 446 * GiB, osEligible: true },
        ],
      },
    }
    open(vi.fn(), mixed)
    await user.click(screen.getByRole('button', { name: 'Next' }))
    expect(screen.getAllByRole('radio')).toHaveLength(1)
    expect(screen.queryByText(/Inspect needed/)).toBeNull()
  })
})
