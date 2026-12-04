package virtualmachine

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	v1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/sirupsen/logrus"
	"golang.org/x/exp/slices"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	runtime "k8s.io/apimachinery/pkg/runtime"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	backupcommon "github.com/harvester/harvester/pkg/backup/common"
	ctlcdiv1 "github.com/harvester/harvester/pkg/generated/controllers/cdi.kubevirt.io/v1beta1"
	ctlharvestercorev1 "github.com/harvester/harvester/pkg/generated/controllers/core/v1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctlcniv1 "github.com/harvester/harvester/pkg/generated/controllers/k8s.cni.cncf.io/v1"
	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	ctllonghornv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/resourcequota"
	vmutil "github.com/harvester/harvester/pkg/util/virtualmachine"
	vmstate "github.com/harvester/harvester/pkg/util/vmstate"
	werror "github.com/harvester/harvester/pkg/webhook/error"
	indexerwebhook "github.com/harvester/harvester/pkg/webhook/indexeres"
	"github.com/harvester/harvester/pkg/webhook/types"
	webhookutil "github.com/harvester/harvester/pkg/webhook/util"
)

func NewValidator(
	nsCache v1.NamespaceCache,
	podCache v1.PodCache,
	pvcCache v1.PersistentVolumeClaimCache,
	rqCache ctlharvestercorev1.ResourceQuotaCache,
	vmBackupCache ctlharvesterv1.VirtualMachineBackupCache,
	vmimCache ctlkubevirtv1.VirtualMachineInstanceMigrationCache,
	vmCache ctlkubevirtv1.VirtualMachineCache,
	vmiCache ctlkubevirtv1.VirtualMachineInstanceCache,
	nadCache ctlcniv1.NetworkAttachmentDefinitionCache,
	kubevirtCache ctlkubevirtv1.KubeVirtCache,
	scCache ctlstoragev1.StorageClassCache,
	settingCache ctlharvesterv1.SettingCache,
	backingImageCache ctllonghornv1.BackingImageCache,
	cdiConfigCache ctlcdiv1.CDIConfigCache,
	sar authorizationv1client.SubjectAccessReviewInterface,
) types.Validator {
	return &vmValidator{
		pvcCache:          pvcCache,
		vmBackupCache:     vmBackupCache,
		vmCache:           vmCache,
		vmiCache:          vmiCache,
		nadCache:          nadCache,
		kubevirtCache:     kubevirtCache,
		scCache:           scCache,
		settingCache:      settingCache,
		backingImageCache: backingImageCache,
		cdiConfigCache:    cdiConfigCache,
		sar:               sar,
		vmbr:              backupcommon.NewVMBackupReader(),
		rqCalculator:      resourcequota.NewCalculator(nsCache, podCache, rqCache, vmimCache, settingCache),
	}
}

type vmValidator struct {
	types.DefaultValidator
	pvcCache          v1.PersistentVolumeClaimCache
	vmBackupCache     ctlharvesterv1.VirtualMachineBackupCache
	vmCache           ctlkubevirtv1.VirtualMachineCache
	vmiCache          ctlkubevirtv1.VirtualMachineInstanceCache
	nadCache          ctlcniv1.NetworkAttachmentDefinitionCache
	kubevirtCache     ctlkubevirtv1.KubeVirtCache
	scCache           ctlstoragev1.StorageClassCache
	settingCache      ctlharvesterv1.SettingCache
	backingImageCache ctllonghornv1.BackingImageCache
	cdiConfigCache    ctlcdiv1.CDIConfigCache
	sar               authorizationv1client.SubjectAccessReviewInterface
	vmbr              backupcommon.VMBackupReader
	rqCalculator      *resourcequota.Calculator
}

func (v *vmValidator) Resource() types.Resource {
	return types.Resource{
		Names:      []string{"virtualmachines", "virtualmachines/status"},
		Scope:      admissionregv1.NamespacedScope,
		APIGroup:   kubevirtv1.SchemeGroupVersion.Group,
		APIVersion: kubevirtv1.SchemeGroupVersion.Version,
		ObjectType: &kubevirtv1.VirtualMachine{},
		OperationTypes: []admissionregv1.OperationType{
			admissionregv1.Create,
			admissionregv1.Update,
		},
	}
}

func (v *vmValidator) getClusterNetworkForNad(nwName string) (clusterNetwork string, err error) {
	words := strings.Split(nwName, "/")
	var namespace, name string
	switch len(words) {
	case 1:
		namespace, name = "default", words[0]
	case 2:
		namespace, name = words[0], words[1]
	default:
		return clusterNetwork, fmt.Errorf("invalid network name %s", nwName)
	}

	nad, err := v.nadCache.Get(namespace, name)
	if err != nil {
		return clusterNetwork, err
	}
	clusterNetwork, ok := nad.Labels[util.KeyClusterNetwork]
	if !ok {
		return clusterNetwork, err
	}

	return clusterNetwork, nil
}

func (v *vmValidator) getVMInterfaceInfo(vms []*kubevirtv1.VirtualMachine) (MacAddrPerCluster map[string]map[string]string, err error) {
	MacAddrPerCluster = make(map[string]map[string]string) //map[clusterName]map[macaddr]intfName

	for _, vm := range vms {
		vmName := vm.Namespace + "/" + vm.Name

		if vm.Spec.Template == nil {
			return MacAddrPerCluster, fmt.Errorf("vm %s template is nil", vm.Name)
		}

		vmCluster := make(map[string]string) // map[netIntfName]clusterNetwork
		vmNetworks := vm.Spec.Template.Spec.Networks
		for _, vmNetwork := range vmNetworks {
			if vmNetwork.Multus == nil || vmNetwork.Multus.NetworkName == "" {
				continue
			}
			cn, err := v.getClusterNetworkForNad(vmNetwork.Multus.NetworkName)
			if err != nil {
				return MacAddrPerCluster, err
			}
			vmCluster[vmNetwork.Name] = cn
		}

		vmInterfaces := vm.Spec.Template.Spec.Domain.Devices.Interfaces

		var macAddrs map[string]string
		for _, vmInterface := range vmInterfaces {
			if vmInterface.MacAddress == "" {
				continue
			}

			clusNet := vmCluster[vmInterface.Name]
			if _, exists := MacAddrPerCluster[clusNet]; !exists {
				macAddrs = make(map[string]string)
			} else {
				macAddrs = MacAddrPerCluster[clusNet]
			}
			macAddrs[vmInterface.MacAddress] = vmInterface.Name + "+" + vmName
			MacAddrPerCluster[clusNet] = macAddrs
		}
	}

	return MacAddrPerCluster, nil
}

func (v *vmValidator) checkForDuplicateMacAddrs(vm *kubevirtv1.VirtualMachine) (err error) {
	var newVMs []*kubevirtv1.VirtualMachine
	newVMs = make([]*kubevirtv1.VirtualMachine, 0, 1)
	var oldVMsInfo map[string]map[string]string
	var oldVMsList []*kubevirtv1.VirtualMachine

	//get map[clustername]map[mac]string info for new vm
	newVMs = append(newVMs, vm)
	newVMsInfo, err := v.getVMInterfaceInfo(newVMs)
	if err != nil {
		return err
	}

	//newVMsInfo will be empty when new vms are created without any mac address config
	//skip processing further as there is no mac address configuration from user
	if len(newVMsInfo) == 0 {
		return nil
	}

	if vm.Spec.Template == nil {
		return fmt.Errorf("vm %s template is nil", vm.Name)
	}

	vmInterfaces := vm.Spec.Template.Spec.Domain.Devices.Interfaces

	for _, vmInterface := range vmInterfaces {
		oldVMs, err := v.vmCache.GetByIndex(indexerwebhook.VMByMacAddress, vmInterface.MacAddress)
		if err != nil {
			return err
		}

		oldVMsList = append(oldVMsList, oldVMs...)
	}

	//No matching mac addresses,skip duplicate mac address check
	if len(oldVMsList) == 0 {
		return nil
	}

	oldVMsInfo, err = v.getVMInterfaceInfo(oldVMsList)
	if err != nil {
		return err
	}

	for cn, macs := range newVMsInfo {
		if othermacs, exists := oldVMsInfo[cn]; exists {
			if comparemacs(macs, othermacs) { //duplicate present
				return fmt.Errorf("duplicate mac address present for vm %s for cluster network %s", vm.Name, cn)
			}
		}
	}

	return nil
}

func comparemacs(macList1 map[string]string, macList2 map[string]string) bool {
	for mac1, newvmIntfName := range macList1 {
		if oldVMIntfName, exists := macList2[mac1]; exists && oldVMIntfName != newvmIntfName { //skip same vms during vm migration,restore cases
			return true
		}
	}

	return false
}

func (v *vmValidator) Create(request *types.Request, newObj runtime.Object) error {
	vm := newObj.(*kubevirtv1.VirtualMachine)
	if vm == nil {
		return nil
	}

	if err := v.checkVMSpec(vm); err != nil {
		return err
	}

	if err := v.checkAllVolumeClaimTemplateEntries(request, vm); err != nil {
		return err
	}

	if err := v.checkStorageResourceQuota(vm, nil); err != nil {
		return err
	}

	if err := v.checkForDuplicateMacAddrs(vm); err != nil {
		return err
	}

	if err := v.checkMaintenanceModeStrategyIsValid(vm, nil); err != nil {
		return err
	}

	if err := v.checkCdRomVolumeIsValid(vm); err != nil {
		return err
	}

	if err := v.validateVMStateStorageClass(vm); err != nil {
		return err
	}

	return nil
}

func (v *vmValidator) Update(request *types.Request, oldObj runtime.Object, newObj runtime.Object) error {
	newVM := newObj.(*kubevirtv1.VirtualMachine)
	if newVM == nil {
		return nil
	}

	if err := v.checkVMSpec(newVM); err != nil {
		return err
	}

	if err := v.checkVolumeReq(newVM); err != nil {
		return err
	}

	oldVM := oldObj.(*kubevirtv1.VirtualMachine)
	if oldVM == nil {
		return nil
	}

	if err := v.validateVMStateStorageClass(newVM); err != nil {
		return err
	}

	if err := v.checkChangedVolumeClaimTemplateEntries(request, oldVM, newVM); err != nil {
		return err
	}

	if err := v.checkStorageResourceQuota(newVM, oldVM); err != nil {
		return err
	}

	// Prevent users to stop/restart VM when there is VMBackup in progress.
	if v.checkVMStoppingStatus(oldVM, newVM) {
		if err := v.checkVMBackup(newVM); err != nil {
			return err
		}
	}

	// Check volume annotations
	entries, err := v.checkVolumeAnnotations(oldVM, newVM)
	if err != nil {
		return err
	}

	// Check targetVolume validations
	if err := v.checkTargetVolumes(entries, newVM); err != nil {
		return err
	}

	if err := v.checkMaintenanceModeStrategyIsValid(newVM, oldVM); err != nil {
		return err
	}

	// This logic will return in case interfaces are existing and not changed
	// make sure new validation logic is added above this comment
	if oldVM.Spec.Template != nil && newVM.Spec.Template != nil && reflect.DeepEqual(oldVM.Spec.Template.Spec.Domain.Devices.Interfaces, newVM.Spec.Template.Spec.Domain.Devices.Interfaces) {
		return nil
	}

	if err := v.checkForDuplicateMacAddrs(newVM); err != nil {
		return err
	}

	if err := v.checkCdRomVolumeIsValid(newVM); err != nil {
		return err
	}

	return nil
}

func (v *vmValidator) checkVMSpec(vm *kubevirtv1.VirtualMachine) error {
	if err := v.checkVolumeClaimTemplatesAnnotation(vm); err != nil {
		message := fmt.Sprintf("the volumeClaimTemplates annotaion is invalid: %v", err)
		return werror.NewInvalidError(message, "metadata.annotations")
	}
	if err := v.checkGoldenImage(vm); err != nil {
		return err
	}
	if err := v.checkOccupiedPVCs(vm); err != nil {
		return err
	}
	if err := v.checkShareableVolumes(vm); err != nil {
		return err
	}
	if err := v.checkTerminationGracePeriodSeconds(vm); err != nil {
		return err
	}
	if err := v.checkEmptyMemory(vm); err != nil {
		return err
	}
	if err := v.checkReservedMemoryAnnotation(vm); err != nil {
		return err
	}
	return v.rqCalculator.CheckIfVMCanStartByResourceQuota(vm)
}

func (v *vmValidator) checkVolumeReq(newVM *kubevirtv1.VirtualMachine) error {
	if newVM.Spec.Template == nil {
		return nil
	}

	// if vm is being created by vm import controller, then we need to skip pvc golden image validation
	// this case needs to be treated differently from a standard image scenario as user will boot directly from disk
	imported := util.IsImportedByVMIC(newVM)

	// status.volumeRequests is only populated by the KubeVirt hotplug
	// subresource API when the HotplugVolumes feature gate is enabled. With
	// the default DeclarativeHotplugVolumes-only configuration, virt-api
	// patches the VM spec directly and this loop never sees any request; it
	// is kept as a defense for clusters that manually re-enable the
	// HotplugVolumes gate.
	for _, volReq := range newVM.Status.VolumeRequests {
		if volReq.AddVolumeOptions == nil {
			continue
		}
		if volReq.AddVolumeOptions.VolumeSource.PersistentVolumeClaim == nil {
			continue
		}
		pvcName := volReq.AddVolumeOptions.VolumeSource.PersistentVolumeClaim.ClaimName
		pvcNS := newVM.Namespace
		pvc, err := v.pvcCache.Get(pvcNS, pvcName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return werror.NewInternalError(fmt.Sprintf("failed to get PVC %s/%s, err: %s", pvcNS, pvcName, err))
		}

		if imported {
			continue
		}

		if _, ok := pvc.Annotations[util.AnnotationGoldenImage]; ok {
			if pvc.Annotations[util.AnnotationGoldenImage] == "true" {
				return werror.NewInvalidError(fmt.Sprintf("PVC %s/%s is a golden image, it can't be used as a hotplug volume in VM", pvcNS, pvcName), "status.volumeRequests")
			}
		}
	}
	return nil
}

// checkShareableVolumes validates every disk with shareable enabled:
//   - the backing volume must be a PVC that passes CheckShareableVolume
//     (block-mode RWX from a provisioner other than Longhorn). KubeVirt has no
//     admission validation on shareable at all, so this webhook is the only gate.
//   - the disk cache must be unset or none; virt-launcher rejects other cache
//     modes at VM start, we surface the error at admission instead.
//   - the disk must not be the boot disk.
func (v *vmValidator) checkShareableVolumes(vm *kubevirtv1.VirtualMachine) error {
	if vm.Spec.Template == nil {
		return nil
	}

	volumes := vm.Spec.Template.Spec.Volumes
	volumesByName := make(map[string]*corev1.PersistentVolumeClaimVolumeSource, len(volumes))
	for i := range volumes {
		if volumes[i].PersistentVolumeClaim != nil {
			volumesByName[volumes[i].Name] = &volumes[i].PersistentVolumeClaim.PersistentVolumeClaimVolumeSource
		}
	}

	disks := vm.Spec.Template.Spec.Domain.Devices.Disks
	anyBootOrder := false
	for i := range disks {
		if disks[i].BootOrder != nil {
			anyBootOrder = true
			break
		}
	}

	for i := range disks {
		disk := &disks[i]
		if disk.Shareable == nil || !*disk.Shareable {
			continue
		}

		// without any explicit bootOrder the first disk boots
		if (disk.BootOrder != nil && *disk.BootOrder == 1) || (!anyBootOrder && i == 0) {
			return werror.NewInvalidError(
				fmt.Sprintf("disk %s cannot be shareable: a shareable disk cannot be used as the boot disk", disk.Name),
				"spec.template.spec.domain.devices.disks")
		}

		if disk.Cache != "" && disk.Cache != kubevirtv1.CacheNone {
			return werror.NewInvalidError(
				fmt.Sprintf("disk %s cannot be shareable: a shareable disk requires cache mode none, got %s", disk.Name, disk.Cache),
				"spec.template.spec.domain.devices.disks")
		}

		pvcSource, ok := volumesByName[disk.Name]
		if !ok {
			return werror.NewInvalidError(
				fmt.Sprintf("disk %s cannot be shareable: a shareable disk must be backed by a persistent volume claim", disk.Name),
				"spec.template.spec.volumes")
		}

		if err := vmutil.CheckShareableVolume(v.pvcCache, v.scCache, vm.Namespace, pvcSource.ClaimName); err != nil {
			return werror.NewInvalidError(err.Error(), "spec.template.spec.volumes")
		}
	}
	return nil
}

func (v *vmValidator) checkVMStoppingStatus(oldVM *kubevirtv1.VirtualMachine, newVM *kubevirtv1.VirtualMachine) bool {
	oldRunStrategy, _ := oldVM.RunStrategy()
	newRunStrategy, _ := newVM.RunStrategy()

	// KubeVirt send stop request or change running from true to false when users stop a VM.
	// use runStrategy to determine state rather than "running"
	if oldRunStrategy == kubevirtv1.RunStrategyAlways && newRunStrategy == kubevirtv1.RunStrategyHalted {
		return true
	}

	// KubeVirt send restart request (stop and start combination request) when users restart a VM.
	// Stop reference: https://github.com/kubevirt/kubevirt/blob/c9e87c4cb6292af33ccad8faa5fb9bf269c0fbf4/pkg/virt-api/rest/subresource.go#L508-L511
	// Restart reference: https://github.com/kubevirt/kubevirt/blob/c9e87c4cb6292af33ccad8faa5fb9bf269c0fbf4/pkg/virt-api/rest/subresource.go#L260-L263
	if len(newVM.Status.StateChangeRequests) != 0 && newVM.Status.StateChangeRequests[0].Action == kubevirtv1.StopRequest {
		return true
	}

	return false
}

// checkVolumeClaimTemplatesAnnotation validates the structure of the annotation (name required per entry).
func (v *vmValidator) checkVolumeClaimTemplatesAnnotation(vm *kubevirtv1.VirtualMachine) error {
	volumeClaimTemplatesStr, ok := vm.Annotations[util.AnnotationVolumeClaimTemplates]
	if !ok || volumeClaimTemplatesStr == "" {
		return nil
	}
	entries, err := util.UnmarshalVolumeClaimTemplates(volumeClaimTemplatesStr)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name == "" {
			return errors.New("PVC name is required")
		}
	}
	return nil
}

// checkVolumeClaimTemplateEntry validates a single entry:
// 1. Resolves the VMImage ID via the SC → BackingImage → imageId annotation chain.
// 2. If unresolvable (no Longhorn SC, no backing image, etc.) — skips all validation.
// 3. Compares the resolved VMImage ID against the entry's imageId annotation; rejects on mismatch.
// 4. Verifies the requester has get access to the referenced VMImage.
func (v *vmValidator) checkVolumeClaimTemplateEntry(request *types.Request, entry util.VolumeClaimTemplateEntry) error {
	if entry.Spec.StorageClassName == nil {
		return nil
	}

	vmImageID, err := v.getVMImageIDFromSC(*entry.Spec.StorageClassName)
	if err != nil {
		return err
	}
	// SC → BackingImage chain incomplete — skip the entire validation
	if vmImageID == "" {
		return nil
	}

	targetVMImageID := vmImageID

	if entryImageID := entry.Annotations[util.AnnotationImageID]; entryImageID != "" && vmImageID != entryImageID {
		return werror.NewInvalidError(
			fmt.Sprintf("imageId %q in volume template does not match backing image of storage class %q (expected %q)",
				entryImageID, *entry.Spec.StorageClassName, vmImageID),
			fmt.Sprintf("metadata.annotations[%s]", util.AnnotationVolumeClaimTemplates),
		)
	}

	parts := strings.SplitN(targetVMImageID, "/", 2)
	if len(parts) != 2 {
		return nil
	}
	imageNS, imageName := parts[0], parts[1]

	allowed, err := util.CheckObjectAccess(request.Context, util.ResourceAccessCheck{
		SAR:       v.sar,
		Username:  request.UserInfo.Username,
		Groups:    request.UserInfo.Groups,
		Verb:      util.VerbGet,
		GVR:       util.VirtualMachineImageGVR,
		Namespace: imageNS,
		Name:      imageName,
	})
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("failed to check access to image %s/%s: %v", imageNS, imageName, err))
	}
	if !allowed {
		logrus.Infof("user %q is not allowed to access image %s/%s", request.UserInfo.Username, imageNS, imageName)
		return werror.NewForbidden(
			fmt.Sprintf("user %q is not authorized to access image %s/%s", request.UserInfo.Username, imageNS, imageName),
			fmt.Sprintf("metadata.annotations[%s]", util.AnnotationVolumeClaimTemplates),
		)
	}
	return nil
}

// checkAllVolumeClaimTemplateEntries runs checkVolumeClaimTemplateEntry for every entry in the annotation.
// Used on CREATE where all entries are new and must be fully validated.
func (v *vmValidator) checkAllVolumeClaimTemplateEntries(request *types.Request, vm *kubevirtv1.VirtualMachine) error {
	volumeClaimTemplatesStr, ok := vm.Annotations[util.AnnotationVolumeClaimTemplates]
	if !ok || volumeClaimTemplatesStr == "" {
		return nil
	}
	entries, err := util.UnmarshalVolumeClaimTemplates(volumeClaimTemplatesStr)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := v.checkVolumeClaimTemplateEntry(request, entry); err != nil {
			return err
		}
	}
	return nil
}

// checkChangedVolumeClaimTemplateEntries runs checkVolumeClaimTemplateEntry only for entries whose
// imageID or StorageClassName changed between oldVM and newVM.
// Used on UPDATE to avoid re-checking unchanged image references.
//
// Edge cases for AnnotationVolumeClaimTemplates transitions:
//   - Empty → non-empty: oldEntryMap remains empty, so every new entry is validated.
//   - Non-empty → empty: the function returns early (newAnn == "") so no entries are validated.
func (v *vmValidator) checkChangedVolumeClaimTemplateEntries(request *types.Request, oldVM, newVM *kubevirtv1.VirtualMachine) error {
	oldAnn := oldVM.Annotations[util.AnnotationVolumeClaimTemplates]
	newAnn := newVM.Annotations[util.AnnotationVolumeClaimTemplates]
	if newAnn == "" || oldAnn == newAnn {
		return nil
	}

	newEntries, err := util.UnmarshalVolumeClaimTemplates(newAnn)
	if err != nil {
		return err
	}

	oldEntryMap := make(map[string]util.VolumeClaimTemplateEntry)
	if oldAnn != "" {
		oldEntries, err := util.UnmarshalVolumeClaimTemplates(oldAnn)
		if err != nil {
			return err
		}
		for _, e := range oldEntries {
			oldEntryMap[e.Name] = e
		}
	}

	for _, newEntry := range newEntries {
		old, exists := oldEntryMap[newEntry.Name]
		if exists &&
			old.Annotations[util.AnnotationImageID] == newEntry.Annotations[util.AnnotationImageID] &&
			reflect.DeepEqual(old.Spec.StorageClassName, newEntry.Spec.StorageClassName) {
			continue
		}
		if err := v.checkVolumeClaimTemplateEntry(request, newEntry); err != nil {
			return err
		}
	}
	return nil
}

// getVMImageIDFromSC resolves the VMImage ID for scName via SC → BackingImage → imageId annotation.
// Returns "" if any step is missing (SC not found, non-Longhorn provisioner, no backingImage param, BI not found, or no imageId annotation).
func (v *vmValidator) getVMImageIDFromSC(scName string) (string, error) {
	sc, err := v.scCache.Get(scName)
	if err != nil {
		return "", werror.NewInternalError(fmt.Sprintf("failed to get storage class %s: %v", scName, err))
	}
	if sc.Provisioner != util.CSIProvisionerLonghorn {
		return "", nil
	}

	biName := sc.Parameters[util.LonghornOptionBackingImageName]
	if biName == "" {
		return "", nil
	}

	bi, err := v.backingImageCache.Get(util.LonghornSystemNamespaceName, biName)
	if err != nil {
		return "", werror.NewInternalError(fmt.Sprintf("failed to get backing image %s: %v", biName, err))
	}

	return bi.Annotations[util.AnnotationImageID], nil
}

func (v *vmValidator) checkVolumeAnnotations(oldVM, newVM *kubevirtv1.VirtualMachine) ([]util.VolumeClaimTemplateEntry, error) {
	oldAnn := oldVM.Annotations[util.AnnotationVolumeClaimTemplates]
	newAnn := newVM.Annotations[util.AnnotationVolumeClaimTemplates]

	if newAnn == "" || oldAnn == newAnn {
		return nil, nil
	}

	fieldPath := fmt.Sprintf("metadata.annotations.%s", util.AnnotationVolumeClaimTemplates)

	newEntries, err := util.UnmarshalVolumeClaimTemplates(newAnn)
	if err != nil {
		return nil, werror.NewInvalidError(
			fmt.Sprintf("failed to unmarshal %s: %v", newAnn, err.Error()),
			fieldPath,
		)
	}

	// this means the annotation is being added for the first time and
	// we need to validate the new entries exist and are correct
	if oldAnn == "" {
		return newEntries, v.checkStorageClassesExist(newEntries)
	}

	oldEntries, err := util.UnmarshalVolumeClaimTemplates(oldAnn)
	if err != nil {
		return nil, werror.NewInvalidError(
			fmt.Sprintf("failed to unmarshal %s: %v", oldAnn, err.Error()),
			fieldPath,
		)
	}

	oldPvcs := util.GetPVCsFromVolumeClaimTemplates(oldEntries)
	newPvcs := util.GetPVCsFromVolumeClaimTemplates(newEntries)

	oldPvcMap := make(map[string]*corev1.PersistentVolumeClaim)
	for _, pvc := range oldPvcs {
		if pvc.Namespace == "" {
			pvc.Namespace = oldVM.Namespace
		}
		oldPvcMap[pvc.Name] = pvc
	}
	newPvcMap := make(map[string]*corev1.PersistentVolumeClaim)
	for _, pvc := range newPvcs {
		newPvcMap[pvc.Name] = pvc
	}

	return newEntries, v.checkPVCsStorageRequestsAndClass(oldPvcMap, newPvcMap)
}

func (v *vmValidator) checkStorageClassesExist(entries []util.VolumeClaimTemplateEntry) error {
	for _, entry := range entries {
		scName := entry.Spec.StorageClassName
		if scName == nil || *scName == "" {
			continue
		}
		_, err := v.scCache.Get(*scName)
		if err == nil {
			continue
		}
		if apierrors.IsNotFound(err) {
			return werror.NewInvalidError(
				fmt.Sprintf("storage class %s does not exist", *scName),
				fmt.Sprintf("metadata.annotations.%s", util.AnnotationVolumeClaimTemplates),
			)
		}
		return werror.NewInternalError(fmt.Sprintf("failed to get storage class %s: %v", *scName, err))
	}
	return nil
}

// checkPVCsStorageRequestsAndClass checks for storage request changes and storage class changes.
func (v *vmValidator) checkPVCsStorageRequestsAndClass(oldPvcMap, newPvcMap map[string]*corev1.PersistentVolumeClaim) error {
	var scChanged strings.Builder
	for name, oldPvc := range oldPvcMap {
		newPvc, ok := newPvcMap[name]
		if !ok || newPvc == nil {
			continue
		}
		if err := v.checkPVCStorageRequestChange(newPvc, oldPvc); err != nil {
			return err
		}
		if oldPvc.Spec.StorageClassName != nil && newPvc.Spec.StorageClassName != nil &&
			*newPvc.Spec.StorageClassName != *oldPvc.Spec.StorageClassName {
			scChanged.WriteString(fmt.Sprintf(" new name %s in volume %s;", *newPvc.Spec.StorageClassName, oldPvc.Name))
		}
	}
	if scChanged.Len() > 0 {
		return fmt.Errorf("storage class names for the volumes in the %s annotation cannot be changed;%s",
			util.AnnotationVolumeClaimTemplates, scChanged.String())
	}
	return nil
}

func (v *vmValidator) checkPVCStorageRequestChange(newPvc, oldPvc *corev1.PersistentVolumeClaim) error {
	cmp := newPvc.Spec.Resources.Requests.Storage().Cmp(*oldPvc.Spec.Resources.Requests.Storage())
	if cmp == -1 {
		return werror.NewInvalidError(
			fmt.Sprintf("%s PVC requests storage can't be less than previous value", newPvc.Name),
			fmt.Sprintf("metadata.annotations.%s", util.AnnotationVolumeClaimTemplates),
		)
	}
	if cmp == 0 {
		return nil
	}

	pvc, err := v.pvcCache.Get(oldPvc.Namespace, oldPvc.Name)
	if err != nil {
		return err
	}

	return webhookutil.CheckExpand(pvc, v.vmCache, v.kubevirtCache, v.scCache, v.settingCache)
}

func (v *vmValidator) checkGoldenImage(vm *kubevirtv1.VirtualMachine) error {
	if vm.Spec.Template == nil {
		return nil
	}

	// if vm is being created by vm import controller, then we need to skip pvc golden image validation
	// this case needs to be treated differently from a standard image scenario as user will boot directly from disk
	imported := util.IsImportedByVMIC(vm)

	for _, volume := range vm.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim == nil {
			continue
		}
		targetPVC, err := v.pvcCache.Get(vm.Namespace, volume.PersistentVolumeClaim.ClaimName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return werror.NewInternalError(fmt.Sprintf("failed to get PVC %s/%s, err: %s", vm.Namespace, volume.PersistentVolumeClaim.ClaimName, err))
		}

		if targetPVC.Annotations == nil {
			continue
		}

		if imported {
			continue
		}

		if _, ok := targetPVC.Annotations[util.AnnotationGoldenImage]; ok {
			if targetPVC.Annotations[util.AnnotationGoldenImage] == "true" {
				return werror.NewInvalidError(fmt.Sprintf("PVC %s/%s is a golden image, it can't be used as a volume in VM", targetPVC.Namespace, targetPVC.Name), "spec.templates.spec.volumes")
			}
		}
	}
	return nil
}

func (v *vmValidator) checkOccupiedPVCs(vm *kubevirtv1.VirtualMachine) error {
	// only block two scenarios:
	// - RWO volume
	// - Longhorn volume
	// other scenarios like RWX volume, user should know what they are doing
	for _, volume := range vm.Spec.Template.Spec.Volumes {
		// only check PVC volumes
		if volume.PersistentVolumeClaim == nil {
			continue
		}
		if err := vmutil.CheckBlockRWXVolumeForVM(v.pvcCache, v.scCache, v.vmCache, vm.Namespace, volume.PersistentVolumeClaim.ClaimName, vm.Namespace, vm.Name); err != nil {
			if err == vmutil.ErrVolumeIsUsedByOtherVM {
				return werror.NewInvalidError(
					fmt.Sprintf("PVC %s/%s is already used by other VM, please use a shareable RWX volume.", vm.Namespace, volume.PersistentVolumeClaim.ClaimName),
					"spec.templates.spec.volumes",
				)
			}
			return werror.NewInternalError(err.Error())
		}
	}

	return nil
}

func (v *vmValidator) checkVMBackup(vm *kubevirtv1.VirtualMachine) error {
	exist, err := webhookutil.HasActiveBackup(v.vmBackupCache, v.vmbr, string(vm.UID))
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if exist {
		return werror.NewBadRequest(fmt.Sprintf("vm %s/%s has a backup in progress; wait for it to finish or delete it before stopping/restarting", vm.Namespace, vm.Name))
	}

	return nil
}

func (v *vmValidator) checkTerminationGracePeriodSeconds(vm *kubevirtv1.VirtualMachine) error {
	terminationGracePeriodSeconds := vm.Spec.Template.Spec.TerminationGracePeriodSeconds

	//During vm's "TerminationGracePeriodSeconds" field is not specified,
	//vm mutator will set this field as "default-vm-termination-grace-period-seconds" from settings.
	//However, we still check it for robustness.
	if terminationGracePeriodSeconds == nil {
		return nil
	}

	if *terminationGracePeriodSeconds < 0 {
		return werror.NewInvalidError("Termination grace period can't be negative",
			"spec.Template.Spec.TerminationGracePeriodSeconds")
	}

	return nil
}

func (v *vmValidator) checkReservedMemoryAnnotation(vm *kubevirtv1.VirtualMachine) error {
	mem := vm.Spec.Template.Spec.Domain.Resources.Limits.Memory()
	if mem.IsZero() {
		return nil
	}

	reservedMemoryStr, ok := vm.Annotations[util.AnnotationReservedMemory]
	if !ok || reservedMemoryStr == "" {
		return nil
	}

	field := fmt.Sprintf("metadata.annotations[%s]", util.AnnotationReservedMemory)
	reservedMemory, err := resource.ParseQuantity(reservedMemoryStr)
	if err != nil {
		return werror.NewInvalidError(err.Error(), field)
	}
	if reservedMemory.Cmp(*mem) >= 0 {
		return werror.NewInvalidError("reservedMemory cannot be equal or greater than limits.memory", field)
	}
	if vm.Spec.Template.Spec.Domain.Memory != nil && vm.Spec.Template.Spec.Domain.Memory.Guest != nil {
		guestMemory := vm.Spec.Template.Spec.Domain.Memory.Guest
		totalMemory := *guestMemory
		totalMemory.Add(reservedMemory)
		if totalMemory.Cmp(*mem) > 0 {
			return werror.NewInvalidError(fmt.Sprintf("guest memory %v plus reservedMemory %v cannot be greater than limits.memory %v", guestMemory.Value(), reservedMemory.Value(), mem.Value()), field)
		}
	}
	if reservedMemory.CmpInt64(0) == -1 {
		return werror.NewInvalidError("reservedMemory cannot be less than 0", field)
	}
	return nil
}

func (v *vmValidator) checkStorageResourceQuota(vm *kubevirtv1.VirtualMachine, oldVM *kubevirtv1.VirtualMachine) error {
	return v.rqCalculator.CheckStorageResourceQuota(vm, oldVM)
}

func (v *vmValidator) checkEmptyMemory(vm *kubevirtv1.VirtualMachine) error {
	guestMem := resource.NewQuantity(0, resource.BinarySI)
	if vm.Spec.Template.Spec.Domain.Memory != nil {
		guestMem = vm.Spec.Template.Spec.Domain.Memory.Guest
	}
	limitMem := vm.Spec.Template.Spec.Domain.Resources.Limits.Memory()
	if guestMem.IsZero() && limitMem.IsZero() {
		return werror.NewInvalidError("either memory.guest or resources.limits.memory must be set", "spec.template.spec.domain")
	}
	return nil
}

func (v *vmValidator) checkMaintenanceModeStrategyIsValid(newVM, oldVM *kubevirtv1.VirtualMachine) error {
	newLabels := newVM.ObjectMeta.Labels
	newStrategy, newOk := newLabels[util.LabelMaintainModeStrategy]
	if !newOk {
		// Third-party integrators (e.g., Rancher) may omit this label, or it
		// may have been removed during an update. Silently accept the missing
		// label to maintain backward compatibility and avoid log spam.
		return nil
	}

	if oldVM != nil {
		oldLabels := oldVM.ObjectMeta.Labels
		oldStrategy, oldOk := oldLabels[util.LabelMaintainModeStrategy]
		if oldOk && newOk && oldStrategy == newStrategy && !slices.Contains(util.MaintenanceModeStrategyValidValues, oldStrategy) { //nolint:govet // inline analyzer: slices.Contains cannot be inlined yet (generic type inference), not actionable
			// Maintenance mode strategy was invalid and was not updted. Emit log
			// message, but return ok
			logrus.WithFields(logrus.Fields{
				"name":      oldVM.Name,
				"namespace": oldVM.Namespace,
			}).Warnf(
				"invalid maintenance-mode strategy for VM, behavior will be equivalent to default `%v`",
				util.MaintainModeStrategyMigrate,
			)
			return nil
		}
	}

	// New maintenance mode strategy is invalid, not ok
	if newOk && !slices.Contains(util.MaintenanceModeStrategyValidValues, newStrategy) { //nolint:govet // inline analyzer: slices.Contains cannot be inlined yet (generic type inference), not actionable
		return werror.NewInvalidError(
			fmt.Sprintf("invalid maintenance mode strategy: %v", newStrategy),
			fmt.Sprintf("metadata.labels[%v]", util.LabelMaintainModeStrategy),
		)
	}

	// VM was created with a valid maintenance mode strategy, or it was updated
	// and the new maintenance mode strategy is valid. Both are ok
	return nil
}

func (v *vmValidator) checkCdRomVolumeIsValid(vm *kubevirtv1.VirtualMachine) error {
	if _, err := vmutil.SupportInsertCdRomVolume(vm); err != nil {
		return err
	}

	if _, err := vmutil.SupportEjectCdRomVolume(vm); err != nil {
		return err
	}

	return nil
}

func (v *vmValidator) checkTargetVolumes(entries []util.VolumeClaimTemplateEntry, vm *kubevirtv1.VirtualMachine) error {
	fieldPath := fmt.Sprintf("metadata.annotations[%s]", util.AnnotationVolumeClaimTemplates)

	if len(entries) == 0 {
		var err error
		entries, err = util.UnmarshalVolumeClaimTemplates(vm.Annotations[util.AnnotationVolumeClaimTemplates])
		if err != nil {
			return werror.NewInvalidError(
				fmt.Sprintf("failed to unmarshal volumeClaimTemplates annotation: %v", err),
				fieldPath,
			)
		}
		if len(entries) == 0 {
			return nil
		}
	}

	// Build sets of volume names from VM spec for validation
	vmPVCNames := map[string]bool{}
	vmDataVolumeNames := map[string]bool{}
	if vm.Spec.Template != nil {
		for _, vol := range vm.Spec.Template.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil {
				vmPVCNames[vol.PersistentVolumeClaim.ClaimName] = true
			}
			if vol.DataVolume != nil {
				vmDataVolumeNames[vol.DataVolume.Name] = true
			}
		}
	}

	targetVolumeCount := 0
	for _, entry := range entries {
		if entry.TargetVolume == "" {
			continue
		}
		targetVolumeCount++
		if targetVolumeCount > 1 {
			return werror.NewInvalidError("only one volume migration is allowed at a time", fieldPath)
		}
		if err := v.validateTargetVolumeEntry(entry, vm, vmPVCNames, vmDataVolumeNames, fieldPath); err != nil {
			return err
		}
	}

	return nil
}

func (v *vmValidator) validateTargetVolumeEntry(entry util.VolumeClaimTemplateEntry, vm *kubevirtv1.VirtualMachine, vmPVCNames, vmDataVolumeNames map[string]bool, fieldPath string) error {
	if entry.Name == "" {
		return werror.NewInvalidError("PVC content must not be empty when targetVolume is set", fieldPath)
	}

	// Migration already in progress
	if vmPVCNames[entry.TargetVolume] {
		return nil
	}

	if vmDataVolumeNames[entry.Name] {
		return werror.NewInvalidError(
			fmt.Sprintf("source volume %s is a DataVolume, only PVC sources are supported for storage migration", entry.Name), fieldPath)
	}

	if !vmPVCNames[entry.Name] {
		return werror.NewInvalidError(
			fmt.Sprintf("PVC %s is not attached to the VM", entry.Name), fieldPath)
	}

	if vm.Status.PrintableStatus != kubevirtv1.VirtualMachineStatusRunning {
		return werror.NewInvalidError(
			"VM must be running to set targetVolume for volume migration", fieldPath)
	}

	sourceSize := entry.Spec.Resources.Requests.Storage()
	targetPVC, err := v.pvcCache.Get(vm.Namespace, entry.TargetVolume)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return werror.NewInvalidError(
				fmt.Sprintf("targetVolume PVC %s/%s not found", vm.Namespace, entry.TargetVolume), fieldPath)
		}
		return werror.NewInternalError(
			fmt.Sprintf("failed to get targetVolume PVC %s/%s: %v", vm.Namespace, entry.TargetVolume, err))
	}

	targetSize := targetPVC.Spec.Resources.Requests.Storage()
	if targetSize.Cmp(*sourceSize) < 0 {
		return werror.NewInvalidError(
			fmt.Sprintf("targetVolume %s size (%s) must not be less than source volume %s size (%s)",
				entry.TargetVolume, targetSize.String(),
				entry.Name, sourceSize.String()), fieldPath)
	}

	return v.validateFilesystemTargetCapacity(entry, targetPVC, fieldPath)
}

// validateFilesystemTargetCapacity rejects a Filesystem target that cannot hold a Block source.
// KubeVirt stores a Filesystem volume as a disk.img file sized to the free space left after the
// filesystem metadata and its own reserve (MinimumReservePVCBytes). A target with the same requested
// size as a Block source therefore always ends up smaller than the source, and the volume migration
// fails and retries forever. The minimum target size follows CDI's sizing of Filesystem volumes
// (size * (1 + filesystem overhead of the target storage class)) plus a fixed margin for filesystems
// with a large fixed cost, such as the ext4 journal on small volumes.
func (v *vmValidator) validateFilesystemTargetCapacity(entry util.VolumeClaimTemplateEntry, targetPVC *corev1.PersistentVolumeClaim, fieldPath string) error {
	if !isBlockVolumeMode(entry.Spec.VolumeMode) || isBlockVolumeMode(targetPVC.Spec.VolumeMode) {
		return nil
	}

	sourceSize := entry.Spec.Resources.Requests.Storage()
	targetSize := targetPVC.Spec.Resources.Requests.Storage()
	scName := ""
	if targetPVC.Spec.StorageClassName != nil {
		scName = *targetPVC.Spec.StorageClassName
	}
	overhead := v.filesystemOverhead(scName)

	minimum := MinFilesystemTargetSize(sourceSize.Value(), overhead)
	if targetSize.Value() >= minimum {
		return nil
	}

	return werror.NewInvalidError(
		fmt.Sprintf("targetVolume %s is a Filesystem volume, so it needs room for the filesystem overhead (%.1f%% for storage class %s) "+
			"in addition to the %s Block source volume %s. Please use a Block volume of at least %s, "+
			"or a Filesystem volume of at least %s",
			targetPVC.Name, overhead*100, scName, sourceSize.String(), entry.Name, sourceSize.String(),
			resource.NewQuantity(minimum, resource.BinarySI).String()), fieldPath)
}

// filesystemTargetMargin covers filesystems with a large fixed cost, such as the ext4 journal and
// metadata on small volumes, and KubeVirt's MinimumReservePVCBytes.
const filesystemTargetMargin = int64(64 * 1024 * 1024)

// MinFilesystemTargetSize returns the smallest Filesystem volume, in bytes rounded up to MiB, that can
// hold a disk of sourceBytes: sourceBytes * (1 + overhead) + filesystemTargetMargin.
func MinFilesystemTargetSize(sourceBytes int64, overhead float64) int64 {
	const mi = int64(1024 * 1024)
	withOverhead := int64(math.Ceil(float64(sourceBytes)*(1+overhead)/float64(mi))) * mi
	return withOverhead + filesystemTargetMargin
}

// cdiConfigName is the name of the cluster-wide CDIConfig object.
const cdiConfigName = "config"

// defaultFilesystemOverhead is CDI's default when CDIConfig has no value.
const defaultFilesystemOverhead = 0.055

// filesystemOverhead returns CDI's filesystem overhead for the storage class, then the global value,
// then CDI's default.
func (v *vmValidator) filesystemOverhead(scName string) float64 {
	if v.cdiConfigCache == nil {
		return defaultFilesystemOverhead
	}
	config, err := v.cdiConfigCache.Get(cdiConfigName)
	if err != nil || config.Status.FilesystemOverhead == nil {
		return defaultFilesystemOverhead
	}
	fo := config.Status.FilesystemOverhead
	if p, ok := fo.StorageClass[scName]; ok && scName != "" {
		if f, ok := parseOverhead(p); ok {
			return f
		}
	}
	if f, ok := parseOverhead(fo.Global); ok {
		return f
	}
	return defaultFilesystemOverhead
}

func parseOverhead(p cdiv1.Percent) (float64, bool) {
	f, err := strconv.ParseFloat(string(p), 64)
	if err != nil || f < 0 || f >= 1 {
		return 0, false
	}
	return f, true
}

func isBlockVolumeMode(mode *corev1.PersistentVolumeMode) bool {
	return mode != nil && *mode == corev1.PersistentVolumeBlock
}

func (v *vmValidator) validateVMStateStorageClass(vm *kubevirtv1.VirtualMachine) error {
	if err := vmstate.CheckVMStateStorageClass(vm, v.scCache, v.pvcCache); err != nil {
		if vmstate.IsVMStateStorageClassMissing(err) {
			return werror.NewInvalidError(err.Error(), "spec.template.spec.domain")
		}
		return werror.NewInternalError(err.Error())
	}
	return nil
}
