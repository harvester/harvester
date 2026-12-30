package virtualmachinebackup

import (
	"fmt"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	cdicommon "kubevirt.io/containerized-data-importer/pkg/controller/common"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/backup/common"
	ctlcdiv1 "github.com/harvester/harvester/pkg/generated/controllers/cdi.kubevirt.io/v1beta1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	ctllonghornv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	restorecommon "github.com/harvester/harvester/pkg/restore/common"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	backuputil "github.com/harvester/harvester/pkg/util/backup"
	vmutil "github.com/harvester/harvester/pkg/util/virtualmachine"
	werror "github.com/harvester/harvester/pkg/webhook/error"
	"github.com/harvester/harvester/pkg/webhook/indexeres"
	"github.com/harvester/harvester/pkg/webhook/types"
	webhookutil "github.com/harvester/harvester/pkg/webhook/util"
)

const (
	fieldSourceName       = "spec.source.name"
	fieldTypeName         = "spec.type"
	fieldFsFreezeDeadline = "spec.fsFreezeDeadline"
)

func NewValidator(
	vms ctlkubevirtv1.VirtualMachineCache,
	setting ctlharvesterv1.SettingCache,
	vmrestores ctlharvesterv1.VirtualMachineRestoreCache,
	pvcCache ctlcorev1.PersistentVolumeClaimCache,
	engineCache ctllonghornv1.EngineCache,
	volumeCache ctllonghornv1.VolumeCache,
	scCache ctlstoragev1.StorageClassCache,
	resourceQuotaCache ctlharvesterv1.ResourceQuotaCache,
	vmimCache ctlkubevirtv1.VirtualMachineInstanceMigrationCache,
	dvCache ctlcdiv1.DataVolumeCache,
	targets backuputil.TargetClient,
) types.Validator {
	return &virtualMachineBackupValidator{
		vms:                vms,
		targets:            targets,
		setting:            setting,
		vmrestores:         vmrestores,
		pvcCache:           pvcCache,
		engineCache:        engineCache,
		volumeCache:        volumeCache,
		scCache:            scCache,
		resourceQuotaCache: resourceQuotaCache,
		vmimCache:          vmimCache,
		dvCache:            dvCache,
		vmbr:               common.NewVMBackupReader(),
		vmrr:               restorecommon.NewVMRestoreReader(),
	}
}

type virtualMachineBackupValidator struct {
	types.DefaultValidator
	targets backuputil.TargetClient

	vms                ctlkubevirtv1.VirtualMachineCache
	setting            ctlharvesterv1.SettingCache
	vmrestores         ctlharvesterv1.VirtualMachineRestoreCache
	pvcCache           ctlcorev1.PersistentVolumeClaimCache
	engineCache        ctllonghornv1.EngineCache
	volumeCache        ctllonghornv1.VolumeCache
	scCache            ctlstoragev1.StorageClassCache
	resourceQuotaCache ctlharvesterv1.ResourceQuotaCache
	vmimCache          ctlkubevirtv1.VirtualMachineInstanceMigrationCache
	dvCache            ctlcdiv1.DataVolumeCache
	vmbr               common.VMBackupReader
	vmrr               restorecommon.VMRestoreReader
}

func (v *virtualMachineBackupValidator) Resource() types.Resource {
	return types.Resource{
		Names:      []string{v1beta1.VirtualMachineBackupResourceName},
		Scope:      admissionregv1.NamespacedScope,
		APIGroup:   v1beta1.SchemeGroupVersion.Group,
		APIVersion: v1beta1.SchemeGroupVersion.Version,
		ObjectType: &v1beta1.VirtualMachineBackup{},
		OperationTypes: []admissionregv1.OperationType{
			admissionregv1.Create,
			admissionregv1.Update,
			admissionregv1.Delete,
		},
	}
}

func (v *virtualMachineBackupValidator) Create(_ *types.Request, newObj runtime.Object) error {
	newVMBackup := newObj.(*v1beta1.VirtualMachineBackup)

	sourceName := v.vmbr.GetSourceName(newVMBackup)
	if sourceName == "" {
		return werror.NewInvalidError("source VM name is empty", fieldSourceName)
	}

	if fsFreezeDeadline := v.vmbr.GetFsFreezeDeadline(newVMBackup); fsFreezeDeadline != nil && fsFreezeDeadline.Duration < 0 {
		return werror.NewInvalidError("must not be negative", fieldFsFreezeDeadline)
	}

	validateFunc := v.validateStandardBackup
	if !v.vmbr.IsMissingStatus(newVMBackup) {
		validateFunc = v.validateVMBackupRecover
	}

	// Execute the selected validation.
	if err := validateFunc(newVMBackup); err != nil {
		return err
	}

	backupType := v.vmbr.GetType(newVMBackup)
	if backupType == v1beta1.Snapshot {
		return nil
	}

	// Additional check for backup type.
	if err := v.checkBackupTarget(backupType); err != nil {
		return werror.NewInvalidError(err.Error(), fieldTypeName)
	}

	return nil
}

func (v *virtualMachineBackupValidator) validateStandardBackup(vmb *v1beta1.VirtualMachineBackup) error {
	// Retrieve the VM instance.
	spec := v.vmbr.GetSpec(vmb)
	vm, err := v.vms.Get(vmb.Namespace, spec.Source.Name)
	if err != nil {
		return werror.NewInvalidError(err.Error(), fieldSourceName)
	}
	// Validate VM migration.
	if err := v.checkVMInstanceMigration(vm); err != nil {
		return werror.NewInvalidError(err.Error(), fieldSourceName)
	}
	// A shareable disk may be written by multiple VMs concurrently, so a
	// backup or snapshot of it cannot be consistent.
	if diskName, ok := vmutil.HasShareableDisk(vm); ok {
		return werror.NewInvalidError(
			fmt.Sprintf("cannot back up VM %s/%s: disk %s is shareable and may be written by multiple VMs concurrently", vm.Namespace, vm.Name, diskName),
			fieldSourceName)
	}
	if err := webhookutil.ValidateBackupSourceVolumes(vm); err != nil {
		return werror.NewInvalidError(err.Error(), fieldSourceName)
	}
	if err := v.checkBackupVolumes(vm, v.vmbr.GetType(vmb)); err != nil {
		return werror.NewInvalidError(err.Error(), fieldSourceName)
	}
	return v.checkTotalSnapshotSize(vm)
}

func (v *virtualMachineBackupValidator) validateVMBackupRecover(vmb *v1beta1.VirtualMachineBackup) error {
	if v.vmbr.GetType(vmb).IsDataMover() {
		return nil
	}

	// Preserve existing validation for Longhorn and snapshots with populated status.
	return webhookutil.IsLHBackupRelated(vmb, v.vmbr)
}

func (v *virtualMachineBackupValidator) checkBackupVolumes(
	vm *kubevirtv1.VirtualMachine,
	backupType v1beta1.BackupType,
) error {
	drivers, err := util.LoadCSIDriverConfig(v.setting)
	if err != nil {
		return err
	}

	volumes := vm.Spec.Template.Spec.Volumes
	for i := range volumes {
		pvcName := util.GetVolumeClaimName(&volumes[i])
		if pvcName == "" {
			continue
		}

		pvc, err := v.pvcCache.Get(vm.Namespace, pvcName)
		if err != nil {
			return fmt.Errorf("failed to get PVC %s/%s: %w", vm.Namespace, pvcName, err)
		}

		if err := v.checkDataVolume(vm, &volumes[i], pvc); err != nil {
			return err
		}
		if err := v.checkLonghornVolume(vm, pvc, backupType); err != nil {
			return err
		}
		if err := checkBlockVolume(pvc, backupType); err != nil {
			return err
		}
		if err := webhookutil.ValidateProvisionerAndConfig(pvc, v.scCache, backupType, drivers); err != nil {
			return err
		}
	}

	return nil
}

// checkDataVolume rejects DataVolumes that CDI has not finished populating. The
// PVC can already be bound at that point, so the backup would be incomplete. A VM
// can also reference the PVC of a DataVolume directly.
func (v *virtualMachineBackupValidator) checkDataVolume(
	vm *kubevirtv1.VirtualMachine,
	volume *kubevirtv1.Volume,
	pvc *corev1.PersistentVolumeClaim,
) error {
	_, createdByCDI := pvc.Annotations[cdicommon.AnnCreatedForDataVolume]
	if volume.DataVolume == nil && !createdByCDI {
		return nil
	}

	dv, err := v.dvCache.Get(pvc.Namespace, pvc.Name)
	if apierrors.IsNotFound(err) {
		// The DataVolume may be removed after its PVC has been populated.
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get DataVolume %s/%s: %w", pvc.Namespace, pvc.Name, err)
	}
	if dv.Status.Phase != cdiv1.Succeeded {
		return fmt.Errorf("DataVolume %s/%s of VM %s is not ready, current phase: %q",
			dv.Namespace, dv.Name, vm.Name, dv.Status.Phase)
	}
	return nil
}

func checkBlockVolume(pvc *corev1.PersistentVolumeClaim, backupType v1beta1.BackupType) error {
	if !backupType.IsDataMover() {
		return nil
	}

	volumeMode := corev1.PersistentVolumeFilesystem
	if pvc.Spec.VolumeMode != nil {
		volumeMode = *pvc.Spec.VolumeMode
	}
	if volumeMode == corev1.PersistentVolumeBlock {
		return nil
	}

	return fmt.Errorf("%s backup requires Block volume mode, but PVC %s/%s uses %s",
		backupType, pvc.Namespace, pvc.Name, volumeMode)
}

func (v *virtualMachineBackupValidator) checkLonghornVolume(
	vm *kubevirtv1.VirtualMachine,
	pvc *corev1.PersistentVolumeClaim,
	backupType v1beta1.BackupType,
) error {
	if !backupType.UsesRemoteBackupTarget() {
		return nil
	}
	if util.GetProvisionedPVCProvisioner(pvc, v.scCache) != util.CSIProvisionerLonghorn {
		return nil
	}

	isV2, err := util.IsLonghornV2Volume(pvc, v.scCache, v.volumeCache)
	if err != nil {
		return err
	}
	// Keep Longhorn v2 limited to local snapshots until GA (#11270)
	// because of the workqueue lockups tracked in #11030.
	if isV2 {
		return fmt.Errorf("VM %s/%s contains Longhorn v2 volume %s from PVC %s; "+
			"only local snapshots are supported",
			vm.Namespace, vm.Name, pvc.Spec.VolumeName, util.GetNamespacedName(pvc))
	}
	if backupType.IsDataMover() {
		return fmt.Errorf(
			"cannot create %s backup for VM %s/%s: Longhorn v1 PVC %s/%s is not supported",
			backupType, vm.Namespace, vm.Name, pvc.Namespace, pvc.Name)
	}
	return nil
}

func (v *virtualMachineBackupValidator) checkBackupTarget(backupType v1beta1.BackupType) error {
	setting, target, err := v.targets.Get()
	if err != nil {
		return err
	}

	if target.IsDefaultBackupTarget() {
		return fmt.Errorf("backup target is not set")
	}
	if err := v.checkThirdPartyTarget(target, backupType); err != nil {
		return err
	}
	if !target.ThirdPartyBackupEnabled {
		return nil
	}

	_, err = v.targets.ReadyRepoSecret(setting, target)
	return err
}

func (v *virtualMachineBackupValidator) checkThirdPartyTarget(
	target *settings.BackupTarget, backupType v1beta1.BackupType,
) error {
	if !backupType.IsDataMover() {
		return nil
	}
	if target.Type != settings.S3BackupType || !target.ThirdPartyBackupEnabled {
		return fmt.Errorf(
			"%s backup requires an S3 backup target with thirdPartyBackupEnabled=true", backupType)
	}
	return v.targets.CheckThirdPartyOptions(target)
}

func (v *virtualMachineBackupValidator) Update(_ *types.Request, oldObj runtime.Object, newObj runtime.Object) error {
	newVMBackup := newObj.(*v1beta1.VirtualMachineBackup)
	oldVMBackup := oldObj.(*v1beta1.VirtualMachineBackup)

	// It's actually pretty useless, since this value is only used during
	// creation, but for the sake of consistency, we'll check it here anyway.
	if fsFreezeDeadline := v.vmbr.GetFsFreezeDeadline(newVMBackup); fsFreezeDeadline != nil && fsFreezeDeadline.Duration < 0 {
		return werror.NewInvalidError("must not be negative", fieldFsFreezeDeadline)
	}

	oldAnnotations := oldVMBackup.GetAnnotations()
	newAnnotations := newVMBackup.GetAnnotations()

	if oldAnnotations[util.AnnotationSVMBackupID] != newAnnotations[util.AnnotationSVMBackupID] {
		return werror.NewBadRequest(fmt.Sprintf("annotation %s isn't allowed for updating", util.AnnotationSVMBackupID))
	}

	return nil
}

func (v *virtualMachineBackupValidator) Delete(_ *types.Request, obj runtime.Object) error {
	vb := obj.(*v1beta1.VirtualMachineBackup)
	key := fmt.Sprintf("%s-%s", v.vmbr.GetNamespace(vb), v.vmbr.GetName(vb))

	vmRestores, err := v.vmrestores.GetByIndex(indexeres.VMRestoreByVMBackupNamespaceAndName, key)
	if err != nil {
		return fmt.Errorf("list vmrestores for vmbackup %s: %w", key, err)
	}

	for _, vmRestore := range vmRestores {
		if v.vmrr.IsDeleting(vmRestore) || !v.vmrr.HasStatus(vmRestore) {
			continue
		}
		if v.vmrr.IsFailed(vmRestore) {
			continue
		}

		if v.vmrr.IsProgressing(vmRestore) {
			restoreName := v.vmrr.GetName(vmRestore)
			restoreNamespace := v.vmrr.GetNamespace(vmRestore)
			return werror.NewBadRequest(fmt.Sprintf("vmrestore %s/%s is in progress", restoreNamespace, restoreName))
		}
	}
	return nil
}

func (v *virtualMachineBackupValidator) checkTotalSnapshotSize(vm *kubevirtv1.VirtualMachine) error {
	resourceQuota, err := v.resourceQuotaCache.Get(vm.Namespace, util.DefaultResourceQuotaName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return werror.NewInternalError(fmt.Sprintf("failed to get resource quota %s/%s, err: %s", vm.Namespace, util.DefaultResourceQuotaName, err))
	}

	if resourceQuota.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota != nil {
		if err := webhookutil.CheckTotalSnapshotSizeOnVM(v.pvcCache, v.engineCache, v.scCache, vm, resourceQuota.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota[vm.Name]); err != nil {
			return err
		}
	}

	if err := webhookutil.CheckTotalSnapshotSizeOnNamespace(v.pvcCache, v.engineCache, v.scCache, vm.Namespace, resourceQuota.Spec.SnapshotLimit.NamespaceTotalSnapshotSizeQuota); err != nil {
		return err
	}
	return nil
}

func (v *virtualMachineBackupValidator) checkVMInstanceMigration(vm *kubevirtv1.VirtualMachine) error {
	srcVM := fmt.Sprintf("%s/%s", vm.Namespace, vm.Name)
	vmims, err := v.vmimCache.GetByIndex(indexeres.VMInstanceMigrationByVM, srcVM)
	if err != nil {
		return err
	}

	if len(vmims) == 0 {
		return nil
	}

	for _, vmim := range vmims {
		if !vmim.IsRunning() {
			continue
		}
		return fmt.Errorf("vm %s is in migration", srcVM)
	}
	return nil
}
