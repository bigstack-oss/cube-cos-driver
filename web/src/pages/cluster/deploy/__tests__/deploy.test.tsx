// @vitest-environment jsdom
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { Deploy, deployBanner, getDeployPlan } from '../../../../api/deploy'
import { DeployModal } from '../DeployModal'
import { DeployProgress } from '../DeployProgress'

const fetchMock = vi.fn()
beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})

describe('getDeployPlan', () => {
  it('throws the message of a refusal that has no rows', async () => {
    fetchMock.mockResolvedValue(
      new Response(
        JSON.stringify({ message: 're-enter the BMC password for server srv-1: unreadable' }),
        { status: 409 },
      ),
    )
    await expect(getDeployPlan('c1')).rejects.toThrow(/re-enter the BMC password for server srv-1/)
  })
})

describe('DeployModal', () => {
  it('shows the plan and starts a deploy on confirm', async () => {
    const user = userEvent.setup()
    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (typeof url === 'string' && url.endsWith('/deploy/plan')) {
        return new Response(
          JSON.stringify({
            allAssigned: true,
            nodes: [
              { hostname: 'cube-1', assigned: true, machineLabel: 'sky141', bmcAddress: '10.0.0.1', osDisk: 'sda', macs: ['aa:01'] },
            ],
          }),
          { status: 200 },
        )
      }
      if (init?.method === 'POST') return new Response('', { status: 202 })
      return new Response('{}', { status: 200 })
    })
    const onStarted = vi.fn()
    render(
      <DeployModal isOpen clusterId="c1" onCancel={() => {}} onStarted={onStarted} />,
    )
    await waitFor(() => expect(screen.getByText(/sky141/)).toBeTruthy())
    await user.click(screen.getByRole('button', { name: 'Power on & deploy' }))
    await waitFor(() => {
      const posted = fetchMock.mock.calls.find(
        (c) =>
          (c[1] as RequestInit | undefined)?.method === 'POST' &&
          typeof c[0] === 'string' &&
          (c[0] as string).endsWith('/deploy'),
      )
      expect(posted).toBeTruthy()
      const body = JSON.parse((posted![1] as RequestInit).body as string)
      expect(body.confirm).toBe(true)
    })
    expect(onStarted).toHaveBeenCalled()
  })

  it('blocks deploy when a machine is busy in another cluster deploy', async () => {
    fetchMock.mockImplementation(async (url: string) => {
      if (typeof url === 'string' && url.endsWith('/pxe/images'))
        return new Response(JSON.stringify({ images: [] }), { status: 200 })
      return new Response(
        JSON.stringify({
          allAssigned: true,
          nodes: [
            { hostname: 'cube-1', assigned: true, machineLabel: 'sky141', bmcAddress: 'x', osDisk: 'sda', conflict: 'sky-lab-b' },
          ],
        }),
        { status: 200 },
      )
    })
    render(<DeployModal isOpen clusterId="c1" onCancel={() => {}} onStarted={() => {}} />)
    await waitFor(() =>
      expect(screen.getByText(/Servers busy in another deploy/)).toBeTruthy(),
    )
    expect(screen.getByText(/deploying in sky-lab-b/)).toBeTruthy()
    expect(
      screen.getByRole('button', { name: 'Power on & deploy' }).hasAttribute('disabled'),
    ).toBe(true)
  })

  it('blocks deploy when not all nodes assigned', async () => {
    fetchMock.mockImplementation(async (url: string) => {
      if (typeof url === 'string' && url.endsWith('/pxe/images'))
        return new Response(JSON.stringify({ images: [] }), { status: 200 })
      return new Response(
        JSON.stringify({
          allAssigned: false,
          nodes: [
            { hostname: 'cube-1', assigned: true, machineLabel: 'm', bmcAddress: 'x', osDisk: 'sda' },
            { hostname: 'cube-2', assigned: false },
          ],
        }),
        { status: 409 },
      )
    })
    render(<DeployModal isOpen clusterId="c1" onCancel={() => {}} onStarted={() => {}} />)
    await waitFor(() => expect(screen.getByText(/Not all nodes assigned/)).toBeTruthy())
    expect(
      screen.getByRole('button', { name: 'Power on & deploy' }).hasAttribute('disabled'),
    ).toBe(true)
  })
})

describe('deployBanner', () => {
  it('is silent while running and for a driver without a status', () => {
    expect(deployBanner({ status: 'running' })).toBeNull()
    expect(deployBanner({})).toBeNull()
  })

  it('carries the reason of a failed deploy', () => {
    const b = deployBanner({
      status: 'failed',
      statusReason: 'master cube-1 failed (APPLY_FAILED): boom',
    })
    expect(b?.type).toBe('error')
    expect(b?.title).toBe('Deployment failed')
    expect(b?.text).toContain('master cube-1 failed (APPLY_FAILED): boom')
  })

  it('tells cancelled and done apart', () => {
    expect(deployBanner({ status: 'cancelled' })?.title).toBe('Deployment cancelled')
    expect(deployBanner({ status: 'done' })?.type).toBe('positive')
  })
})

describe('DeployProgress', () => {
  it('shows the overall result and the peers of a failed master as failed', async () => {
    const node = (hostname: string, errCode: string, message: string) => ({
      hostname,
      machineId: hostname,
      state: 'error' as const,
      errCode,
      message,
      updatedAt: '',
      light1: 'green' as const,
      light2: 'red' as const,
      phase: 'error' as const,
    })
    const deploy: Deploy = {
      clusterId: 'c1',
      startedAt: '2026-12-25T00:00:00Z',
      status: 'failed',
      statusReason: 'master cube-1 failed (APPLY_FAILED): boom',
      nodes: {
        'cube-1': node('cube-1', 'APPLY_FAILED', 'boom'),
        'cube-2': node('cube-2', 'MASTER_FAILED', 'master cube-1 failed (APPLY_FAILED)'),
      },
    }
    fetchMock.mockResolvedValue(new Response(JSON.stringify(deploy), { status: 200 }))
    render(<DeployProgress clusterId="c1" />)
    await waitFor(() => expect(screen.getByText('Deployment failed')).toBeTruthy())
    expect(screen.getByText(/Fix the cause, then deploy the cluster again/).textContent).toContain(
      'master cube-1 failed (APPLY_FAILED): boom',
    )
    expect(screen.getByText('MASTER_FAILED')).toBeTruthy()
    expect(screen.queryByText('Wait for master')).toBeNull()
  })

  it('renders per-node state, preflight, and error message', async () => {
    const deploy: Deploy = {
      clusterId: 'c1',
      startedAt: '2026-07-24T00:00:00Z',
      nodes: {
        'cube-1': {
          hostname: 'cube-1',
          machineId: 'm1',
          state: 'done',
          updatedAt: '',
          light1: 'green',
          light2: 'green',
          phase: 'done',
          preflight: [
            { target: 'gateway 10.0.0.254', ok: true },
            { target: 'time sync', ok: true, detail: 'corrected skew 3s' },
          ],
        },
        'cube-2': {
          hostname: 'cube-2',
          machineId: 'm2',
          state: 'error',
          message: 'bmc unreachable',
          errCode: 'BMC_UNREACHABLE',
          light1: 'red',
          light2: 'off',
          phase: 'error',
          updatedAt: '',
        },
      },
    }
    fetchMock.mockResolvedValue(new Response(JSON.stringify(deploy), { status: 200 }))
    render(<DeployProgress clusterId="c1" />)
    await waitFor(() => expect(screen.getByText('cube-1')).toBeTruthy())
    expect(screen.getByText('Done')).toBeTruthy()
    expect(screen.getByText('Error')).toBeTruthy()
    expect(screen.getByText('BMC_UNREACHABLE')).toBeTruthy()
    expect(screen.getByText('bmc unreachable')).toBeTruthy()
    expect(screen.getByText(/gateway 10.0.0.254/)).toBeTruthy()
  })

  it('shows the no-check-in message of a netbooting node', async () => {
    const hint =
      'No check-in from the installer after 5 minutes. Check that the server can reach the driver at http://192.0.2.5:3001 (host firewall, port, routing) and that it booted the selected image.'
    const deploy: Deploy = {
      clusterId: 'c1',
      startedAt: '2026-07-24T00:00:00Z',
      nodes: {
        'cube-1': {
          hostname: 'cube-1',
          machineId: 'm1',
          state: 'netbooting',
          message: hint,
          light1: 'off',
          light2: 'off',
          phase: 'boot',
          updatedAt: '',
        },
      },
    }
    fetchMock.mockResolvedValue(new Response(JSON.stringify(deploy), { status: 200 }))
    render(<DeployProgress clusterId="c1" />)
    await waitFor(() => expect(screen.getByText('cube-1')).toBeTruthy())
    const msg = screen.getByText(hint)
    // The row truncates; the full text is the tooltip. Not styled as an error.
    expect(msg.getAttribute('title')).toBe(hint)
    expect(msg.className).not.toContain('text-status-negative')
  })

  it('asks before cancelling and says the servers stay powered on', async () => {
    const user = userEvent.setup()
    const deploy: Deploy = {
      clusterId: 'c1',
      startedAt: '2026-07-24T00:00:00Z',
      nodes: {
        'cube-1': {
          hostname: 'cube-1',
          machineId: 'm1',
          state: 'netbooting',
          updatedAt: '',
          light1: 'off',
          light2: 'off',
          phase: 'boot',
        },
      },
    }
    fetchMock.mockImplementation(
      async () => new Response(JSON.stringify(deploy), { status: 200 }),
    )
    const cancelPosts = () =>
      fetchMock.mock.calls.filter(
        (c) =>
          typeof c[0] === 'string' &&
          (c[0] as string).endsWith('/deploy/cancel') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
    render(<DeployProgress clusterId="c1" />)
    await waitFor(() => expect(screen.getByText('cube-1')).toBeTruthy())

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(screen.getByText(/stay powered on/)).toBeTruthy()
    expect(screen.getByText(/back to disk/)).toBeTruthy()
    expect(cancelPosts()).toHaveLength(0)

    await user.click(screen.getByRole('button', { name: 'Cancel deployment' }))
    await waitFor(() => expect(cancelPosts()).toHaveLength(1))
  })
})
