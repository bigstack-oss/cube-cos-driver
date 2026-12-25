// @vitest-environment jsdom
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import {
  cancelImpact,
  Deploy,
  deployBanner,
  getDeployPlan,
  NodeDeploy,
} from '../../../../api/deploy'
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

describe('DeployModal with unreadable BMC passwords', () => {
  it('lists every affected server, not only the first one the plan names', async () => {
    fetchMock.mockImplementation(async (url: string) => {
      if (typeof url === 'string' && url.endsWith('/deploy/plan')) {
        return new Response(
          JSON.stringify({ message: 're-enter the BMC password for server srv-1: unreadable' }),
          { status: 409 },
        )
      }
      return new Response('null', { status: 404 })
    })
    render(
      <DeployModal
        isOpen
        clusterId="c1"
        unreadableServers={['srv-1', 'srv-2', 'srv-3']}
        onCancel={() => {}}
        onStarted={() => {}}
      />,
    )
    await waitFor(() => expect(screen.getByText('Deploy refused')).toBeTruthy())
    expect(screen.getByText(/3 server\(s\) of this cluster cannot be read: srv-1, srv-2, srv-3\./)).toBeTruthy()
    expect(screen.queryByText(/re-enter the BMC password for server srv-1/)).toBeNull()
    expect(
      screen.getByRole('button', { name: 'Power on & deploy' }).hasAttribute('disabled'),
    ).toBe(true)
  })
})

describe('DeployModal with a plan problem', () => {
  it('shows what the start would refuse and keeps deploy disabled', async () => {
    const problem =
      'install disk "/dev/sdz" is not in the inventory of server srv-2 — assign the server again'
    fetchMock.mockImplementation(async (url: string) => {
      if (typeof url === 'string' && url.endsWith('/deploy/plan')) {
        return new Response(
          JSON.stringify({
            allAssigned: true,
            nodes: [
              { hostname: 'cube-1', assigned: true, machineLabel: 'srv-1', osDisk: '/dev/sda' },
              { hostname: 'cube-2', assigned: true, machineLabel: 'srv-2', osDisk: '/dev/sdz', problem },
            ],
          }),
          { status: 200 },
        )
      }
      return new Response('null', { status: 404 })
    })
    render(<DeployModal isOpen clusterId="c1" onCancel={() => {}} onStarted={() => {}} />)
    await waitFor(() => expect(screen.getByText('Install disk refused')).toBeTruthy())
    expect(screen.getByText(`cube-2: ${problem}`)).toBeTruthy()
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

  it('puts one full stop between the reason and the advice', () => {
    expect(
      deployBanner({
        status: 'failed',
        statusReason: 'master cube-1 failed (APPLY_FAILED): hex_config apply failed',
      })?.text,
    ).toBe(
      'master cube-1 failed (APPLY_FAILED): hex_config apply failed. Fix the cause, then deploy the cluster again.',
    )
  })

  it('does not repeat advice the reason already gives', () => {
    const reason =
      "node cube-3 failed (RESTORE_TIMEOUT): no progress in restore for 1 minute, the time limit of this step. Check the server's console, then deploy the cluster again."
    expect(deployBanner({ status: 'failed', statusReason: reason })?.text).toBe(reason)
  })

  it('says set ready is still running until it has finished', () => {
    const cell = (status: 'active' | 'done') => ({
      'cube-1': {
        hostname: 'cube-1',
        machineId: 'm1',
        state: 'done' as const,
        updatedAt: '',
        light1: 'green' as const,
        light2: 'green' as const,
        phase: 'done' as const,
        progress: [{ name: 'set-ready', status }],
      },
    })
    const installed = deployBanner({ status: 'done', setReadyDone: false, nodes: cell('active') })
    expect(installed?.title).toBe('All nodes installed')
    expect(installed?.text).toMatch(/Set ready is still running on the master/)
    const ready = deployBanner({ status: 'done', setReadyDone: true, nodes: cell('done') })
    expect(ready?.title).toBe('Cluster ready')
    expect(ready?.text).toBe('Every node finished applying its snapshot. Set ready has finished.')
    // A run without the master has no set-ready step to wait for.
    expect(deployBanner({ status: 'done', nodes: {} })?.text).toBe(
      'Every node finished applying its snapshot.',
    )
  })

  it('tells cancelled and done apart', () => {
    expect(deployBanner({ status: 'cancelled' })?.title).toBe('Deployment cancelled')
    expect(deployBanner({ status: 'done' })?.type).toBe('positive')
  })

  it('keeps the plain cancelled line when every node was stopped', () => {
    const b = deployBanner({
      status: 'cancelled',
      statusReason: 'cancelled by the operator',
      nodes: { 'cube-1': stopNode('cube-1', { errCode: 'CANCELLED' }) },
    })
    expect(b).toEqual({
      type: 'warning',
      title: 'Deployment cancelled',
      text: 'Cancelled by the operator. Deploy the cluster again to restart it.',
    })
  })

  it('names the nodes a cancel did not stop', () => {
    const b = deployBanner({
      status: 'cancelled',
      statusReason:
        'cancelled by the operator — restore not stopped, still running on cube-1; may not have been stopped: cube-2',
      nodes: {
        'cube-1': stopNode('cube-1', {
          errCode: 'CANCELLED_TOO_LATE',
          restoreAfterStop: 'running',
        }),
        'cube-2': stopNode('cube-2', { errCode: 'CANCELLED', restoreAfterStop: 'possible' }),
      },
    })
    expect(b?.type).toBe('error')
    expect(b?.title).toBe('Deployment cancelled, 1 server was not stopped')
    expect(b?.text).toBe(
      'Cancelled by the operator — restore not stopped, still running on cube-1; may not have been stopped: cube-2. Deploy the cluster again to restart it.',
    )
  })
})

const stopNode = (hostname: string, over: Partial<NodeDeploy>): NodeDeploy => ({
  hostname,
  machineId: hostname,
  state: 'error',
  updatedAt: '',
  light1: 'red',
  light2: 'off',
  phase: 'error',
  ...over,
})

describe('cancelImpact', () => {
  it('sorts nodes into not stopped, maybe, and the rest', () => {
    const live = (hostname: string, state: NodeDeploy['state'], gates?: number[]) =>
      stopNode(hostname, { state, gates, phase: 'preflight-net' })
    const impact = cancelImpact({
      nodes: {
        n6: live('n6', 'applying', [1, 2, 3]),
        n1: live('n1', 'restoring', [1, 2]),
        n2: live('n2', 'preflight-ok', [1, 2]),
        n3: live('n3', 'preflight-ok'), // manual mode: no go yet
        n4: live('n4', 'preflighting', [1, 2]),
        n5: live('n5', 'done', [1, 2, 3]),
        n7: stopNode('n7', { restoreAfterStop: 'running' }),
      },
    })
    expect(impact).toEqual({ notStopped: ['n1', 'n6'], maybe: ['n2'] })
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

    // Every node can still be stopped: no warning about late nodes.
    expect(screen.queryByText(/will not stop these servers/)).toBeNull()
    expect(screen.queryByText(/may not stop these servers/)).toBeNull()

    await user.click(screen.getByRole('button', { name: 'Cancel deployment' }))
    await waitFor(() => expect(cancelPosts()).toHaveLength(1))
  })

  it('lists in the cancel dialog the nodes a cancel will not stop', async () => {
    const user = userEvent.setup()
    const live = (hostname: string, state: NodeDeploy['state'], gates: number[]) =>
      stopNode(hostname, { state, gates, phase: 'preflight-net' })
    const deploy: Deploy = {
      clusterId: 'c1',
      startedAt: '2026-12-26T00:00:00Z',
      status: 'running',
      nodes: {
        'cube-1': live('cube-1', 'restoring', [1, 2, 3]),
        'cube-2': live('cube-2', 'preflight-ok', [1, 2]),
        'cube-3': live('cube-3', 'preflighting', [1, 2]),
      },
    }
    fetchMock.mockImplementation(
      async () => new Response(JSON.stringify(deploy), { status: 200 }),
    )
    render(<DeployProgress clusterId="c1" />)
    await waitFor(() => expect(screen.getByText('cube-1')).toBeTruthy())
    await user.click(screen.getByRole('button', { name: 'Cancel' }))

    expect(screen.getByText('A cancel will not stop these servers')).toBeTruthy()
    const late = screen.getByText(/Already restoring or later: cube-1\./)
    expect(late.textContent).toContain('Treat these servers as wiped')
    expect(late.textContent).not.toContain('cube-2')
    expect(screen.getByText('A cancel may not stop these servers')).toBeTruthy()
    const maybe = screen.getByText(/The go to restore is already given: cube-2\./)
    expect(maybe.textContent).not.toContain('cube-3')
    // Still the operator's call.
    expect(screen.getByRole('button', { name: 'Cancel deployment' })).toBeTruthy()
  })

  it('shows a late cancel in full and keeps polling until the restore ends', async () => {
    const message =
      'deploy cancelled by operator; the restore had already started on this server: its disks are being overwritten and that cannot be stopped from the driver — treat the server as wiped'
    const late = (over: Partial<NodeDeploy>): Deploy => ({
      clusterId: 'c1',
      startedAt: '2026-12-26T00:00:00Z',
      status: 'cancelled',
      statusReason: 'cancelled by the operator — restore not stopped, still running on cube-1',
      nodes: {
        'cube-1': stopNode('cube-1', {
          errCode: 'CANCELLED_TOO_LATE',
          stoppedIn: 'restoring',
          restoreAfterStop: 'running',
          message,
          progress: [
            { name: 'preflight', status: 'done' },
            { name: 'restore', status: 'active' },
            { name: 'reboot', status: 'pending' },
            { name: 'apply', status: 'pending' },
          ],
          ...over,
        }),
      },
    })
    let doc = late({})
    fetchMock.mockImplementation(async () => new Response(JSON.stringify(doc), { status: 200 }))
    render(<DeployProgress clusterId="c1" />)
    await waitFor(() =>
      expect(screen.getByText('Deployment cancelled, 1 server was not stopped')).toBeTruthy(),
    )
    expect(screen.getByText('CANCELLED_TOO_LATE')).toBeTruthy()
    const msg = screen.getByText(message)
    expect(msg.className).not.toContain('truncate')
    expect(screen.getByTitle('Preflight: done')).toBeTruthy()
    expect(screen.getByTitle('Restore: active')).toBeTruthy()

    // The installer reports restore-done later: the card picks it up by itself.
    const done = `${message}; the restore has now finished: the installer is now waiting and will not boot the new system`
    doc = late({
      restoreAfterStop: 'done',
      message: done,
      progress: [
        { name: 'preflight', status: 'done' },
        { name: 'restore', status: 'done' },
        { name: 'reboot', status: 'pending' },
        { name: 'apply', status: 'pending' },
      ],
    })
    await waitFor(() => expect(screen.getByTitle('Restore: done')).toBeTruthy(), {
      timeout: 4000,
    })
    expect(screen.getByText(done)).toBeTruthy()
  })
})
