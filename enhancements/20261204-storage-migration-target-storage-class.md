# Storage Migration: Create the Target Volume From a Storage Class

## Summary

Online storage migration (HEP [20260224-storage-migration](./20260224-storage-migration.md), v1.8.0) requires the user to create an empty target volume before starting a migration, with a size they have to guess. This proposal lets the user pick only a target **storage class** for each volume of a VM. Harvester then creates the target volume with the right volume mode, access modes, and a safe size, migrates the volumes one at a time, optionally deletes the source volumes, and reports failures on the VM instead of retrying silently forever.

A front-end-only version already exists (harvester/harvester-ui-extension#1284). It creates the PVC in the browser and calls the existing action. Building it showed which parts belong on the server; those lessons drive this design (see [Lessons From the UI-Only Version](#lessons-from-the-ui-only-version)).

### Related Issues

- https://github.com/harvester/harvester/issues/10387 (this enhancement)
- https://github.com/harvester/harvester/issues/10361 (create the volume automatically)
- https://github.com/harvester/harvester/issues/12538 (same-size Filesystem target retries forever; webhook fix https://github.com/harvester/harvester/pull/12539)
- https://github.com/harvester/harvester/issues/12542 (Epic: storage migration hardening)
- https://github.com/harvester/harvester-ui-extension/pull/1284 (UI-only version)

## Motivation

- **The target size is easy to get wrong.** KubeVirt stores a Filesystem volume as a `disk.img` file sized to the free space left after the filesystem metadata and its `MinimumReservePVCBytes` reserve. A Filesystem target of the same size as a Block source is therefore always too small, and the migration fails and retries forever (#12538). The minimum depends on the target's filesystem overhead, which users cannot be expected to know.
- **Two manual steps in two places.** Users create the volume on the Volumes page, then start the migration from the VM page. On the Volumes page, the volume mode for non-Longhorn classes defaults to Block (even for NFS), so the target can stay Pending.
- **One volume at a time, by hand.** Moving a VM with several volumes to a new array means repeating the flow per volume and waiting for each one.
- **Failures are easy to miss.** The reason appears only as one `Migrated` event among many `MigrationBackoff` rows. The original HEP planned to surface the failure reason in the VM status; that is not implemented yet.

### Lessons From the UI-Only Version

Building and testing harvester/harvester-ui-extension#1284 on a v1.10.0-rc4 cluster (Longhorn, NetApp ONTAP NFS, and Ceph RBD) showed:

1. **The volume mode and access modes come from CDI's `StorageProfile`.** The first `claimPropertySets` entry is CDI's preference (for example, `Filesystem` + `ReadWriteMany` for `ontap-nas`, `Block` + `ReadWriteMany` for Longhorn). This works well, but StorageProfiles and `CDIConfig` are cluster-scoped, so namespace-scoped users may not be able to read them. The UI has to fall back to guesses; the server does not.
2. **Size rule:** `source × (1 + CDI filesystem overhead) + 64 MiB` for Filesystem targets, and the source size for Block targets. `source × (1 + overhead)` is CDI's own sizing. The 64 MiB margin is needed because ext4 has a fixed cost: on a 1Gi source, a Longhorn ext4 volume of `1Gi × 1.06` leaves 1,071,812,608 bytes free, which is too little. The webhook in #12539 enforces this rule.
3. **Blank DataVolume targets do not work.** A blank DataVolume (the `storage` API) gets the right mode and an enlarged PVC, but CDI pre-creates `disk.img` 1 MiB smaller than the request, and KubeVirt reuses that file as the migration target. The migration then fails the same way as #12538. **The target must be a plain PVC** (or a DataVolume that does not pre-create an image).
4. **A larger target grows the guest disk.** KubeVirt sizes `disk.img` to the whole Filesystem volume, so after the next restart the guest sees the larger size. That is useful when moving to a bigger array, but it must be visible to the user.
5. **Create-then-migrate in the browser is not atomic.** If the action fails after the PVC was created, the browser must delete it again, and a closed tab leaves an orphan. Chained migrations also grow names (`vm-disk-0-netapp-nfs-harvester-longhorn-…`).
6. **The existing `volumeClaimTemplates` bookkeeping works.** After each migration, the VM annotation points at the new PVC with its new size and storage class, so backups and later edits see the right volume.

### Goals

- The user selects a target storage class (and optionally a size) per volume; Harvester creates the target PVC.
- Volume mode and access modes follow the storage class's StorageProfile, with a per-volume override.
- The default and minimum sizes follow the rule above; larger sizes are allowed and shown as a guest disk expansion.
- Several volumes of one VM can be queued in one request and migrate one after another.
- Optionally delete each source volume after its migration succeeds.
- Show the failure reason on the VM, and stop retrying after repeated identical failures.
- Keep the current API (`sourceVolume` + `targetVolume`) working unchanged.

### Non-goals

- Cross-cluster storage migration.
- Shrinking volumes.
- Offline (VM powered-off) migration changes.
- Changing KubeVirt's volume migration behavior. Upstream improvements, such as failing fast instead of tolerating a smaller target (`ToleratedSmallPV`), are tracked separately.

## Proposal

### User Stories

#### Story 1: Move a VM to NFS storage

Before: the user creates a 96Gi volume on the NFS storage class, starts Storage Migration, and the migration never completes because the Filesystem target is smaller than the 96Gi Block source (#12538).

After: the user selects **Storage Migration**, picks the NFS storage class for `disk-0`, and keeps the prefilled 102Gi. Harvester creates a Filesystem/RWX volume of that size and migrates it.

#### Story 2: Move all volumes of a VM to a new array

Before: three volumes, three manual volume creations, three migrations started one by one, then three source volumes deleted by hand.

After: the user selects the new storage class for all three volumes, ticks **Delete the source volumes after migration**, and applies once. Harvester migrates the volumes in order and deletes each source after its migration succeeds.

#### Story 3: Namespace-scoped user

Before (UI-only version): a project member cannot read StorageProfiles or CDIConfig, so the UI falls back to guessing the volume mode and overhead.

After: the server resolves the volume mode, access modes, and size, both for the preview before Apply and for the created volume, so the result does not depend on the user's read access to cluster-scoped CDI objects.

### User Experience In Detail

**VM actions > Storage Migration** opens a dialog with one row per PVC volume of the VM:

| Volume | Current (class / mode / size) | Target |
|---|---|---|
| disk-0 | longhorn / Block / 96Gi | New volume in `[netapp-nfs ▼]`, size `[102Gi]` |
| disk-1 | longhorn / Block / 10Gi | Keep (no migration) |
| data | ceph-rbd / Block / 50Gi | Existing volume `[pick an unattached PVC ▼]` |

- **New volume** (default): the dialog shows the volume mode and access modes the storage class will use, and the minimum size. It gets them from the `storageMigrationTargetPreview` action (see [API changes](#api-changes)), so they are correct even for users who cannot read StorageProfiles or `CDIConfig`. On clusters without that action, the dialog falls back to reading the objects directly, as harvester-ui-extension#1284 does. A size above the minimum shows "The guest sees the larger disk after its next restart."
- **Existing volume**: today's behavior, with the webhook's minimum-size check (#12539).
- Checkbox: **Delete the source volumes after a successful migration** (off by default). It is shown only when the user may delete volumes in the namespace.
- Apply queues all selected rows. The VM page shows per-volume progress (Pending, Migrating, Done, Failed) while the queue runs.
- A **Migrate to Storage Class** action on the Volumes page opens the same dialog with only that volume selected.
- While a migration is failing, the VM page shows a banner with the failure reason (from the latest `VirtualMachineInstanceMigration`) and a **Cancel Storage Migration** button.

### API changes

#### `storageMigration` action input

The current input stays valid:

```json
{"sourceVolume": "disk-0", "targetVolume": "existing-pvc"}
```

New optional fields, single volume:

```json
{"sourceVolume": "disk-0", "targetStorageClass": "netapp-nfs", "targetSize": "102Gi"}
```

Several volumes:

```json
{
  "volumes": [
    {"sourceVolume": "disk-0", "targetStorageClass": "netapp-nfs"},
    {"sourceVolume": "data", "targetVolume": "existing-pvc"}
  ],
  "deleteSourceAfterMigration": true
}
```

- Exactly one of `targetVolume` or `targetStorageClass` per volume.
- `targetSize` (optional): defaults to the minimum size; smaller values are rejected.
- `targetVolumeMode` and `targetAccessModes` (optional): override the StorageProfile preference.
- Submitting a request for a volume whose request is `Stopped` replaces it, which is how the user retries.

**Authorization.** The action already requires permission to update the VM. Because the controller later creates and deletes PVCs with its own service account, the handler also checks the requesting user with `SubjectAccessReview`s when the action is submitted, like the existing validators do:

- `create persistentvolumeclaims` in the VM namespace for each `targetStorageClass` entry;
- `delete persistentvolumeclaims` in the VM namespace, for each source volume, when `deleteSourceAfterMigration` is set.

If a check fails, the whole request is rejected with `403 Forbidden` and nothing is queued. The handler does not silently drop the deletion, so a request never does less than the user asked for without telling them. The requesting user is recorded in the request for auditing.

#### `storageMigrationTargetPreview` action

A read-only action on the VM, with the same permission as `storageMigration`, that the dialog calls before Apply:

Input:

```json
{"sourceVolume": "disk-0", "targetStorageClass": "netapp-nfs"}
```

The input also accepts the optional `targetVolumeMode`, `targetAccessModes`, and `targetSize` of the `storageMigration` input, and applies them with the same rules as the resolver. For example, a `targetVolumeMode: Block` override returns `Block` and the source size as the minimum.

Output:

```json
{"volumeMode": "Filesystem", "accessModes": ["ReadWriteMany"], "filesystemOverhead": "0.06", "minimumSize": "104267Mi"}
```

The server reads the StorageProfile and `CDIConfig` with its own credentials and returns only the derived values, so namespace-scoped users get the same preview as administrators without being granted read access to cluster-scoped CDI objects. It uses the same code as the target resolver, so the preview and the created volume always agree.

#### `harvesterhci.io/volumeClaimTemplates` annotation

`VolumeClaimTemplateEntry` keeps `targetVolume` with its current meaning, the target of the migration that is **active** now, so the existing `SetTargetVolumeStrategy` and `CleanupTargetVolumeAnnotation` logic stays unchanged. Queued and stopped requests live in a new `migrationRequest` field, so every request, including several existing target PVCs, survives controller restarts:

```go
type VolumeClaimTemplateEntry struct {
	corev1.PersistentVolumeClaim `json:",inline"`
	// Target of the active migration (unchanged)
	TargetVolume string `json:"targetVolume,omitempty"`
	// New: queued, creating, active, or stopped request for this volume
	MigrationRequest *StorageMigrationRequest `json:"migrationRequest,omitempty"`
}

type StorageMigrationRequestState string

const (
	RequestQueued   StorageMigrationRequestState = "Queued"   // waiting for its turn
	RequestCreating StorageMigrationRequestState = "Creating" // target PVC name recorded, PVC being created
	RequestActive   StorageMigrationRequestState = "Active"   // TargetVolume set, migration running
	RequestStopped  StorageMigrationRequestState = "Stopped"  // stopped after repeated failures
	RequestDeletingSource StorageMigrationRequestState = "DeletingSource" // migrated; source PVC waiting to be deleted
	RequestCancelling     StorageMigrationRequestState = "Cancelling"     // cancelled while Creating; target PVC waiting to be deleted
)

type StorageMigrationRequest struct {
	State StorageMigrationRequestState `json:"state"`
	// PVC the migration started from; needed after the entry is renamed to the target
	SourceVolume string `json:"sourceVolume,omitempty"`
	// UID of that PVC, so that only the original PVC is deleted, never a new PVC with the same name
	SourceVolumeUID types.UID `json:"sourceVolumeUID,omitempty"`
	// Existing PVC chosen by the user, or the name reserved for a PVC Harvester creates
	TargetVolume       string                              `json:"targetVolume,omitempty"`
	TargetStorageClass string                              `json:"targetStorageClass,omitempty"`
	TargetSize         *resource.Quantity                  `json:"targetSize,omitempty"`
	TargetVolumeMode   *corev1.PersistentVolumeMode        `json:"targetVolumeMode,omitempty"`
	TargetAccessModes  []corev1.PersistentVolumeAccessMode `json:"targetAccessModes,omitempty"`
	DeleteSource       bool                                `json:"deleteSource,omitempty"`
	RequestedBy        string                              `json:"requestedBy,omitempty"`
	Failures           int                                 `json:"failures,omitempty"`
	LastFailureReason  string                              `json:"lastFailureReason,omitempty"`
}
```

Rules:

- Requests are processed in annotation order. At most one entry is `Creating` or `Active` at a time, which preserves today's "one migration at a time" rule.
- Only `Queued` requests are picked up. `Stopped` requests stay in the annotation, visible to the user, until they are retried (a new `storageMigration` request for that volume sets them back to `Queued`) or cancelled.
- `DeletingSource` and `Cancelling` do not block the queue: the next request can start while a source PVC waits for its old launcher pod to go away, or while a cancelled target PVC is deleted.
- **Only Harvester writes `migrationRequest`.** The VM validating webhook rejects any create or update that adds, changes, or removes a `migrationRequest` unless the request comes from the Harvester service account, which the action handler and the controller use. A user who can update the VM therefore cannot queue a request, skip the authorization checks above, or change a request's state by editing the annotation. Requests are created through `storageMigration` and removed through `cancelStorageMigration`.

**Cancellation.** `cancelStorageMigration` removes the requests of the VM in every state except `DeletingSource` (the migration already succeeded, and the source deletion was authorized) and `Cancelling` (already being cancelled):

- `Queued` and `Stopped`: removed.
- `Active`: the existing cancel logic runs (VM spec back to the source, `targetVolume` cleared), then the request is removed.
- `Creating`: the request is not removed right away. Its state changes to `Cancelling`, and the reserved name stays in `migrationRequest.targetVolume`. A handler then deletes the PVC with that name if it exists and carries this VM's `storageMigrationSource` label, and removes the request only after the PVC is gone (deleted, or never created). A controller restart at any point therefore finds the `Cancelling` request and resumes the cleanup, so the target is never orphaned. The resolver re-reads the VM after creating the PVC and only moves to `Active` if the request is still `Creating`; if it is `Cancelling` or gone, it leaves the PVC to the cleanup handler. Both steps use the VM's `resourceVersion`, so a cancellation that races with creation always ends with no request and no labelled PVC.
- Targets that Harvester created are deleted on cancellation; existing PVCs chosen by the user are kept, as today.

#### VM conditions

- `StorageMigrationFailing`: `True` while the latest volume migration attempt failed; `message` holds the `VirtualMachineInstanceMigration` failure reason and `reason` a short code (for example, `DestinationTooSmall`).
- `StorageMigrationStopped`: set when Harvester stops retrying (see below).

## Design

### Implementation Overview

1. **Action handler** (`pkg/api/vm`): validates the input, runs the authorization checks above, and writes the requests into the annotation with state `Queued`. It does not create PVCs, so the request is a single VM update and cannot leave orphans.
2. **Target resolver** (new VM controller handler): when no entry is `Creating` or `Active`, it takes the first `Queued` request.
   - For an existing target, it sets the entry's `targetVolume` and the state `Active`.
   - For a `targetStorageClass` request, it first reserves the name. In one VM update, it writes a generated name `<vm>-<volume>-<random>` (like other VM volumes) into `migrationRequest.targetVolume` and sets the state `Creating`. Only then does it create the PVC with that exact name. A controller restart between the two steps therefore finds the name in the annotation and retries the creation; `AlreadyExists` is accepted when the existing PVC carries the labels `harvesterhci.io/vmName=<vm>` and `harvesterhci.io/storageMigrationSource=<source>`, and is reported as a failure otherwise. No second PVC is created.
   - The PVC is a **plain PVC** (never a blank DataVolume, see lesson 3). Volume mode and access modes come from the StorageProfile of `targetStorageClass` (first `claimPropertySets` entry, unless overridden). The size is the source size for Block, `source × (1 + overhead) + 64 MiB` for Filesystem (overhead from `CDIConfig`), or `targetSize` if it is larger. The source size is the larger of the source PVC's request and its bound capacity.
   - Once the PVC exists, it sets the entry's `targetVolume` and the state `Active`. The existing `SetTargetVolumeStrategy` flow then starts the migration unchanged.
3. **Completion** (`CleanupTargetVolumeAnnotation`): after a successful migration, if `deleteSource` is not set, it clears the request. If `deleteSource` is set, it changes the request to `DeletingSource` with `sourceVolume` and `sourceVolumeUID` recorded, in the same VM update that renames the entry to the target. A handler then deletes that PVC once no launcher pod uses it (see #12132 and #12470), and clears the request only after the deletion succeeded, so a controller restart during the wait resumes the deletion. The deletion uses a UID precondition (`DeleteOptions.Preconditions.UID`), so a PVC created later with the same name is never deleted. If the PVC is absent, or a PVC with that name has a different UID, the original is already gone and the request is cleared as completed. The permission was checked when the request was submitted. The resolver moves to the next `Queued` request without waiting for the deletion.
4. **Failure tracking**: a handler on `VirtualMachineInstanceMigration` updates `StorageMigrationFailing` with the failure reason and counts consecutive identical failures in `migrationRequest.failures`. After `N` such failures (default 3, configurable through a setting), it runs the existing cancel logic (spec back to the source, `targetVolume` cleared), keeps the target PVC for inspection, sets the request state `Stopped`, and sets `StorageMigrationStopped`. Because the resolver only picks `Queued` requests, a stopped request is not resolved again and no new target is created; the queue continues with the next request. This also avoids the `ManualRecoveryRequired` state that a stop during the loop causes today.
5. **Webhook**: the size check from #12539 also applies to resolved targets, the handler validates that `targetStorageClass` exists and is not internal, and the VM validator rejects `migrationRequest` changes that do not come from the Harvester service account.
6. **UI**: the dialog from harvester-ui-extension#1284 gains multi-volume rows, uses `storageMigrationTargetPreview` for the preview, and sends `targetStorageClass` when the cluster supports it (new feature flag). On older clusters it keeps creating the PVC in the browser.

### Test plan

- Unit tests: input validation, authorization checks (missing `create` or `delete` permission rejects the request), preview output, size computation (Block, Filesystem, override, per-class overhead, bound capacity larger than the request), queue ordering with several existing targets, name reservation and adoption after a simulated restart between reservation and creation, failure counting, stopped requests not being resolved again, preview with overrides, the webhook rejecting user edits of `migrationRequest`, cancellation in every state (including a cancellation racing with PVC creation, and a restart between the `Cancelling` update and the PVC deletion), source deletion resuming after a restart, source deletion skipping a recreated PVC with the same name but a different UID, and the upgrade gate rejecting requests while old controller pods can run.
- Robot tests (harvester/tests):
  - Longhorn Block → NFS Filesystem via `targetStorageClass`: target is Filesystem/RWX with the minimum size, data intact.
  - Two volumes queued with `deleteSourceAfterMigration`: both migrate in order, and both sources are deleted.
  - Existing-volume request keeps working.
  - A target that keeps failing (for example, a same-size Filesystem target with the #12539 check disabled): the condition shows the reason, the migration stops after `N` attempts with the VM running on the source, the request is `Stopped`, and no second target is created. A new request for that volume retries it.
- Manual: a namespace-scoped user previews and creates a migration with `targetStorageClass`; the same user without `delete persistentvolumeclaims` gets `403` when ticking source deletion.

### Upgrade strategy

- The annotation change is additive (`migrationRequest` is a new optional field); existing entries keep working.
- Old controllers do not know `migrationRequest`. When an old controller rewrites the annotation (for example, in `CleanupTargetVolumeAnnotation`), it decodes the entries without that field and re-encodes them, so every request would be dropped silently. During a rolling update, old and new controller pods can run at the same time. Therefore the action handler and the VM webhook accept no new `migrationRequest` until no pre-upgrade controller can run: the `harvester` Deployment rollout must be complete (`observedGeneration` current, and `updatedReplicas`, `availableReplicas`, and `replicas` equal, with no pods of an older ReplicaSet left), and no Harvester `Upgrade` may be in progress. Until then, the action returns `409 Conflict` with a message asking the user to retry after the upgrade, and the UI keeps the existing-volume flow. Because no request exists before the gate opens, an old controller has nothing to drop.
- Clusters upgraded with a migration in progress continue with `targetVolume` as today.
- The UI uses the new fields only behind a feature flag for the new release; older clusters keep the UI-only flow.

## Note

Open questions for reviewers:

- Should the created target PVC get an owner reference to the VM, or only labels (current proposal, matching other VM volumes)?
- Default `N` for stopping retries, and whether to expose it as a setting.
- `WaitForFirstConsumer` storage classes: the PVC binds when the migration target pod starts; confirm KubeVirt handles this for volume migration on all supported CSI drivers.
- Source deletion when VM backups or snapshots still reference the source volume.
