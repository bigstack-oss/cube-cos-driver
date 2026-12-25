import { Machine, MachineInput } from '../model/machine'

const jsonOrThrow = async (resp: Response): Promise<unknown> => {
  if (resp.ok) return resp.status === 204 ? undefined : resp.json()
  let message = `${resp.status} ${resp.statusText}`
  try {
    const body = (await resp.json()) as { message?: string }
    if (body.message) message = body.message
  } catch {
    // keep status text
  }
  throw new Error(message)
}

export const listMachines = async (): Promise<Machine[]> =>
  (await jsonOrThrow(await fetch('/api/v1/machines'))) as Machine[]

export const createMachine = async (input: MachineInput): Promise<Machine> =>
  (await jsonOrThrow(
    await fetch('/api/v1/machines', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(input),
    }),
  )) as Machine

export const updateMachine = async (
  id: string,
  input: MachineInput,
): Promise<Machine> =>
  (await jsonOrThrow(
    await fetch(`/api/v1/machines/${encodeURIComponent(id)}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(input),
    }),
  )) as Machine

export const deleteMachine = async (id: string): Promise<void> => {
  await jsonOrThrow(
    await fetch(`/api/v1/machines/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  )
}

export const fetchMachineHardware = async (id: string): Promise<void> => {
  await jsonOrThrow(
    await fetch(`/api/v1/machines/${encodeURIComponent(id)}/fetch`, {
      method: 'POST',
    }),
  )
}

// Inspect (hardware discovery) boot: power-cycle machines into an inventory-only
// boot that reports CPU/mem/disk/NIC, then halts.
export type InspectStatus = {
  machineId: string
  label: string
  state: string // booting | reported | error
  message?: string
  updatedAt: string
}

export const startInspect = async (
  ids: string[],
  image?: string,
): Promise<void> => {
  await jsonOrThrow(
    await fetch('/api/v1/machines/inspect', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ids, image: image ?? '' }),
    }),
  )
}

export const getInspectStatus = async (): Promise<InspectStatus[]> => {
  const resp = await fetch('/api/v1/machines/inspect')
  if (!resp.ok) return []
  return (await resp.json()) as InspectStatus[]
}

export type ImportRowError = { row: number; message: string }
// errors is null from a driver older than the #193 follow-up.
export type ImportResult = {
  created: number
  errors?: ImportRowError[] | null
}

export const importMachines = async (file: File): Promise<ImportResult> => {
  const form = new FormData()
  form.append('file', file)
  return (await jsonOrThrow(
    await fetch('/api/v1/machines/import', { method: 'POST', body: form }),
  )) as ImportResult
}

// importSummary is the result sentence of an import, for the dialog and the
// pool page.
export const importSummary = (res: ImportResult): string => {
  const skipped = res.errors ?? []
  const parts = [`Imported ${res.created} machine(s).`]
  if (skipped.length) {
    parts.push(
      `${skipped.length} row(s) skipped: ` +
        skipped.map((e) => `row ${e.row} (${e.message})`).join(', ') +
        '.',
    )
  }
  if (res.created) {
    parts.push(
      'Their hardware is being read in the background.',
      'A server can be assigned once its status is Ready.',
    )
  }
  return parts.join(' ')
}

export const importTemplateUrl = '/api/v1/machines/import/template'

export const assignMachine = async (
  id: string,
  clusterId: string,
  hostname: string,
  osDisk: string,
): Promise<void> => {
  await jsonOrThrow(
    await fetch(`/api/v1/machines/${encodeURIComponent(id)}/assignment`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ clusterId, hostname, osDisk }),
    }),
  )
}

export const unassignMachine = async (id: string): Promise<void> => {
  await jsonOrThrow(
    await fetch(`/api/v1/machines/${encodeURIComponent(id)}/assignment`, {
      method: 'DELETE',
    }),
  )
}
