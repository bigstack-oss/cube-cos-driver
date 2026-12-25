// Thin fetch wrappers for the /api/v1 enterprise-module-install endpoints.
// The Go Install/Step/InstallParams/Artifacts structs have no json tags, so
// their wire keys are the Go field names verbatim (PascalCase). Only the POST
// request body's top-level keys are lowercase (the handler's request struct
// IS tagged).

export type StepState = 'pending' | 'active' | 'done' | 'error' | 'skipped'
export type InstallState = 'running' | 'done' | 'error' | 'cancelled'

export type InstallParams = {
  Project: string
  PublicNet: string
  MgmtNet: string
  LBIP: string
  OSImage: string
  // an extpack (.ext under appfw/) to import the appfw images from, instead of FsImage/LBImage/OSImage files
  ExtpackFile?: string
  Framework: string
  AppFile: string
  FsImage: string
  LBImage: string
  AdvisorFile: string
  AdvisorLBIP: string
  // Web-console origin addresses, one per upstream; empty leaves it off.
  AdvisorPool: string[]
  // The origin browsers reach the advisor on; '' = https://<AdvisorLBIP>.
  AdvisorBaseURL: string
  AdvisorProviderURL: string
  AdvisorProviderModel: string
  // The firmware/fixpack package store; omitted = the driver's defaults.
  AdvisorUpdates?: UpdateStore
  StorageBackend: string
}

// The Advisor's package store (chart value `updates`).
export type UpdateStore = {
  Enabled: boolean
  // PVC size in Gi or Ti, e.g. '100Gi'.
  Storage: string
  // '' = the cluster's default storage class.
  StorageClass: string
  // Absolute node path used instead of the PVC; '' = a PVC.
  HostPath: string
  // Must stay under Storage.
  QuotaGiB: number
}

export const DEFAULT_UPDATE_STORE: UpdateStore = {
  Enabled: true,
  Storage: '100Gi',
  StorageClass: '',
  HostPath: '',
  QuotaGiB: 80,
}

// Mirrors the driver's check; returns an error message or ''.
export function updateStoreError(u: UpdateStore): string {
  if (!u.Enabled) return ''
  const m = /^([1-9][0-9]*)(Gi|Ti)$/.exec(u.Storage.trim())
  if (!m) return 'Storage must be a whole number of Gi or Ti (e.g. 100Gi).'
  const gib = Number(m[1]) * (m[2] === 'Ti' ? 1024 : 1)
  if (!Number.isInteger(u.QuotaGiB) || u.QuotaGiB <= 0)
    return 'Quota must be a positive whole number of GiB.'
  if (u.QuotaGiB >= gib) return `Quota must be less than storage (${gib} GiB).`
  const hp = u.HostPath.trim()
  if (hp && !hp.startsWith('/')) return 'Host path must be absolute.'
  return ''
}

export type Step = {
  Name: string
  Title: string
  State: StepState
  Output: string
  Err: string
  StartedAt?: string
  FinishedAt?: string
}

export type Install = {
  ClusterID: string
  Module: string
  Op?: 'install' | 'uninstall'
  Host?: string
  StartedAt: string
  Manual: boolean
  ManualStep: number
  SimulateAirgap: boolean
  Params: InstallParams
  Steps: Step[]
  Current: number
  State: InstallState
  Portal: string
  // Checks the run skipped (no signature, no .md5, no matching manifest).
  Warnings?: string[] | null
}

export type Artifacts = { AppFW: string[]; CMP: string[]; Advisor: string[] }

export type Module = 'appfw' | 'cmp' | 'advisor'

export type StartInstallBody = {
  module: Module
  params: InstallParams
  manual: boolean
  simulateAirgap: boolean
  password: string
  manifest: string
  // ad-hoc target by VIP instead of a configured cluster (optional)
  vip?: string
  // The advisor's inference API key; filed on the driver for the run, never
  // stored with the run.
  providerKey?: string
  // allow package versions outside the support matrix
  lab?: boolean
}

const jsonOrThrow = async (resp: Response): Promise<unknown> => {
  if (resp.ok) {
    return resp.status === 204 ? undefined : resp.json()
  }
  let message = `${resp.status} ${resp.statusText}`
  try {
    const body = (await resp.json()) as { message?: string }
    if (body.message) message = body.message
  } catch {
    // keep the status text
  }
  throw new Error(message)
}

export const getArtifacts = async (): Promise<Artifacts> =>
  (await jsonOrThrow(await fetch('/api/v1/enterprise/artifacts'))) as Artifacts

// The enterprise images folder (App-Framework + CubeCMP + Advisor install
// artifacts). Large; can live on separately-mounted media (USB / virtual
// media), pointed at from the UI — kept apart from the cluster snapshot store.
export type EnterpriseDir = {
  imageDir: string
  mounted: boolean
  appfwCount: number
  cmpCount: number
  advisorCount: number
}

export const getEnterpriseDir = async (): Promise<EnterpriseDir> =>
  (await jsonOrThrow(await fetch('/api/v1/enterprise/dir'))) as EnterpriseDir

// Server-side directory listing so the UI can browse the driver host's
// filesystem to the enterprise images folder (e.g. a mounted USB).
export type DirListing = { path: string; parent: string; dirs: string[] }

export const listDirs = async (path: string): Promise<DirListing> =>
  (await jsonOrThrow(
    await fetch(`/api/v1/fs/dirs?path=${encodeURIComponent(path)}`),
  )) as DirListing

// Block devices (removable media etc.) the operator can mount to reach images.
export type BlockDevice = {
  name: string
  size: string
  fstype: string
  label: string
  mountpoint: string
  removable: boolean
}

export const getDevices = async (): Promise<BlockDevice[]> => {
  const r = (await jsonOrThrow(await fetch('/api/v1/fs/devices'))) as {
    devices?: BlockDevice[]
  }
  return r.devices ?? []
}

// mountDevice mounts a /dev device and returns its mountpoint; throws the
// server's message on failure.
export const mountDevice = async (device: string): Promise<string> => {
  const r = (await jsonOrThrow(
    await fetch('/api/v1/fs/mount', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ device }),
    }),
  )) as { mountpoint: string }
  return r.mountpoint
}

// setEnterpriseDir points the driver at a new enterprise images folder; throws
// the server's message on a bad path (not a directory / not mounted).
export const setEnterpriseDir = async (
  imageDir: string,
): Promise<EnterpriseDir> =>
  (await jsonOrThrow(
    await fetch('/api/v1/enterprise/dir', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ imageDir }),
    }),
  )) as EnterpriseDir

export const startInstall = async (
  id: string,
  body: StartInstallBody,
): Promise<Install> =>
  (await jsonOrThrow(
    await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/enterprise/install`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }),
  )) as Install

export type StartUninstallBody = {
  module: Module
  // framework name to tear down (defaults to "appfw" server-side); the backend
  // needs a name, not the install image params.
  params: { Project?: string; Framework?: string }
  manual: boolean
  // ad-hoc target by VIP instead of a configured cluster (optional)
  vip?: string
}

export const startUninstall = async (
  id: string,
  body: StartUninstallBody,
): Promise<Install> =>
  (await jsonOrThrow(
    await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/enterprise/uninstall`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }),
  )) as Install

// listInstalls returns every known install run across all clusters (dashboard).
export const listInstalls = async (): Promise<Install[]> =>
  (await jsonOrThrow(await fetch('/api/v1/enterprise/installs'))) as Install[]

// StepStats maps a step Name to its median observed duration (seconds) across
// past runs — the data-driven "typical" baseline for the progress view.
export type StepStats = Record<string, number>

export const getStepStats = async (): Promise<StepStats> => {
  const resp = await fetch('/api/v1/enterprise/step-stats')
  if (!resp.ok) return {}
  const body = (await resp.json()) as { stepDurations?: StepStats }
  return body.stepDurations ?? {}
}

export const getInstall = async (
  id: string,
  module: Module,
): Promise<Install> =>
  (await jsonOrThrow(
    await fetch(
      `/api/v1/clusters/${encodeURIComponent(id)}/enterprise/install?module=${encodeURIComponent(module)}`,
    ),
  )) as Install

export const nextStep = async (id: string, module: Module): Promise<Install> =>
  (await jsonOrThrow(
    await fetch(
      `/api/v1/clusters/${encodeURIComponent(id)}/enterprise/install/step/next?module=${encodeURIComponent(module)}`,
      { method: 'POST' },
    ),
  )) as Install

export const cancelInstall = async (id: string, module: Module): Promise<void> => {
  await jsonOrThrow(
    await fetch(
      `/api/v1/clusters/${encodeURIComponent(id)}/enterprise/install/cancel?module=${encodeURIComponent(module)}`,
      { method: 'POST' },
    ),
  )
}

// ClusterInfo is the selected cluster's OpenStack projects + networks (and
// whether it supports air-gap simulation), used to populate the install form.
export type ClusterInfo = {
  projects: string[]
  networks: string[]
  airgapSupported: boolean
  suggestedLBIP: string
  suggestedStorage: string
  version: string
  manifest: string
  // the matched manifest's appfw.osImage: the rancher glance image an extpack carries
  manifestOSImage?: string
  suggestedAdvisorPool?: string[]
  // the advisor's own LB IP: its current one, else a free address outside the pool
  suggestedAdvisorLBIP?: string
  manifests: string[]
}

export const clusterInfo = async (
  id: string,
  password: string,
  vip?: string,
  framework?: string,
): Promise<ClusterInfo> =>
  (await jsonOrThrow(
    await fetch(
      `/api/v1/clusters/${encodeURIComponent(id)}/enterprise/cluster-info`,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ password, vip, framework }),
      },
    ),
  )) as ClusterInfo

export type MatrixStatus = 'supported' | 'untested' | 'deprecated' | 'blocked'
export type ModuleEntry = {
  version: string
  status: MatrixStatus
  reason?: string
  link?: string
}
export type Manifest = {
  name: string
  schema?: number
  match: { version: string }
  modules?: Record<string, ModuleEntry[]>
}

export const getMatrix = async (): Promise<Manifest[]> =>
  (await jsonOrThrow(await fetch('/api/v1/enterprise/matrix'))) as Manifest[]

// Same patterns as the Go side: X.Y.Z, optional +build / -build tag.
const versionRE = {
  cmp: /^cube-portal-(\d+\.\d+\.\d+)(?:[+-][^/]*)?\.pigz$/,
  advisor: /^cube-advisor-(\d+\.\d+\.\d+)(?:[+-][^/]*)?\.pigz$/,
}

export function artifactVersion(
  module: 'cmp' | 'advisor',
  file: string,
): string | null {
  return versionRE[module].exec(file)?.[1] ?? null
}
