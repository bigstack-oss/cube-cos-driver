// Dry-run plan + external-network (set_ready) input + confirm before powering
// real servers. The set_ready values are submitted up front so the run goes
// hands-free through to a ready cluster; they're pre-filled from the last saved
// value so a re-image reuses them.
import { CosInlineNotification, CosModal } from '@cube-frontend/ui-library'
import { useEffect, useState } from 'react'
import { ImagePicker } from '../../../components/ImagePicker'
import {
  getDeployPlan,
  getSetReady,
  Plan,
  startDeploy,
  submitSetReady,
} from '../../../api/deploy'
import { nowrap } from '../../../utils/text'

export type DeployModalProps = {
  isOpen: boolean
  clusterId: string
  onCancel: () => void
  onStarted: () => void
  // Labels of this cluster's servers whose stored BMC password cannot be read.
  unreadableServers?: string[]
}

const Field = (props: {
  label: string
  value: string
  placeholder: string
  onChange: (v: string) => void
}) => (
  <label className="flex flex-col gap-y-1">
    <span className="secondary-body5 font-medium text-functional-text-secondary">
      {props.label}
    </span>
    <input
      className="primary-body4 rounded-md border border-functional-border-divider px-3 py-2 font-mono outline-none focus:border-primary"
      value={props.value}
      placeholder={props.placeholder}
      onChange={(e) => props.onChange(e.target.value)}
    />
  </label>
)

export const DeployModal = (props: DeployModalProps) => {
  const { isOpen, clusterId, onCancel, onStarted, unreadableServers = [] } = props
  const [plan, setPlan] = useState<Plan | null>(null)
  const [error, setError] = useState('')
  const [starting, setStarting] = useState(false)
  const [createExternal, setCreateExternal] = useState(true)
  const [cidr, setCidr] = useState('')
  const [gateway, setGateway] = useState('')
  const [ipRange, setIpRange] = useState('')
  const [manual, setManual] = useState(false)
  const [image, setImage] = useState('')
  const [optOutRepair, setOptOutRepair] = useState(false)
  const [simulateAirgap, setSimulateAirgap] = useState(false)

  useEffect(() => {
    if (!isOpen) return
    setPlan(null)
    setError('')
    getDeployPlan(clusterId)
      .then(setPlan)
      .catch((e) => setError(e instanceof Error ? e.message : String(e)))
    // Pre-fill the external network from the last saved set_ready value so a
    // re-image reuses it instead of re-entering.
    getSetReady(clusterId)
      .then((s) => {
        if (!s) return
        setCreateExternal(s.createExternal)
        setCidr(s.cidr)
        setGateway(s.gateway)
        setIpRange(s.ipRange)
      })
      .catch(() => {})
  }, [isOpen, clusterId])

  if (!isOpen) return null

  const conflicts = plan?.nodes.filter((n) => n.conflict) ?? []
  const problems = plan?.nodes.filter((n) => n.problem) ?? []

  const run = async () => {
    setStarting(true)
    setError('')
    try {
      // The external network is optional: no CIDR → set_ready finalizes WITHOUT
      // creating one. Submit the finalize input first (armed for the master to
      // consume once all nodes apply), then start the deploy.
      // The CIDR/gateway/pool only describe the shared external network, so
      // clear them when it isn't being created — otherwise stale pre-filled
      // values would persist a createExternal=false + params inconsistency.
      const willCreate = createExternal && cidr.trim() !== ''
      await submitSetReady(clusterId, {
        createExternal: willCreate,
        cidr: willCreate ? cidr : '',
        gateway: willCreate ? gateway : '',
        ipRange: willCreate ? ipRange : '',
      })
      await startDeploy(clusterId, { manual, image, optOutRepair, simulateAirgap })
      onStarted()
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setStarting(false)
    }
  }

  return (
    <CosModal
      isOpen={isOpen}
      title="Deploy cluster"
      size="md"
      actionText="Power on & deploy"
      actionButtonProps={{
        disabled:
          !plan?.allAssigned ||
          conflicts.length > 0 ||
          problems.length > 0 ||
          starting,
        loading: starting,
      }}
      onActionClick={run}
      onCloseClick={onCancel}
    >
      <div className="flex flex-col gap-y-4">
        <CosInlineNotification
          type="warning"
          isClosable={false}
          title="This powers real servers"
        >
          Each node below will be set to boot from the network and
          power-cycled over IPMI, then re-imaged. The network-boot setting is
          persistent; the driver sets it back to disk after imaging, or when
          the deploy is cancelled or the node fails. Make sure these are the
          right machines.
        </CosInlineNotification>

        <label className="flex items-start gap-x-2 rounded-md border border-functional-border-divider px-3 py-2">
          <input
            type="checkbox"
            className="mt-1"
            checked={manual}
            onChange={(e) => setManual(e.target.checked)}
          />
          <span>
            <span className="primary-body4 font-semibold">
              Manual (step-by-step)
            </span>
            <span className="secondary-body5 block text-functional-text-light">
              Gate each phase — preflight → restore → reboot → apply master →
              apply rest + set ready — behind a Next button. Preflight can be
              re-run per node before you proceed.
            </span>
          </span>
        </label>

        <details className="rounded-md border border-functional-border-divider">
          <summary className="primary-body4 cursor-pointer px-3 py-2 font-semibold text-functional-text-light">
            Advanced (validation)
          </summary>
          <div className="flex flex-col gap-y-2 px-3 pb-3">
            <label className="flex items-start gap-x-2 rounded-md border border-functional-border-divider px-3 py-2">
              <input
                type="checkbox"
                className="mt-1"
                checked={optOutRepair}
                onChange={(e) => setOptOutRepair(e.target.checked)}
              />
              <span>
                <span className="primary-body4 font-semibold">
                  Opt out of repair
                </span>
                <span className="secondary-body5 block text-functional-text-light">
                  Skip the post-set_ready check_repair and health auto_repair so
                  the raw cluster state stays visible (surfaces FTS issues
                  instead of auto-healing them). Cleared on the next normal
                  deploy.
                </span>
              </span>
            </label>
            <label className="flex items-start gap-x-2 rounded-md border border-functional-border-divider px-3 py-2">
              <input
                type="checkbox"
                className="mt-1"
                checked={simulateAirgap}
                onChange={(e) => setSimulateAirgap(e.target.checked)}
              />
              <span>
                <span className="primary-body4 font-semibold">
                  Simulate air-gapped install
                </span>
                <span className="secondary-body5 block text-functional-text-light">
                  Block off-subnet egress for the whole install to catch steps
                  that reach the internet, and leave the block in place so the
                  cluster stays air-gapped for inspection. Clear it on all nodes
                  when done:
                  <code className="mt-1 block rounded bg-functional-bg-hover px-2 py-1 font-mono">
                    cubectl node exec -p 'hex_sdk airgap_sim_clear'
                  </code>
                </span>
              </span>
            </label>
          </div>
        </details>

        {unreadableServers.length > 0 && (
          <CosInlineNotification
            type="error"
            isClosable={false}
            title={nowrap('Deploy refused')}
          >
            {`The stored BMC password of ${unreadableServers.length} server(s) of this cluster cannot be read: ${unreadableServers.join(', ')}. ` +
              "Restore the driver's key file and restart the driver, or enter each password again on the Hardware page."}
          </CosInlineNotification>
        )}

        {/* The plan refusal names one server only; the notice above lists all. */}
        {error && !(unreadableServers.length > 0 && !plan) && (
          <CosInlineNotification type="error" title="Error" isClosable={false}>
            {error}
          </CosInlineNotification>
        )}

        {plan && !plan.allAssigned && (
          <CosInlineNotification
            type="error"
            isClosable={false}
            title="Not all nodes assigned"
          >
            Every node needs a server assigned before deploy. Unassigned:{' '}
            {plan.nodes
              .filter((n) => !n.assigned)
              .map((n) => n.hostname)
              .join(', ')}
          </CosInlineNotification>
        )}

        {conflicts.length > 0 && (
          <CosInlineNotification
            type="error"
            isClosable={false}
            title="Servers busy in another deploy"
          >
            {conflicts
              .map((n) => `${n.machineLabel} (${n.hostname}) → ${n.conflict}`)
              .join(', ')}{' '}
            — wait for that deploy to finish or cancel it first.
          </CosInlineNotification>
        )}

        {problems.length > 0 && (
          <CosInlineNotification
            type="error"
            isClosable={false}
            title={nowrap('Install disk refused')}
          >
            <div className="flex flex-col gap-y-1">
              {problems.map((n) => (
                <span key={n.hostname}>{`${n.hostname}: ${n.problem}`}</span>
              ))}
            </div>
          </CosInlineNotification>
        )}

        {plan && (
          <details className="rounded-md border border-functional-border-divider">
            <summary className="secondary-body4 cursor-pointer px-3 py-2 font-semibold">
              Nodes ({plan.nodes.length})
            </summary>
            <div className="flex flex-col gap-y-2 px-3 pb-3">
              {plan.nodes.map((n) => (
                <div
                  key={n.hostname}
                  className="secondary-body4 flex items-center gap-x-3 rounded-md border border-functional-border-divider px-3 py-2"
                >
                  <span className="w-24 font-semibold">{n.hostname}</span>
                  {n.assigned ? (
                    <span className="flex-1 text-functional-text-light">
                      {n.machineLabel} · BMC {n.bmcAddress} · disk {n.osDisk} ·{' '}
                      {(n.macs ?? []).join(', ')}
                      {n.conflict && (
                        <span className="ml-2 rounded bg-status-negative/10 px-1.5 py-0.5 font-semibold text-status-negative">
                          deploying in {n.conflict}
                        </span>
                      )}
                    </span>
                  ) : (
                    <span className="flex-1 text-status-negative">
                      no server assigned
                    </span>
                  )}
                </div>
              ))}
            </div>
          </details>
        )}

        <ImagePicker onChange={setImage} />

        <div className="flex flex-col gap-y-3 rounded-md border border-functional-border-divider p-3">
          <span className="primary-body3 font-semibold">
            Finalize — cluster set ready
          </span>
          <p className="secondary-body5 text-functional-text-light">
            Runs <span className="font-mono">cluster set_ready</span> on the
            master once every node applies, bringing the cluster into service
            hands-free. The external network below is <b>optional</b> — leave it
            unchecked (or the CIDR blank) to finalize without a shared external
            network.
          </p>
          <label className="flex items-center gap-x-2">
            <input
              type="checkbox"
              checked={createExternal}
              onChange={(e) => setCreateExternal(e.target.checked)}
            />
            <span className="primary-body4 font-medium">
              Create a shared external network (optional)
            </span>
          </label>
          {createExternal && (
            <div className="flex flex-col gap-y-3 border-l-2 border-functional-border-divider pl-4">
              <Field
                label="External CIDR"
                value={cidr}
                placeholder="e.g. 10.32.0.0/16"
                onChange={setCidr}
              />
              <Field
                label="Gateway"
                value={gateway}
                placeholder="e.g. 10.32.0.254"
                onChange={setGateway}
              />
              <Field
                label="Floating IP pool"
                value={ipRange}
                placeholder="e.g. 10.32.5.10-10.32.5.99"
                onChange={setIpRange}
              />
            </div>
          )}
        </div>
      </div>
    </CosModal>
  )
}
