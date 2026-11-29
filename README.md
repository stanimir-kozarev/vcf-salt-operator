# vcf-salt-operator

A Kubernetes operator that automates the full **Salt minion key lifecycle** for VMs
provisioned by [VM Service](https://techdocs.broadcom.com/us/en/vmware-cis/vcf/vcf-9-0-and-later/9-0/building-your-cloud-applications/provision-and-manage-virtual-machines/deploying-and-managing-virtual-machines-in-vsphere-iaas-control-plane.html)
on a **VCF9 vSphere Supervisor**. It integrates with
VMware Salt's RaaS API to accept
Salt keys when VMs are created, run the bootstrap configuration chain, detect and apply
Day-2 role changes, and delete keys when VMs are destroyed.

This operator is purpose-built for VCF9 Supervisor clusters. It is not a generic
Kubernetes operator and does not support plain Kind or kubeadm clusters.

Version history is in [CHANGELOG.md](CHANGELOG.md). The controls, the duties of the organisation that
runs the operator, and the known limits are in [SECURITY-MODEL.md](SECURITY-MODEL.md).

## Platform support

| Platform | Installed as | Status |
|---|---|---|
| VCF 9.1.1 | [VCF Service](#deploy-as-a-vcf-service-vcf-91), from VCF Automation | Tested in 0.5.0, 0.5.1, 0.5.2 and 0.7.0, including in-place upgrade, fresh install, the install, upgrade and Edit forms, key accept, preseeded keys, early key clear, highstate and key deletion, and in 0.7.0 the `<namespace>.<vm name>` minion ID, a tenant connection, the key possession proof, a minion answering after `acceptTimeout` and the admission policy |
| VCF 9.1.1 | [Supervisor Service](#deploy-as-a-vcf9-supervisor-service), from vCenter | Expected to work, not tested |
| VCF 9.1.0 | VCF Service, from VCF Automation | Tested with 0.4.0 release candidates, including in-place upgrades and Day-2 runs |
| VCF 9.1.0 | Supervisor Service, from vCenter | Tested with 0.4.0 release candidates |
| VCF 9.0.x | Supervisor Service, from vCenter | Expected to work, not tested |
| VCF 9.0.x | VCF Service | Not available, VCF Services start with VCF 9.1 |

Tested platforms get fixes. Untested ones are expected to work because the Supervisor Service install
uses only the `v1alpha4` VirtualMachine API and objects in the operator's own namespace, and fixes for
them are best effort. VCF 9.0.x support may end in a future release.

---

## Full VM lifecycle

### Phase 1: Key acceptance

The operator watches all `VirtualMachine` resources (`vmoperator.vmware.com/v1alpha4`)
cluster-wide. For each VM annotated `salt.vcf.io/managed=true` it:

1. Waits until the VM reaches `Running` phase with a `primaryIP4` address.
2. Under discovery, queries RaaS for a pending Salt key whose ID is the VM's minion ID,
   `<namespace>.<vm name>`, see [The minion ID](#the-minion-id).
3. Accepts the key via RaaS and records `keyStatus: Accepted` and `acceptedAt` in the VM's
   `SaltMinion`.
4. Adds a Kubernetes finalizer (`salt.vcf.io/cleanup`) so key deletion runs before
   the VM object is garbage-collected.

If no pending key appears within `acceptTimeout` (default `10m`), counted from the VM's
creation in vSphere, the VM is marked
`status.keyStatus=Failed`, with one `SaltKeyTimeout` event, and the operator stops
polling. The VM is not given up on: whenever it is reconciled again, for example after an
operator restart, a VM update or a `salt.vcf.io/retry-request`, a matching pending key is
accepted and the chain continues.

### Phase 2: Bootstrap chain

After acceptance a 30-second grace period is enforced before the first Salt command.
This gives the minion time to re-establish its ZeroMQ connection to the master after
its key is accepted. Nothing is written to the record during this wait. A silent requeue
prevents spurious watch events from bypassing the delay.

Once the grace period expires the operator runs, in order:

```
test.ping  →  saltutil.refresh_pillar  →  state.highstate
```

A preseeded VM proves its key between the ping and the pillar refresh, see Key possession proof.

Each step advances the phase in the `SaltMinion`'s `status.saltStatus`:

| `saltStatus` value | Meaning |
|---|---|
| *(empty)* | Grace period or waiting for first ping |
| `Pinged` | `test.ping` returned `true` |
| `KeyProven` | A preseeded VM's minion signed the operator's challenge with the key the operator generated |
| `PillarRefreshed` | `saltutil.refresh_pillar` returned `true` |
| `HighstateDispatched` | `state.highstate` dispatched, its JID stored and polled |
| `Ready` | Highstate completed successfully |
| `Failed/Ping` | `test.ping` failed and retry window expired |
| `Failed/KeyProof` | The minion answering for the ID did not prove it holds the operator's key |
| `Failed/PillarRefresh` | `refresh_pillar` failed and retry window expired |
| `Failed/HighstateDispatch` | Highstate could not be dispatched |
| `Failed/Highstate` | Highstate completed with one or more failed states |
| `Failed/IntentSkewPersisted` | A state on the master refused the highstate because its pillar still differed from the VM's intent 10 minutes after the first refusal |
| `Failed/IntentUnverifiable` | A state on the master could not compare the intent hash, see [The intent hash check](#the-intent-hash-check) |

Every `Failed/<step>` state is recoverable, not permanent, see
[Phase 3: Ready, Day-2, and reconvergence](#phase-3-ready-day-2-and-reconvergence).

`test.ping` and `saltutil.refresh_pillar` are dispatched without waiting. The step's JID
goes to `status.pendingStep` and the answer is read every 10 seconds, so a slow
minion never holds one of the operator's workers. A step not answered within 2 minutes
counts as failed. Failed steps are retried with a 60-second backoff for up
to 10 minutes from the acceptance timestamp. After that window, failure is terminal
and requires operator intervention. `state.highstate` is dispatched asynchronously.
The JID is stored in `status.highstate.jid` and polled on subsequent reconciles.

`saltutil.refresh_pillar` is always run before `state.highstate`. The operator assumes the master
builds each VM's pillar from the same Git repository that holds the VM's manifest, and a highstate
on a stale pillar would apply the wrong states.

### Phase 3: Ready, Day-2, and reconvergence

Once highstate succeeds the operator sets `status.ready=true` and enters the
Day-2 watch loop. On every reconcile it hashes the full set of tenant-set
`salt.vcf.io/*` annotations (roles, `cis-profile`, `environment`, `tag/*`,
`cis-exceptions/*`, `vault-path`, and any other intent annotation) and compares it
against `status.intentHash`, written at the last highstate dispatch. A mismatch
triggers a new `refresh_pillar → highstate` cycle. This detects any intent change
pushed by GitOps (e.g. ArgoCD updating an annotation) without polling. The
annotation change itself generates the watch event. A VM with no roles configured is
included, since the baseline configuration applies regardless of roles.

Reconvergence is reached from `Ready` and from every terminal `Failed/<step>` state, and
four things can trigger it. An intent-hash change, described above, applies to both. Two
explicit triggers pull a failed VM back into the bootstrap chain:

- `salt.vcf.io/retry-request` is set to a new value (any value different from
  `status.retryHandled`, which the operator writes once it acts).
- `SaltKeyConfig.spec.retryToken` is set to a new value, retrying every VM in the
  namespace currently in a `Failed/<step>` state.

The fourth is scheduled rather than event-driven: with
`SaltKeyConfig.spec.enforcementInterval` set, a `Ready` VM whose last highstate is older
than that interval re-runs the chain on its own. See
[Scheduled enforcement](#scheduled-enforcement) for how the schedule is derived and why
it never touches a failed VM.

A reconvergence resets to the start of the chain (`test.ping` first) rather than
resuming at the failed step, so a stale connection is re-verified before anything else
runs. The operator never clears `retry-request` or `retryToken` itself, it only
records what it last acted on in `status.retryHandled` /
`status.bulkRetryHandled` - this is what makes the trigger safe to leave set
in Git under continuous GitOps reconciliation.

### VM deletion

When a VM's `DeletionTimestamp` is set the finalizer fires:

1. The operator calls RaaS to delete the Salt key. A failed delete is logged and recorded as
   `keyStatus: DeleteFailed` with event `SaltKeyDeleteFailed`, and does not hold the VM. If the
   operator has no usable RaaS connection for the VM at all, it keeps the finalizer, and the VM
   stays in `Terminating` until the connection works and the VM is reconciled again.
2. The finalizer is removed, and Kubernetes proceeds with VM garbage collection.
3. The Scavenger CronJob (see [Scavenger](#scavenger-cronjob)) handles keys whose VMs
   lost their finalizer by hand while the operator was not running.

---

## Status record and annotations reference

### The SaltMinion record, written by the operator

The operator keeps its evidence for each managed VM in a `SaltMinion` object
(`salt.vcf.io/v1alpha1`, short name `sm`) with the VM's name in the VM's namespace, labelled `salt.vcf.io/vm-uid` with the VM's UID. It has
no owner reference and no finalizer: the operator deletes it once the VM is gone, so it survives the
VM's own cleanup even when Argo CD prunes with foreground deletion, and uninstalling the operator
never waits on it. Only the operator writes it. Evidence keys written on the VM
itself, such as a `salt.vcf.io/key-status` annotation, are ignored. A `SaltMinion` left by an
earlier VM of the same name is recognised by its UID label and replaced, never trusted.

A lost record does not cost a running VM its key. Uninstalling the Supervisor Service deletes the
`SaltMinion` CRD and with it every record, and a record can be deleted by hand. The operator then
finds a preseed VM with no record and a key the master already accepted for its minion ID, and takes
the VM over again without a new key when both hold: the minion's `ipv4` grain in RaaS contains the
VM's IP, and the minion answers `test.ping`. It records event
`SaltMinionReadopted` and runs the Salt chain once more, a highstate included, so a fleet that lost
all its records runs one highstate per VM. A taken-over VM has no recorded public key, so deleting it
deletes its key by name, which needs the broader role. If a check
fails, the VM takes the stale-key path below and keeps checking every minute, so a minion that was
only down is taken over once it answers.

```bash
kubectl -n <tenant-namespace> get saltminions
kubectl -n <tenant-namespace> get saltminion <vm-name> -o yaml
```

| Field in `status` | Values | Description |
|---|---|---|
| `health` | `Healthy: …` · `Progressing: …` · `Degraded: …` | Summary with its reason, also on the VM as `salt.vcf.io/health` |
| `keyStatus` | `Preseeded` · `TimedOut` · `Accepted` · `Failed` · `Deleted` · `DeleteFailed` | Key acceptance lifecycle state. `Preseeded` means the key was sent to the master's key runner and the VM is not running yet. `TimedOut` means a preseeded minion had not answered by `acceptTimeout` and the operator still checks it |
| `minionID` | string | Salt minion ID matched and accepted |
| `matchMethod` | `name` · `preseed` | `name` for a pending key accepted under discovery, `preseed` for a key the operator generated |
| `acceptedAt` | timestamp | When the key was accepted, drives the grace period and the retry window |
| `keyCleared` | `true` | Preseed only. The private key in `<vm>-salt-bootstrap` was replaced, see Preseeded keys |
| `publicKeys` | list of PEM | Preseed only. The public key sent to the master for this VM, used to delete its key |
| `staleKeySince` | timestamp | Preseed only. When the operator first saw another accepted key for the minion ID |
| `saltStatus` | See phase table above | Post-accept bootstrap phase |
| `ready` | `true` · `false` | Salt management fully complete and healthy |
| `intentHash` | hex string, `v2:`-prefixed | Hash of the full tenant-set `salt.vcf.io/*` intent-annotation set at last highstate dispatch |
| `highstate.jid` | JID string | JID of the running or last completed highstate |
| `highstate.status` | `InProgress` · `Success` · `Failed` · `IntentSkew` | Last highstate outcome. `IntentSkew` means a state on the master refused it as built from other intent, and the operator dispatches again |
| `highstate.time` | timestamp | Completion time of the last highstate |
| `highstate.failedCount` | integer | Number of failed states (`0` = all succeeded) |
| `highstate.failedStates` | comma-separated state IDs | Failed state identifiers, state map keys only, never rendered values or secrets |
| `retryHandled` | string | Last `salt.vcf.io/retry-request` value the operator acted on |
| `bulkRetryHandled` | string | Last `SaltKeyConfig.spec.retryToken` value this VM acted on |
| `pendingStep` | function, JID, dispatch time | The `test.ping` or `saltutil.refresh_pillar` dispatched and not yet answered |
| `probeJID` | string | JID of the last `test.ping` sent to a preseeded VM whose status shows no IP yet |
| `probeAt` | timestamp | When the operator sent that `test.ping` |

`highstate.failedCount` and `highstate.failedStates` are safe to expose to application teams.
They contain Salt state IDs (e.g. `pkg_|-install_agent_|-my-package_|-installed`), static strings
defined in the state tree with no rendered pillar values, secrets, or command output.

`config/rbac/saltminion_viewer_role.yaml` grants read access to `SaltMinion` objects for people
who should see them.

### Written by the operator on the VM

| Annotation | Values | Description |
|---|---|---|
| `salt.vcf.io/health` | `Healthy: …` · `Progressing: …` · `Degraded: …` | The `SaltMinion`'s `status.health`, written only when it changes, for an Argo CD health check, which reads a resource's own fields only |

Anyone who can edit the VM can also edit `salt.vcf.io/health`, until the operator's next change
of state overwrites it. Use the `SaltMinion` as the evidence for audit and reporting.

### Set by GitOps / user (read by the operator)

| Annotation | Purpose |
|---|---|
| `salt.vcf.io/managed` | Set to `"true"` to opt a VM into Salt key management. Any other value stops new work on the VM, but the operator still clears a preseeded private key at its usual time, and on the VM's delete it still deletes the key and removes its finalizer |
| `salt.vcf.io/roles` | Comma-separated role list watched for Day-2 changes (e.g. `web_server,monitoring_agent`) |
| `salt.vcf.io/retry-request` | Any value different from the `SaltMinion`'s `status.retryHandled` re-runs the Salt chain, including from a `Failed/<step>` state |

---

## The minion ID

The minion ID of a managed VM is `<namespace>.<vm name>`, for example `dev-ns-kzhhd.web-01`. VCF lets
two namespaces use the same VM name, while a Salt master keeps one key per minion ID, so the namespace
is part of the ID. The text before the first dot is the namespace, the rest the VM name. The guest
hostname stays the VM name.

- **The VM name must be a DNS label:** at most 63 lower case letters, digits and hyphens, with no dot,
  as VM Operator recommends. For any other name the operator generates no key, marks the VM `Failed`
  and records event `SaltVMNameInvalid`.
- **Under preseed** the operator writes the ID into the bootstrap Secret's `minion_id`.
- **Under discovery** the guest's cloud-init writes it, and the operator accepts only a pending key
  whose ID is exactly `<namespace>.<vm name>`. A key named by the bare VM name, an IP or an FQDN is
  never accepted.
- **Salt's `append_domain`** in the minion configuration also changes an explicit ID, so the minion
  would log in as `<namespace>.<vm name>.<domain>` and match no key. Leave it unset on managed VMs.
- **Keep other minions out of this shape** on a master the operator uses, such as the master's own
  minion and hosts it does not manage. The Scavenger reports such a key, since no VM has it.
- **A team target group** in RaaS for one namespace's VMs is the glob `<namespace>.*`. A guest cannot
  fake it, since its ID is bound to the key the operator generated.

---

## Preseeded keys

With `keyAcceptance: preseed` on a `SaltKeyConfig` the operator never matches pending keys
in that namespace. It follows Salt's preseed practice instead:

1. When a managed VM appears, before it boots, the operator generates an RSA key pair, 3072
   bits by default, for the minion ID itself, `<namespace>.<vm name>` (see The minion ID). If RaaS already
   shows an accepted key for that ID, it generates nothing, see the key state rules below. It
   also generates nothing for a VM without the `salt-key-written` readinessProbe shown below.
2. It writes the Secret `<vm>-salt-bootstrap`, owned by the VM, with `minion.pem`,
   `minion.pub`, `minion_master.pub` and `minion_id`. `minion_master.pub` comes from the
   connection's `masterPublicKey`.
3. It runs the RaaS job `vcf-salt-operator-vcf-keys-preaccept-<cluster>` with the minion ID
   and the public key. The master's key runner stores that key as accepted (see
   [A least-privilege RaaS account](#a-least-privilege-raas-account)). The private key never
   leaves the operator and the Secret. Its `SaltMinion` records `keyStatus: Preseeded`
   and event `SaltKeyPreseeded` carries the job ID. If the job cannot be sent, the operator
   retries with the same key and leaves the Secret as it is, so a VM that booted meanwhile
   keeps a key the master will trust.
4. The VM's cloud-init places the four files before the minion starts. The minion
   authenticates with a key the master already trusts and refuses any master whose key
   differs from `minion_master.pub`.
5. When the VM runs with an IP the key status becomes `Accepted` and the bootstrap chain
   starts as usual. Until then the operator also sends the minion a `test.ping` once a
   minute, from two minutes after the VM's creation in vSphere and not while the VM is
   powered off, and reads the answer on the next pass. An answer counts as acceptance too,
   so a VM whose status shows its IP late, as when VM Operator promotes the disks of a
   linked clone, does not wait for it. The last probe's JID is in `status.probeJID`.
   The operator cannot read the key runner's result, so the first successful `test.ping`
   is what proves the key was trusted. If the ping fails for good,
   the event points to the job in `SaltKeyPreseeded`, whose result in RaaS gives the
   runner's reason.
6. The operator sets `minion.pem` and `minion.pub` in the Secret to `cleared` and records
   `keyCleared: true` in the `SaltMinion`, once, on whichever comes first:
   - the guest's signal that the files are written (see below),
   - the first successful `test.ping`,
   - `acceptTimeout` after the VM's creation in vSphere, or a final ping failure. A VM
     not yet created in vSphere waits without a limit. A VM still not running
     with an IP and whose minion has not answered by then is marked `keyStatus: TimedOut`
     with event `SaltKeyTimeout`. The clear bounds how long the private key is readable,
     it does not give up on the VM: a guest that wrote its key before the clear holds a
     working key even when its minion starts later. The operator keeps sending a
     `test.ping` while the VM is not powered off, 2 minutes after the timeout, then at
     intervals that double up to 30 minutes, and accepts the VM on an answer, with a
     `SaltKeyAccepted` event naming the timeout and the job's JID, then runs the Salt
     chain. An IP alone does not count, since a guest that read its key only after the
     clear holds the `cleared` placeholder and can never log in. A VM whose minion has
     not answered 24 hours after its creation in vSphere is marked `keyStatus: Failed`
     with a second `SaltKeyTimeout` event and must be recreated, which gives it a new
     key.

   Event `SaltKeyCleared` names the trigger. The VM update makes VM Operator render the
   VM's cloud-init data again, now without the private key. Cloud-init writes files once
   per VM instance, so the minion keeps its key through reboots and power cycles.

A host that guesses the minion ID and presents its own key is denied by the master. The
VM manifest references the Secret, which only the operator creates, so VM Operator waits
for it before the VM boots. Use the structured `cloudConfig` with `write_files`, since a
`rawCloudConfig` cannot take files from a second Secret:

```yaml
spec:
  readinessProbe:
    guestInfo:
    - key: salt-key-written
  bootstrap:
    cloudInit:
      cloudConfig:
        runcmd:
        - vmtoolsd --cmd "info-set guestinfo.salt-key-written 1"
        write_files:
        - path: /etc/salt/pki/minion/minion.pem
          permissions: "0400"
          content: {name: <vm>-salt-bootstrap, key: minion.pem}
        - path: /etc/salt/pki/minion/minion.pub
          content: {name: <vm>-salt-bootstrap, key: minion.pub}
        - path: /etc/salt/pki/minion/minion_master.pub
          content: {name: <vm>-salt-bootstrap, key: minion_master.pub}
        - path: /etc/salt/minion_id
          content: {name: <vm>-salt-bootstrap, key: minion_id}
```

The image must not carry a Salt key, a minion ID or a cached master key, and nothing in
cloud-init may delete `/etc/salt/pki` after `write_files`.

The `readinessProbe` and the `runcmd` line give the guest signal, and the probe is required.
A VM without it gets no key: its `SaltMinion` shows `keyStatus: Failed` and event
`SaltGuestProbeMissing` names the probe. Adding the probe to the VM lets the operator go on.
The guest needs VMware Tools. Keep the `vmtoolsd` line first in `runcmd`. cloud-init runs `runcmd` after `write_files`, so
the key `guestinfo.salt-key-written` means the files are on disk. VM Operator then sets
the VM condition `Ready=True`, and the operator clears the key, usually minutes before
the first ping. It honours `Ready=True` only from a probe on `salt-key-written` and only
the first time, so a later change of the key or the condition does nothing.

Without further settings any process in the guest can set that key, and a non-root
process could make the operator clear the Secret before cloud-init has read it. That VM
then never works, but no key is exposed. Set the VM configuration parameter
`guest_rpc.rpci.auth.cmd.info-set = "TRUE"` in the VM class, under
`spec.configSpec.extraConfig`, so that only root can set GuestInfo keys and only through
`vmtoolsd --cmd` (Broadcom KB 377294). cloud-init keeps working with it and logs refused
writes of the `guestinfo.local-ipv4` and `local-ipv6` values it publishes. Do not set the
companion `guest_rpc.rpci.auth.cmd.info-get`: cloud-init 23.1.1, as on Photon OS 5, reads
GuestInfo only through `vmware-rpctool`, which that parameter refuses, so the VM boots
with no network and no files.

Key state rules:

| Situation | What happens |
|---|---|
| The VM's `SaltMinion` already shows `keyStatus: Accepted` | The operator keeps the key. A namespace switching from discovery adopts its running VMs |
| The VM name is not a DNS label | The operator generates nothing and marks the VM `Failed` with event `SaltVMNameInvalid` |
| The master has no key, a denied one, or a pending or rejected one, as from a host that guessed the ID first | The key runner stores the operator's key as accepted and that host is denied |
| The master already accepted the same key | Nothing changes, the retry case |
| RaaS shows an accepted key for the minion ID before the operator sent one | Usually a VM recreated with the name of one whose key was not deleted. The operator generates nothing, checks again for 2 minutes from the time in `status.staleKeySince`, so a key deleted with the previous VM can clear, takes the VM over if the key turns out to be its own (see the `SaltMinion` record section), otherwise marks the VM `Failed` with event `SaltKeyConflict` and sets the private key in a leftover `<vm>-salt-bootstrap` of the earlier VM to `cleared`. Without that Secret VM Operator does not create the VM in vSphere meanwhile. The operator checks again every minute. If a live host uses the minion ID, rename the VM. If the key is stale, from an earlier VM of that name that is gone, delete it with `salt-key -d <minion ID>`: the operator then raises `SaltKeyConflictResolved` and preseeds the VM without a recreate. The operator never deletes that key itself. RaaS shows a key state only for minions in the account's target group whose minion has connected at least once |
| The master accepted a different key that RaaS did not show | The key runner refuses. If no host answers for the ID, the first ping fails with event `SaltPingFailed`. If the host holding that key answers, the key possession proof fails and the VM ends `Failed` with event `SaltKeyNotHeld`. Delete the old key on the master, then recreate the VM |
| The master deleted this key for this minion ID before, as when a delete job ran with a live minion's key | The key runner refuses with `this key was deleted for this id`, the first ping fails with event `SaltPingFailed`. Remove the record with `salt-run cache.flush vcf_keys_deleted <minion-id>`, then set a retry request on the VM, which resends the key |

### Key possession proof

A minion that answers a ping proves only that some host holds an accepted key for its ID. When a
different key than the operator's is accepted for the ID, the key runner refuses the operator's key,
the master denies the VM when it connects, and the host holding the other key answers instead. RaaS
records only a state per minion ID, so `accepted` with `denied` reads the same when our VM is the
denied one and when some other host tried our ID and was denied. The operator therefore checks
possession directly. After the first ping of a preseeded VM it runs two saved jobs on the minion:
`vcf-salt-operator-saltutil-sync-modules`, which fetches `_modules/vcf_keys.py` from the master's
file server, and `vcf-salt-operator-vcf-keys-prove`, which signs `vcf-salt-operator:<minion
ID>:<challenge>` with the minion's private key, where the challenge is 32 random bytes drawn for
this attempt. The operator verifies the signature with the public key it generated for the VM, so
only a host holding the operator's key passes. On success the VM moves to `KeyProven` with event
`SaltKeyProven` and the pillar refresh follows. A signature by another key ends the VM `Failed`
with event `SaltKeyNotHeld`, which also names a denied key for the ID when RaaS shows one. A minion
that gives no proof, as when the module is missing, is retried every minute for 10 minutes after
acceptance, then ends the same way. The minion signs with `PKCS1v15-SHA224`, which needs Salt 3008
or later on the minion. A SHA-1 signature is refused, and an older minion fails the proof with a
message naming Salt 3008 and `keyProof: off`. VMs whose key discovery accepted are not proven, since
the operator did not generate their key.

The proof is on by default. `raas.connection.keyProof: off`, `keyProof` on a tenant connection,
`raasKeyProof` in the VCF Service form, or key `keyProof` in a credentials Secret switches it off
for that connection's VMs, which then go from the first ping straight to the pillar refresh. A
missing key means `on`, and any value other than `on` or `off` makes the `SaltKeyConfig`
`Ready=False` with reason `SecretInvalid`. Switch it off only while that master cannot serve the
module, since without the proof a host holding another accepted key for the ID can answer for the
VM.

The module is delivered like the key runner: from the Ops team's Git repository as
`_modules/vcf_keys.py` in the base environment, or for lab and test masters with
`raas-setup -upload-runner`. Minions fetch it through the sync job, so nothing is installed in the
guest image.

The public key the operator sent for the VM is recorded in the `SaltMinion`'s
`status.publicKeys`. Deleting the VM runs the job
`vcf-salt-operator-vcf-keys-delete-<cluster>` with it, and the runner deletes
the accepted key only when the given public key matches it. RaaS runs the trust and delete jobs
in no fixed order, so the runner also records each key it is asked to delete and never trusts
that key for that minion ID again. A trust job that runs after the delete job of its VM is
refused with `this key was deleted for this id` instead of trusting the key of a deleted VM.
A retry after an error resends
the same key, so a job that ran despite the error changes nothing. A retry request on a VM that
failed before its first highstate, such as at `Failed/Ping`, resends the recorded key too, so a VM
whose key the master lost, for example when an earlier VM of the same name was deleted within a
minute of its creation, is trusted again.

Preseed for enrolled namespaces needs only `enrolment.keyAcceptance: preseed`, or
`enrolKeyAcceptance` in the VCF Service install form (see Automatic enrolment). For a team's
own `SaltKeyConfig` it needs install value `rbac.preseedKeys: true`, or `preseedKeys` in the VCF Service
install form, which grants the operator cluster-wide create, update and patch of Secrets. A patch
returns the whole Secret, so keep `rbac.restrictWrites` on, see Limiting the operator's writes. The private key is never sent to RaaS or the master.

VM Operator delivers the rendered cloud-init data, Secret content included, to the guest
as `guestinfo.userdata`, which any process in the guest can read through VMware Tools and
any vCenter user with a permission on the VM, the `Read-only` role included, can read in
its advanced settings or through the API. Step 6 limits that exposure of the private
key to the time from the VM's creation in vSphere to the guest signal or the first
`test.ping`, and to `acceptTimeout` at most.

The minion trusts only the master key in `minion_master.pub`. If the master's key changes,
preseeded minions refuse it until that file is replaced on each of them. Masters that share
one key pair pass this check. The minion's key is accepted on the master named by the RaaS
connection, so with several masters the others must share its minion keys, as a Salt master
cluster does through `cluster_pki_dir`. Several masters are not tested yet.

### Key procedures for administrators

These run with an administrator's access to the Salt master and to the cluster, which the
operator's restricted RaaS account does not have. `salt-run` exits 0 even when the key runner
refuses, so read the `refused:` line of its output.

**Register a VM's key by hand.** When the trust job cannot run for long, as when RaaS is down
while the master works, the VM waits on its first ping with a key the master does not trust.
The operator keeps resending the same recorded key, so this only shortens the wait. Read the
minion ID and the recorded public key from the cluster, copy the key file to the master, and
call the runner there with the key on one line:

```bash
kubectl -n <tenant-namespace> get saltminion <vm-name> -o jsonpath='{.status.minionID}'
kubectl -n <tenant-namespace> get saltminion <vm-name> -o jsonpath='{.status.publicKeys[0]}' > <vm-name>.pub
```

```bash
PUB=$(grep -v -- '-----' <vm-name>.pub | tr -d '\n')
salt-run vcf_keys.preaccept id_=<minion ID> pub="$PUB"
```

`changed: True` means the master now trusts the key, and the next ping lets the VM go on. A
multi-line PEM in `pub=` does not work, since Salt then reads it as a second value for `id_`. The
runner applies the same rules as the job, such as refusing a key deleted for that ID. Do not copy
the key into the master's `minions` directory instead, which skips those rules and the accept
event.

**Delete the key of a VM taken over after its record was lost.** Such a VM has no recorded
public key, so when it is deleted an account holding only `job-run` cannot delete its key: the
VM shows event `SaltKeyDeleteFailed` and the Scavenger reports the key. Once the VM is gone,
check that no other VM uses the minion ID, then delete the key on the master:

```bash
kubectl get saltminions -A -o custom-columns=NAMESPACE:.metadata.namespace,MINION:.status.minionID | grep <minion ID>
salt-key -f <minion ID>
salt-key -y -d <minion ID>
```

**Replace a compromised minion key.** Recreate the VM. Deleting it runs the delete job with
the recorded key, the runner deletes that key and refuses to trust it for that ID for a day,
and the new VM gets a new key pair. There is no rotation in place. Check on the master that
the new key differs from the old one, and treat the data the old key could reach as exposed:
rotate the secrets in that minion's pillar.

**Respond to a changed key runner.** Start when file integrity monitoring reports a change
under the master's `extmods/runners` without a change record, when `raas-setup -check` reports
the runner `DIFFERS`, or when the Scavenger reports an accepted key no VM declares.

1. Stop the operator, so it sends no key job meanwhile, and check that it stays at zero:
   `kubectl -n <operator-namespace> scale deploy/controller-manager --replicas=0`.
2. Keep the evidence: a copy of `extmods/runners`, the master log, and the RaaS audit and job
   history.
3. Remove every file in `extmods/runners` that no change record names, then deliver the runner
   again from the Ops repository: `salt-run fileserver.update` and
   `salt-run saltutil.sync_runners`. Run `raas-setup -check` and compare `sha256sum` of the
   file with the release's.
4. Compare the master's accepted keys with the VMs: run the Scavenger now with
   `kubectl -n <operator-namespace> create job --from=cronjob/vcf-salt-scavenger scavenge-now`
   and read its report. Delete each key no VM declares with `salt-key -d`.
5. For each preseeded VM, compare the key the master holds with the recorded one, using the
   key file from the first procedure:
   `cmp <(openssl rsa -pubin -in <vm-name>.pub) <(openssl rsa -pubin -in /etc/salt/pki/master/minions/<minion ID>)`.
   Recreate every VM whose key differs.
6. Scale the operator back to one replica and handle the rest as a security incident under
   the organisation's process.

### Key size and FIPS 140-3

Install value `minionKeyBits`, the same field in the VCF Service form, sets the size of the minion
keys the operator generates: 2048, 3072 or 4096, default 3072. It applies to keys generated after
the change, and a running VM keeps its key. BSI TR-02102-1 asks for at least 3000 bits and NIST
SP 800-57 part 1 allows 2048 until 2030. It is an install value, so a namespace cannot lower it.

A FIPS build links the Go Cryptographic Module v1.0.0, CMVP certificate 5247, and runs it in FIPS
140-3 mode. Build with `make lab-build GOFIPS140=v1.0.0 ...`, or pass `--build-arg
GOFIPS140=v1.0.0` to `docker build`. Name the version literally, since an alias can select a
module that has no certificate yet. `go version -m manager` then shows
`GOFIPS140=v1.0.0-c2097c7c` and `fips140=on`, and the operator logs `Cryptography` with `fips140`
and `minionKeyBits` when it starts. The certificate covers the module, not the operator.

Salt does not use that module. Its master and minions encrypt with `OAEP-SHA1` and sign with
`PKCS1v15-SHA1` by default. Set `encryption_algorithm: OAEP-SHA224` and `signing_algorithm:
PKCS1v15-SHA224` on the master and every minion, and `publish_signing_algorithm:
PKCS1v15-SHA224` and `cluster_encryption_algorithm: OAEP-SHA224` on the master. Salt's
`fips_mode` option changes only its nacl and x509 modules, not this traffic.

---

## SaltKeyConfig reference

One `SaltKeyConfig` per enrolled namespace connects the operator to a RaaS endpoint. It
either uses the operator's default connection, set in the install values under
`raas.connection`, or names a credentials Secret in its own namespace. With the default
connection every field is optional and `spec: {}` is enough.

```yaml
apiVersion: salt.vcf.io/v1alpha1
kind: SaltKeyConfig
metadata:
  name: default
  namespace: <tenant-namespace>
spec:
  raasURL: https://<raas-host>          # RaaS API base URL. Optional with the default connection
  masterID: <salt-master-id>            # Salt master ID registered in RaaS. Optional with the default connection
  credentialsSecret: <secret-name>      # Secret with keys username and password. Empty uses the default connection
  skipTLSVerify: false                  # Set true for self-signed RaaS certificates
  keyAcceptance: discovery              # discovery or preseed, see Preseeded keys
  vmSelector:                           # Optional. Only annotated VMs matching it are onboarded
    matchLabels:
      salt: enabled
  acceptTimeout: "10m"                  # Pending key wait, and in preseed the latest key clear
  requeueInterval: "30s"               # How often to re-check for pending keys
  retryToken: ""                        # Any new value retries every Failed/<step> VM in this namespace
  enforcementInterval: ""               # e.g. "24h". Re-runs a Ready VM whose last highstate is older. Empty disables
```

The `SaltKeyConfigReconciler` resolves the connection and sets
`status.conditions[Ready=True]`. On the default connection the message reads "Using the
operator's default RaaS connection" and states the TLS mode. A config on the default
connection may restate its URL and master ID. One that names another URL or master, or
asks to skip TLS verification the default does not allow, is refused with reason
`ConnectionMismatch`. A config waiting for its Secret is checked again every 30 seconds
and turns `Ready` on its own once the Secret is there. The VM reconciler only acts in
namespaces where this condition is met.

`vmSelector` limits which annotated VMs in the namespace are onboarded. A VM that is
being deleted always has its key removed, whatever the selector, so narrowing it never
strands a key. An invalid selector sets `Ready=False` with reason `InvalidSelector`.

---

## Prerequisites

- **VCF9 Supervisor** with VM Service enabled (API group `vmoperator.vmware.com/v1alpha4`).
  See [Platform support](#platform-support) for the versions each release is tested on.
- **VMware Salt** RaaS instance reachable from the Supervisor worker nodes.
- **For preseeded keys, Salt 3008 or later on the master.** The key runner uses the key cache and key
  classes Salt 3008 introduced. On an earlier master it does not load, and `raas-setup` reports it
  `NOT LOADED` with the master's answer.
- **For the key possession proof, Salt 3008 or later on each minion**, which signs with SHA-224.
  Older minions need `keyProof: off` on their connection.
- **On a Salt 3008 master, the RaaS master plugin (SSEAPE) 8.18.3.8 or later**, as Broadcom
  KB 448159 requires. Salt 3008 keeps minion grains in a new cache layout that earlier plugins do
  not read, so they never report new minions to RaaS. RaaS then never adds a new VM to a target
  group, and an operator account limited to its target group never sees the VM's ping. Seen with
  SSEAPE 8.18.3.6 and Salt 3008.2. With 8.18.3.8 on the same master the ping was visible 10 seconds
  after the minion started.
- **Container registry** reachable from the Supervisor, public
  (`ghcr.io/stanimir-kozarev/vcf-salt-operator`) or private (see air-gap path below).
- **Carvel tools** (`imgpkg`, `kbld`, `ytt`) on the build host (required for both Path A and Path B):
  ```bash
  curl -L https://carvel.dev/install.sh | sudo bash
  ```
- **`kubectl`** configured for the Supervisor.

### What each feature needs from outside the operator

Every feature that depends on something outside the operator can be switched off, and with it off
the operator needs nothing for it. A missing prerequisite fails only that feature, and its message
names the setting.

| Feature | Needs from outside the operator | Switched off by | Default |
|---|---|---|---|
| Any managed VM | A RaaS account and the operator's saved jobs, which `raas-setup` creates, or the right to save jobs for the per-command fallback | not applicable | on |
| [Preseeded keys](#preseeded-keys) | The master's public key in the connection, the key runner `vcf_keys` on a Salt 3008 master, the guest probe `salt-key-written` on each VM, and the Secret write grant | `keyAcceptance: discovery`, on the `SaltKeyConfig` or as `enrolment.keyAcceptance` | preseed for enrolled namespaces, discovery for a team's own `SaltKeyConfig` |
| [Key possession proof](#key-possession-proof) | The execution module `vcf_keys` served from the master's `base` environment, and Salt 3008 or later on each minion | `keyProof: off` per connection | on |
| [Intent hash check](#the-intent-hash-check) | A pillar source on the master that publishes the same hash, and a state that refuses a mismatch. Without them the hash is ignored | `intentHash: off` per connection | `v2` |
| [Write policy](#limiting-the-operators-writes) | `ValidatingAdmissionPolicy`, Kubernetes 1.30 or later | `rbac.restrictWrites: false` | on |
| [Credential provider](#the-raas-credential-from-cyberark-or-hashicorp-vault) | CyberArk Secrets Manager or HashiCorp Vault, and the agent image in your registry | `raas.credentialProvider.type: none` | none |
| [Tenant connections](#with-a-tenant-connection) | Each tenant's RaaS account and master | an empty `raas.tenantConnections` | none |
| [Scheduled enforcement](#scheduled-enforcement) | nothing more | an unset `enforcementInterval` | off |
| [Scavenger](#scavenger-cronjob) deletion | The right to delete keys | `--dry-run=true` | report only |

**The minion ID** is not a feature and has no switch. A pillar source on the master that looks a VM
up by minion ID must use [`<namespace>.<vm name>`](#the-minion-id), split at the first dot.

### A least-privilege RaaS account

The operator does not need the RaaS `root` account. Give it a dedicated user whose role holds only
what it uses, and a target group that limits the minions its jobs reach. A RaaS administrator sets
this up once, through the RaaS API or the UI, and then runs `raas-setup`:

| Step | RaaS API call | Content |
|---|---|---|
| Role | `auth.save_role` | `role_name: vcf-salt-operator`, `perms: [job-run]` |
| Target group | `tgt.save_target_group` | The minions the operator manages, for example `{"*": {"tgt": "* and not L@<master minion>", "tgt_type": "compound"}}` |
| Target access | `tgt.save_target_group_access` | `vcf-salt-operator` with `read` and `discover` |
| User | `auth.save_user` | `config_name: internal`, a long random password, `roles: [vcf-salt-operator]` |
| Jobs and key runner | `raas-setup` | Seven jobs the role may run, and the key runner on the master, see below |

RaaS adds its built-in User role to every account, which supplies the read rights and `job-run`.
RaaS 8.18.3 refuses a role without permissions, so the role names `job-run` itself, which adds
nothing. The account can then run only the jobs `raas-setup` grants it:

| Job | Runs | Reaches |
|---|---|---|
| `vcf-salt-operator-test-ping` | `test.ping` | The VM's minion, inside the target group |
| `vcf-salt-operator-saltutil-refresh-pillar` | `saltutil.refresh_pillar` | The VM's minion, inside the target group |
| `vcf-salt-operator-state-highstate` | `state.highstate` | The VM's minion, inside the target group |
| `vcf-salt-operator-saltutil-sync-modules` | `saltutil.sync_modules` | The VM's minion, inside the target group, for the key possession proof |
| `vcf-salt-operator-vcf-keys-prove` | `vcf_keys.prove` | The VM's minion, inside the target group, for the key possession proof |
| `vcf-salt-operator-vcf-keys-preaccept-<cluster>` | runner `vcf_keys.preaccept` | The master's minion key store |
| `vcf-salt-operator-vcf-keys-delete-<cluster>` | runner `vcf_keys.delete` | The master's minion key store |

The two key jobs take only a minion ID and a public key. The runner refuses a wildcard or an invalid
ID, never replaces a key the master already accepted for that ID, and deletes a key only when the
caller names the same public key. So a stolen password cannot replace the key of a running minion or
delete one without knowing its key. It can trust a key for a minion ID that has no accepted key yet:
protect the password like a key store credential. RaaS records the account, the job and the minion
of every run. The account cannot read the results of the key jobs, which RaaS shows only to holders
of `cmd-runner-run`, so the operator learns that a key was trusted from the minion's first ping.

RaaS passes a caller's positional arguments to a saved job that declares none, and the minion reads
a `key=value` argument as a keyword argument. So `raas-setup` gives the highstate job a hidden input
`test` with no value and the pillar refresh job a hidden input `wait` set to `false`, the functions'
own defaults, and RaaS then drops every argument a caller adds, such as an inline `pillar=` that would
override the VM's pillar. `test.ping` takes no arguments, so an added one only fails that run. The
operator refuses to run a job without these inputs and names `raas-setup` as the repair.

The account also reads the returns of every user's jobs on the minions of its target group,
command output and state changes included. Keep only the operator's VMs in that group.

Discovery mode, where the operator accepts a pending key named by the minion ID, and the scavenger's
delete mode still call wheel key commands. They need `cmd-wheel-run` and `cmd-runner-run` in the
role. Those rights are not limited by the target group: the account can then manage any minion key
on the master and run any runner, and a runner such as `salt.execute` reaches every minion of the
master, the master's own included. Protect that password like a root credential of the master.

#### The key runner

`vcf_keys.py` is a Salt runner module, shipped as `salt/_runners/vcf_keys.py` in this repository and
embedded in `raas-setup`. The master needs it in its runner path. Two ways, the first for production:

- **The Ops team's Git repository**, when the master reads it through gitfs: commit the file as
  `_runners/vcf_keys.py` at the root of the base environment, under the same review as `top.sls`,
  since it decides which keys the master trusts. Commit the key possession module beside it as
  `_modules/vcf_keys.py`. Then on the master run
  `salt-run fileserver.update` and `salt-run saltutil.sync_runners`.
- **The RaaS file server**, for lab and test masters only: `raas-setup -upload-runner` stores
  it and the key possession module in saltenv `base`. Then on the master run `salt-run fileserver.clear_file_list_cache` and
  `salt-run saltutil.sync_runners`. The clear is needed because the RaaS file server backend keeps
  Salt's file list cache and `fileserver.update` does not renew it.

The runner loads only on Salt 3008 or later. It refuses an invalid minion ID and any key that is
not RSA of at least 2048 bits, the smallest size Salt itself generates. After storing a key it fires
the `salt/key` event with `act: accept` and the public key, the same event `salt-key -a` fires, so
reactors and the other masters of a cluster see the accept. It records each key it is asked to
delete in the master's cache bank `vcf_keys_deleted`, by minion ID and key hash, and refuses that
key for that ID afterwards. Each delete drops the records older than a day, since a record only
has to outlast the RaaS delay of about 30 seconds between a VM's trust and delete jobs. Its calls on one master run one at a time, and a call that waits more
than 30 seconds for another is refused with `the key store is busy, try again`.

To trust a key again that the runner refuses with `this key was deleted for this id`, for example
after a delete job sent with a live minion's public key by mistake, remove the record for that
minion ID on the master and send the trust job again:

```sh
salt-run cache.fetch vcf_keys_deleted <minion-id>
salt-run cache.flush vcf_keys_deleted <minion-id>
```

The first command shows the key hashes recorded for the ID with the time of each delete. The
second removes them all, so remove them only when no deleted VM of that name can still send a late
trust job, which RaaS can hold back for about a minute. `make runner-test` tests it
against the Salt library without a master. After an operator upgrade, `raas-setup -check
-upload-runner` names a runner in the RaaS file server that differs from the image `OUTDATED`.
`raas-setup -check` compares the runner the master has loaded with its own copy in any case, see
below.

When the master runs as the `salt` user and `salt-run` ran as root, give the synced files back to it:
`chown -R salt:salt /var/cache/salt/master/extmods`. Removing the file the same way and syncing
again removes the runner.

#### raas-setup

`raas-setup` is in the operator image. It runs with the administrator's own RaaS login, which the
operator never gets. `-master-id` is the master ID of the operator's RaaS connection:

```sh
export RAAS_PASSWORD='<administrator password>'
raas-setup -url https://raas.corp -user <administrator> -role vcf-salt-operator -master-id <master> -check
raas-setup -url https://raas.corp -user <administrator> -role vcf-salt-operator -master-id <master>
```

It creates a missing job, repairs a changed one in place and grants the role `run` and `read`,
keeping every other role's access. With `-master-id` it also creates the two key jobs for that
master, checks that the master has loaded the key runner by calling it with an ID it always refuses,
and prints the master's public key for the `masterPublicKey` install value. It then has Salt hash
the loaded `runners/vcf_keys.py` under the master's `extension_modules`, through the `config.get`
and `salt.cmd` runners, and compares the hash with its own copy. A runner that differs, or whose hash
cannot be read, is a problem. This finds a master still running an older runner after an upgrade, or
an edited one. It does not prove the runner genuine: a custom runner module of the same name replaces
a built-in one, so whoever can change the runner can also answer this check. Protect the runner by
who can change it: the Ops repository with a signed protected path, no file server route in
production, privileged access to the master and RaaS, file integrity monitoring of the master's
`extmods/runners` directory, and a reviewed Scavenger report. A copy in the RaaS file server that differs is a problem too, even without
`-upload-runner`. The check sends four runner jobs and takes about a minute. A RaaS serving several
masters gets one pair of key jobs per master, since RaaS runs a saved job on the masters stored in
it. Add `-upload-runner` to store the runner in the RaaS file server. With `-check` it changes
nothing, reports what is missing, wrong, outdated, changed or not loaded and exits 1 if anything
is. Run it on a schedule, for example hourly from cron, with exit 1 wired to alerting, since the key
runner decides which keys the master trusts. It is safe to repeat. Add `-ca-bundle <file>` for a RaaS certificate from an
internal CA.

It also reports every RaaS schedule that runs one of the operator's jobs, and exits 1 for it with or
without `-check`. The operator never schedules a job, but the built-in User role lets its account
schedule the jobs it may run, and on RaaS 8.18.4 such a schedule kept firing as the account after
its password was rotated. So a stolen password can leave a recurring highstate behind that a
rotation does not stop. `raas-setup` never removes a schedule: remove it under Schedules in RaaS,
and find who saved it.

The operator needs no setting for the jobs. Before each command it looks the job up by name and runs
it by ID. RaaS runs the job's own function whatever the caller sends and records the account, the job
and the minion with each run. A job whose command, function, arguments, inputs, masters or target
were changed, or a second job with the same name, is refused, and the VM's Events name the job and
`raas-setup`. Without the five minion jobs the operator saves a job per command and then needs
`job-write`. The key jobs have no such fallback.

The VM's Events carry the job ID of every RaaS command the operator ran for it, so a RaaS job leads to
its VM and back.

### Rotating the RaaS password

Changing the password of the account in use leaves a window: once RaaS has the new password and the
operator still has the old one, every login fails, the operator waits 5 minutes after each rejected
login, and new VMs get no keys. So keep two RaaS users with the same role, for example
`svc-vcf-salt-operator-a` and `svc-vcf-salt-operator-b`, and switch between them, the
alternating-users strategy of AWS Secrets Manager:

1. Give the user not in use a new long random password, from the vault.
2. Switch the operator to that user: Edit the VCF Service and set `raasUsername` and `raasPassword`, or
   send them with the pipeline step in
   [From a pipeline, with the password from a vault](config/vcf-service/README.md#from-a-pipeline-with-the-password-from-a-vault),
   or on the Supervisor Service route apply a new service configuration with `raas.connection.username`
   and `password`.
3. Check the switch. `raas-connection` in the operator's namespace names the new user:

   ```bash
   kubectl -n <operator namespace> get secret raas-connection -o jsonpath='{.data.username}' | base64 -d
   ```

   Every `SaltKeyConfig` stays `Ready`, the operator pod is not restarted, and the next RaaS command
   runs as the new user, which `cmd.get_cmds` shows to a RaaS administrator.
4. Retire the user just left: give it a new random password that nobody keeps.

Only the Secret changes, so the operator keeps running. It reads its connection again within 30
seconds, drops the RaaS clients logged in with the old user, and logs in as the new one. No login fails
at any point, since the old user still works until step 4, and each rotation is one switch in the
audit trail. The rotation interval follows the organisation's risk analysis, as PCI DSS 4.0 8.6.3
allows.

Rotate after every upgrade too. VCF Automation keeps the values Secret of each uninstalled version,
`vcf-salt-operator.salt.vcf.io-<version>-config-secret-*` in `vmware-system-supervisor-services`, with
the password in it, and the operator has no rights there to remove it. After the switch and step 4 it
holds a password that no longer works. Within one version an Edit or a pipeline change replaces the
Secret under a new name and leaves no old password behind.

With [the vault agent](#the-raas-credential-from-cyberark-or-hashicorp-vault) the same two users
apply: write the other user's name and new password to the vault secret, wait for the operator to log in
as it, then retire the old user. A password changed in place has the same window as above, for up to
the agent's refresh interval plus 30 seconds.

The switch between two users without a restart is tested locally. The full cycle is not yet tested on
a Supervisor.

### The RaaS credential from CyberArk or HashiCorp Vault

Instead of a password in the install values, the operator can get the RaaS username and password from
CyberArk Secrets Manager (Self-Hosted or SaaS) or HashiCorp Vault Enterprise. The vendor's own agent
runs as a second container in the operator pod and in the scavenger job. It logs in to the vault with
the pod's service account token and writes the two values to a memory volume that only the pod mounts.
The password is then in neither the install values nor any Kubernetes Secret, the vault's audit log
names the operator, and a password rotated in the vault reaches the operator within the refresh
interval plus 30 seconds, without a restart.

Use a vault for production on VCF 9.1. VCF Automation keeps a VCF Service's install values and shows
them in clear text, passwords included, in the form and YAML views of Edit on the installed service,
with a download in the YAML view, to anyone allowed to edit the service. A password given as an install
value, `raasPassword` or a tenant connection's `password`, can be read there.

Set `raas.credentialProvider` in the install values, keep `raas.connection.url` and `masterID`, and
leave `raas.connection.username` and `password` empty. The package refuses to render both a password
and a provider. On VCF 9.1 send the same block as `credentialProvider` inside a region's
`configuration` through the Service Manager API, see [Deploy as a VCF Service](#deploy-as-a-vcf-service-vcf-91).
The install form does not offer it, and an Edit in the form keeps it.

```yaml
raas:
  connection:
    url: https://raas.example.com
    masterID: saltstack_enterprise_installer
  credentialProvider:
    type: vault                      # or cyberark
    image: registry.example.com/hashicorp/vault@sha256:<digest>
    refreshInterval: 5m
    tokenAudience: vcf-salt-operator
    vault:
      address: https://vault.example.com:8200
      namespace: platform            # Vault Enterprise namespace, empty for root
      authMethod: jwt                # or kubernetes
      role: vcf-salt-operator
      secretPath: kv/data/vcf/raas   # KV version 2 API path
    # cyberark:
    #   applianceURL: https://conjur.example.com
    #   account: acme
    #   authnJWTServiceID: vcf-supervisor
    #   usernamePath: vcf/raas/username
    #   passwordPath: vcf/raas/password
```

When the vault's server certificate does not name the host in `vault.address`, for example when the
agent dials a load balancer IP and the certificate names only a host name, set `vault.tlsServerName`
to a name the certificate holds. The agent checks the certificate against that name instead, and
verification stays on.

The agent image is required by digest. The operator and scavenger run as two service accounts in the
operator's namespace, `controller-manager` and `vcf-salt-scavenger`, and both need read access to the
RaaS credential. What the vault team sets up:

| | HashiCorp Vault Enterprise | CyberArk Secrets Manager |
|---|---|---|
| Trust in the Supervisor's tokens | JWT auth with the Supervisor's service account public keys (`jwt_validation_pubkeys`) or its issuer discovery URL, or Kubernetes auth with a TokenReview reviewer | A JWT authenticator with the Supervisor's public keys or JWKS URI |
| Identity | A `jwt` role with `bound_audiences` set to `tokenAudience`, `user_claim: sub` and `bound_claims` listing `system:serviceaccount:<namespace>:controller-manager` and `system:serviceaccount:<namespace>:vcf-salt-scavenger` | Two hosts named after the same two subjects, with the authenticator's `kubernetes.io/namespace` and `kubernetes.io/serviceaccount/name` annotations |
| Secret | A KV secret with the keys `username` and `password`, and a policy that only reads it | Two variables, read and execute granted to both hosts |

With Vault's Kubernetes auth, the token the agent presents is for the vault only, not for the
Kubernetes API: set the role's `audience` to `tokenAudience`, and give Vault its own reviewer
credential for the TokenReview call. Keep the Vault role's token TTL short, since the agent keeps no
token file that a shutdown could revoke.

Inside the pod the credential file is readable only by the pod's user, the operator mounts it
read-only, and the agent keeps its own vault token to itself. The agent gets no Kubernetes API token:
the pod does not mount one automatically, and only the operator container mounts its own. If the vault
withdraws access, CyberArk's agent deletes the file and the operator stops logging in within the
refresh interval plus 30 seconds. Vault's agent stops with an error and leaves the last file, so the
operator keeps working until the password is changed in RaaS. Anyone allowed to `exec` into the agent
container or with root on the Supervisor node can still read it, as with any credential a process
uses, so the least-privilege account above still applies.

---

## Deploy as a VCF9 Supervisor Service

VCF9 Supervisor users cannot create cluster-scoped RBAC resources directly. The
operator must be installed by a vSphere administrator as a **Supervisor Service** via
the vSphere Client. The Carvel kapp-controller bundled in the Supervisor applies the
manifests with the elevated permissions the service package declares.

On VCF 9.1 the same release can instead be installed from VCF Automation, see
[Deploy as a VCF Service](#deploy-as-a-vcf-service-vcf-91).

Set these variables once for your environment before running any command below:

```bash
export IMAGE_REPO=<image-repository>   # e.g. ghcr.io/stanimir-kozarev/vcf-salt-operator
export BUNDLE_REPO=<bundle-repository> # e.g. ghcr.io/stanimir-kozarev/vcf-salt-operator-bundle
export VERSION=<version>               # e.g. 0.7.0
```

---

### Path A: Internet-connected Supervisor (public or reachable registry)

If your Supervisor nodes can pull images from your registry directly, the flow is:

**1. Build and push the operator image**

Build on a **native `linux/amd64` host**. Cross-compiling from Apple Silicon
(`--platform=linux/amd64`) produces a correct binary but QEMU emulation makes the
build take hours rather than minutes. Use a Linux x86\_64 build host for production
builds.

```bash
# On your linux/amd64 build host
git clone https://github.com/stanimir-kozarev/vcf-salt-operator
cd vcf-salt-operator

docker build -t ${IMAGE_REPO}:${VERSION} .
docker push ${IMAGE_REPO}:${VERSION}
```

**2. Build and push the Supervisor Service bundle**

```bash
mkdir -p dist
make supervisor-bundle \
    VERSION=${VERSION} \
    IMG=${IMAGE_REPO}:${VERSION} \
    BUNDLE_IMG=${BUNDLE_REPO}:${VERSION}
```

This runs `ytt` + `kbld` + `imgpkg push`. `kbld` rewrites image references to
immutable digests, so `docker push` in step 1 must complete successfully before this
step.

**3. Generate the Supervisor Service YAML**

```bash
make supervisor-service-yaml VERSION=${VERSION} BUNDLE_IMG=${BUNDLE_REPO}:${VERSION}
# Produces: dist/vcf-salt-operator-supervisorservice-${VERSION}.yaml
```

**4. Upload to vSphere Client**

vSphere Client → **Supervisor Management → Services → Add New Service** →
upload `dist/vcf-salt-operator-supervisorservice-${VERSION}.yaml` →
register at cluster scope → **Install on Supervisors**.

**5. Set install values**

Paste the following into **YAML Service Config** during install, editing to match your
environment:

```yaml
#@data/values
---
namespace: vcf-salt-operator-system

imagePullSecret:
  dockerconfigjson: "<base64-encoded-dockerconfigjson>"

raas:
  connection:                        # the default RaaS connection, see Enrol a namespace
    url: https://<raas-host>
    masterID: <salt-master-id>
    username: <raas-username>
    password: <raas-password>
    insecureSkipVerify: false        # set true if RaaS uses a self-signed certificate
    caBundle: ""                     # PEM of the CA that signed the RaaS certificate, see below
    masterPublicKey: ""              # PEM of the master's master.pub, for preseed, see below
```

Every value is optional. `config/supervisor-service/sample-values.yaml` lists them all with their
defaults, except `image.repository` and `image.tag`. Leave both unset: the build writes the image
it bundles, and kapp-controller points it at the relocated copy after an `imgpkg copy`. The
values schema in `config/supervisor-service/package/package.yaml` describes each one, and
vCenter shows those descriptions on install.

**A RaaS certificate from an internal CA.** Put the PEM certificates of the CA that signed
the RaaS certificate in `raas.connection.caBundle` and leave `insecureSkipVerify` false. The
operator and the scavenger then trust only these CAs for the default connection, not the
public roots in the image, and still check that the certificate names the host in
`raas.connection.url`. A bundle together with `insecureSkipVerify` is refused at install.
A credentials Secret in a tenant namespace takes its own bundle as key `caBundle`. A bundle
that holds no PEM certificate, or one together with `skipTLSVerify`, turns the
`SaltKeyConfig` `Ready=False` with reason `SecretInvalid`. In the VCF Service the field is
`raasCABundle`. A PEM keeps its line breaks through the Service Manager API. Whether the
VCF Automation install form keeps them is not tested yet.

**The master's public key for preseed.** `raas.connection.masterPublicKey` holds the PEM of the
master's `master.pub`, as `raas-setup -master-id` prints it. The operator writes it into each
preseeded VM as `minion_master.pub`, so the minion trusts only that master. Preseed requires it.
Without it a `SaltKeyConfig` with `keyAcceptance: preseed` is `Ready=False` with reason
`MasterPublicKeyMissing`, and no VM in that namespace gets a key. The operator never reads the
key from the master, so an account holding only job-run is enough. A value that is not exactly one PEM public key is refused at install. A
credentials Secret in a tenant namespace takes its own key as `masterPublicKey`, and an invalid one
turns the `SaltKeyConfig` `Ready=False` with reason `SecretInvalid`. In the VCF Service the field
is `raasMasterPublicKey`.

#### The intent hash check

Argo CD and the Salt master read a VM's intent from Git independently, so a highstate can run on
pillar that has not yet caught up with the intent the operator dispatched it for. The operator sends
a hash of that intent with each highstate, so a state on the master can refuse such a run. It is on
by default and costs nothing on a master that does not check it, since the extra pillar key is
simply unused there.

**Setting.** `raas.connection.intentHash`, and `intentHash` on each tenant connection, take `v2`,
the default, or `off`. In the VCF Service form the field is `raasIntentHash`, and in a credentials
Secret the key is `intentHash`, where a missing key means `v2`. Any other value is refused at install
and makes the `SaltKeyConfig` `Ready=False` with reason `SecretInvalid`. With `off` the operator sends
nothing and needs nothing for this feature.

**What the operator sends.** The pillar key `operator_intent_hash`, a string `v2:` followed by 16
lowercase hex digits, computed from the VM's annotations:

1. Take the annotations whose key starts with `salt.vcf.io/`.
2. Drop the operator's status keys: `key-status`, `minion-id`, `match-method`, `salt-status`,
   `ready`, `highstate-jid`, `highstate-status`, `highstate-time`, `roles-hash`, `accepted-at`,
   `key-cleared`, `minion-public-keys`, `highstate-failed-count`, `highstate-failed-states`,
   `retry-handled`, `bulk-retry-handled`, `probe-jid`, `probe-at`, `pending-step`, `stale-key-since`,
   `health` and `retry-request`, each under `salt.vcf.io/`.
3. Sort the remaining keys and write one line per key, `key=value` and a line feed, in UTF-8.
4. Take the SHA-256 of that text, keep its first 8 bytes as 16 lowercase hex digits, and prefix `v2:`.

For example `managed=true`, `roles=web_server,db_server`, `environment=dev`,
`cis-profile=dev-standard` and `tag-db_port=5433`, all under `salt.vcf.io/`, give
`v2:608d99144d11f85d`, and no intent annotations at all give `v2:e3b0c44298fc1c14`.

**What the master needs for the check to work.** A pillar source that publishes the same hash for
the VM, computed from the manifest it read, and a state that runs first in the highstate, compares
the two and fails with `failhard` when they differ. The pillar source must read the same
`VirtualMachine` manifest from Git that Argo CD applies, since the check compares the two readings
of one intent. Where it keeps the hash in the pillar is its own choice, since the operator never
reads pillar. The operator hashes the annotations on the live VM, so a `salt.vcf.io/` annotation
set outside Git, by `kubectl annotate` or a mutating webhook, makes every run a skew until it is in
Git too. The operator reacts to two state IDs:

| Failed state ID | Meaning | What the operator does |
|---|---|---|
| `pillar_guard_intent_skew` | The master's pillar was built from other intent | Returns the VM to `PillarRefreshed` with event `SaltIntentSkew` and dispatches again after 120 seconds. After 10 minutes from the first refusal it ends `Failed/IntentSkewPersisted` |
| `pillar_guard_intent_unverifiable` | The hash is malformed, or the master has no hash or another version to compare | Ends `Failed/IntentUnverifiable` at once |

A highstate without `operator_intent_hash`, for example a manual or scheduled run, should pass,
so break-glass runs keep working. A value sent with the job is chosen by whoever runs it, so check
its form before using it in a state.

**The saved highstate job.** `raas-setup` saves `vcf-salt-operator-state-highstate` with one
optional string pillar input, `operator_intent_hash`. RaaS passes only the pillar keys a saved job
declares and forces each to its input type, so whoever runs the job can set this one string and no
other pillar. A saved job without this input fails the dispatch with a message naming
`raas-setup`, which saves it again.

Generate the `dockerconfigjson` value on your build host:

```bash
cat ~/.docker/config.json | base64 -w0
```

---

### Path B: Air-gap or private registry

Use this path when Supervisor nodes have no internet access. All images travel as a
single tar archive from the build machine to the lab jump host.

#### On the build machine (internet access, any OS)

**1. Package the source**

On macOS, use `COPYFILE_DISABLE=1` to prevent macOS extended-attribute sidecars
(`._*` files) that cause `ytt` parse errors on the lab host.

```bash
cd <repo-root>
COPYFILE_DISABLE=1 tar -czf /tmp/vcf-salt-operator-src-${VERSION}.tar.gz \
  --exclude='._*' --exclude='.DS_Store' \
  --exclude='.git' --exclude='bin' --exclude='dist' \
  --exclude='cover.out' \
  --exclude='config/supervisor-service/bundle/.imgpkg/images.yml' \
  --exclude='config/supervisor-service/bundle/config/002-crd.yaml' \
  -C .. vcf-salt-operator
```

Transfer the tar to the build host:

```bash
scp /tmp/vcf-salt-operator-src-${VERSION}.tar.gz <user>@<build-host>:/tmp/
```

#### On the build host (linux/amd64, internet access)

**2. Install build tools**

```bash
# Carvel tools (imgpkg, kbld, ytt)
curl -L https://carvel.dev/install.sh | sudo bash

# Docker must also be installed and the daemon running
docker info
```

**3. Build the operator image and bundle, export as offline tar**

```bash
cd /tmp
tar -xzf vcf-salt-operator-src-${VERSION}.tar.gz
cd vcf-salt-operator

export VERSION=<version>
export IMAGE_REPO=<image-repository>
export BUNDLE_REPO=<bundle-repository>

# Run a local staging registry
docker run -d -p 5000:5000 --restart=always --name localreg registry:2

# Build and stage locally
make supervisor-bundle \
    VERSION=${VERSION} \
    IMG=localhost:5000/vcf-salt-operator:${VERSION} \
    BUNDLE_IMG=localhost:5000/vcf-salt-operator-bundle:${VERSION}

make supervisor-service-yaml \
    VERSION=${VERSION} \
    BUNDLE_IMG=localhost:5000/vcf-salt-operator-bundle:${VERSION}

# Pack bundle + operator image into a single offline tar
mkdir -p dist
make supervisor-offline-tar \
    VERSION=${VERSION} \
    BUNDLE_IMG=localhost:5000/vcf-salt-operator-bundle:${VERSION}
```

Transfer these three files to the lab jump host:

```bash
scp dist/vcf-salt-operator-airgap-${VERSION}.tar \
    dist/vcf-salt-operator-supervisorservice-${VERSION}.yaml \
    config/supervisor-service/sample-values.yaml \
    <user>@<lab-jump-host>:/tmp/
```

#### On the lab jump host (linux/amd64, access to private registry and vSphere)

**4. Install imgpkg on the jump host**

```bash
curl -L https://carvel.dev/install.sh | sudo bash
# Verify: imgpkg version
```

**5. Push to private registry and rewrite service YAML**

```bash
export DEST_REPO=<private-registry>/<project>/vcf-salt-operator-bundle
export VERSION=<version>

docker login <private-registry>
imgpkg login -r <private-registry> --username <user> --password <password>

make supervisor-offline-import \
    TAR=/tmp/vcf-salt-operator-airgap-${VERSION}.tar \
    DEST_REPO=${DEST_REPO} \
    SERVICE_YAML=/tmp/vcf-salt-operator-supervisorservice-${VERSION}.yaml
```

If `make` is not available on the jump host, run the two underlying commands directly:

```bash
imgpkg copy \
    --tar /tmp/vcf-salt-operator-airgap-${VERSION}.tar \
    --to-repo ${DEST_REPO} \
    --cosign-signatures \
    --lock-output /tmp/bundle.lock.yml

DIGEST=$(awk '/image:/{print $2; exit}' /tmp/bundle.lock.yml)
sed -E -i.bak \
    "/imgpkgBundle:/,/image:/ s|image:[[:space:]]+.*|image: ${DIGEST}|" \
    /tmp/vcf-salt-operator-supervisorservice-${VERSION}.yaml
```

**6. Trust the private registry CA on the Supervisor**

vSphere Client → **Supervisor Management → Supervisors → the Supervisor →
Configure → Image Registry → Trusted CAs** → upload the registry's CA certificate PEM.

This is required for the Supervisor container runtime to pull images from a
self-signed registry. The `imagePullSecret` handles authentication, the CA trust
handles TLS.

**7. Upload the service YAML and install**

vSphere Client → **Supervisor Management → Services → Add New Service** →
upload `/tmp/vcf-salt-operator-supervisorservice-${VERSION}.yaml` →
register at cluster scope → **Install on Supervisors**.

Edit `/tmp/sample-values.yaml`. Leave `image` unset: `imgpkg copy` moved the operator image into
`${DEST_REPO}` with the bundle, and kapp-controller points the image reference there.

```yaml
#@data/values
---
namespace: vcf-salt-operator-system

imagePullSecret:
  dockerconfigjson: "<base64-encoded-dockerconfigjson>"

raas:
  connection:
    url: https://<raas-host>
    masterID: <salt-master-id>
    username: <raas-username>
    password: <raas-password>
    insecureSkipVerify: false
```

Paste the edited YAML into **YAML Service Config** and complete the install.

**8. Verify the install**

```bash
# Operator namespace (name is assigned by the Supervisor)
SVC_NS=$(kubectl get ns -o name | grep 'svc-vcf-salt-operator' | head -1 | cut -d/ -f2)

kubectl -n ${SVC_NS} get pods -o wide
kubectl -n ${SVC_NS} logs deploy/controller-manager --tail=80
kubectl get crd saltkeyconfigs.salt.vcf.io
```

Expected: pod `controller-manager-*` in `Running`, log lines showing both controllers
starting (`"controller": "saltkeyconfig"` and `"controller": "virtualmachine"`), and the
CRD `saltkeyconfigs.salt.vcf.io` present cluster-wide. The first log lines also show the
default connection's URL, master ID and TLS setting, or why it is not usable yet.

### Upgrade

In the vSphere Client add the new version to the existing service, then upgrade the
Supervisor's install to it. Do not uninstall first: uninstalling the service deletes
every `SaltKeyConfig` on the Supervisor.

---

## Deploy as a VCF Service (VCF 9.1)

On VCF 9.1, VCF Automation installs partner services as VCF Services on the Supervisors of
a region, from one bundle uploaded in Provider Management, Service Management, Partner
Services. The release attaches `vcf-salt-operator.salt.vcf.io-<version>.tar` for this. It
wraps the same Carvel payload as the Supervisor Service.

What differs from the Supervisor Service:

- The bundle is unsigned, so VCF Automation shows a warning on upload. VCF 9.1 refuses an
  unsigned service's cluster-wide Secret reads, so every namespace uses the default
  connection and `rbac.tenantCredentialSecrets` is false.
- Enter the install values in the VCF Automation install form. For CI/CD pipelines and
  other automation, send the same values through the Service Manager API as the user
  overwrite. The upgrade and Edit forms open with the installed values. A pipeline that
  upgrades through the API sends the values to the new version right away, since each
  version stores its own. Until then the operator has no RaaS connection, and new VMs get
  no keys. The `SaltKeyConfig`s it enrolled stay in place.
- The Supervisor Service and the VCF Service share a service ID. Moving from one to the
  other means uninstalling and deleting the Supervisor Service first, which deletes every
  `SaltKeyConfig`. Re-apply enrolment from Git afterwards, or use automatic enrolment.

[`config/vcf-service/README.md`](config/vcf-service/README.md) has the steps, the API
calls and the platform behaviour measured on VCF 9.1.

---

## Enrol a namespace

A namespace is enrolled by a `SaltKeyConfig` in it. There are three ways to get one there. Which
RaaS connection it uses is decided separately: a tenant connection that lists the namespace, otherwise
the default connection or the namespace's own Secret.

### With the default connection

When the install values set `raas.connection`, a namespace needs only an empty
`SaltKeyConfig`, with no Secret and no RBAC grant:

```bash
TENANT_NS=<tenant-namespace>
kubectl apply -f - <<EOF
apiVersion: salt.vcf.io/v1alpha1
kind: SaltKeyConfig
metadata:
  name: default
  namespace: ${TENANT_NS}
spec: {}
EOF
```

Expected: condition `Ready=True` with the message "Using the operator's default RaaS
connection, TLS verification on". This keeps RaaS credentials out of tenant namespaces.

### With a tenant connection

When one operator serves namespaces of several tenants, each with its own Salt master, the install
values list a connection per tenant and the namespaces it serves. The platform sets these, so a team
cannot point its namespace at another tenant's master:

```yaml
raas:
  connection: {url: https://raas.example, masterID: shared-master, username: svc-default, password: "..."}
  tenantConnections:
  - name: acme
    url: https://raas.example
    masterID: acme-master-01
    username: svc-vcf-salt-acme
    password: "..."
    masterPublicKey: |
      -----BEGIN PUBLIC KEY-----
      ...
    namespaces: [acme-dev-x7k2p, acme-prod-9qd4m]
enrolment:
  namespaces: [acme-dev-x7k2p, acme-prod-9qd4m]
```

- The bundle writes each tenant connection into a Secret `raas-connection-<name>` in the operator's
  namespace, and the operator reads only those Secrets by name.
- A listed namespace uses its tenant connection, with that tenant's account, master and master public
  key. Its `SaltKeyConfig` reports "Using the platform connection raas-connection-<name>".
- A namespace may be listed in one tenant only. The values refuse a second listing, and the operator
  reports `ConnectionAmbiguous` if a Secret changed by hand lists it twice.
- A listed namespace whose `SaltKeyConfig` names its own credentials Secret, another URL or another
  master gets `ConnectionMismatch`.
- If a tenant Secret is invalid, the namespaces it lists get that error and none falls back to the
  default connection, which may be another tenant's master. Other tenants and the default keep
  working. If a tenant Secret is missing, or its `namespaces` are empty or not namespace names, every
  namespace gets the error, since any of them could be its own.
- Listing a namespace does not enrol it. Enrol it as usual.
- Each tenant connection has its own `intentHash`, so the
  [intent hash check](#the-intent-hash-check) can be switched off for one tenant's master alone.
- With a credential provider (see The RaaS credential from CyberArk or HashiCorp Vault), leave a tenant's
  `username` and `password` empty and give its own vault path instead: `vaultSecretPath` for Vault, read
  with the provider's `usernameKey` and `passwordKey`, or `cyberarkUsernamePath` and
  `cyberarkPasswordPath` for CyberArk. The agent writes `/var/run/raas/tenant-<name>.json` beside the
  default credential, and the tenant Secret then holds only the path to it. The operator's vault
  identity must be allowed to read every tenant's path, which is the same trust position as holding
  every tenant's password. Without a provider, the username and password come from the values.
- On a VCF Service install, the install form lists tenant connections per region, and the API takes
  them in the region's configuration as `tenantConnections`, with the same fields.
- Run `raas-setup` once per tenant, with that tenant's master and account, so each tenant's key jobs
  and target group exist.

### Automatic enrolment

Install values under `enrolment` let the operator create the `SaltKeyConfig` itself, named
`salt-config` and using the default connection:

```yaml
enrolment:
  namespaces: [team-a, team-b]   # by name
  all: false                     # or every namespace
  namespaceSelector: ""          # or by label, for example salt=enabled
  keyAcceptance: preseed         # the default, or discovery for break-glass, see Preseeded keys
```

Enrolment is off by default. Namespaces whose names start with `kube-`, `vmware-system-`,
`svc-`, `tkg-system` or `kapp-controller` are never enrolled, and a non-empty
`excludePrefixes` replaces that list. A namespace that already has a `SaltKeyConfig` is
left alone, and when a team adds its own later, the operator removes `salt-config`.
Removing a namespace from enrolment, or turning enrolment off, deletes only the configs
the operator created, those labelled `salt.vcf.io/managed-by=vcf-salt-operator`. An
operator that starts with no install values at all, so without its default connection
Secret, keeps them, as after an upgrade through the API before the values are sent.

`keyAcceptance` sets the mode of every `salt-config` the operator creates, and changing it
changes them in place. Running VMs keep their keys either way. With `preseed` the install
also grants the operator cluster-wide create, update and patch of Secrets, so `rbac.preseedKeys`
is not needed. A team's own `SaltKeyConfig` keeps the mode it states. The VCF Service
install form calls this value `enrolKeyAcceptance`. Preseed is the default. Discovery is for
break-glass only, since it needs a RaaS account that may accept any pending key.

### Limiting the operator's writes

Kubernetes RBAC cannot limit a write grant to Secret names it does not know yet, and a patch
returns the whole object, so the Secret write that preseed needs also lets the operator read
every Secret in the cluster through an empty patch. `rbac.restrictWrites: true`, `restrictWrites`
in the VCF Service form, installs the admission policy `vcf-salt-operator-writes`, bound to the
operator's service account only. It refuses that account any Secret write except to a Secret named
`<vm>-salt-bootstrap`, and any change to a `VirtualMachine` other than its metadata. A refused
patch returns nothing, so the write grant reads no other Secret, and the operator can no longer
change a VM's spec or its bootstrap reference. It needs Kubernetes 1.30 or later and the right to
install `ValidatingAdmissionPolicy` objects. It is on by default, and a VCF 9.1.1 Supervisor installs it
from the unsigned VCF Service. Set it to false only where the Supervisor refuses the policy. It does not limit reads: `rbac.tenantCredentialSecrets`, true by default on a
Supervisor Service install, still grants `get` on every Secret, so set it to false where every
namespace uses the default connection.

### With a credentials Secret per namespace

Each namespace holds its own RaaS credentials:

1. A `Secret` with RaaS credentials.
2. A `SaltKeyConfig` pointing at the RaaS endpoint.
3. A namespace-scoped RBAC grant so the operator can read the Secret. Needed only when
   `rbac.tenantCredentialSecrets` is false. By default the operator may `get` Secrets
   cluster-wide.

This route is not available on a VCF Service install.

```bash
TENANT_NS=<tenant-namespace>
SVC_NS=$(kubectl get ns -o name | grep 'svc-vcf-salt-operator' | head -1 | cut -d/ -f2)

# RBAC: allows the operator's ServiceAccount to read Secrets in this namespace only
sed "s/TARGET_NAMESPACE/${TENANT_NS}/g" \
    config/vcf9/namespace-enroll.yaml | kubectl apply -f -

# Credentials and SaltKeyConfig
kubectl apply -f - <<EOF
---
apiVersion: v1
kind: Secret
metadata:
  name: raas-credentials
  namespace: ${TENANT_NS}
type: Opaque
stringData:
  username: <raas-username>
  password: <raas-password>
---
apiVersion: salt.vcf.io/v1alpha1
kind: SaltKeyConfig
metadata:
  name: default
  namespace: ${TENANT_NS}
spec:
  raasURL: https://<raas-host>
  masterID: <salt-master-id>
  skipTLSVerify: false
  credentialsSecret: raas-credentials
  requeueInterval: "30s"
  acceptTimeout: "10m"
EOF

# Confirm Ready
kubectl -n ${TENANT_NS} get saltkeyconfig default -o jsonpath='{.status.conditions}' | jq .
```

Expected: condition `Ready=True`.

---

## Opt a VM in

Add `salt.vcf.io/managed=true` to the VM's annotations. The operator picks it up on
the next watch event. If the namespace's `SaltKeyConfig` sets `spec.vmSelector`, the VM
must match it too.

For a preseed VM, the default in enrolled namespaces, use the manifest in Preseeded keys. A VM under
discovery installs and configures the salt-minion itself, with the correct `minion_id` and master
address:

```yaml
apiVersion: vmoperator.vmware.com/v1alpha4
kind: VirtualMachine
metadata:
  name: <vm-name>
  namespace: <tenant-namespace>
  annotations:
    salt.vcf.io/managed: "true"
    salt.vcf.io/roles: "web_server,monitoring_agent"  # optional; triggers Day-2 on change
spec:
  className: <vm-class>
  image:
    kind: VirtualMachineImage
    name: <image-name>
  imageName: <image-name>
  storageClass: <storage-class>
  powerState: PoweredOn
  network:
    interfaces:
    - name: eth0
      network:
        apiVersion: crd.nsx.vmware.com/v1alpha1
        kind: SubnetSet
        name: vm-default
  bootstrap:
    cloudInit:
      cloudConfig:
        users:
        - name: user
          lock_passwd: false
          sudo: ALL=(ALL) NOPASSWD:ALL
          passwd:
            name: <vm-name>-bootstrap-secret  # Secret with key: user-passwd (hashed)
            key: user-passwd
        write_files:
        - path: /etc/salt/minion_id
          content: |
            <tenant-namespace>.<vm-name>
        - path: /etc/salt/minion.d/master.conf
          content: |
            master: <salt-master-host>
            id: <tenant-namespace>.<vm-name>
        runcmd:
        # Purge any stale Salt state baked into the VM image before installing.
        # Without this, a pre-existing salt-minion or leftover /etc/salt/pki
        # re-registers under the image hostname instead of the intended minion_id.
        - systemctl stop salt-minion 2>/dev/null || true
        - rm -rf /etc/salt/pki /var/cache/salt/minion
        - rm -f  /etc/salt/minion
        - echo <tenant-namespace>.<vm-name> > /etc/salt/minion_id
        # Install from the Broadcom Salt repository (distro repos ship outdated versions).
        - apt-get update -y
        - apt-get install -y curl ca-certificates gnupg
        - mkdir -p /etc/apt/keyrings
        - curl -fsSL https://packages.broadcom.com/artifactory/api/security/keypair/SaltProjectKey/public -o /etc/apt/keyrings/salt-archive-keyring.pgp
        - echo 'deb [signed-by=/etc/apt/keyrings/salt-archive-keyring.pgp arch=amd64] https://packages.broadcom.com/artifactory/saltproject-deb stable main' > /etc/apt/sources.list.d/salt.list
        - apt-get update -y
        - apt-get install -y salt-minion
        - systemctl enable salt-minion
        - systemctl restart salt-minion
```

Create the bootstrap Secret before applying the VM manifest:

```bash
HASHED_PASS=$(openssl passwd -6 '<password>')

kubectl -n <tenant-namespace> create secret generic <vm-name>-bootstrap-secret \
  --from-literal=user-passwd="${HASHED_PASS}" \
  --dry-run=client -o yaml | kubectl apply -f -
```

> The bootstrap Secret is consumed by cloud-init at **first boot only**. Updating it
> after the VM exists has no effect. To apply a new password, delete and recreate the VM.

---

## Verifying the lifecycle

**Watch operator logs during VM provisioning:**

```bash
SVC_NS=$(kubectl get ns -o name | grep 'svc-vcf-salt-operator' | head -1 | cut -d/ -f2)
kubectl -n ${SVC_NS} logs deploy/controller-manager -f
```

Expected log progression for a preseeded VM, abridged:

```
Reconciling VirtualMachine                         name=<vm-name>  namespace=<tenant-namespace>  saltConfig=salt-config
Preseeded Salt key                                 name=<vm-name>  minionID=<tenant-namespace>.<vm-name>  jid=<jid>
Waiting for VM to be running with an IP            name=<vm-name>  phase=Running  powerState=PoweredOn  primaryIP=""
Cleared the private key from the bootstrap Secret  name=<vm-name>  minionID=<tenant-namespace>.<vm-name>  trigger=the guest signal
Dispatching test.ping                              name=<vm-name>  minionID=<tenant-namespace>.<vm-name>
test.ping succeeded                                name=<vm-name>  minionID=<tenant-namespace>.<vm-name>
Dispatching saltutil.refresh_pillar                name=<vm-name>  minionID=<tenant-namespace>.<vm-name>
refresh_pillar succeeded                           name=<vm-name>  minionID=<tenant-namespace>.<vm-name>
Dispatching state.highstate                        name=<vm-name>  minionID=<tenant-namespace>.<vm-name>
Highstate dispatched                               name=<vm-name>  minionID=<tenant-namespace>.<vm-name>  jid=<jid>
Highstate not yet complete                         name=<vm-name>  jid=<jid>
Highstate succeeded                                name=<vm-name>  minionID=<tenant-namespace>.<vm-name>  jid=<jid>
```

A VM accepted by discovery logs `Matched pending Salt key` and `Waiting for minion to connect after
key acceptance` instead of the preseed and key clear lines.

**Check the Salt record after completion:**

```bash
kubectl -n <tenant-namespace> get saltminion <vm-name> -o jsonpath='{.status}' | jq .
```

Expected on success:

```json
{
  "health":      "Healthy: highstate succeeded",
  "keyStatus":   "Accepted",
  "minionID":    "<tenant-namespace>.<vm-name>",
  "matchMethod": "name",
  "saltStatus":  "Ready",
  "ready":       true,
  "highstate":   {"status": "Success", "time": "2025-06-01T10:00:00Z", "failedCount": 0}
}
```

Expected on highstate failure (example):

```json
{
  "health":     "Degraded: highstate failed: pkg_|-install_agent_|-my-agent_|-installed,file_|-config_write_|-/etc/app/config.conf_|-managed",
  "saltStatus": "Failed/Highstate",
  "ready":      false,
  "highstate":  {
    "status":       "Failed",
    "failedCount":  2,
    "failedStates": "pkg_|-install_agent_|-my-agent_|-installed,file_|-config_write_|-/etc/app/config.conf_|-managed"
  }
}
```

The failed state IDs identify exactly which states in the Salt tree need attention.
The full job output (including any error messages) is available in the RaaS UI or via
`salt-run jobs.lookup_jid <jid>` on the Salt master.

**Trigger a Day-2 role change:**

```bash
kubectl annotate vm <vm-name> -n <tenant-namespace> \
  salt.vcf.io/roles='web_server,monitoring_agent,database_client' --overwrite
```

The operator detects the intent-hash change on the next reconcile and re-runs
`refresh_pillar → highstate`. The log will show:

```
Reconvergence triggered, running refresh_pillar + highstate   minionID=<tenant-namespace>.<vm-name>
Day-2 highstate dispatched                                    minionID=<tenant-namespace>.<vm-name>  jid=<jid>
```

**Retry a VM stuck in a `Failed/<step>` state:**

```bash
kubectl annotate vm <vm-name> -n <tenant-namespace> \
  salt.vcf.io/retry-request="$(date +%s)" --overwrite
```

**Retry every failed VM in a namespace at once:**

```bash
kubectl patch saltkeyconfig default -n <tenant-namespace> --type=merge \
  -p '{"spec":{"retryToken":"'"$(date +%s)"'"}}'
```

Either trigger resets the affected VM to the start of the bootstrap chain. The log
will show:

```
Reconvergence triggered from a terminal state, resetting the Salt chain   minionID=<tenant-namespace>.<vm-name>  from=Failed/Highstate
```

---

## Scheduled enforcement

The bootstrap chain and Day-2 detection are both event-driven: a VM converges when it is
created and whenever its intent changes. Nothing re-checks it in between, so
configuration changed in-guest after the last highstate stays changed until something
else happens to trigger a run.

`SaltKeyConfig.spec.enforcementInterval` closes that window. Set it to a duration
(for example `"24h"`) and a VM whose `SaltMinion` shows `saltStatus: Ready` and whose last highstate
completed longer ago than that interval re-runs `refresh_pillar -> highstate`,
re-asserting the configuration Git describes. It is unset by default, so enforcement
stays purely event-driven until you opt in.

The schedule is derived per VM rather than shared. Each VM's interval is measured from
its own `status.highstate.time`, so VMs that bootstrapped at different moments come
due at different moments and the load spreads itself across the estate without batching
or rate limiting. VMs onboarded together in one batch would otherwise stay in lockstep,
so a jitter of up to a tenth of the interval is added, derived from the VM's UID and
therefore stable across reconciles and operator restarts rather than drifting on each
evaluation.

Enforcement applies only to VMs whose `saltStatus` is `Ready`. A VM in a terminal
`Failed/<step>` state is never picked up by the interval, which preserves the rule that
a broken VM stays visibly broken until something explicitly retries it rather than
looping against a failure nobody has looked at.

A malformed duration is rejected by the CRD at admission, so a typo is a failed apply
rather than enforcement that silently never runs.

---

## Scavenger CronJob

The operator uses a Kubernetes finalizer to delete Salt keys when VMs are removed. While
the operator is not running, a deleted VM waits in `Terminating` until it returns. When
someone removes the finalizer by hand meanwhile, as to release such a VM, its key remains
in RaaS as an orphan.

The **Scavenger CronJob** runs nightly inside the operator namespace and reconciles
this: it lists all accepted keys in RaaS and checks whether any VM in any Supervisor
namespace still has a `SaltMinion` with that `status.minionID`.

The Scavenger runs in report-only mode by default (`--dry-run=true`): a key with no
correlated VM is logged at error level but never deleted. This also covers a VM whose
CR was recreated after its key was already accepted, which has no `SaltMinion` with that
minion ID yet but is still live. Surfacing it rather than
deleting it avoids acting on that false positive. Pass `--dry-run=false` to the
CronJob's container args to enable deletion once the report has been reviewed.

Minions with no VirtualMachine by design, such as the Salt master's own minion, are
reported too, and would be deleted with `--dry-run=false`. List them in the install value
`scavenger.excludeMinions` as comma-separated glob patterns, and the Scavenger never
reports or deletes them.

Deleting a key runs the wheel command `key.delete`, so `--dry-run=false` needs a role with
`cmd-wheel-run`, such as the broader role in [A least-privilege RaaS account](#a-least-privilege-raas-account).
With an account that holds only `job-run`, RaaS refuses the first delete. The Scavenger then logs
once that deleting needs `cmd-wheel-run`, reports the remaining stale keys without trying to delete
them, and ends the summary line with `deletePermissionDenied=true`.

A run fails when RaaS refuses its login or a namespace's `SaltMinion` records cannot be listed.
The Scavenger skips that RaaS endpoint, still handles the others, and exits 1, so the Job ends
`Failed` and an alert on failed Jobs catches a wrong or expired RaaS password. The Job tries once
more and keeps the pods of both tries, so their logs show the cause.

The Scavenger is included in the Supervisor Service bundle and needs no other
configuration.

---

## Audit trail

The operator's actions leave a trail in four places, listed here with what VCF Automation keeps of
a change to the operator's configuration. With the default settings only the RaaS job history
keeps a trail beyond an hour:

| Where | What it holds | Kept by default |
|---|---|---|
| Events on each VM | Every key job and Salt command the operator sent, with its RaaS job ID | One hour, the Kubernetes API server's `--event-ttl` default |
| The `SaltMinion` record | The current key and Salt state | The current state only, not its history |
| RaaS job history | Each job, its account, target and returns | Without limit, unless `keep_history` in `/etc/raas/raas` sets one |
| RaaS audit log | Each login and API call with account, time, result and arguments | Not recorded: `audit: enabled: false` |
| VCF Automation Events | For a change of the VCF Service's values, only that the account got a token, not the change or its result | Not a record of the change |

To make the operator's actions traceable, send the trail to a store the people who run the
operator and RaaS cannot change, and keep it as long as the organisation's policy asks, for
example 12 months with 3 months at hand under PCI DSS 4.0 10.5.1:

- **Events.** Run an event exporter in the cluster that watches Events and writes them to the
  organisation's log platform, such as Fluent Bit's `kubernetes_events` input. Keep at least the
  Events of the VMs in enrolled namespaces whose reason starts with `Salt`. Export the logs of the
  `controller-manager` and Scavenger containers the same way. Not tested on a Supervisor yet.
- **RaaS audit log.** Turn it on in `/etc/raas/raas` and restart the `raas` service:

  ```yaml
  audit:
    enabled: true
    auth: true
    valid_logins: true
    rpc: true
    system: true
    tasks: false
    rpc_max_payload: 100
  ```

  RaaS keeps the records in its database. Read them on a schedule with the API call
  `audit.get_audit`, which pages with `limit` and `page` and filters by `username`,
  `event_type`, `event_name` and `daterange`, and write them to the log platform. Filtering on the
  operator's RaaS account gives its calls. Proven on RaaS 8.18.4, where each record carried the
  account, start and end time, `failed`, and the call's arguments.
- **RaaS job history.** Export it the same way, or set `keep_history` no shorter than the retention
  the policy asks for, since RaaS deletes older jobs and returns when it is set.
- **Changes to the operator's configuration.** VCF Automation 9.1.1 records no event when a VCF
  Service's values change. For the account that sends the change, its Events show only
  `authorize`, `Access token created` and `session/logout`, the same for an accepted and a refused
  change, and nothing for a failed token request. Keep the pipeline's job log with the HTTP code of
  each call, see
  [From a pipeline, with the password from a vault](config/vcf-service/README.md#from-a-pipeline-with-the-password-from-a-vault),
  and on each Supervisor the creation time of the service's new config Secret in
  `vmware-system-supervisor-services`, which confirms when the change arrived.

The operator's Events name the RaaS job ID of each command, so a VM's Events lead to the job
and its audit record, and a RaaS job leads back to its VM by the minion ID in its target.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Manager exits at start with `Missing access`, the error names a verb and a resource | Its ClusterRole lacks `list` or `watch` on a resource it watches: VirtualMachines, SaltKeyConfigs, SaltMinions, and Namespaces with automatic enrolment on. Without `watch` its cache would fill once and never see a change | Restore the verb in the manager's ClusterRole. A check the API server cannot answer is logged and the manager starts anyway |
| Pod `exec format error` on Supervisor | Image built for `arm64` instead of `amd64` | Build on a native `linux/amd64` host; verify with `docker image inspect $IMG --format '{{.Architecture}}'` |
| `ImagePullBackOff: x509: certificate signed by unknown authority` | Supervisor container runtime does not trust the registry CA | vSphere Client → Supervisor Management → Supervisors → the Supervisor → Configure → Image Registry → Trusted CAs → upload the registry CA PEM |
| `ImagePullBackOff: unauthorized` | `imagePullSecret.dockerconfigjson` missing or expired | Regenerate `cat ~/.docker/config.json \| base64 -w0` and reinstall the Service with the fresh value via vSphere Client → Edit values |
| `ytt: control characters are not allowed` on `._001-namespace.yaml` | macOS `tar` embedded AppleDouble sidecars | Re-package with `COPYFILE_DISABLE=1` and `--exclude='._*'` (see air-gap step 1) |
| `kbld: MANIFEST_UNKNOWN` during `supervisor-bundle` | Operator image not in registry | Complete `docker push` before running `make supervisor-bundle` |
| Minion appears as reverse-DNS name instead of VM name | `salt-minion` started before `/etc/salt/minion_id` was written | Pre-seed `minion_id` and add the pre-install purge `runcmd` shown in the VM manifest above |
| Minion registered under wrong ID despite correct `minion_id` file | VM image had `salt-minion` pre-installed with leftover `/etc/salt/pki` | The `runcmd` purge block in the discovery VM manifest handles this, do not omit it |
| `saltStatus: Failed/Ping` immediately after acceptance | Minion not yet reconnected after key acceptance | The 30s grace period handles this. If it still fails, check that the VM can reach the Salt master on port 4505/4506 |
| `SaltKeyConfig` stays `Ready=False` | RaaS unreachable or credentials wrong | Check `skipTLSVerify` for self-signed certs; verify credentials with `kubectl logs` on the operator pod |
| Operator log `x509: certificate signed by unknown authority` on RaaS calls | The RaaS certificate comes from a CA the operator does not trust | Set `raas.connection.caBundle` to the PEM of that CA, or key `caBundle` in a tenant credentials Secret |
| Operator log `x509: certificate is valid for ..., not ...` | The RaaS URL names a host the certificate does not | Use a RaaS URL with a host name from the certificate |
| `SaltKeyConfig` `Ready=False`, reason `ConnectionMismatch` | It names a RaaS URL or master other than the default, or asks to skip TLS verification the default does not allow | Remove `raasURL`, `masterID` and `skipTLSVerify`, or make them match the default |
| `SaltKeyConfig` `Ready=False`, reason `SecretNotFound` | Its credentials Secret does not exist, or on the default connection the install values set no `raas.connection`, so `raas-connection` is missing from the operator's namespace | Create the Secret, or set `raas.connection` in the install values. The config is checked again every 30 seconds |
| `SaltKeyConfig` `Ready=False`, reason `CredentialFileMissing` or `CredentialFileInvalid` | With `raas.credentialProvider` set, the vault agent has not written the RaaS credential yet, or wrote something other than JSON with `username` and `password`. Missing for a few seconds after the pod starts is normal | Read the agent's log, `kubectl logs deploy/controller-manager -c vault-agent` or `-c cyberark-secrets-provider-for-k8s`, for its login or permission error. The config is checked again every 30 seconds |
| `SaltKeyConfig` `Ready=False`, reason `InvalidSelector` | `spec.vmSelector` is not a valid label selector | Fix the selector |
| `SaltKeyConfig` `Ready=False`, reason `MasterPublicKeyMissing` | It uses `keyAcceptance: preseed` and its RaaS connection has no `masterPublicKey` | Set `raas.connection.masterPublicKey`, `raasMasterPublicKey` in the VCF Service form, or key `masterPublicKey` in a tenant credentials Secret, to the PEM `raas-setup -master-id` prints. The config is checked again every 30 seconds |
| Preseed VM ends `keyStatus: Failed` with event `SaltGuestProbeMissing`, no key was generated | The VM has no `spec.readinessProbe.guestInfo` entry with key `salt-key-written` | Add the probe and the `vmtoolsd` `runcmd` line shown in Preseeded keys. The operator goes on once the VM changes |
| Event `SaltMasterSilent` on a VM | `test.ping` or `refresh_pillar` failed and the Salt master's presence record in RaaS did not change for a minute or more | The master is down or cut off from RaaS. Fix the master, then retry the VM with `salt.vcf.io/retry-request` |
| `raas-setup` reports `schedule "<name>" (<uuid>) runs the operator's job` | Someone scheduled an operator job, most likely with the operator's password, since the operator never does | Remove the schedule under Schedules in RaaS, rotate the password, and review the audit log for who saved it |
| `raas-setup` reports `runner vcf_keys.preaccept: NOT LOADED` | The master has not synced `_runners/vcf_keys.py` | Deliver it through the Ops repository or `raas-setup -upload-runner`, then on the master `salt-run fileserver.clear_file_list_cache` and `salt-run saltutil.sync_runners`, and give `extmods` to the master's user if it is not root |
| Preseeded VM ends `Failed/Ping`, `SaltKeyPreseeded` was raised | The key runner refused the key, or the master never trusted it | Open the RaaS job named in `SaltKeyPreseeded`. `a different key is accepted for this id` means an old key for that name is still accepted: delete it on the master and recreate the VM |
| Preseeded VM ends `keyStatus: Failed` with event `SaltKeyConflict`, no key was generated | RaaS showed an accepted key for the VM's minion ID for 2 minutes before the operator sent one, usually from an earlier VM of that name whose key was not deleted | If a live host uses that minion ID, rename the VM. Otherwise check on the master that the key is stale, `salt-key -f <minion ID>`, and delete it with `salt-key -d <minion ID>`. Within a minute the operator raises `SaltKeyConflictResolved` and preseeds the VM, no recreate needed |
| Preseeded VM ends `Failed/Ping` although RaaS shows the ping succeeded | The operator's account cannot see the new minion, since RaaS has not added it to the account's target group | On a Salt 3008 master update the RaaS master plugin to 8.18.3.8 or later, see Prerequisites. Saving the target group again in RaaS adds the minion at once |
| VM ends `Failed/IntentUnverifiable`, event `SaltIntentUnverifiable` | The master checks the intent hash but has no hash of its own for the VM, or another version | Make the master's pillar publish the hash, or set the connection's `intentHash: off`, then set `salt.vcf.io/retry-request` |
| VM ends `Failed/IntentSkewPersisted`, event `SaltIntentSkewPersisted` | The pillar still differs from the VM's annotations 10 minutes after the first refusal | Compare the VM's `salt.vcf.io/` annotations with its manifest in Git, the two hashes are in the failed state's name. Fix the difference, then set `salt.vcf.io/retry-request` |
| VM ends `Failed/HighstateDispatch`, the event says the job `does not take exactly the pillar input operator_intent_hash` | The saved highstate job lacks the intent hash input or takes other inputs | Run `raas-setup` again |
| Operator upgrade has no effect despite new image push | Same-tag push without bundle rebuild, so the Supervisor pulls the old digest | Run the full build → bundle → service-yaml cycle and use **Upgrade** (not re-install) in vSphere Client |

---

## Development checks

`make render-check` renders the operator offline with ytt for each install mode: Supervisor
Service with and without the tenant Secret read, with preseed, and the VCF Service with and
without preseed enrolment. It asserts each mode's Secret permissions and that the VCF Service
install form offers every schema field and keeps the values a provider entered.

`make local-e2e` installs a lab build through kapp-controller, the installer a Supervisor
uses, into a kind cluster on podman, in both install modes. It runs VMs through discovery,
preseed and the guest signal against a real RaaS, with a Salt minion container standing in
for the guest. VM Operator, the Supervisor's service namespace, its signing rules and the
install screens are not covered.

```bash
make local-e2e-up
make lab-build VERSION=<version> LAB_REGISTRY=<registry>/<project>
make local-e2e VERSION=<version> RAAS_URL=https://<raas-host> RAAS_MASTER_ID=<salt-master-id> \
  RAAS_USERNAME=<user> RAAS_PASSWORD=<password> RAAS_MASTER_PUBKEY=<file with master.pub>
make local-e2e-down
```

| Variable | Meaning |
|---|---|
| `RAAS_INSECURE` | skip TLS verification of RaaS, default `true` |
| `RAAS_CA_BUNDLE` | PEM file of the CA that signed the RaaS certificate. Set, every install mode trusts it and verifies TLS, with `RAAS_INSECURE` false |
| `SALT_MASTER` | address the minion connects to, default the host of `RAAS_URL` |
| `VM_NAME` | VM name, default `e2e-vm-01`. The minion ID is `<namespace>.<VM_NAME>` |
| `SCAVENGER_EXCLUDE` | scavenger exclude globs, such as the master's own minion ID |

`make local-e2e-restricted` runs a preseed VM through real RaaS with `RAAS_USERNAME` an account
whose role holds only `job-run`, set up as in [A least-privilege RaaS account](#a-least-privilege-raas-account).
It checks that the saved key runner jobs still run for that account and that RaaS still drops an
argument a caller adds to the highstate job. The [security model](SECURITY-MODEL.md) rests on both
RaaS behaviours, so run it against every new RaaS, master plugin or Salt version before upgrading
production.

---

## License

Licensed under the [MIT No Attribution License (MIT-0)](LICENSE).
No attribution is required: use, modify, redistribute or rebrand this code freely, with no
obligation to the author and no warranty from the author.

## Disclaimer

This operator interfaces with VMware Salt through its RaaS REST API. VMware Salt and
its API are governed by VMware/Broadcom's licensing terms, not by this MIT-0 licensed
code. This project is not affiliated with or endorsed by VMware or Broadcom.
