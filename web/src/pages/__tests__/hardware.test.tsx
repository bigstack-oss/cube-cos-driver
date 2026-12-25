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
    expect(screen.getByText('Hardware not read yet — press Fetch')).toBeTruthy()
    expect(screen.getByText(/BMC password unreadable/)).toBeTruthy()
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
})
