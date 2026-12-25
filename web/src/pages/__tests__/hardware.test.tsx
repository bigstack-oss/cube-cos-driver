// @vitest-environment jsdom
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { Machine } from '../../model/machine'
import { HardwarePage } from '../hardware/HardwarePage'

const fetchMock = vi.fn()

const machine = (over: Partial<Machine> = {}): Machine => ({
  id: 'm1',
  label: 'node-1',
  bmc: { address: '10.0.0.1', username: 'admin' },
  hasPassword: true,
  fetchState: 'ok',
  inventory: {
    fetchedAt: '2026-07-24T00:00:00Z',
    source: 'redfish',
    serial: 'SN123',
    cpuModel: 'Xeon',
    cpuCount: 2,
    memoryBytes: 128 * 1024 ** 3,
    nics: [{ name: 'eth0', mac: 'aa:bb', speedMbps: 10000, up: true }],
    disks: [{ name: 'sda', type: 'SSD', sizeBytes: 480 * 1024 ** 3 }],
  },
  ...over,
})

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})

describe('HardwarePage', () => {
  it('lists machines with fetched hardware facts', async () => {
    fetchMock.mockResolvedValue(
      new Response(JSON.stringify([machine()]), { status: 200 }),
    )
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('node-1')).toBeTruthy())
    expect(screen.getByText('SN123')).toBeTruthy()
    expect(screen.getByText('Xeon ×2')).toBeTruthy()
    expect(screen.getByText('128 GiB')).toBeTruthy()
  })

  it('says Inspect is needed when the disks are listed by BMC name', async () => {
    const m = machine()
    const bmc = machine({
      id: 'm2',
      label: 'srv-bmc',
      inventory: {
        ...m.inventory!,
        disks: [{ name: 'Solid State Disk 0:1:0', type: 'SSD', sizeBytes: 480 * 1024 ** 3 }],
      },
    })
    fetchMock.mockImplementation(async (url: string) =>
      typeof url === 'string' && url.endsWith('/machines/inspect')
        ? new Response('[]', { status: 200 })
        : new Response(JSON.stringify([m, bmc]), { status: 200 }),
    )
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('srv-bmc')).toBeTruthy())
    expect(screen.getAllByText('Inspect needed')).toHaveLength(1)
    expect(screen.getByText(/press Inspect selected before assigning it/)).toBeTruthy()
    expect(screen.getAllByText('Ready')).toHaveLength(1)
  })

  it('shows why an imported server is not ready and fetches it', async () => {
    const user = userEvent.setup()
    const imported = machine({ id: 'm2', label: 'imp-1', fetchState: 'idle', inventory: undefined })
    const lost = machine({ id: 'm3', label: 'srv-lost', passwordUnreadable: true })
    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST') return new Response('{"message":"fetch started"}', { status: 202 })
      if (typeof url === 'string' && url.endsWith('/machines/inspect')) return new Response('[]', { status: 200 })
      return new Response(JSON.stringify([imported, lost]), { status: 200 })
    })
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('imp-1')).toBeTruthy())
    expect(screen.getByText('Not read yet')).toBeTruthy()
    expect(screen.getByText('Password unreadable')).toBeTruthy()
    // One page-level notice says how to fix every server at once.
    expect(screen.getByText('Stored BMC passwords cannot be read')).toBeTruthy()
    expect(screen.getByText(/Restore the driver's key file/)).toBeTruthy()
    // A server whose password cannot be read cannot be picked for inspect.
    const boxes = screen.getAllByRole('checkbox', { name: 'select for inspect' })
    expect(boxes[0].hasAttribute('disabled')).toBe(false)
    expect(boxes[1].hasAttribute('disabled')).toBe(true)
    const buttons = screen.getAllByRole('button', { name: 'Fetch' })
    expect(buttons).toHaveLength(2)
    // The server whose password cannot be read is not fetchable.
    expect(buttons[1].hasAttribute('disabled')).toBe(true)
    await user.click(buttons[0])
    await waitFor(() =>
      expect(
        fetchMock.mock.calls.some(
          (c) =>
            c[0] === '/api/v1/machines/m2/fetch' &&
            (c[1] as RequestInit | undefined)?.method === 'POST',
        ),
      ).toBe(true),
    )
  })

  it('creates a machine via the modal (password sent on create)', async () => {
    const user = userEvent.setup()
    fetchMock.mockImplementation(async (_url: string, init?: RequestInit) => {
      if (init?.method === 'POST') {
        return new Response(JSON.stringify(machine()), { status: 201 })
      }
      return new Response('[]', { status: 200 })
    })
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => screen.getByText('Add machine'))
    await user.click(screen.getByRole('button', { name: 'Add machine' }))

    await user.type(screen.getByLabelText('Label'), 'node-x')
    await user.type(screen.getByLabelText('BMC address'), '10.0.0.9')
    await user.type(screen.getByLabelText('BMC username'), 'root')
    await user.type(screen.getByLabelText('BMC password'), 'pw')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => {
      const post = fetchMock.mock.calls.find(
        (c) => (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      expect(post).toBeTruthy()
      const body = JSON.parse((post![1] as RequestInit).body as string)
      expect(body).toEqual({
        label: 'node-x',
        bmc: { address: '10.0.0.9', username: 'root', password: 'pw' },
      })
    })
  })

  it('triggers a hardware inspect', async () => {
    const user = userEvent.setup()
    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (typeof url === 'string' && url.endsWith('/machines/inspect')) {
        if (init?.method === 'POST') {
          return new Response('', { status: 202 })
        }
        return new Response(JSON.stringify([]), { status: 200 })
      }
      return new Response(JSON.stringify([machine({ fetchState: 'idle' })]), {
        status: 200,
      })
    })
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => screen.getByText('node-1'))
    await user.click(screen.getByRole('checkbox', { name: 'select for inspect' }))
    await user.click(screen.getByRole('button', { name: 'Inspect selected (1)' }))
    await user.click(screen.getByRole('button', { name: 'Power-cycle & inspect' }))
    await waitFor(() => {
      const posted = fetchMock.mock.calls.some(
        (c) =>
          (c[1] as RequestInit | undefined)?.method === 'POST' &&
          typeof c[0] === 'string' &&
          c[0].endsWith('/machines/inspect'),
      )
      expect(posted).toBe(true)
    })
  })

  // A driver before the #193 follow-up answers "errors": null for a clean file.
  it.each([['[]'], ['null']])(
    'closes a clean import (errors %s) and says hardware is being read',
    async (errors) => {
      const user = userEvent.setup()
      const reading = machine({ id: 'm9', label: 'imp-9', fetchState: 'fetching', inventory: undefined })
      fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
        if (typeof url === 'string' && url.endsWith('/machines/import')) {
          return new Response(`{"created":4,"fetching":4,"errors":${errors}}`, { status: 200 })
        }
        if (typeof url === 'string' && url.endsWith('/machines/inspect')) return new Response('[]', { status: 200 })
        return new Response(JSON.stringify(init ? [] : [reading]), { status: 200 })
      })
      render(
        <MemoryRouter>
          <HardwarePage />
        </MemoryRouter>,
      )
      await waitFor(() => screen.getByText('imp-9'))
      expect(screen.getByText('Reading hardware…')).toBeTruthy()
      await user.click(screen.getByRole('button', { name: 'Import from file' }))
      await user.upload(
        screen.getByLabelText('import file'),
        new File(['label,bmc_address\n'], 'machines.csv', { type: 'text/csv' }),
      )
      await user.click(screen.getByRole('button', { name: 'Import' }))
      await waitFor(() => expect(screen.getByText('Import finished')).toBeTruthy())
      expect(
        screen.getByText(
          'Imported 4 machine(s). Their hardware is being read in the background. A server can be assigned once its status is Ready.',
        ),
      ).toBeTruthy()
      // The dialog closed and the page is still there.
      expect(screen.queryByLabelText('import file')).toBeNull()
      expect(screen.getByText('Hardware inventory')).toBeTruthy()
    },
  )

  it('keeps the dialog open with the skipped rows', async () => {
    const user = userEvent.setup()
    fetchMock.mockImplementation(async (url: string) => {
      if (typeof url === 'string' && url.endsWith('/machines/import')) {
        return new Response(
          '{"created":1,"fetching":1,"errors":[{"row":3,"message":"bmc_address is required"}]}',
          { status: 200 },
        )
      }
      return new Response('[]', { status: 200 })
    })
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await user.click(await screen.findByRole('button', { name: 'Import from file' }))
    await user.upload(
      screen.getByLabelText('import file'),
      new File(['x'], 'machines.csv', { type: 'text/csv' }),
    )
    await user.click(screen.getByRole('button', { name: 'Import' }))
    await waitFor(() =>
      expect(
        screen.getByText(
          'Imported 1 machine(s). 1 row(s) skipped: row 3 (bmc_address is required). Their hardware is being read in the background. A server can be assigned once its status is Ready.',
        ),
      ).toBeTruthy(),
    )
    expect(screen.getByLabelText('import file')).toBeTruthy()
  })

  it('shows an inspect refusal inside the confirm dialog', async () => {
    const user = userEvent.setup()
    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (typeof url === 'string' && url.endsWith('/machines/inspect')) {
        if (init?.method === 'POST') {
          return new Response('{"message":"server node-1 is in a running deploy"}', { status: 409 })
        }
        return new Response('[]', { status: 200 })
      }
      return new Response(JSON.stringify([machine()]), { status: 200 })
    })
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => screen.getByText('node-1'))
    await user.click(screen.getByRole('checkbox', { name: 'select for inspect' }))
    await user.click(screen.getByRole('button', { name: 'Inspect selected (1)' }))
    await user.click(screen.getByRole('button', { name: 'Power-cycle & inspect' }))
    await waitFor(() => expect(screen.getByText('Inspect refused')).toBeTruthy())
    expect(screen.getByText('server node-1 is in a running deploy')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Power-cycle & inspect' })).toBeTruthy()
  })

  it('asks for the password again when the stored one cannot be read', async () => {
    const user = userEvent.setup()
    const lost = machine({ id: 'm3', label: 'srv-lost', passwordUnreadable: true })
    fetchMock.mockImplementation(async (url: string) => {
      if (typeof url === 'string' && url.endsWith('/machines/inspect')) return new Response('[]', { status: 200 })
      return new Response(JSON.stringify([lost]), { status: 200 })
    })
    render(
      <MemoryRouter>
        <HardwarePage />
      </MemoryRouter>,
    )
    await waitFor(() => screen.getByText('srv-lost'))
    await user.click(screen.getByRole('button', { name: 'Edit' }))
    expect(screen.getByText('Enter the BMC password again')).toBeTruthy()
    expect(screen.getByLabelText('BMC password').getAttribute('placeholder')).toBe(
      'Enter the password again',
    )
  })
})
