# Install Fresh Clusters Without the Default Longhorn Data Disk

## Summary

Harvester currently creates a `HARV_LH_DEFAULT` partition on the installation disk, or formats a configured `DataDisk`, and registers it as Longhorn's default disk. This is unnecessary for users who provide storage through another CSI driver, but it consumes local-disk capacity even when that capacity will never be used for Longhorn volumes.

This HEP adds the fresh-install-only setting `install.skipLonghornDefaultDisk`. It is supported by the installer TUI, `harvester.install.config_url`, and kernel parameters. When selected, the installer does not create or mount `HARV_LH_DEFAULT`; the remaining installation-disk space is assigned to `COS_PERSISTENT`.

This is **not** a “Harvester without Longhorn” feature. Longhorn workloads and CRDs remain installed. The feature only skips Longhorn's automatically created default disk. It reduces default local-disk allocation, not Longhorn's pod, CPU, or memory footprint.

The default installation remains unchanged. Repartitioning an existing node, migrating existing Longhorn data, and disabling Longhorn are out of scope.

### Related issue

- <https://github.com/harvester/harvester/issues/9098>

## Motivation

On a 250 GiB single installation disk, the default layout assigns approximately 77 GiB to `HARV_LH_DEFAULT`. On larger disks, all capacity beyond the fixed system partitions is assigned to that partition. Users who provide storage through another CSI driver should be able to retain that capacity in `COS_PERSISTENT`.

Skipping the default disk does not mean that every external CSI driver can replace Longhorn features such as storage networks, share-manager-backed RWX, backup integration, snapshots, or guest-cluster CSI support.

## Goals

- Preserve current installation and Longhorn default-disk behavior unless the user explicitly opts out.
- Provide a fresh-install option that:
  - creates no `HARV_LH_DEFAULT` partition and does not use `DataDisk`;
  - leaves Longhorn workloads and CRDs installed;
  - lets system consumers use an administrator-provided StorageClass without Harvester manufacturing a class for an arbitrary CSI provisioner.
- Use the existing 180 GiB multiple-disk minimum when the default Longhorn disk is skipped, while retaining the 150 GiB `COS_PERSISTENT` floor. The default single-disk installation remains 250 GiB.
- Fail early with an actionable error when an operation requires storage that is not configured.

## Non-goals

- Installing, configuring, certifying, or health-checking a third-party CSI driver during installation.
- Creating a StorageClass from a CSI provisioner name or making an external class the Kubernetes default automatically.
- Converting an existing Longhorn-backed cluster, changing an existing node's partition layout, migrating PVs, or moving existing data to another CSI driver.
- Replacing Longhorn storage-network, RWX-network, backup/restore, snapshots, or guest-cluster CSI support with an external backend.
- Removing Longhorn workloads or changing Longhorn CRD ownership.
- Supporting Block-mode volumes for the upgrade repository in this release.

## Proposal

### User story

A user installs a new Harvester cluster on nodes without capacity to reserve for Longhorn. They select **Skip Longhorn default disk**. Harvester creates no `HARV_LH_DEFAULT` partition and Longhorn receives no automatically created disk. The user installs their CSI driver and configures the required StorageClass before enabling a storage-dependent feature.

Adding a Longhorn disk later makes capacity available to Longhorn, but does not change the installation profile or repartition a node. StorageClasses that are intentionally omitted by the selected profile must be restored through a documented, explicit administration workflow. Adding a disk must not be described as implicitly recreating StorageClasses unless an implemented reconciler owns and tests that action.

### User experience

```text
Longhorn default disk
  (*) Create Longhorn default disk (default)
  ( ) Skip Longhorn default disk

If you skip the Longhorn default disk, no HARV_LH_DEFAULT partition is created on this node.
Longhorn remains installed, but no Longhorn default disk is created.

Before enabling storage-dependent features, configure suitable storage:
  - Monitoring and K3K require a cluster default StorageClass.
  - CDI requires the configured scratch-space StorageClass.
  - Upgrade requires a selected or default StorageClass that supports RWO Filesystem volumes
    and remains available while nodes drain.
  - Persistent vTPM and EFI require vmstate-persistence.

Minimum root disk: 180 GiB when the Longhorn default disk is skipped (250 GiB for the default installation).
```

The installer does not ask for a CSI provisioner or StorageClass name. When `skipLonghornDefaultDisk` is selected:

- `DataDisk` is hidden in the TUI. Automated configuration that supplies `dataDisk` is rejected or cleared with a warning according to the installer API contract; it must never format that disk.
- The installer does not create or mount `HARV_LH_DEFAULT`.
- The node does not receive `node.longhorn.io/create-default-disk=true`.
- The confirmation page displays the resulting `skipLonghornDefaultDisk` value.

### Root-disk layout

```text
Default                                   Skip Longhorn default disk

sda  250G                                 sda  250G
├─sda1 vfat  COS_GRUB          64M        ├─sda1 vfat  COS_GRUB          64M
├─sda2 ext4  COS_OEM           50M        ├─sda2 ext4  COS_OEM           50M
├─sda3 ext4  COS_STATE         15G        ├─sda3 ext4  COS_STATE         15G
├─sda4 ext4  COS_RECOVERY       8G        ├─sda4 ext4  COS_RECOVERY       8G
├─sda5 ext4  COS_PERSISTENT   150G        └─sda5 ext4  COS_PERSISTENT  ~227G
└─sda6 ext4  HARV_LH_DEFAULT  ~77G
```

The layout is selected at installation time. Reclaiming `HARV_LH_DEFAULT` later is destructive. On the same 250 GiB installation disk, skip mode returns the approximately 77 GiB that would have been `HARV_LH_DEFAULT` to `COS_PERSISTENT`.

Skip mode also uses the existing 180 GiB multiple-disk minimum because no Longhorn default disk is created. At that minimum, `COS_PERSISTENT` receives approximately 157 GiB: its 150 GiB floor plus the remaining system-disk capacity. The default installation continues to require 250 GiB.

### StorageClass behavior

The profile must define exact ownership and lifecycle for every Harvester-managed StorageClass.

| StorageClass or consumer | Default-disk install | Skip-default-disk install | How it becomes usable |
|---|---|---|---|
| `harvester-longhorn` | Created as the Longhorn default StorageClass | Not created by the skip profile | Administrator configures Longhorn storage or an external default StorageClass; no implicit recreation promise |
| `vmstate-persistence` | Created for persistent VM state | Not created by the skip profile | Administrator provides it after configuring a suitable CSI backend, or configures Longhorn through the documented workflow |
| `longhorn-static` | Retained for compatibility | Retained for compatibility | It is not the upgrade repository's required class and does not substitute for a selected/default external class |
| Rancher Monitoring and K3K | Use the Kubernetes default StorageClass | Use the Kubernetes default StorageClass | Set a working default StorageClass before enabling the add-on |
| CDI scratch space | Uses the configured scratch-space StorageClass | Uses the configured scratch-space StorageClass | Configure the class before CDI image operations |
| Upgrade repository | Uses the selected class, falling back to the cluster default | Uses the selected class, falling back to the cluster default | Select or configure a compatible class before upgrade |

Any future change that makes a class appear after a disk is added must name the owning Helm release or controller, reconciliation trigger, permissions, and tests.

### Default-disk labeling

Longhorn default-disk creation is label based. The chart enables `createDefaultDiskLabeledNodes`, and the installer applies `node.longhorn.io/create-default-disk=true` only to eligible normal nodes that use the default-disk profile.

- Nodes using `skipLonghornDefaultDisk` do not receive the label.
- Witness nodes never receive the label.
- When an older cluster upgrades to the release that enables label-based default-disk creation, existing Longhorn disks remain unchanged. The upgrade must not label existing nodes in a way that creates an unexpected additional disk.

### Storage-dependent consumers

#### VM persistent state

Persistent vTPM and persistent EFI require `vmstate-persistence`. VM and VMI admission validates that the class exists before a new backend-state PVC is needed. Validation permits a restart that reuses an existing usable backend-state PVC.

The UI displays prerequisite guidance and disables persistent-state controls when `vmstate-persistence` is absent. The guidance links to supported storage requirements and explains that the class needs a CSI backend appropriate for the VM's access and live-migration requirements.

#### Add-ons

Rancher Monitoring and K3K use the cluster default StorageClass. The add-on validator rejects enabling either add-on when no default StorageClass exists. A non-empty `storageClassName` at an arbitrary location in `valuesContent` is not sufficient: it cannot prove that every PVC template resolves to an existing class.

If Harvester later supports documented per-add-on overrides, validation must resolve every enabled PVC's effective StorageClass and verify that each named class exists.

#### CDI

CDI image operations use the configured scratch-space StorageClass. The design must document the precedence between CDI configuration, VM image backend selection, and the default StorageClass. A missing or invalid effective class must fail the image operation with an actionable error rather than leaving a PVC pending.

### Upgrade repository

The upgrade repository uses one nginx Deployment replica with `Recreate` strategy and a `ReadWriteOnce`, **Filesystem** PVC. Block volume mode is explicitly unsupported: a raw block device cannot be mounted as the directory from which nginx serves the ISO.

The administrator may select a StorageClass for an Upgrade through `harvesterhci.io/upgrade-storage-class`. If the annotation is absent, the cluster default StorageClass is used. The upgrade UI presents this choice for online and air-gapped upgrades; an air-gapped ISO upload propagates the selected class as `targetStorageClassName` on the resulting `VirtualMachineImage`.

The upgrade validating webhook verifies that the effective class exists and meets the repository requirements before upgrade starts. It must provision an RWO Filesystem volume that can remain available during the drain sequence. Node-local or topology-constrained classes must be rejected unless the upgrade controller has an explicit, tested placement and drain-exclusion design.

#### Why RWO is safe

`checkEligibleToDrain` in `/home/po/suse/harvester/harvester/pkg/controller/master/upgrade/secret_controller.go` permits only one node to drain at a time, and `/home/po/suse/harvester/harvester/pkg/controller/master/upgrade/upgrade_controller.go` sets both control-plane and worker concurrency to one. Therefore, after a repository pod is evicted from the draining node, its PVC can detach and the replacement pod can attach before another node enters the drain phase.

This serialization does not make every RWO StorageClass suitable. The preflight above is required to ensure the replacement repository pod can actually schedule and attach on an eligible node.

## Delivery phases

### Phase 1 — Skip default Longhorn disk

All Phase 1 changes ship together:

1. Add `install.skipLonghornDefaultDisk` to the TUI, automated configuration, and kernel parameters. It is valid only for fresh installations.
2. Omit `HARV_LH_DEFAULT`, preserve unused capacity in `COS_PERSISTENT`, and apply the existing 180 GiB multiple-disk minimum to skip-default-disk installations.
3. Enable label-based Longhorn default-disk creation while preserving existing-node behavior on upgrade.
4. Implement the StorageClass contract in [StorageClass behavior](#storageclass-behavior), including explicit ownership and no unimplemented reconciliation promises.
5. Use the Kubernetes default StorageClass for Monitoring and K3K and validate it before the add-ons are enabled.
6. Validate persistent VM-state storage, provide UI guidance, and document CDI storage configuration.
7. Use the selected/default StorageClass for the upgrade repository, restricted to compatible RWO Filesystem volumes.
8. Update installer, external-storage, upgrade, troubleshooting, and dashboard documentation. Support bundles remain supported; the Health Dashboard should report missing required StorageClasses when it can detect them.

### Phase 2 — Remove Longhorn (future, not committed)

Disabling Longhorn (`longhorn.enabled: false`) and providing a day-2 Longhorn installation flow require separate design review. That design must address every Longhorn API consumer and CRD ownership before Longhorn can be disabled or later re-enabled safely.

## Test plan

### Installer and disk layout

- [ ] Default installation preserves the existing partition layout and default-disk behavior.
- [ ] `skipLonghornDefaultDisk: true` accepts an 180 GiB installation disk, does not create `HARV_LH_DEFAULT`, and assigns the remaining capacity to `COS_PERSISTENT`.
- [ ] TUI, `config_url`, and kernel parameters apply the flag consistently.
- [ ] `dataDisk` supplied with skip mode cannot format the supplied disk.
- [ ] Skipped nodes and witness nodes have no default-disk label; eligible normal default-profile nodes receive it.
- [ ] Upgrade from a prior release preserves existing Longhorn disks and does not create unexpected disks.

### Storage classes and consumers

- [ ] The StorageClass inventory for each installation profile exactly matches [StorageClass behavior](#storageclass-behavior).
- [ ] Adding a Longhorn disk follows the documented StorageClass lifecycle; no class is asserted to reappear without its owning reconciliation path.
- [ ] Persistent vTPM/EFI VM and VMI creation is rejected when a new backend-state PVC needs a missing `vmstate-persistence` class, accepted when the class exists, and accepted on reuse of an existing usable PVC.
- [ ] The UI exposes the VM-state prerequisite and disables unavailable controls.
- [ ] Monitoring and K3K are rejected without a default StorageClass and succeed with a working default StorageClass.
- [ ] CDI uses its configured effective scratch-space class and returns an actionable error for a missing or unusable class.

### Upgrade repository

- [ ] Upgrade succeeds through node drain with a selected external RWO **Filesystem** StorageClass that can attach on an eligible replacement node.
- [ ] Upgrade succeeds with the cluster default when no annotation is provided.
- [ ] The selected annotation and air-gapped `targetStorageClassName` are propagated to the image/PVC.
- [ ] A missing class, a non-Filesystem class, and a node-local/topology-constrained class without supported placement are rejected before upgrade starts with a recorded reason.
- [ ] Block-mode StorageClasses are rejected for the repository in this release.
- [ ] The serial-drain repository-rescheduling path is exercised on Longhorn and an external compatible CSI driver.

### Regression

- [ ] With the flag absent, existing install, VM image, add-on, and upgrade suites pass unchanged.
