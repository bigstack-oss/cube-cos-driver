export type FetchState = 'idle' | 'fetching' | 'ok' | 'error'

export type NIC = {
  name?: string
  mac?: string
  pciAddr?: string
  pciVendor?: string
  speedMbps?: number
  up?: boolean // interface operstate up
  carrier?: boolean // physical link (cable) up; undefined = unknown
}

const PCI_VENDORS: Record<string, string> = {
  '0x8086': 'Intel',
  '0x8087': 'Intel',
  '0x15b3': 'Mellanox',
  '0x14e4': 'Broadcom',
  '0x1077': 'QLogic',
  '0x19a2': 'Emulex',
  '0x1924': 'Solarflare',
  '0x1425': 'Chelsio',
  '0x10ec': 'Realtek',
  '0x1af4': 'virtio',
  '0x1137': 'Cisco',
  '0x10de': 'NVIDIA',
}

export const pciVendorName = (id?: string): string =>
  id ? (PCI_VENDORS[id.toLowerCase()] ?? id) : ''

// pciLabel renders "<vendor> <bus-id>" for a NIC (either part optional).
export const pciLabel = (n: NIC): string =>
  [pciVendorName(n.pciVendor), n.pciAddr].filter(Boolean).join(' ') || '—'

// CubeCOS names Ethernet ports eth0..ethN in PCI bus order (hex
// rc.nicdetect.sh walks /sys/class/pci_bus/*/device/*/class sorted). The
// inspect boot reports the kernel's own probe-order names, which interleave
// cards, so re-derive the order and labels here — the mapper binds ports by
// list position (IF.N), so a wrong order maps the wrong physical port.
const pciRank = (addr?: string): number[] => {
  const m = /^(?:([0-9a-f]+):)?([0-9a-f]+):([0-9a-f]+)\.([0-9a-f]+)$/i.exec(
    (addr ?? '').trim(),
  )
  if (!m) return [Infinity, Infinity, Infinity, Infinity]
  return [
    parseInt(m[1] ?? '0', 16),
    parseInt(m[2], 16),
    parseInt(m[3], 16),
    parseInt(m[4], 16),
  ]
}

// cosNics returns the NICs in CubeCOS ethX order, relabeled eth0..ethN.
// Inventory without PCI addresses (e.g. Redfish-sourced) is left untouched.
export const cosNics = (nics?: NIC[]): NIC[] => {
  const list = nics ?? []
  if (list.length === 0 || !list.every((n) => n.pciAddr)) return list
  return list
    .map((n, i) => ({ n, i }))
    .sort((a, b) => {
      const ra = pciRank(a.n.pciAddr)
      const rb = pciRank(b.n.pciAddr)
      for (let k = 0; k < ra.length; k++) {
        if (ra[k] !== rb[k]) return ra[k] - rb[k]
      }
      return a.i - b.i
    })
    .map(({ n }, i) => ({ ...n, name: `eth${i}` }))
}

export const formatSpeed = (mbps?: number): string =>
  !mbps || mbps <= 0
    ? '—'
    : mbps >= 1000
      ? `${mbps / 1000} Gb/s`
      : `${mbps} Mb/s`

export type Disk = {
  name?: string
  model?: string
  sizeBytes?: number
  type?: string
  tran?: string // transport: sata | sas | nvme | iscsi | fc | usb
  osEligible?: boolean // agent-computed: safe as a CubeCOS OS-install target
}

// A disk is a valid CubeCOS OS-install target only if it is a local physical
// disk — never a SAN LUN (iSCSI/FC, e.g. Dell Compellent) or BMC virtual media.
// Prefer the agent's computed flag; fall back to a transport/model heuristic so
// inventory captured before the agent reported osEligible is still filtered.
const SAN_OR_VIRTUAL =
  /compellent|virtual|idrac|vdvd|dvd|cd-?rom|iscsi|multipath|mpath|3par|\bmsa\b|nimble|unity|powerstore|vnx|netapp|\bpure\b|eternus/i

export const isOsEligible = (d: Disk): boolean => {
  if (typeof d.osEligible === 'boolean') return d.osEligible
  const tran = (d.tran ?? '').toLowerCase()
  if (tran === 'iscsi' || tran === 'fc' || tran === 'fcoe') return false
  if (SAN_OR_VIRTUAL.test(`${d.model ?? ''} ${d.name ?? ''}`)) return false
  return (d.sizeBytes ?? 0) > 0
}

export const osEligibleDisks = (inv?: HardwareInventory): Disk[] =>
  (inv?.disks ?? []).filter(isOsEligible)

// diskMediaType is a human label for where a disk lives: a local physical disk
// (valid OS target) vs. a SAN LUN (iSCSI/FC) or BMC virtual media (not valid).
// Transport-first, with a model fallback for inventory captured before `tran`.
export const diskMediaType = (d: Disk): string => {
  const tran = (d.tran ?? '').toLowerCase()
  const hay = `${d.model ?? ''} ${d.name ?? ''}`.toLowerCase()
  // HW-RAID virtual disk (explicitly OS-eligible from discovery) — label it
  // before the generic /virtual/ checks would call it virtual media.
  if (d.osEligible === true && /raid virtual disk/.test(hay)) return 'RAID · virtual disk'
  if (d.osEligible === false && (tran === '' || tran === 'sas' || tran === 'sata') && !/virtual|compellent|usb/.test(hay))
    return 'RAID member'
  if (tran === 'iscsi') return 'SAN · iSCSI'
  if (tran === 'fc' || tran === 'fcoe') return 'SAN · FC'
  if (/virtual|vdvd|\bidrac\b|vdisk/.test(hay)) return 'Virtual media'
  if (/compellent|3par|\bmsa\b|nimble|unity|powerstore|vnx|netapp|\bpure\b|eternus/.test(hay))
    return 'SAN'
  if (tran === 'usb') return 'USB / virtual'
  if (tran) return `Local · ${tran.toUpperCase()}`
  return 'Local'
}

export type Card = {
  slot?: string
  name?: string
  type?: string
}

export type HardwareInventory = {
  fetchedAt: string
  source: string
  manufacturer?: string
  model?: string
  serial?: string
  cpuModel?: string
  cpuCount?: number
  cpuCores?: number
  memoryBytes?: number
  nics?: NIC[]
  disks?: Disk[]
  cards?: Card[]
}

export type Assignment = {
  clusterId: string
  hostname: string
  osDisk?: string
}

export type Machine = {
  id: string
  label: string
  bmc: { address: string; username: string }
  hasPassword: boolean
  // A password is stored but the driver's key cannot decrypt it.
  passwordUnreadable?: boolean
  inventory?: HardwareInventory
  fetchState: FetchState
  fetchError?: string
  assignment?: Assignment // primary (first) — back-compat
  assignments?: Assignment[]
}

export type MachineInput = {
  label: string
  bmc: { address: string; username: string; password?: string }
}

export const formatBytes = (bytes?: number): string => {
  if (!bytes) return '—'
  const gib = bytes / 1024 ** 3
  if (gib >= 1024) return `${(gib / 1024).toFixed(1)} TiB`
  return `${gib.toFixed(gib < 10 ? 1 : 0)} GiB`
}

// Smallest install disk the driver accepts; mirrors inventory.MinOSDiskBytes
// (internal/inventory/model.go).
export const MIN_OS_DISK_BYTES = 32 * 1024 ** 3

// A disk as the installer sees it (/dev/sda, nvme0n1), not as a BMC names it
// ("Physical Disk 0:1:3"); mirrors inventory.IsOSDeviceName.
const OS_DEVICE = /^((sd|vd|xvd|hd)[a-z]+|nvme\d+n\d+|mmcblk\d+|md\d+|dm-\d+)$/
export const isOsDeviceName = (name?: string): boolean => {
  const n = (name ?? '').trim().toLowerCase()
  return n.startsWith('/dev/') ? n.length > 5 && !/\s/.test(n) : OS_DEVICE.test(n)
}

// Whether the disk list names disks by device, as an Inspect does. Only then
// can an install disk be picked and checked; a BMC name is not a device.
export const hasOsDeviceNames = (inv?: HardwareInventory): boolean =>
  (inv?.disks ?? []).some((d) => isOsDeviceName(d.name))

// Disks an install disk can be picked from: eligible and named by device.
export const pickableOsDisks = (inv?: HardwareInventory): Disk[] =>
  osEligibleDisks(inv).filter((d) => isOsDeviceName(d.name))

// needsInspect: the hardware is read but no disk has a device name, and no
// assignment already holds one. The install disk cannot be picked yet.
export const needsInspect = (m: Machine): boolean =>
  !!m.inventory &&
  !hasOsDeviceNames(m.inventory) &&
  ![...(m.assignments ?? []), ...(m.assignment ? [m.assignment] : [])].some(
    (a) => isOsDeviceName(a.osDisk),
  )

// How to run Inspect, as the Hardware page names it.
export const INSPECT_HOW =
  'On the Hardware page, tick the server and press Inspect selected.'

// A disk of unknown size passes, as it does in the driver.
export const isBelowOsDiskMin = (d: Disk): boolean =>
  !!d.sizeBytes && d.sizeBytes < MIN_OS_DISK_BYTES

export type HardwareStatus = {
  ok: boolean
  // Full sentence, used where there is no room for a tag (assign dialog).
  text: string
  // Short tag text and its CosStatus kind.
  label: string
  kind: 'ok' | 'neutral' | 'error' | 'pending'
  // What the operator has to do; absent when there is nothing to do.
  detail?: string
}

// hardwareStatus is the pool-page status of a machine: whether its hardware
// has been read and its stored password is usable. ok=false carries the reason
// the operator has to act on.
export const hardwareStatus = (m: Machine): HardwareStatus => {
  if (m.passwordUnreadable) {
    return {
      ok: false,
      text: 'BMC password unreadable — edit the server and enter it again',
      label: 'Password unreadable',
      kind: 'error',
      detail: 'Edit the server and enter the BMC password again.',
    }
  }
  if (m.fetchState === 'fetching') {
    return {
      ok: false,
      text: 'Reading hardware…',
      label: 'Reading hardware…',
      kind: 'neutral',
    }
  }
  if (m.fetchState === 'error') {
    return {
      ok: false,
      text: `Hardware fetch failed${m.fetchError ? `: ${m.fetchError}` : ''} — press Fetch to retry`,
      label: 'Fetch failed',
      kind: 'error',
      detail: `${m.fetchError ? `${m.fetchError}. ` : ''}Press Fetch to retry.`,
    }
  }
  if (!m.inventory || m.fetchState !== 'ok') {
    return {
      ok: false,
      text: 'Hardware not read yet — press Fetch',
      label: 'Not read yet',
      kind: 'pending',
      detail: 'Press Fetch to read the hardware.',
    }
  }
  if (needsInspect(m)) {
    return {
      ok: false,
      text: 'Inspect needed before the server can be assigned',
      label: 'Inspect needed',
      kind: 'pending',
      detail:
        'Tick the server and press Inspect selected before assigning it: the install disk is picked by device name.',
    }
  }
  return { ok: true, text: 'Ready', label: 'Ready', kind: 'ok' }
}

// unassignableReason says why a machine cannot be picked for a node; undefined
// when it can. A machine needs an inventory: the installer's check-in is
// matched by its serial and MACs.
export const unassignableReason = (m: Machine): string | undefined => {
  if (m.inventory && m.fetchState === 'ok') return undefined
  return hardwareStatus(m).text
}
