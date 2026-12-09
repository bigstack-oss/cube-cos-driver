// @vitest-environment jsdom
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { InstallModal } from './InstallModal'

const fetchMock = vi.fn()

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})

const artifacts = {
  AppFW: [
    'rancher-cluster-image-rke2-v1.32.4.raw',
    'manila-service-image-yoga.qcow2',
    'amphora-x64-haproxy-yoga.qcow2',
  ],
  CMP: ['cube-portal-2.1.0.pigz'],
  Advisor: ['cube-advisor-1.0.0.pigz'],
}

// Shared fetch stub for clusters/cluster-detail/artifacts/install-POST.
const stubFetch = (
  arts: typeof artifacts = artifacts,
  info: Record<string, unknown> = {},
  matrix: unknown[] = [],
) => {
  fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url === '/api/v1/enterprise/matrix') {
      return new Response(JSON.stringify(matrix), { status: 200 })
    }
    if (url === '/api/v1/clusters') {
      return new Response(
        JSON.stringify([{ id: 'aabbccddee01', name: 'sky-lab', nodes: [] }]),
        { status: 200 },
      )
    }
    if (url === '/api/v1/clusters/aabbccddee01') {
      return new Response(
        JSON.stringify({
          clusterInfo: { id: 'aabbccddee01', name: 'sky-lab' },
          clusterConfig: { HASettings: { virtualIP: '10.32.10.140' } },
          nodeData: [],
        }),
        { status: 200 },
      )
    }
    if (url === '/api/v1/enterprise/artifacts') {
      return new Response(JSON.stringify(arts), { status: 200 })
    }
    if (url.endsWith('/enterprise/cluster-info') && init?.method === 'POST') {
      return new Response(
        JSON.stringify({
          projects: ['admin'],
          networks: ['public'],
          airgapSupported: false,
          suggestedLBIP: '',
          suggestedStorage: 'CubeStorage',
          version: '3.1.0',
          manifest: '',
          manifests: [],
          ...info,
        }),
        { status: 200 },
      )
    }
    // No install in flight (reattach probe): 404.
    if (url.includes('/enterprise/install?') && (!init || init.method === undefined)) {
      return new Response('not found', { status: 404 })
    }
    if (url.endsWith('/enterprise/install') && init?.method === 'POST') {
      const params = JSON.parse(init.body as string).params
      return new Response(
        JSON.stringify({
          ClusterID: 'aabbccddee01',
          Module: 'cmp',
          StartedAt: '',
          Manual: false,
          ManualStep: 0,
          SimulateAirgap: false,
          Params: params,
          Steps: [],
          Current: 0,
          State: 'running',
          Portal: '',
        }),
        { status: 200 },
      )
    }
    return new Response('{}', { status: 200 })
  })
}

describe('InstallModal', () => {
  it('shows CMP-only fields and posts PascalCase params to startInstall', async () => {
    const user = userEvent.setup()
    stubFetch()

    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )

    // CMP-only fields present.
    expect(screen.getByLabelText('Framework')).toBeTruthy()
    expect(screen.getByLabelText('.pigz package')).toBeTruthy()

    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')

    // VIP-derived password placeholder.
    await waitFor(() =>
      expect(screen.getByLabelText('Password').getAttribute('placeholder')).toBe(
        'Cube@10.140',
      ),
    )

    await user.clear(screen.getByLabelText('Framework'))
    await user.type(screen.getByLabelText('Framework'), 'demo-project')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')

    await waitFor(() =>
      expect(
        screen.getByText('rancher-cluster-image-rke2-v1.32.4.raw'),
      ).toBeTruthy(),
    )
    await user.selectOptions(
      screen.getByLabelText('OS image'),
      'rancher-cluster-image-rke2-v1.32.4.raw',
    )
    await user.selectOptions(
      screen.getByLabelText('.pigz package'),
      'cube-portal-2.1.0.pigz',
    )

    await user.click(screen.getByRole('button', { name: 'Install' }))

    await waitFor(() => {
      const posted = fetchMock.mock.calls.find(
        (c) =>
          typeof c[0] === 'string' &&
          (c[0] as string).endsWith('/enterprise/install') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      expect(posted).toBeTruthy()
      const body = JSON.parse((posted![1] as RequestInit).body as string)
      expect(body.module).toBe('cmp')
      expect(body.password).toBe('')
      expect(body.params.Project).toBe('demo-project')
      expect(body.params.PublicNet).toBe('public')
      expect(body.params.MgmtNet).toBe('public')
      expect(body.params.LBIP).toBe('10.32.36.120')
      expect(body.params.OSImage).toMatch(/\.raw$/)
      expect(body.params.AppFile).toBe('cube-portal-2.1.0.pigz')
      // Framework defaults to the Project value (no framework_list API exists).
      expect(body.params.Framework).toBe('demo-project')
      expect(body.params.FsImage).toBe('manila-service-image-yoga.qcow2')
      expect(body.params.LBImage).toBe('amphora-x64-haproxy-yoga.qcow2')
    })

    await waitFor(() =>
      expect(screen.getByLabelText('install progress')).toBeTruthy(),
    )
  })

  it('installs from an extpack with the manifest OS image when appfw/ holds only a .ext', async () => {
    const user = userEvent.setup()
    stubFetch(
      { AppFW: ['CUBE_3.2.0_20261007-0633_.ext'], CMP: ['cube-portal-2.1.1+rev4902.pigz'], Advisor: [] },
      { manifest: 'v3.2.0', manifestOSImage: 'rancher-cluster-image-rke2-v1.32.4' },
    )
    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')
    await waitFor(() => expect(screen.getByLabelText('Extpack')).toBeTruthy())
    expect((screen.getByLabelText('Extpack') as HTMLSelectElement).value).toBe('CUBE_3.2.0_20261007-0633_.ext')
    await waitFor(() => expect(screen.getByText('rancher-cluster-image-rke2-v1.32.4')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('OS image'), 'rancher-cluster-image-rke2-v1.32.4')
    await user.selectOptions(screen.getByLabelText('.pigz package'), 'cube-portal-2.1.1+rev4902.pigz')
    await user.click(screen.getByRole('button', { name: 'Install' }))
    await waitFor(() => {
      const posted = fetchMock.mock.calls.find(
        (c) => typeof c[0] === 'string' && (c[0] as string).endsWith('/enterprise/install') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      expect(posted).toBeTruthy()
      const params = JSON.parse((posted![1] as RequestInit).body as string).params
      expect(params.ExtpackFile).toBe('CUBE_3.2.0_20261007-0633_.ext')
      expect(params.OSImage).toBe('rancher-cluster-image-rke2-v1.32.4')
    })
  })

  it('labels .pigz options with version and matrix status', async () => {
    const user = userEvent.setup()
    stubFetch(
      { AppFW: [], CMP: ['cube-portal-2.1.1+rev4902.pigz', 'cube-portal-9.0.0.pigz'], Advisor: [] },
      { manifest: 'v3.2.0', manifests: ['v3.2.0'] },
      [{ name: 'v3.2.0', match: { version: '3.2.0' }, modules: { cmp: [{ version: '2.1.1', status: 'supported' }] } }],
    )
    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await waitFor(() => expect(screen.getByText('2.1.1 · supported — cube-portal-2.1.1+rev4902.pigz')).toBeTruthy())
    expect(screen.getByText('9.0.0 · not in matrix — cube-portal-9.0.0.pigz')).toBeTruthy()
  })

  it('keeps two builds of one version distinguishable', async () => {
    const user = userEvent.setup()
    stubFetch(
      { AppFW: [], CMP: ['cube-portal-2.1.1+rev4902.pigz', 'cube-portal-2.1.1+rev4950.pigz'], Advisor: [] },
      { manifest: 'v3.2.0', manifests: ['v3.2.0'] },
      [{ name: 'v3.2.0', match: { version: '3.2.0' }, modules: { cmp: [{ version: '2.1.1', status: 'supported' }] } }],
    )
    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await waitFor(() => expect(screen.getByText('2.1.1 · supported — cube-portal-2.1.1+rev4902.pigz')).toBeTruthy())
    expect(screen.getByText('2.1.1 · supported — cube-portal-2.1.1+rev4950.pigz')).toBeTruthy()
  })

  it('sends lab when the lab checkbox is ticked', async () => {
    const user = userEvent.setup()
    stubFetch()
    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')
    await waitFor(() => expect(screen.getByText('rancher-cluster-image-rke2-v1.32.4.raw')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('OS image'), 'rancher-cluster-image-rke2-v1.32.4.raw')
    await user.selectOptions(screen.getByLabelText('.pigz package'), 'cube-portal-2.1.0.pigz')
    const postedBody = () => {
      const posted = fetchMock.mock.calls.find(
        (c) => typeof c[0] === 'string' && (c[0] as string).endsWith('/enterprise/install') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      return posted ? JSON.parse((posted[1] as RequestInit).body as string) : null
    }
    await user.click(screen.getByLabelText(/Lab install/))
    await user.click(screen.getByLabelText(/Lab install/))
    await user.click(screen.getByRole('button', { name: 'Install' }))
    await waitFor(() => expect(postedBody()).toBeTruthy())
    expect('lab' in postedBody()).toBe(false)
  })

  it('sends lab=true when ticked', async () => {
    const user = userEvent.setup()
    stubFetch()
    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')
    await waitFor(() => expect(screen.getByText('rancher-cluster-image-rke2-v1.32.4.raw')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('OS image'), 'rancher-cluster-image-rke2-v1.32.4.raw')
    await user.selectOptions(screen.getByLabelText('.pigz package'), 'cube-portal-2.1.0.pigz')
    await user.click(screen.getByLabelText(/Lab install/))
    await user.click(screen.getByRole('button', { name: 'Install' }))
    await waitFor(() => {
      const posted = fetchMock.mock.calls.find(
        (c) => typeof c[0] === 'string' && (c[0] as string).endsWith('/enterprise/install') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      expect(posted).toBeTruthy()
      expect(JSON.parse((posted![1] as RequestInit).body as string).lab).toBe(true)
    })
  })

  it('keeps Install disabled for cmp until a .pigz is selected', async () => {
    const user = userEvent.setup()
    stubFetch()

    render(
      <MemoryRouter>
        <InstallModal module="cmp" onClose={vi.fn()} />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await user.clear(screen.getByLabelText('Framework'))
    await user.type(screen.getByLabelText('Framework'), 'demo-project')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')
    await waitFor(() =>
      expect(
        screen.getByText('rancher-cluster-image-rke2-v1.32.4.raw'),
      ).toBeTruthy(),
    )
    await user.selectOptions(
      screen.getByLabelText('OS image'),
      'rancher-cluster-image-rke2-v1.32.4.raw',
    )

    // Cluster + Project + LB IP + OS image filled, but no .pigz selected yet.
    expect(
      screen.getByRole('button', { name: 'Install' }).hasAttribute('disabled'),
    ).toBe(true)

    await user.selectOptions(
      screen.getByLabelText('.pigz package'),
      'cube-portal-2.1.0.pigz',
    )

    expect(
      screen.getByRole('button', { name: 'Install' }).hasAttribute('disabled'),
    ).toBe(false)
  })

  it('shows advisor-only fields and disables submit until package + LB IP are set', async () => {
    const user = userEvent.setup()
    stubFetch()

    render(
      <MemoryRouter>
        <InstallModal module="advisor" onClose={vi.fn()} />
      </MemoryRouter>,
    )

    // Advisor-only fields present (no CMP-only .pigz-package ambiguity since
    // only one module's fields render at a time).
    expect(screen.getByLabelText('.pigz package')).toBeTruthy()
    expect(screen.getByLabelText('Advisor LB IP')).toBeTruthy()

    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await user.clear(screen.getByLabelText('Framework'))
    await user.type(screen.getByLabelText('Framework'), 'demo-project')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')
    await waitFor(() =>
      expect(
        screen.getByText('rancher-cluster-image-rke2-v1.32.4.raw'),
      ).toBeTruthy(),
    )
    await user.selectOptions(
      screen.getByLabelText('OS image'),
      'rancher-cluster-image-rke2-v1.32.4.raw',
    )

    // Cluster + Project + LB IP + OS image filled, but no advisor package or
    // Advisor LB IP set yet.
    expect(
      screen.getByRole('button', { name: 'Install' }).hasAttribute('disabled'),
    ).toBe(true)

    await user.selectOptions(
      screen.getByLabelText('.pigz package'),
      'cube-advisor-1.0.0.pigz',
    )

    // Package selected but no Advisor LB IP yet — still disabled.
    expect(
      screen.getByRole('button', { name: 'Install' }).hasAttribute('disabled'),
    ).toBe(true)

    await user.type(screen.getByLabelText('Advisor LB IP'), '10.32.36.121')

    expect(
      screen.getByRole('button', { name: 'Install' }).hasAttribute('disabled'),
    ).toBe(false)

    await user.click(screen.getByRole('button', { name: 'Install' }))

    await waitFor(() => {
      const posted = fetchMock.mock.calls.find(
        (c) =>
          typeof c[0] === 'string' &&
          (c[0] as string).endsWith('/enterprise/install') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      expect(posted).toBeTruthy()
      const body = JSON.parse((posted![1] as RequestInit).body as string)
      expect(body.module).toBe('advisor')
      expect(body.params.AdvisorFile).toBe('cube-advisor-1.0.0.pigz')
      expect(body.params.AdvisorLBIP).toBe('10.32.36.121')
      expect(body.params.AdvisorProviderURL).toBe('https://api.anthropic.com/v1')
      expect(body.params.AdvisorProviderModel).toBe('claude-sonnet-5')
      // No key typed → none sent; the driver never invents one.
      expect(body.providerKey).toBeUndefined()
      expect(body.params.Framework).toBe('demo-project')
      // CMP-only field stays empty for an advisor install.
      expect(body.params.AppFile).toBe('')
      // The package store goes with lab defaults.
      expect(body.params.AdvisorUpdates).toEqual({
        Enabled: true,
        Storage: '100Gi',
        StorageClass: '',
        HostPath: '',
        QuotaGiB: 80,
      })
    })
  })

  it('refuses a package store quota at or over its size', async () => {
    const user = userEvent.setup()
    stubFetch()

    render(
      <MemoryRouter>
        <InstallModal module="advisor" onClose={vi.fn()} />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')
    await user.type(screen.getByLabelText('LB IP'), '10.32.36.120')
    await waitFor(() =>
      expect(
        screen.getByText('rancher-cluster-image-rke2-v1.32.4.raw'),
      ).toBeTruthy(),
    )
    await user.selectOptions(
      screen.getByLabelText('OS image'),
      'rancher-cluster-image-rke2-v1.32.4.raw',
    )
    await user.selectOptions(
      screen.getByLabelText('.pigz package'),
      'cube-advisor-1.0.0.pigz',
    )
    await user.type(screen.getByLabelText('Advisor LB IP'), '10.32.36.121')
    const install = () => screen.getByRole('button', { name: 'Install' })
    expect(install().hasAttribute('disabled')).toBe(false)

    await user.clear(screen.getByLabelText('Store quota (GiB)'))
    await user.type(screen.getByLabelText('Store quota (GiB)'), '100')
    expect(screen.getByText(/Quota must be less than storage/)).toBeTruthy()
    expect(install().hasAttribute('disabled')).toBe(true)

    await user.type(screen.getByLabelText('Store host path'), 'srv/updates')
    await user.clear(screen.getByLabelText('Store quota (GiB)'))
    await user.type(screen.getByLabelText('Store quota (GiB)'), '50')
    expect(screen.getByText('Host path must be absolute.')).toBeTruthy()

    // Turning the store off clears the check.
    await user.click(screen.getByLabelText(/Update package store/))
    expect(screen.queryByLabelText('Store size')).toBeNull()
    expect(install().hasAttribute('disabled')).toBe(false)
  })
  it('disables the address fields while free addresses are detected', async () => {
    const user = userEvent.setup()
    stubFetch(artifacts, { suggestedAdvisorLBIP: '10.32.36.121' })
    const stubbed = fetchMock.getMockImplementation()!
    let release = () => {}
    const gate = new Promise<void>((r) => (release = r))
    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url.endsWith('/enterprise/cluster-info')) await gate
      return stubbed(url, init)
    })

    render(
      <MemoryRouter>
        <InstallModal module="advisor" onClose={vi.fn()} />
      </MemoryRouter>,
    )
    await waitFor(() => expect(screen.getByText('sky-lab')).toBeTruthy())
    await user.selectOptions(screen.getByLabelText('Cluster'), 'aabbccddee01')

    const adv = screen.getByLabelText('Advisor LB IP') as HTMLInputElement
    await waitFor(() => expect(adv.disabled).toBe(true))
    expect(adv.placeholder).toBe('Detecting a free address…')
    expect((screen.getByLabelText('LB IP') as HTMLInputElement).disabled).toBe(true)
    expect(
      (screen.getByLabelText('Web-console addresses') as HTMLInputElement).disabled,
    ).toBe(true)

    release()
    await waitFor(() => expect(adv.disabled).toBe(false))
    expect(adv.value).toBe('10.32.36.121')
  })
})
