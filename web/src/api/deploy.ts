export type DeployState =
  | 'pending'
  | 'bmc-preflight'
  | 'set-boot-pxe'
  | 'power-cycle'
  | 'netbooting'
  | 'preflighting'
  | 'preflight-ok'
  | 'restoring'
  | 'rebooting'
  | 'imaging'
  | 'imaged'
  | 'checked-in'
  | 'waiting-controller'
  | 'net-preflight'
  | 'applying'
  | 'applied'
  | 'done'
  | 'error'

// Traffic-light status for the two deploy gates (green light 1 = network
// preflight, green light 2 = apply).
export type Light = 'off' | 'yellow' | 'green' | 'red'

// Coarse per-node phase shown in the deploy UI.
export type Phase =
  | 'boot'
  | 'preflight-net'
  | 'time'
  | 'wait-for-master'
  | 'applying'
  | 'done'
  | 'error'

export type PreflightResult = { target: string; ok: boolean; detail?: string }

export type NodePreflight = {
  carrierOk: boolean
  clockSkewSec: number
  matrix?: PreflightResult[]
  passed: boolean
  reportedAt: string
}

export type NodeDeploy = {
  hostname: string
  machineId: string
  state: DeployState
  message?: string
  errCode?: string
  // Gate stages authorized for the node (1 = restore).
  gates?: number[]
  // The state the node was in when the driver stopped it.
  stoppedIn?: DeployState
  // What the server's restore did although the node was stopped.
  restoreAfterStop?: 'possible' | 'running' | 'done'
  preflight?: PreflightResult[]
  installerPreflight?: NodePreflight
  updatedAt: string
  light1: Light
  light2: Light
  phase: Phase
  progress?: PhaseCell[]
}

// One cell of the per-node progress strip: preflight → restore → reboot → apply.
export type CellStatus = 'pending' | 'active' | 'done' | 'error'
export type PhaseCell = { name: string; status: CellStatus }

// Overall result of a deploy, derived by the driver from its nodes.
export type DeployStatus = 'running' | 'failed' | 'done' | 'cancelled'

export type Deploy = {
  clusterId: string
  startedAt: string
  status?: DeployStatus
  // Why it failed or was cancelled: the node and code behind it.
  statusReason?: string
  nodes: Record<string, NodeDeploy>
  // Manual step-gated deploy: manualStep is the current gate cursor
  // (1=preflight 2=restore 3=reboot 4=apply-master 5=apply-rest 6=set-ready).
  manual?: boolean
  manualStep?: number
  // Computed: whether the current step's nodes have reached it, so the Next
  // button can gate on real progress (not let the operator click through).
  canAdvance?: boolean
  // Whole-cluster set_ready finished — greens the final step + Set-ready cell.
  setReadyDone?: boolean
}

// Manual-deploy step labels, indexed by manualStep (1..6).
export const MANUAL_STEPS = [
  'Preflight check',
  'Restore all',
  'Reboot all',
  'Applying master',
  'Apply rest',
  'Set ready',
] as const

export type PlanRow = {
  hostname: string
  assigned: boolean
  machineLabel?: string
  bmcAddress?: string
  osDisk?: string
  macs?: string[]
  /** Another cluster whose active deploy already claims this machine. */
  conflict?: string
  /** Why the start would refuse this node (its install disk). */
  problem?: string
}

export type Plan = { allAssigned: boolean; nodes: PlanRow[] }

// getDeployPlan returns the plan body whether or not all nodes are assigned
// (the endpoint uses 409 to signal "not all assigned" but still returns rows).
export const getDeployPlan = async (id: string): Promise<Plan> => {
  const resp = await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/deploy/plan`)
  const body = (await resp.json()) as Plan & { message?: string }
  // A refusal (for example a BMC password to re-enter) has no rows.
  if (!Array.isArray(body.nodes)) {
    throw new Error(body.message ?? `${resp.status} ${resp.statusText}`)
  }
  return body
}

const RETRY_ADVICE = 'Fix the cause, then deploy the cluster again.'

// failedText joins the driver's reason and the advice: one full stop between
// them, and no second advice when the reason already carries one.
const failedText = (reason?: string): string => {
  const r = (reason ?? '').trim()
  if (!r) return `A node failed. ${RETRY_ADVICE}`
  const sentence = /[.!?]$/.test(r) ? r : `${r}.`
  return /deploy the cluster again/i.test(sentence)
    ? sentence
    : `${sentence} ${RETRY_ADVICE}`
}

// setReadyCell is the master's set-ready cell; undefined when this run has
// none (the master is not part of it, or an older driver).
const setReadyCell = (d: Pick<Deploy, 'nodes'>): PhaseCell | undefined =>
  Object.values(d.nodes ?? {})
    .flatMap((n) => n.progress ?? [])
    .find((c) => c.name === 'set-ready')

// deployBanner is the overall-result line of the deploy progress card; null
// while the deploy is running or its status is unknown (an older driver).
export const deployBanner = (
  d: Pick<Deploy, 'status' | 'statusReason'> &
    Partial<Pick<Deploy, 'nodes' | 'setReadyDone'>>,
): { type: 'error' | 'warning' | 'positive'; title: string; text: string } | null => {
  switch (d.status) {
    case 'failed':
      return {
        type: 'error',
        title: 'Deployment failed',
        text: failedText(d.statusReason),
      }
    case 'cancelled': {
      // The reason names the servers the cancel did not, or may not, stop.
      const r = (d.statusReason ?? '').trim() || 'cancelled by the operator'
      const late = Object.values(d.nodes ?? {}).filter(
        (n) => n.errCode === 'CANCELLED_TOO_LATE',
      ).length
      return {
        type: late > 0 ? 'error' : 'warning',
        title:
          late > 0
            ? `Deployment cancelled, ${late} ${late === 1 ? 'server was' : 'servers were'} not stopped`
            : 'Deployment cancelled',
        text: `${r[0].toUpperCase()}${r.slice(1)}. Deploy the cluster again to restart it.`,
      }
    }
    case 'done': {
      const installed = 'Every node finished applying its snapshot.'
      if (d.setReadyDone) {
        return {
          type: 'positive',
          title: 'Cluster ready',
          text: `${installed} Set ready has finished.`,
        }
      }
      return {
        type: 'positive',
        title: 'All nodes installed',
        text: setReadyCell({ nodes: d.nodes ?? {} })
          ? `${installed} Set ready is still running on the master. The cluster is not ready yet.`
          : installed,
      }
    }
  }
  return null
}

const throwOnError = async (resp: Response): Promise<unknown> => {
  if (resp.ok) {
    if (resp.status === 204) return undefined
    try {
      return await resp.json()
    } catch {
      return undefined // empty/non-JSON success body is fine
    }
  }
  let message = `${resp.status} ${resp.statusText}`
  try {
    const b = (await resp.json()) as { message?: string }
    if (b.message) message = b.message
  } catch {
    // keep status text
  }
  throw new Error(message)
}

export const startDeploy = async (
  id: string,
  opts?: {
    hostnames?: string[]
    manual?: boolean
    image?: string
    optOutRepair?: boolean
    simulateAirgap?: boolean
  },
): Promise<void> => {
  await throwOnError(
    await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/deploy`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        confirm: true,
        hostnames: opts?.hostnames,
        manual: opts?.manual ?? false,
        image: opts?.image ?? '',
        optOutRepair: opts?.optOutRepair ?? false,
        simulateAirgap: opts?.simulateAirgap ?? false,
      }),
    }),
  )
}

// advanceStep clears the current manual-deploy gate (operator "Next").
export const advanceStep = async (id: string): Promise<void> => {
  await throwOnError(
    await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/deploy/step/next`, {
      method: 'POST',
    }),
  )
}

export const getDeployStatus = async (id: string): Promise<Deploy | null> => {
  const resp = await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/deploy`)
  if (resp.status === 404) return null
  return (await throwOnError(resp)) as Deploy
}

export const cancelDeploy = async (id: string): Promise<void> => {
  await throwOnError(
    await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/deploy/cancel`, {
      method: 'POST',
    }),
  )
}

const RESTORE_GATE = 1
const PAST_RESTORE_START: DeployState[] = [
  'restoring',
  'rebooting',
  'checked-in',
  'waiting-controller',
  'net-preflight',
  'applying',
  'applied',
]

// cancelImpact names the nodes a cancel sent now would not stop (restoring or
// later) and those it may not stop (the go to restore is already given).
export const cancelImpact = (
  d: Pick<Deploy, 'nodes'>,
): { notStopped: string[]; maybe: string[] } => {
  const nodes = Object.values(d.nodes ?? {}).sort((a, b) =>
    a.hostname.localeCompare(b.hostname),
  )
  return {
    notStopped: nodes
      .filter((n) => PAST_RESTORE_START.includes(n.state))
      .map((n) => n.hostname),
    maybe: nodes
      .filter(
        (n) => n.state === 'preflight-ok' && (n.gates ?? []).includes(RESTORE_GATE),
      )
      .map((n) => n.hostname),
  }
}

// restoreOpen: a stopped node whose restore may still be running.
export const restoreOpen = (n: NodeDeploy): boolean =>
  n.state === 'error' &&
  (n.restoreAfterStop === 'running' || n.restoreAfterStop === 'possible')

// A deploy node is done stepping when it reaches a terminal state.
export const isTerminal = (s: DeployState): boolean =>
  s === 'done' || s === 'error'

// set_ready (FTS finalize) — the operator supplies the external network; the
// master agent polls this and runs `cluster set_ready`.
export type SetReady = {
  trigger: boolean
  createExternal: boolean
  cidr: string
  gateway: string
  ipRange: string
  ready: boolean
  message?: string
}

export const getSetReady = async (id: string): Promise<SetReady | null> => {
  const resp = await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/set-ready`)
  if (!resp.ok) return null
  return (await resp.json()) as SetReady
}

export const submitSetReady = async (
  id: string,
  input: { createExternal: boolean; cidr: string; gateway: string; ipRange: string },
): Promise<void> => {
  await throwOnError(
    await fetch(`/api/v1/clusters/${encodeURIComponent(id)}/set-ready`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(input),
    }),
  )
}

// rekickPreflight asks a parked node's installer agent to redo preflight in
// place (fresh check-in + updated snapshot) — no PXE reboot.
export const rekickPreflight = async (
  id: string,
  hostname: string,
): Promise<void> => {
  await throwOnError(
    await fetch(
      `/api/v1/clusters/${encodeURIComponent(id)}/deploy/preflight/rekick/${encodeURIComponent(hostname)}`,
      { method: 'POST' },
    ),
  )
}

// PxeImage is one bootable image on the PXE server (deploy/inspect picker).
export type PxeImage = { name: string; default: boolean }

// stripBootMode drops the trailing "(UEFI)"/"(BIOS)" from a grub entry name for
// display — the firmware mode is noise to the operator. The raw name is kept as
// the value sent to the API (it must match the grub menuentry exactly).
export const stripBootMode = (name: string): string =>
  name.replace(/\s*\((?:UEFI|BIOS)\)\s*$/i, '')

// listPxeImages returns the PXE server's images (empty if selection disabled).
export const listPxeImages = async (): Promise<PxeImage[]> => {
  const resp = await fetch('/api/v1/pxe/images')
  if (!resp.ok) return []
  const body = (await resp.json()) as { images?: PxeImage[] }
  return body.images ?? []
}
