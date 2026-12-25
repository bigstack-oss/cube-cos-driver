// Assignment flow: pick a server (BMC machine) → pick the CubeCOS OS disk →
// bind its real NICs to the snapshot's network topology (correcting IF.N
// picks with real hardware info). Binds the machine to the node and applies
// any interface-label corrections back onto the node config.
import { CosButton, CosInlineNotification } from '@cube-frontend/ui-library'
import { useEffect, useMemo, useState } from 'react'
import {
  cosNics,
  Disk,
  formatBytes,
  hasOsDeviceNames,
  INSPECT_HOW,
  isBelowOsDiskMin,
  isOsDeviceName,
  Machine,
  MIN_OS_DISK_BYTES,
  NIC,
  osEligibleDisks,
  pickableOsDisks,
  unassignableReason,
} from '../../../model/machine'
import { NodeConfig } from '../../../model/types'
import { Select } from '../../../components/form/Select'
import { WizardModal, WizardStep } from '../../../components/WizardModal'
import { NodeWizard } from '../../../components/wizards/node/NodeWizard'
import { SnapshotNetworkMapper } from './SnapshotNetworkMapper'
import { nowrap } from '../../../utils/text'

export type AssignResult = {
  machineId: string
  osDisk: string
  node: NodeConfig
}

export type AssignServerFlowProps = {
  isOpen: boolean
  node: NodeConfig
  machines: Machine[]
  currentMachineId?: string
  onCancel: () => void
  // Rejects when the driver refuses the assignment; the dialog then stays
  // open with the message.
  onFinish: (result: AssignResult) => void | Promise<void>
}

export const AssignServerFlow = (props: AssignServerFlowProps) => {
  const { isOpen, node, machines, currentMachineId, onCancel, onFinish } = props

  // Edit-node-network sub-modal: opened from the mapper when the real NICs
  // don't match the node's snapshot network. Saving returns to the mapper with
  // the updated topology.
  const [editNet, setEditNet] = useState(false)

  // A server may be assigned to multiple nodes/clusters, so any inventoried
  // machine is selectable (a same-cluster duplicate is flagged, not blocked).
  const selectable = useMemo(
    () => machines.filter((m) => m.fetchState === 'ok' && m.inventory),
    [machines],
  )

  // Servers that cannot be picked yet, each with the reason.
  const blocked = useMemo(
    () =>
      machines
        .map((m) => ({ m, why: unassignableReason(m) }))
        .filter((b) => b.why),
    [machines],
  )

  const [machineId, setMachineId] = useState<string | undefined>()
  const [osDisk, setOsDisk] = useState<string>('')
  const [ports, setPorts] = useState<NIC[]>([])
  const [workingNode, setWorkingNode] = useState<NodeConfig>(node)
  const [refusal, setRefusal] = useState('')
  const [busy, setBusy] = useState(false)

  const machine = machines.find((m) => m.id === machineId)
  // Only a disk named by device (an Inspect) can be picked: the installer
  // ignores a BMC disk name.
  const deviceNamed = hasOsDeviceNames(machine?.inventory)
  const pickable = pickableOsDisks(machine?.inventory)
  const diskLine = (d: Disk) =>
    `${d.name || d.model || 'disk'}${d.type ? ` · ${d.type}` : ''}${d.sizeBytes ? ` · ${formatBytes(d.sizeBytes)}` : ''}`

  useEffect(() => {
    if (!isOpen) return
    setMachineId(currentMachineId)
    setWorkingNode(node)
    setRefusal('')
  }, [isOpen, currentMachineId, node])

  useEffect(() => {
    if (!machine?.inventory) {
      setPorts([])
      return
    }
    setPorts(cosNics(machine.inventory.nics))
    // Default to the assigned disk when it is a device name, else the first
    // pickable disk of at least the minimum size.
    const stored = machine.assignment?.osDisk
    setOsDisk(
      (isOsDeviceName(stored) ? stored : undefined) ??
        pickableOsDisks(machine.inventory).find((d) => !isBelowOsDiskMin(d))
          ?.name ??
        '',
    )
    setRefusal('')
  }, [machineId]) // eslint-disable-line react-hooks/exhaustive-deps

  if (!isOpen) return null

  const steps: WizardStep[] = [
    {
      label: 'Server',
      canNext: !!machine?.inventory,
      content: (
        <div className="flex flex-col gap-y-4">
          {selectable.length === 0 ? (
            <p className="primary-body3">
              No server with a hardware inventory is available. On the
              Hardware page, add a server or press <strong>Fetch</strong> on
              one that is listed.
            </p>
          ) : (
            <Select<string>
              label="Server (BMC machine)"
              value={machineId}
              options={selectable.map((m) => ({
                value: m.id,
                label: `${m.label} — ${m.inventory?.serial ?? m.bmc.address}`,
              }))}
              onChange={setMachineId}
            />
          )}
          {blocked.length > 0 && (
            <div className="flex flex-col gap-y-1">
              <span className="secondary-body5 text-functional-text-light">
                Not selectable until fixed on the Hardware page:
              </span>
              <ul className="secondary-body5 list-inside list-disc text-functional-text-light">
                {blocked.map(({ m, why }) => (
                  <li key={m.id}>{`${m.label} — ${why}`}</li>
                ))}
              </ul>
            </div>
          )}
          {machine?.inventory && (
            <p className="secondary-body4 text-functional-text-light">
              {`${machine.inventory.cpuModel ?? 'CPU'} ×${machine.inventory.cpuCount ?? 1}, ` +
                `${formatBytes(machine.inventory.memoryBytes)}, ` +
                `${machine.inventory.nics?.length ?? 0} NIC(s), ` +
                `${osEligibleDisks(machine.inventory).length} local disk(s)`}
            </p>
          )}
        </div>
      ),
    },
    {
      label: 'OS disk',
      // Not without a device name; a too-small disk kept from an older
      // assignment cannot go on either.
      canNext:
        isOsDeviceName(osDisk) &&
        !pickable.some((d) => d.name === osDisk && isBelowOsDiskMin(d)),
      content: (
        <div className="flex flex-col gap-y-2">
          <span className="primary-body3 font-semibold">
            CubeCOS install disk
          </span>
          {deviceNamed ? (
            <p className="secondary-body5 text-functional-text-light">
              {`The install disk must be at least ${formatBytes(MIN_OS_DISK_BYTES)}.`}
            </p>
          ) : (
            <CosInlineNotification
              type="warning"
              isClosable={false}
              title={nowrap('Inspect needed to pick the install disk')}
            >
              {`The install disk can be picked only after Inspect has read this server's device names (such as /dev/sda). ${INSPECT_HOW} Then assign the server again.`}
            </CosInlineNotification>
          )}
          {(() => {
            const eligible = osEligibleDisks(machine?.inventory)
            const total = machine?.inventory?.disks?.length ?? 0
            const current = osDisk !== '' &&
              !pickable.some((d) => d.name === osDisk) && (
                <p className="secondary-body5 text-functional-text-light">
                  {`Current install disk: ${osDisk}. It is kept${deviceNamed ? ' unless another disk is picked' : ''}.`}
                </p>
              )
            if (!deviceNamed) {
              // Information only: nothing here can be picked.
              return (
                <>
                  {eligible.length > 0 && (
                    <>
                      <span className="secondary-body5 text-functional-text-light">
                        Disks as the BMC lists them (cannot be picked):
                      </span>
                      <ul className="primary-body4 list-inside list-disc text-functional-disable-text">
                        {eligible.map((d, i) => (
                          <li key={i}>{diskLine(d)}</li>
                        ))}
                      </ul>
                    </>
                  )}
                  {current}
                </>
              )
            }
            const excluded = total - pickable.length
            if (pickable.length === 0) {
              return (
                <>
                  <p className="secondary-body4 text-functional-text-light">
                    No local install disks discovered
                    {total > 0
                      ? ` (${total} SAN/virtual/RAID-member device(s) excluded — not valid OS targets)`
                      : ''}
                    .
                  </p>
                  {current}
                </>
              )
            }
            return (
              <>
                {pickable.map((d, i) => {
                  const name = d.name ?? ''
                  const tooSmall = isBelowOsDiskMin(d)
                  return (
                    <label
                      key={i}
                      className={`primary-body4 flex items-center gap-x-2 ${tooSmall ? 'text-functional-disable-text' : ''}`}
                    >
                      <input
                        type="radio"
                        name="os-disk"
                        checked={osDisk === name}
                        disabled={tooSmall}
                        onChange={() => {
                          setOsDisk(name)
                          setRefusal('')
                        }}
                      />
                      {diskLine(d)}
                      {tooSmall && (
                        <span className="secondary-body5 text-functional-text-light">
                          {`Too small: below the ${formatBytes(MIN_OS_DISK_BYTES)} minimum`}
                        </span>
                      )}
                    </label>
                  )
                })}
                {current}
                {excluded > 0 && (
                  <p className="secondary-body5 text-functional-text-light">
                    {excluded} SAN / virtual / RAID-member device(s) hidden — only OS-visible local
                    physical disks can host the OS.
                  </p>
                )}
              </>
            )
          })()}
        </div>
      ),
    },
    {
      label: 'Network',
      canNext: true,
      content: machine?.inventory ? (
        <div className="flex flex-col gap-y-3">
          <div className="flex items-center justify-end">
            <CosButton
              type="secondary"
              size="sm"
              onClick={() => setEditNet(true)}
            >
              Edit node network
            </CosButton>
          </div>
          <SnapshotNetworkMapper
            node={workingNode}
            ports={ports}
            onChange={setWorkingNode}
          />
        </div>
      ) : (
        <p className="primary-body3">Select a fetched server first.</p>
      ),
    },
  ]

  return (
    <>
      <WizardModal
        isOpen={isOpen}
        title={`Assign server to ${node.hostname}`}
        steps={steps}
        finishText="Assign"
        busy={busy}
        notice={
          refusal && (
            <CosInlineNotification
              type="error"
              isClosable={false}
              title={nowrap('Assignment refused')}
            >
              {refusal}
            </CosInlineNotification>
          )
        }
        onCancel={onCancel}
        onFinish={async () => {
          if (!machine) return
          setBusy(true)
          setRefusal('')
          try {
            await onFinish({ machineId: machine.id, osDisk, node: workingNode })
          } catch (e) {
            setRefusal(e instanceof Error ? e.message : String(e))
          } finally {
            setBusy(false)
          }
        }}
      />
      {/* On-the-fly node-network edit: Network + Role (role type locked), no
          Hostname. Saving updates the working node so the mapper reflects the
          new topology. */}
      <NodeWizard
        isOpen={editNet}
        initial={workingNode}
        takenHostnames={[]}
        hideHostname
        lockRole
        title={`Edit node network — ${node.hostname}`}
        onCancel={() => setEditNet(false)}
        onFinish={(updated) => {
          setWorkingNode(updated)
          setEditNet(false)
        }}
      />
    </>
  )
}
