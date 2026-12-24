package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/gorilla/mux"
	cniv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	longhorntypes "github.com/longhorn/longhorn-manager/types"
	"github.com/pkg/errors"
	"github.com/rancher/apiserver/pkg/apierror"
	ctlbatchv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/batch/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	wranglername "github.com/rancher/wrangler/v3/pkg/name"
	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	"github.com/rancher/wrangler/v3/pkg/slice"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8suser "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	kubevirtmultus "kubevirt.io/kubevirt/pkg/network/multus"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	"kubevirt.io/kubevirt/pkg/tpm"
	kubevirtutil "kubevirt.io/kubevirt/pkg/virt-operator/util"

	apiutil "github.com/harvester/harvester/pkg/api/util"
	volumeapi "github.com/harvester/harvester/pkg/api/volume"
	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/builder"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctlcniv1 "github.com/harvester/harvester/pkg/generated/controllers/k8s.cni.cncf.io/v1"
	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	vmicommon "github.com/harvester/harvester/pkg/image/common"
	harvesterServer "github.com/harvester/harvester/pkg/server/http"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/drainhelper"
	"github.com/harvester/harvester/pkg/util/virtualmachine"
	"github.com/harvester/harvester/pkg/util/virtualmachineinstance"
)

const (
	vmResource    = "virtualmachines"
	vmiResource   = "virtualmachineinstances"
	sshAnnotation = "harvesterhci.io/sshNames"
)

var (
	cloneVMAnnotationKeys = []string{
		util.AnnotationReservedMemory,
		util.AnnotationEnableCPUAndMemoryHotplug,
	}
)

type vmActionHandler struct {
	namespace                 string
	clientSet                 kubernetes.Interface
	virtRestClient            rest.Interface
	virtSubresourceRestClient rest.Interface
	vmio                      vmicommon.VMIOperator

	backupClient            ctlharvesterv1.VirtualMachineBackupClient
	jobClient               ctlbatchv1.JobClient
	pvcClient               ctlcorev1.PersistentVolumeClaimClient
	resourceQuotaClient     ctlharvesterv1.ResourceQuotaClient
	restoreClient           ctlharvesterv1.VirtualMachineRestoreClient
	secretClient            ctlcorev1.SecretClient
	vmClient                ctlkubevirtv1.VirtualMachineClient
	vmImageClient           ctlharvesterv1.VirtualMachineImageClient
	vmTemplateClient        ctlharvesterv1.VirtualMachineTemplateClient
	vmTemplateVersionClient ctlharvesterv1.VirtualMachineTemplateVersionClient
	vmiClient               ctlkubevirtv1.VirtualMachineInstanceClient
	vmimClient              ctlkubevirtv1.VirtualMachineInstanceMigrationClient

	backupCache       ctlharvesterv1.VirtualMachineBackupCache
	jobCache          ctlbatchv1.JobCache
	kubevirtCache     ctlkubevirtv1.KubeVirtCache
	nadCache          ctlcniv1.NetworkAttachmentDefinitionCache
	nodeCache         ctlcorev1.NodeCache
	podCache          ctlcorev1.PodCache
	pvCache           ctlcorev1.PersistentVolumeCache
	pvcCache          ctlcorev1.PersistentVolumeClaimCache
	secretCache       ctlcorev1.SecretCache
	settingCache      ctlharvesterv1.SettingCache
	storageClassCache ctlstoragev1.StorageClassCache
	vmCache           ctlkubevirtv1.VirtualMachineCache
	vmImageCache      ctlharvesterv1.VirtualMachineImageCache
	vmiCache          ctlkubevirtv1.VirtualMachineInstanceCache
	vmimCache         ctlkubevirtv1.VirtualMachineInstanceMigrationCache
}

func (h *vmActionHandler) Do(ctx *harvesterServer.Ctx) (harvesterServer.ResponseBody, error) {
	r, rw := ctx.Req(), ctx.RespWriter()

	vars := util.EncodeVars(mux.Vars(r))
	action := vars["action"]
	namespace := vars["namespace"]
	name := vars["name"]

	user, ok := request.UserFrom(r.Context())
	if !ok {
		return nil, apierror.NewAPIError(validation.Unauthorized, "failed to get user from request")
	}

	switch action {
	case insertCdRomVolume:
		var input InsertCdRomVolumeActionInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		return nil, h.insertCdRomVolume(r.Context(), user, name, namespace, input)
	case ejectCdRomVolume:
		var input EjectCdRomVolumeActionInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		return nil, h.ejectCdRomVolume(name, namespace, input)
	case migrate:
		var input MigrateInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		return nil, h.migrate(r.Context(), namespace, name, input.NodeName)
	case abortMigration:
		return nil, h.abortMigration(namespace, name)
	case findMigratableNodes:
		return nil, h.findMigratableNodes(rw, namespace, name)
	case startVM, restartVM:
		if err := h.subresourceOperate(r.Context(), vmResource, namespace, name, action); err != nil {
			return nil, fmt.Errorf("%s virtual machine %s/%s failed, %v", action, namespace, name, err)
		}
	case stopVM:
		// To align behavior with kubevirt v1.1.1, we set runStrategy to Halted when stopping a VM.
		if err := h.stopVM(namespace, name); err != nil {
			return nil, fmt.Errorf("%s virtual machine %s/%s failed, %v", action, namespace, name, err)
		}
	case pauseVM, unpauseVM, softReboot:
		if err := h.subresourceOperate(r.Context(), vmiResource, namespace, name, action); err != nil {
			return nil, fmt.Errorf("%s virtual machine %s/%s failed, %v", action, namespace, name, err)
		}
	case backupVM:
		var input BackupInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}

		if input.Name == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter `name` is required")
		}
		if input.FsFreezeDeadline != nil && input.FsFreezeDeadline.Duration < 0 {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter `fsFreezeDeadline` must not be negative")
		}

		if err := h.checkBackupTargetConfigured(); err != nil {
			return nil, err
		}

		if err := h.createVMBackup(name, namespace, input); err != nil {
			return nil, err
		}

		return nil, nil
	case snapshotVM:
		// TODO: currently the snapshot CRD creation is handled by UI, we do nothing here.
		return nil, nil
	case restoreVM:
		var input RestoreInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}

		if input.Name == "" || input.BackupName == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter name and backupName are required")
		}

		if err := h.checkBackupTargetConfigured(); err != nil {
			return nil, err
		}

		if err := h.restoreBackup(name, namespace, input); err != nil {
			return nil, err
		}
		return nil, nil
	case createTemplate:
		var input CreateTemplateInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}

		if input.Name == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Template name is required")
		}
		return nil, h.createTemplate(namespace, name, input)
	case addVolume:
		var input AddVolumeInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		if input.DiskName == "" || input.VolumeSourceName == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter `diskName` and `volumeName` are required")
		}
		return nil, h.addVolume(r.Context(), namespace, name, input)
	case removeVolume:
		var input RemoveVolumeInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		if input.DiskName == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter `volumeName` are required")
		}
		return nil, h.removeVolume(r.Context(), namespace, name, input)
	case addNic:
		var input AddNicInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		return nil, h.addNic(r.Context(), namespace, name, input)
	case removeNic:
		var input RemoveNicInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		return nil, h.removeNic(r.Context(), namespace, name, input)
	case findHotunpluggableNics:
		return nil, h.findHotunpluggableNics(rw, namespace, name)
	case cloneVM:
		var input CloneInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}

		if input.TargetVM == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter targetVm are required")
		}

		if err := h.cloneVM(name, namespace, input); err != nil {
			return nil, err
		}
		return nil, nil
	case forceStopVM:
		var gracePeriod int64
		stopOptions := &kubevirtv1.StopOptions{GracePeriod: &gracePeriod}
		body, err := json.Marshal(stopOptions)
		if err != nil {
			return nil, fmt.Errorf("%s virtual machine %s/%s failed, %v", action, namespace, name, err)
		}
		// The request is equal to "virtctl stop my-vm --grace-period 0 --force"
		if err := h.virtSubresourceRestClient.Put().Namespace(namespace).Resource(vmResource).SubResource(stopVM).Name(name).Body(body).Do(r.Context()).Error(); err != nil {
			// Kubevirt returns "Halted does not support manual stop requests" error when VM runStrategy is Halted,
			// but the request will still forcely stop the VM.
			if strings.Contains(err.Error(), "Halted does not support manual stop requests") {
				return nil, nil
			}
			return nil, err
		}
	case dismissInsufficientResourceQuota:
		return nil, h.dismissInsufficientResourceQuota(name, namespace)
	case updateResourceQuotaAction:
		if ok, err := apiutil.CanUpdateResourceQuota(h.clientSet, namespace, user.GetName()); err != nil {
			return nil, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to check permission: %v", err))
		} else if !ok {
			return nil, apierror.NewAPIError(validation.PermissionDenied, "User does not have permission to update resource quota")
		}
		var updateResourceQuotaInput UpdateResourceQuotaInput
		if err := json.NewDecoder(r.Body).Decode(&updateResourceQuotaInput); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v ", err))
		}
		return nil, h.updateResourceQuota(namespace, name, updateResourceQuotaInput)
	case deleteResourceQuotaAction:
		if ok, err := apiutil.CanUpdateResourceQuota(h.clientSet, namespace, user.GetName()); err != nil {
			return nil, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to check permission: %v", err))
		} else if !ok {
			return nil, apierror.NewAPIError(validation.PermissionDenied, "User does not have permission to update resource quota")
		}
		return nil, h.deleteResourceQuota(namespace, name)
	case cpuAndMemoryHotplug:
		vm, err := h.vmCache.Get(namespace, name)
		if err != nil {
			return nil, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to get virtual machine %s/%s: %v", namespace, name, err))
		}
		if !canCPUAndMemoryHotplug(vm) {
			return nil, apierror.NewAPIError(validation.InvalidAction, "CPU and memory hotplug is not supported for this VM")
		}
		var input CPUAndMemoryHotplugInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		return nil, h.cpuAndMemoryHotplug(namespace, name, input)
	case storageMigration:
		var input StorageMigrationInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to decode request body: %v", err))
		}
		if input.SourceVolume == "" || input.TargetVolume == "" {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "Parameter `sourceVolume` and `targetVolume` are required")
		}
		if input.SourceVolume == input.TargetVolume {
			return nil, apierror.NewAPIError(validation.InvalidBodyContent, "sourceVolume and targetVolume must be different")
		}
		return nil, h.storageMigration(namespace, name, input)
	case cancelStorageMigration:
		return nil, h.cancelStorageMigration(namespace, name)
	default:
		return nil, apierror.NewAPIError(validation.InvalidAction, "Unsupported action")
	}

	return nil, nil
}

func (h *vmActionHandler) insertCdRomVolume(ctx context.Context, userInfo k8suser.Info, name, namespace string, input InsertCdRomVolumeActionInput) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	if !virtualmachine.HasDiskSataCdRomWithName(vm, input.DeviceName) {
		return apierror.NewAPIError(validation.InvalidBodyContent, fmt.Errorf("can not find the SATA CD-ROM device %s from the VM %s/%s", input.DeviceName, vm.Namespace, vm.Name).Error())
	}

	vmCopy := vm.DeepCopy()

	parts := strings.SplitN(input.ImageName, "/", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid image name: %s, should be namespace/name", input.ImageName)
	}
	imageNS, imageName := parts[0], parts[1]

	if err := h.checkVMImageAccess(ctx, userInfo, imageNS, imageName); err != nil {
		return err
	}

	vmImage, err := h.vmImageCache.Get(imageNS, imageName)
	if err != nil {
		return err
	}

	storageSize, err := util.GetImageDiskSizeQuantity(vmImage)
	if err != nil {
		return err
	}

	newPvc := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: names.SimpleNameGenerator.GenerateName(fmt.Sprintf("%s-%s-", name, input.DeviceName)),
			Annotations: map[string]string{
				util.AnnotationImageID: input.ImageName,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			VolumeMode:  ptr.To(corev1.PersistentVolumeBlock),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: *storageSize,
				},
			},
			StorageClassName: &vmImage.Status.StorageClassName,
		},
	}
	newVol := kubevirtv1.Volume{
		Name: input.DeviceName,
		VolumeSource: kubevirtv1.VolumeSource{
			PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
				PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: newPvc.Name,
				},
				Hotpluggable: true,
			},
		},
	}

	err = appendVolumeClaimTemplatesFromVMAnnotation(vmCopy, newPvc)
	if err != nil {
		return err
	}
	vmCopy.Spec.Template.Spec.Volumes = append(vmCopy.Spec.Template.Spec.Volumes, newVol)
	_, err = h.vmClient.Update(vmCopy)
	return err
}

func (h *vmActionHandler) checkVMImageAccess(ctx context.Context, userInfo k8suser.Info, namespace, name string) error {
	if h.clientSet == nil {
		return apierror.NewAPIError(validation.ServerError, "Kubernetes client is not configured")
	}

	allowed, err := util.CheckObjectAccess(ctx, util.ResourceAccessCheck{
		SAR:       h.clientSet.AuthorizationV1().SubjectAccessReviews(),
		Username:  userInfo.GetName(),
		Groups:    userInfo.GetGroups(),
		Verb:      util.VerbGet,
		GVR:       util.VirtualMachineImageGVR,
		Namespace: namespace,
		Name:      name,
	})
	if err != nil {
		return apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to check access to image %s/%s: %v", namespace, name, err))
	}
	if !allowed {
		return apierror.NewAPIError(validation.PermissionDenied, fmt.Sprintf("user %q is not allowed to access image %s/%s", userInfo.GetName(), namespace, name))
	}

	return nil
}

func (h *vmActionHandler) ejectCdRomVolume(name, namespace string, input EjectCdRomVolumeActionInput) error {
	var toRemoveClaimNames []string
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		toRemoveClaimNames, err = h.removeCdRomVolumeFromVM(name, namespace, input)
		return err
	}); err != nil {
		return err
	}

	// The PVC deletion must stay outside the VM retry above. At this point
	// the VM update has already succeeded, so re-running it would find no
	// volume to remove and silently leave the PVC behind.
	// The PVC validating webhook rejects the deletion with a conflict as
	// long as its own VM cache still sees the volume attached, so retry with
	// a backoff to give that cache time to catch up with the VM update.
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		for _, claimName := range toRemoveClaimNames {
			if err := h.pvcClient.Delete(namespace, claimName, &metav1.DeleteOptions{}); err != nil {
				if !apierrors.IsNotFound(err) {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		// The CD-ROM is already ejected and a repeated eject can not find the
		// PVC anymore, so tell the caller which PVC has to be removed manually.
		return fmt.Errorf("the CD-ROM %s was ejected from the VM %s, but the PVC(s) %s could not be deleted, please delete them manually: %w",
			input.DeviceName, util.NamespacedName(namespace, name), strings.Join(toRemoveClaimNames, ", "), err)
	}
	return nil
}

// removeCdRomVolumeFromVM removes the volume of the given SATA CD-ROM device
// from the VM and returns the names of the PVCs that backed it.
func (h *vmActionHandler) removeCdRomVolumeFromVM(name, namespace string, input EjectCdRomVolumeActionInput) ([]string, error) {
	// Read the live object, the cache may hold a stale resourceVersion
	// which makes the update below fail with a conflict on every retry.
	vm, err := h.vmClient.Get(namespace, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	if !virtualmachine.HasDiskSataCdRomWithName(vm, input.DeviceName) {
		return nil, apierror.NewAPIError(validation.InvalidBodyContent, fmt.Errorf("can not find the SATA CD-ROM device %s from the VM %s/%s", input.DeviceName, vm.Namespace, vm.Name).Error())
	}

	vmCopy := vm.DeepCopy()

	volumes := make([]kubevirtv1.Volume, 0, len(vm.Spec.Template.Spec.Volumes))
	toRemoveClaimNames := make([]string, 0, 1)
	for _, vol := range vm.Spec.Template.Spec.Volumes {
		if input.DeviceName != vol.Name {
			volumes = append(volumes, vol)
			continue
		}
		if vol.VolumeSource.PersistentVolumeClaim != nil {
			toRemoveClaimNames = append(toRemoveClaimNames, vol.VolumeSource.PersistentVolumeClaim.ClaimName)
		}
	}

	if err := removeVolumeClaimTemplatesFromVMAnnotation(vmCopy, toRemoveClaimNames); err != nil {
		return nil, err
	}

	vmCopy.Spec.Template.Spec.Volumes = volumes
	if _, err = h.vmClient.Update(vmCopy); err != nil {
		return nil, err
	}

	return toRemoveClaimNames, nil
}

func (h *vmActionHandler) startPreCheck(namespace, name string) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	for _, volume := range vm.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			pvcName := volume.PersistentVolumeClaim.PersistentVolumeClaimVolumeSource.ClaimName
			pvcNamespace := vm.Namespace
			pvc, err := h.pvcCache.Get(pvcNamespace, pvcName)
			if err != nil {
				return err
			}
			if volumeapi.IsResizing(pvc, h.storageClassCache) {
				return fmt.Errorf("can not start the VM %s/%s which has a resizing volume %s/%s", vm.Namespace, vm.Name, pvcNamespace, pvcName)
			}
		}
	}

	return nil
}

func (h *vmActionHandler) subresourceOperate(ctx context.Context, resource, namespace, name, subresourece string) error {
	switch subresourece {
	case startVM:
		if err := h.startPreCheck(namespace, name); err != nil {
			return err
		}
	}

	return h.virtSubresourceRestClient.Put().Namespace(namespace).Resource(resource).SubResource(subresourece).Name(name).Do(ctx).Error()
}

func (h *vmActionHandler) stopVM(namespace, name string) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return fmt.Errorf("failed to get virtual machine %s/%s: %v", namespace, name, err)
	}

	vmCopy := vm.DeepCopy()
	runStrategy := kubevirtv1.RunStrategyHalted
	vmCopy.Spec.RunStrategy = &runStrategy
	if !reflect.DeepEqual(vm, vmCopy) {
		_, err = h.vmClient.Update(vmCopy)
		return err
	}
	return nil
}

func appendVolumeClaimTemplatesFromVMAnnotation(vm *kubevirtv1.VirtualMachine, pvc corev1.PersistentVolumeClaim) error {
	volumeClaimTemplatesStr, ok := vm.Annotations[util.AnnotationVolumeClaimTemplates]
	if !ok {
		return nil
	}
	entries, err := util.UnmarshalVolumeClaimTemplates(volumeClaimTemplatesStr)
	if err != nil {
		return err
	}

	entries = append(entries, util.VolumeClaimTemplateEntry{PersistentVolumeClaim: pvc})
	data, err := util.MarshalVolumeClaimTemplates(entries)
	if err != nil {
		return err
	}
	vm.Annotations[util.AnnotationVolumeClaimTemplates] = data
	return nil
}

func removeVolumeClaimTemplatesFromVMAnnotation(vm *kubevirtv1.VirtualMachine, toRemoveDiskNames []string) error {
	volumeClaimTemplatesStr, ok := vm.Annotations[util.AnnotationVolumeClaimTemplates]
	if !ok {
		return nil
	}
	entries, err := util.UnmarshalVolumeClaimTemplates(volumeClaimTemplatesStr)
	if err != nil {
		return err
	}
	var toUpdate []util.VolumeClaimTemplateEntry
	for _, entry := range entries {
		if !slice.ContainsString(toRemoveDiskNames, entry.Name) {
			toUpdate = append(toUpdate, entry)
		}
	}
	data, err := util.MarshalVolumeClaimTemplates(toUpdate)
	if err != nil {
		return err
	}
	vm.Annotations[util.AnnotationVolumeClaimTemplates] = data
	return nil
}

func (h *vmActionHandler) migrate(ctx context.Context, namespace, vmName string, nodeName string) error {
	vmi, err := h.vmiCache.Get(namespace, vmName)
	if err != nil {
		return err
	}
	if !vmi.IsRunning() {
		return errors.New("The VM is not in running state")
	}
	if !isReady(vmi) {
		return errors.New("Can't migrate the VM, the VM is not in ready status")
	}

	if err := virtualmachineinstance.ValidateVMMigratable(vmi); err != nil {
		return err
	}

	if ok, err := h.isMigratableNode(nodeName, vmi); err != nil {
		return fmt.Errorf("can't migrate the VM to the node %s: %s", nodeName, err.Error())
	} else if !ok {
		return errors.New("The target node is non-migratable")
	}

	kubevirt, err := h.kubevirtCache.Get(util.HarvesterSystemNamespaceName, util.KubeVirtObjectName)
	if err != nil {
		return err
	}
	isKubeVirtReady := false
	for _, condition := range kubevirt.Status.Conditions {
		if condition.Type == kubevirtv1.KubeVirtConditionAvailable {
			if condition.Reason == kubevirtutil.ConditionReasonDeploymentReady {
				isKubeVirtReady = condition.Status == corev1.ConditionTrue
			}
			break
		}
	}
	if !isKubeVirtReady {
		return errors.New("KubeVirt is not ready")
	}

	vmim := &kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: vmName + "-",
			Namespace:    namespace,
		},
		Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
			VMIName: vmName,
		},
	}
	if nodeName != "" {
		// check node name is valid
		if nodeName == vmi.Status.NodeName {
			return apierror.NewAPIError(validation.InvalidBodyContent, "The VM is currently running on the target node")
		}

		// set vmi node selector before starting the migration
		toUpdateVmi := vmi.DeepCopy()
		if toUpdateVmi.Annotations == nil {
			toUpdateVmi.Annotations = make(map[string]string)
		}
		toUpdateVmi.Annotations[util.AnnotationMigrationTarget] = nodeName

		if err := util.VirtClientUpdateVmi(ctx, h.virtRestClient, h.namespace, namespace, vmName, toUpdateVmi); err != nil {
			logrus.Errorf("failed to update vmi %s/%s with migration target %s: %v", namespace, vmName, nodeName, err)
			return err
		}

		vmim.Spec.AddedNodeSelector = map[string]string{
			corev1.LabelHostname: nodeName,
		}
	}

	vmimc, err := h.vmimClient.Create(vmim)
	if err != nil {
		logrus.Infof("start migration of vm %s/%s to node %s but fail to create vmim %s", namespace, vmName, nodeName, err.Error())
		return err
	}
	logrus.Infof("start migration of vm %s/%s to node %s, vmim %s", namespace, vmName, nodeName, vmimc.Name)
	return nil
}

func (h *vmActionHandler) isMigratableNode(targetNode string, vmi *kubevirtv1.VirtualMachineInstance) (bool, error) {
	if targetNode == "" {
		return true, nil
	}

	nodes, err := h.findMigratableNodesByVMI(vmi)
	if err != nil {
		return false, err
	}

	if len(nodes) == 0 {
		return false, errors.New("no matching migratable nodes found")
	}

	return slice.ContainsString(nodes, targetNode), nil
}

func (h *vmActionHandler) abortMigration(namespace, name string) error {
	vmi, err := h.vmiCache.Get(namespace, name)
	if err != nil {
		return err
	}
	if !canAbortMigrate(vmi) {
		return errors.New("The VM is not in migrating state")
	}

	vmims, err := h.vmimCache.List(namespace, labels.Everything())
	if err != nil {
		return err
	}
	migrationUID := getMigrationUID(vmi)
	for _, vmim := range vmims {
		if migrationUID == string(vmim.UID) {
			if !isVmimAbortable(vmim) {
				return fmt.Errorf("cannot abort the migration as it is in %q phase", vmim.Status.Phase)
			}
			// Migration is aborted by deleting the VMIM object
			logrus.Infof("abort migration of vm %s/%s, delete vmim %s", namespace, name, vmim.Name)
			if err := h.vmimClient.Delete(namespace, vmim.Name, &metav1.DeleteOptions{}); err != nil {
				return err
			}
		}
	}
	return nil
}

func isVmimAbortable(vmim *kubevirtv1.VirtualMachineInstanceMigration) bool {
	switch vmim.Status.Phase {
	case kubevirtv1.MigrationPhaseUnset,
		kubevirtv1.MigrationPending,
		kubevirtv1.MigrationScheduling,
		kubevirtv1.MigrationScheduled,
		kubevirtv1.MigrationPreparingTarget,
		kubevirtv1.MigrationTargetReady,
		kubevirtv1.MigrationRunning:
		return true
	default:
		return false
	}
}

func (h *vmActionHandler) findMigratableNodes(rw http.ResponseWriter, namespace, name string) error {
	vmi, err := h.vmiCache.Get(namespace, name)
	if err != nil {
		return err
	}

	if err := virtualmachineinstance.ValidateVMMigratable(vmi); err != nil {
		return err
	}

	nodes, err := h.findMigratableNodesByVMI(vmi)
	if err != nil {
		return err
	}
	resp := FindMigratableNodesOutput{
		Nodes: nodes,
	}

	util.ResponseOKWithBody(rw, resp)
	return nil
}

func (h *vmActionHandler) findMigratableNodesByVMI(vmi *kubevirtv1.VirtualMachineInstance) ([]string, error) {
	required, err := h.getMigrationTargetNodeAffinity(vmi)
	if err != nil {
		return nil, err
	}

	nodes, err := h.nodeCache.List(labels.Everything())
	if err != nil || len(nodes) == 0 {
		return nil, err
	}

	// ignore the node where the VM is running
	migratableNodes := make([]string, 0, len(nodes)-1)
	for _, node := range nodes {
		if vmi.Status.NodeName == node.Name {
			continue
		}

		if isDrained(node) {
			continue
		}

		match, err := required.Match(node)
		if err != nil {
			return nil, fmt.Errorf("failed to match node %s against the scheduling rules of VMI %s/%s: %w", node.Name, vmi.Namespace, vmi.Name, err)
		}
		if !match {
			continue
		}

		migratableNodes = append(migratableNodes, node.Name)
	}
	return migratableNodes, nil
}

func isDrained(node *corev1.Node) bool {
	if util.IsMaintenanceModeEngaged(node) {
		return true
	}
	if drainhelper.HasDrainRequest(node) {
		return true
	}
	if node.Spec.Unschedulable {
		return true
	}
	if node.Spec.Taints != nil {
		for _, taint := range node.Spec.Taints {
			if taint.Key == corev1.TaintNodeUnreachable || taint.Key == corev1.TaintNodeUnschedulable {
				return true
			}
		}
	}

	return false
}

// getMigrationTargetNodeAffinity returns the node selector and required node affinity that the
// migration target pod of the VMI gets. KubeVirt renders that pod from the VMI spec, so the user
// defined rules come from the VMI (and include changes applied live with the LiveUpdate rollout
// strategy, which the running pod doesn't have). On top of them, KubeVirt adds rules of its own:
//   - the architecture node selector and the cluster-wide node selectors of the KubeVirt
//     configuration, which the VMI may override;
//   - node labels that KubeVirt generates from the VMI spec, such as the schedulable, CPU model and
//     CPU feature labels, which are taken from the running pod;
//   - required DoesNotExist expressions for forbidden CPU features and for obsolete host models,
//     which are added to every node selector term.
//
// The hostname node selector that the running pod may have from a migration to a selected node,
// and user rules that the running pod still has but the VMI no longer has, are skipped.
func (h *vmActionHandler) getMigrationTargetNodeAffinity(vmi *kubevirtv1.VirtualMachineInstance) (nodeaffinity.RequiredNodeAffinity, error) {
	if vmi == nil {
		return nodeaffinity.GetRequiredNodeAffinity(&corev1.Pod{}), nil
	}

	vmiPod, err := h.getVMIPod(vmi)
	if err != nil {
		return nodeaffinity.RequiredNodeAffinity{}, err
	}

	clusterWideNodeSelectors, err := h.getClusterWideNodeSelectors()
	if err != nil {
		return nodeaffinity.RequiredNodeAffinity{}, err
	}

	nodeSelector := make(map[string]string)
	// KubeVirt drops the architecture selector when cross-architecture virtualization is enabled,
	// so keep it only when the running pod has it.
	if arch := strings.ToLower(vmi.Spec.Architecture); arch != "" && vmiPod.Spec.NodeSelector[corev1.LabelArchStable] == arch {
		nodeSelector[corev1.LabelArchStable] = arch
	}
	maps.Copy(nodeSelector, clusterWideNodeSelectors)
	maps.Copy(nodeSelector, vmi.Spec.NodeSelector)
	for key, value := range vmiPod.Spec.NodeSelector {
		if isKubeVirtGeneratedNodeLabel(vmi, key) {
			nodeSelector[key] = value
		}
	}

	targetPod := &corev1.Pod{
		Spec: corev1.PodSpec{
			NodeSelector: nodeSelector,
			Affinity:     withKubeVirtNodeAffinity(vmi),
		},
	}
	return nodeaffinity.GetRequiredNodeAffinity(targetPod), nil
}

// getClusterWideNodeSelectors returns the node selectors that KubeVirt adds to every
// virt-launcher pod, from spec.configuration.developerConfiguration.nodeSelectors.
func (h *vmActionHandler) getClusterWideNodeSelectors() (map[string]string, error) {
	kubevirt, err := h.kubevirtCache.Get(util.HarvesterSystemNamespaceName, util.KubeVirtObjectName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get the KubeVirt configuration: %w", err)
	}
	if kubevirt.Spec.Configuration.DeveloperConfiguration == nil {
		return nil, nil
	}
	return kubevirt.Spec.Configuration.DeveloperConfiguration.NodeSelectors, nil
}

// withKubeVirtNodeAffinity returns the affinity of the VMI with the required node affinity
// expressions that KubeVirt adds to the virt-launcher pod: a node must not have an obsolete host
// model when the VMI uses the host model, nor any CPU feature that the VMI forbids.
func withKubeVirtNodeAffinity(vmi *kubevirtv1.VirtualMachineInstance) *corev1.Affinity {
	var rejectLabels []string
	cpu := vmi.Spec.Domain.CPU
	if cpu == nil || cpu.Model == "" || cpu.Model == kubevirtv1.CPUModeHostModel {
		rejectLabels = append(rejectLabels, kubevirtv1.NodeHostModelIsObsoleteLabel)
	}
	if cpu != nil {
		for _, feature := range cpu.Features {
			if feature.Policy == "forbid" {
				rejectLabels = append(rejectLabels, kubevirtv1.CPUFeatureLabel+feature.Name)
			}
		}
	}
	if len(rejectLabels) == 0 {
		return vmi.Spec.Affinity
	}

	var requirements []corev1.NodeSelectorRequirement
	for _, label := range rejectLabels {
		requirements = append(requirements, corev1.NodeSelectorRequirement{
			Key:      label,
			Operator: corev1.NodeSelectorOpDoesNotExist,
		})
	}

	affinity := vmi.Spec.Affinity.DeepCopy()
	if affinity == nil {
		affinity = &corev1.Affinity{}
	}
	if affinity.NodeAffinity == nil {
		affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	required := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil || len(required.NodeSelectorTerms) == 0 {
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: requirements}},
		}
		return affinity
	}
	// Node selector terms are ORed, so every term gets the requirements.
	for i := range required.NodeSelectorTerms {
		required.NodeSelectorTerms[i].MatchExpressions = append(required.NodeSelectorTerms[i].MatchExpressions, requirements...)
	}
	return affinity
}

// tscFrequencySchedulingLabel is the prefix of the node selector that KubeVirt adds for a manual
// TSC frequency (the constant is not exported by the KubeVirt API package).
const tscFrequencySchedulingLabel = "scheduling.node.kubevirt.io/tsc-frequency"

// isKubeVirtGeneratedNodeLabel tells whether the key is a node selector that virt-controller
// generates for the virt-launcher pod from the current spec of the VMI. A key under a kubevirt.io
// domain that the user set and later removed from the VMI is not generated, so the running pod may
// still have it but the migration target pod will not.
func isKubeVirtGeneratedNodeLabel(vmi *kubevirtv1.VirtualMachineInstance, key string) bool {
	switch key {
	case kubevirtv1.NodeSchedulable,
		kubevirtv1.RealtimeLabel,
		kubevirtv1.SEVLabel,
		kubevirtv1.SEVESLabel,
		kubevirtv1.SEVSNPLabel,
		kubevirtv1.SecureExecutionLabel,
		kubevirtv1.TDXLabel:
		return true
	case kubevirtv1.CPUManager:
		return vmi.IsCPUDedicated()
	}

	cpu := vmi.Spec.Domain.CPU
	hostModel := cpu == nil || cpu.Model == "" || cpu.Model == kubevirtv1.CPUModeHostModel
	switch {
	case strings.HasPrefix(key, kubevirtv1.SupportedHostModelMigrationCPU):
		// The migration controller adds the host model of the source node to the target pod.
		return hostModel
	case strings.HasPrefix(key, kubevirtv1.CPUModelLabel):
		return cpu != nil && cpu.Model != "" && key == kubevirtv1.CPUModelLabel+cpu.Model
	case strings.HasPrefix(key, kubevirtv1.CPUFeatureLabel):
		if hostModel {
			// The migration controller adds the required features of the host model of the source node.
			return true
		}
		for _, feature := range cpu.Features {
			if (feature.Policy == "" || feature.Policy == "require") && key == kubevirtv1.CPUFeatureLabel+feature.Name {
				return true
			}
		}
		return false
	case strings.HasPrefix(key, kubevirtv1.SupportedMachineTypeLabel):
		machineType := ""
		if vmi.Status.Machine != nil && vmi.Status.Machine.Type != "" {
			machineType = vmi.Status.Machine.Type
		} else if vmi.Spec.Domain.Machine != nil {
			machineType = vmi.Spec.Domain.Machine.Type
		}
		return machineType != "" && key == kubevirtv1.SupportedMachineTypeLabel+machineType
	case strings.HasPrefix(key, kubevirtv1.VMArchLabel):
		return vmi.Spec.Architecture != "" && key == kubevirtv1.VMArchLabel+vmi.Spec.Architecture
	case strings.HasPrefix(key, kubevirtv1.HypervLabel), strings.HasPrefix(key, kubevirtv1.CPUModelVendorLabel):
		// KubeVirt generates these only from the Hyper-V features of the VMI.
		return vmi.Spec.Domain.Features != nil && vmi.Spec.Domain.Features.Hyperv != nil
	case strings.HasPrefix(key, tscFrequencySchedulingLabel):
		// KubeVirt generates this only from the TSC frequency in the topology hints of the VMI.
		return vmi.Status.TopologyHints != nil && vmi.Status.TopologyHints.TSCFrequency != nil
	}
	return false
}

func (h *vmActionHandler) getVMIPod(vmi *kubevirtv1.VirtualMachineInstance) (*corev1.Pod, error) {
	selector := labels.SelectorFromSet(labels.Set{
		kubevirtv1.CreatedByLabel: string(vmi.UID),
	})

	vmiPods, err := h.podCache.List(vmi.Namespace, selector)
	if err != nil {
		return nil, fmt.Errorf("failed to get pods for VMI %s/%s: %w", vmi.Namespace, vmi.Name, err)
	}

	var activePods []*corev1.Pod
	for _, pod := range vmiPods {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			activePods = append(activePods, pod)
		}
	}

	if len(activePods) == 0 {
		return nil, fmt.Errorf("there are no active pods for VMI: %s/%s, migration target cannot be picked unless only 1 pod is active", vmi.Namespace, vmi.Name)
	}
	if len(activePods) > 1 {
		return nil, fmt.Errorf("there are multiple active pods for VMI: %s/%s, migration target can be picked only when at most 1 pod is active", vmi.Namespace, vmi.Name)
	}

	return activePods[0], nil
}

func (h *vmActionHandler) createVMBackup(vmName, vmNamespace string, input BackupInput) error {
	apiGroup := kubevirtv1.SchemeGroupVersion.Group
	backup := &harvesterv1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      input.Name,
			Namespace: vmNamespace,
		},
		Spec: harvesterv1.VirtualMachineBackupSpec{
			Source: corev1.TypedLocalObjectReference{
				APIGroup: &apiGroup,
				Kind:     kubevirtv1.VirtualMachineGroupVersionKind.Kind,
				Name:     vmName,
			},
			Type:             harvesterv1.Backup,
			FsFreezeDeadline: input.FsFreezeDeadline,
		},
	}

	if _, err := h.backupClient.Create(backup); err != nil {
		return fmt.Errorf("failed to create VM backup, error: %s", err.Error())
	}

	return nil
}

func (h *vmActionHandler) restoreBackup(vmName, vmNamespace string, input RestoreInput) error {
	if _, err := h.backupCache.Get(vmNamespace, input.BackupName); err != nil {
		return err
	}

	restore := buildVirtualMachineRestore(vmName, vmNamespace, input)

	_, err := h.restoreClient.Create(restore)
	if err != nil {
		return fmt.Errorf("failed to create restore, error: %v", err)
	}

	return nil
}

func buildVirtualMachineRestore(vmName, vmNamespace string, input RestoreInput) *harvesterv1.VirtualMachineRestore {
	restore := &harvesterv1.VirtualMachineRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      input.Name,
			Namespace: vmNamespace,
		},
		Spec: harvesterv1.VirtualMachineRestoreSpec{
			Target: corev1.TypedLocalObjectReference{
				APIGroup: ptr.To(kubevirtv1.SchemeGroupVersion.Group),
				Kind:     kubevirtv1.VirtualMachineGroupVersionKind.Kind,
				Name:     vmName,
			},
			VirtualMachineBackupNamespace: vmNamespace,
			VirtualMachineBackupName:      input.BackupName,
			NewVM:                         false,
		},
	}

	if input.KeepMacAddress {
		restore.Spec.KeepMacAddress = true
	}

	if input.HaltAfterRestore {
		restore.Spec.HaltAfterRestore = true
	}

	return restore
}

func (h *vmActionHandler) checkBackupTargetConfigured() error {
	targetSetting, err := h.settingCache.Get(settings.BackupTargetSettingName)
	if err == nil && harvesterv1.SettingConfigured.IsTrue(targetSetting) {
		// backup target may be reset to initial/default, the SettingConfigured.IsTrue meets
		target, err := settings.DecodeBackupTarget(targetSetting.Value)
		if err != nil {
			return err
		}
		if !target.IsDefaultBackupTarget() {
			return nil
		}
	}
	return fmt.Errorf("backup target is invalid")
}

func getMigrationUID(vmi *kubevirtv1.VirtualMachineInstance) string {
	if vmi.Annotations[util.AnnotationMigrationUID] != "" {
		return vmi.Annotations[util.AnnotationMigrationUID]
	} else if vmi.Status.MigrationState != nil {
		return string(vmi.Status.MigrationState.MigrationUID)
	}
	return ""
}

// Since the LH volume creation and replica scheduling are asynchronous
// Even the CreateVolume csi call success, the replica scheduling may still fail
// However for the sc with VolumeBindingMode is Immediate
// we could check annotation for corresponding error if it exists
func (h *vmActionHandler) checkAttachable(pvc *corev1.PersistentVolumeClaim) error {
	// Even Harvester specify default StorageClass,
	// we check the sc existence for robustness
	if pvc.Spec.StorageClassName == nil {
		return fmt.Errorf("volme %v with empty StorageClass is not permitted", pvc.Name)
	}

	sc, err := h.storageClassCache.Get(*pvc.Spec.StorageClassName)
	if err != nil {
		return err
	}

	if sc.VolumeBindingMode == nil {
		logrus.Infof("volme %v not specify VolumeBindingMode", pvc.Name)
		return nil
	}

	if *sc.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
		return nil
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		return fmt.Errorf("volme %v not bound yet", pvc.Name)
	}

	pv, err := h.pvCache.Get(pvc.Spec.VolumeName)
	if err != nil {
		return err
	}

	//Even the volume is in degrade mode, it still could be attached
	scheduleErrAnno := pv.Annotations[longhorntypes.PVAnnotationLonghornVolumeSchedulingError]
	if scheduleErrAnno != "" && scheduleErrAnno != longhorn.ErrorReplicaScheduleSchedulingFailed {
		return fmt.Errorf("volme %v with error %v", pvc.Name, scheduleErrAnno)
	}

	return nil
}

// addVolume add a hotplug volume with given volume source and disk name.
// name -> VM name, namespace -> VM namespace, input.VolumeSourceName -> PVC name
func (h *vmActionHandler) addVolume(ctx context.Context, namespace, name string, input AddVolumeInput) error {
	// We only permit volume source from existing PersistentVolumeClaim at this moment.
	// KubeVirt won't check PVC existence so we validate it on our own.
	pvc, err := h.pvcCache.Get(namespace, input.VolumeSourceName)
	if err != nil {
		return err
	}

	if err := h.checkAttachable(pvc); err != nil {
		return err
	}

	if err := virtualmachine.CheckBlockRWXVolumeForVM(h.pvcCache, h.storageClassCache, h.vmCache, namespace, input.VolumeSourceName, namespace, name); err != nil {
		return err
	}

	if input.Shareable {
		if err := virtualmachine.CheckShareableVolume(h.pvcCache, h.storageClassCache, namespace, input.VolumeSourceName); err != nil {
			return err
		}
	}

	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	vmCopy := vm.DeepCopy()

	// Restrict the flexibility of disk options here but future extension may be possible.
	newDisk := kubevirtv1.Disk{
		Name: input.DiskName,
		DiskDevice: kubevirtv1.DiskDevice{
			Disk: &kubevirtv1.DiskTarget{
				// https://kubevirt.io/user-guide/storage/hotplug_volumes/#supported-disk-busses
				Bus: "scsi",
			},
		},
	}
	if input.Shareable {
		newDisk.Shareable = ptr.To(true)
	}
	newVol := kubevirtv1.Volume{
		Name: input.DiskName,
		VolumeSource: kubevirtv1.VolumeSource{
			PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
				PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvc.Name,
				},
				Hotpluggable: true,
			},
		},
	}
	vmCopy.Spec.Template.Spec.Domain.Devices.Disks = append(vmCopy.Spec.Template.Spec.Domain.Devices.Disks, newDisk)
	vmCopy.Spec.Template.Spec.Volumes = append(vmCopy.Spec.Template.Spec.Volumes, newVol)

	volumeClaimTemplate := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: pvc.Name,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      pvc.Spec.AccessModes,
			Resources:        pvc.Spec.Resources,
			VolumeMode:       pvc.Spec.VolumeMode,
			StorageClassName: pvc.Spec.StorageClassName,
		},
	}
	err = appendVolumeClaimTemplatesFromVMAnnotation(vmCopy, volumeClaimTemplate)
	if err != nil {
		return err
	}

	_, err = h.vmClient.Update(vmCopy)
	return err
}

// removeVolume remove a hotplug volume by its disk name
func (h *vmActionHandler) removeVolume(ctx context.Context, namespace, name string, input RemoveVolumeInput) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	oldDisks := vm.Spec.Template.Spec.Domain.Devices.Disks
	newDisks := make([]kubevirtv1.Disk, 0, len(oldDisks))
	for _, disk := range oldDisks {
		if disk.Name != input.DiskName {
			newDisks = append(newDisks, disk)
		}
	}
	if len(oldDisks) == len(newDisks) {
		return fmt.Errorf("disk `%s` not found in virtual machine `%s/%s`", input.DiskName, namespace, name)
	}

	oldVolumes := vm.Spec.Template.Spec.Volumes
	newVolumes := make([]kubevirtv1.Volume, 0, len(oldVolumes))
	toRemoveClaimNames := make([]string, 0, 1)
	for _, vol := range oldVolumes {
		if vol.Name != input.DiskName {
			newVolumes = append(newVolumes, vol)
			continue
		}
		if vol.VolumeSource.PersistentVolumeClaim != nil {
			toRemoveClaimNames = append(toRemoveClaimNames, vol.VolumeSource.PersistentVolumeClaim.ClaimName)
		}
	}

	vmCopy := vm.DeepCopy()
	vmCopy.Spec.Template.Spec.Domain.Devices.Disks = newDisks
	vmCopy.Spec.Template.Spec.Volumes = newVolumes

	if err := removeVolumeClaimTemplatesFromVMAnnotation(vmCopy, toRemoveClaimNames); err != nil {
		return err
	}

	_, err = h.vmClient.Update(vmCopy)
	return err
}

func (h *vmActionHandler) getVmNetwork(name, vmNamespaceFallback string) (*cniv1.NetworkAttachmentDefinition, error) {
	nadNamespacedName := kubevirtmultus.NetAttachDefNamespacedName(vmNamespaceFallback, name)
	nad, err := h.nadCache.Get(nadNamespacedName.Namespace, nadNamespacedName.Name)
	if err != nil {
		return nil, err
	}
	return nad, nil
}

func isVmNetworkHotpluggable(nad *cniv1.NetworkAttachmentDefinition) (bool, error) {
	if nad.DeletionTimestamp != nil {
		return false, nil
	}

	// nads created by system are not hotpluggable
	// they were used for special cases, like migration network or storage network
	if util.IsNadCreatedBySystem(nad) {
		return false, nil
	}

	conf, err := util.DecodeNadConfigToNetConf(nad)
	if err != nil {
		return false, err
	}

	if !conf.IsBridgeCNI() {
		return false, nil
	}

	return true, nil
}

// addNic add a hotplug NIC with given interface name and network name.
func (h *vmActionHandler) addNic(ctx context.Context, namespace, name string, input AddNicInput) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	nad, err := h.getVmNetwork(input.NetworkName, namespace)
	if err != nil {
		return err
	}

	ok, err := isVmNetworkHotpluggable(nad)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("network %s is not hot-pluggable", input.NetworkName)
	}

	vmCopy := vm.DeepCopy()

	newIface := kubevirtv1.Interface{
		Name:                   input.InterfaceName,
		MacAddress:             input.MacAddress,
		Model:                  kubevirtv1.VirtIO,
		InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{Bridge: &kubevirtv1.InterfaceBridge{}},
	}
	vmCopy.Spec.Template.Spec.Domain.Devices.Interfaces = append(vmCopy.Spec.Template.Spec.Domain.Devices.Interfaces, newIface)

	newNetwork := kubevirtv1.Network{
		Name:          input.InterfaceName,
		NetworkSource: kubevirtv1.NetworkSource{Multus: &kubevirtv1.MultusNetwork{NetworkName: input.NetworkName}},
	}
	vmCopy.Spec.Template.Spec.Networks = append(vmCopy.Spec.Template.Spec.Networks, newNetwork)

	_, err = h.vmClient.Update(vmCopy)
	if err != nil {
		return err
	}

	logrus.Infof("VM %s/%s has interface %s backed by network %s hot-plugged", namespace, name, input.InterfaceName, input.NetworkName)

	// https://kubevirt.io/user-guide/network/hotplug_interfaces/#migration-based-hotplug
	// Although it's not required to manually migrate the VM as mentioned in the document,
	// we still immediately call the migration here for better UX instead of waiting KubeVirt to discover and reconcile.
	return h.migrate(ctx, namespace, name, "")
}

// removeNic remove a hotplug NIC by its interface name
func (h *vmActionHandler) removeNic(ctx context.Context, namespace, name string, input RemoveNicInput) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	if _, err := virtualmachine.SupportHotUnplugNic(vm); err != nil {
		return err
	}

	vmCopy := vm.DeepCopy()

	found := false
	interfaces := vmCopy.Spec.Template.Spec.Domain.Devices.Interfaces
	for idx := range interfaces {
		if interfaces[idx].Name == input.InterfaceName {
			if ok, _ := virtualmachine.IsInterfaceHotUnpluggable(interfaces[idx]); ok {
				interfaces[idx].State = kubevirtv1.InterfaceStateAbsent
				found = true
				break
			}
			return fmt.Errorf("interface %s is not hot-unpluggable", input.InterfaceName)
		}
	}

	if !found {
		return fmt.Errorf("interface %s doesn't exist", input.InterfaceName)
	}

	_, err = h.vmClient.Update(vmCopy)
	if err != nil {
		return err
	}

	logrus.Infof("VM %s/%s has interface %s hot-unplugged", namespace, name, input.InterfaceName)

	// https://kubevirt.io/user-guide/network/hotplug_interfaces/#migration-based-hotplug
	// Although it's not required to manually migrate the VM as mentioned in the document,
	// we still immediately call the migration here for better UX instead of waiting KubeVirt to discover and reconcile.
	return h.migrate(ctx, namespace, name, "")
}

// findHotunpluggableNics return a list of NIC names that could be hot-unplugged
func (h *vmActionHandler) findHotunpluggableNics(rw http.ResponseWriter, namespace, name string) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	ifaceNames := make([]string, 0)
	if ok, _ := virtualmachine.SupportHotUnplugNic(vm); ok {
		iterfaces := vm.Spec.Template.Spec.Domain.Devices.Interfaces
		for _, iface := range iterfaces {
			if ok, _ := virtualmachine.IsInterfaceHotUnpluggable(iface); ok {
				ifaceNames = append(ifaceNames, iface.Name)
			}
		}
	}
	resp := FindHotunpluggableNicsOutput{
		Interfaces: ifaceNames,
	}

	util.ResponseOKWithBody(rw, resp)
	return nil
}

// cloneVM creates a VM which uses volume cloning from the source VM.
// AnnotationBSCloneStatus signals the clone progress to the UI.
// "cloning" = in progress, "cloned" = done.
func (h *vmActionHandler) cloneVM(name string, namespace string, input CloneInput) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return fmt.Errorf("cannot get vm %s/%s, err: %w", namespace, name, err)
	}
	newVM := getClonedVMYamlFromSourceVM(input, vm)

	newPVCs, secretNameMap, err := h.cloneVolumes(newVM)
	if err != nil {
		return fmt.Errorf("clone volumes error for new vm %s/%s, err %w", newVM.Namespace, newVM.Name, err)
	}
	newEntries := make([]util.VolumeClaimTemplateEntry, len(newPVCs))
	for i, pvc := range newPVCs {
		newEntries[i] = util.VolumeClaimTemplateEntry{PersistentVolumeClaim: pvc}
	}
	newPVCsString, err := util.MarshalVolumeClaimTemplates(newEntries)
	if err != nil {
		return fmt.Errorf("cannot marshal value %+v, err: %w", newEntries, err)
	}

	if backendstorage.IsBackendStorageNeeded(newVM) {
		if err := h.prepareBackendStorageClone(newVM, vm); err != nil {
			return fmt.Errorf("prepare backend storage clone error for new vm %s/%s, err %w", newVM.Namespace, newVM.Name, err)
		}
	}

	newVM.ObjectMeta.Annotations[util.AnnotationVolumeClaimTemplates] = newPVCsString
	if newVM, err = h.vmClient.Create(newVM); err != nil {
		return fmt.Errorf("cannot create new VM %s/%s, err: %w", newVM.Namespace, newVM.Name, err)
	}

	for oldSecretName, newSecretName := range secretNameMap {
		secret, err := h.secretCache.Get(namespace, oldSecretName)
		if err != nil {
			return fmt.Errorf("cannot get secret %s/%s, err: %w", namespace, oldSecretName, err)
		}

		newSecret := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      newSecretName,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: newVM.APIVersion,
						Kind:       newVM.Kind,
						Name:       newVM.Name,
						UID:        newVM.UID,
					},
				},
			},
			Data:       secret.Data,
			StringData: secret.StringData,
			Type:       secret.Type,
		}
		if _, err = h.secretClient.Create(&newSecret); err != nil {
			return fmt.Errorf("cannot create a new secret from %s/%s, err: %w", namespace, oldSecretName, err)
		}
	}
	return nil
}

func (h *vmActionHandler) cloneVolumes(newVM *kubevirtv1.VirtualMachine) ([]corev1.PersistentVolumeClaim, map[string]string, error) {
	var (
		err           error
		newPVCs       []corev1.PersistentVolumeClaim
		secretNameMap = map[string]string{} // sourceVM secret name to newVM secret name
	)

	for i, volume := range newVM.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			var pvc *corev1.PersistentVolumeClaim
			pvc, err = h.pvcCache.Get(newVM.Namespace, volume.PersistentVolumeClaim.ClaimName)
			if err != nil {
				return nil, nil, fmt.Errorf("cannot get pvc %s, err: %w", volume.PersistentVolumeClaim.ClaimName, err)
			}

			annotations := map[string]string{}
			if imageID, ok := pvc.Annotations[util.AnnotationImageID]; ok {
				annotations[util.AnnotationImageID] = imageID
			}
			newPVC := corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   newVM.Namespace,
					Name:        names.SimpleNameGenerator.GenerateName(fmt.Sprintf("%s-%s-", newVM.Name, volume.Name)),
					Annotations: annotations,
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: pvc.Spec.AccessModes,
					DataSource: &corev1.TypedLocalObjectReference{
						Kind: "PersistentVolumeClaim",
						Name: pvc.Name,
					},
					Resources:        pvc.Spec.Resources,
					StorageClassName: pvc.Spec.StorageClassName,
					VolumeMode:       pvc.Spec.VolumeMode,
				},
			}
			newPVCs = append(newPVCs, newPVC)
			volume.PersistentVolumeClaim.ClaimName = newPVC.Name
		} else if volume.CloudInitNoCloud != nil {
			if volume.CloudInitNoCloud.UserDataSecretRef != nil {
				if _, ok := secretNameMap[volume.CloudInitNoCloud.UserDataSecretRef.Name]; !ok {
					secretNameMap[volume.CloudInitNoCloud.UserDataSecretRef.Name] = names.SimpleNameGenerator.GenerateName(fmt.Sprintf("%s-", newVM.Name))
				}
				volume.CloudInitNoCloud.UserDataSecretRef.Name = secretNameMap[volume.CloudInitNoCloud.UserDataSecretRef.Name]
			}
			if volume.CloudInitNoCloud.NetworkDataSecretRef != nil {
				if _, ok := secretNameMap[volume.CloudInitNoCloud.NetworkDataSecretRef.Name]; !ok {
					secretNameMap[volume.CloudInitNoCloud.NetworkDataSecretRef.Name] = names.SimpleNameGenerator.GenerateName(fmt.Sprintf("%s-", newVM.Name))
				}
				volume.CloudInitNoCloud.NetworkDataSecretRef.Name = secretNameMap[volume.CloudInitNoCloud.NetworkDataSecretRef.Name]
			}
		} else if volume.Secret != nil {
			cloneSecretVolume(&volume, secretNameMap)
		} else if volume.ContainerDisk != nil {
			continue
		} else {
			return nil, nil, fmt.Errorf("invalid volume %s, only support PersistentVolumeClaim, CloudInitNoCloud, Secret, and ContainerDisk", volume.Name)
		}
		newVM.Spec.Template.Spec.Volumes[i] = volume
	}
	return newPVCs, secretNameMap, nil
}

func cloneSecretVolume(volume *kubevirtv1.Volume, secretNameMap map[string]string) {
	if _, ok := secretNameMap[volume.Secret.SecretName]; !ok {
		secretNameMap[volume.Secret.SecretName] = names.SimpleNameGenerator.GenerateName("clone-")
	}
	volume.Secret.SecretName = secretNameMap[volume.Secret.SecretName]
}

func (h *vmActionHandler) prepareBackendStorageClone(newVM, sourceVM *kubevirtv1.VirtualMachine) error {
	runStrategy, err := newVM.RunStrategy()
	if err != nil {
		return err
	}

	// Backend storage PVCs are KubeVirt-managed and not tracked in
	// vm.Spec.Template.Spec.Volumes. If the source VM has no current backend
	// storage PVC yet, there is no state to clone and we should fall back to a
	// normal VM clone.
	sourcePVCs, err := h.pvcCache.List(sourceVM.Namespace, labels.SelectorFromSet(labels.Set{
		backendstorage.PVCPrefix: sourceVM.Name,
	}))
	if err != nil {
		return fmt.Errorf("failed to list backend storage PVCs for source VM %s/%s: %w", sourceVM.Namespace, sourceVM.Name, err)
	}

	switch len(sourcePVCs) {
	case 0:
		return nil
	case 1:
		// continue the clone process.
	default:
		return fmt.Errorf("expected exactly 1 backend storage PVC for source VM %s/%s (label %s=%s), got %d", sourceVM.Namespace, sourceVM.Name, backendstorage.PVCPrefix, sourceVM.Name, len(sourcePVCs))
	}

	newVM.Annotations[util.AnnotationBSCloneRunStrategy] = string(runStrategy)
	newVM.Annotations[util.AnnotationBSCloneSourceVM] = sourceVM.Name
	if cloneAction := h.determineCloneAction(newVM); cloneAction != "" {
		newVM.Annotations[util.AnnotationBSCloneActions] = cloneAction
	}
	newVM.Annotations[util.AnnotationBSCloneStartTime] = time.Now().Format(time.RFC3339)

	halted := kubevirtv1.RunStrategyHalted
	newVM.Spec.RunStrategy = &halted
	newVM.Annotations[util.AnnotationBSCloneStatus] = util.CloneInProgress
	return nil
}

// determineCloneAction determines what post-clone action is needed based on the
// clone VM's desired backend storage configuration (EFI/TPM).
// The backend storage PVC is always cloned entirely from the source, but the clone VM
// spec may differ (e.g., user disables EFI or TPM in the clone), requiring cleanup.
//
// [Cases]
// Clone both: needs to rename EFI NVRAM file from source VM.
// Clone TPM only: needs to delete EFI files from cloned PVC.
// Clone EFI only: needs to delete TPM state from cloned PVC.
// Clone CBT only (or no EFI/TPM): no post-clone Job is needed.
func (h *vmActionHandler) determineCloneAction(cloneVM *kubevirtv1.VirtualMachine) string {
	if cloneVM == nil || cloneVM.Spec.Template == nil {
		return ""
	}

	cloneHasEFI := backendstorage.HasPersistentEFI(&cloneVM.Spec.Template.Spec)
	cloneHasTPM := tpm.HasPersistentDevice(&cloneVM.Spec.Template.Spec)

	switch {
	case cloneHasEFI && cloneHasTPM:
		return util.CloneActionRenameEFI
	case cloneHasEFI:
		return util.CloneActionDeleteTPMRenameEFI
	case cloneHasTPM:
		return util.CloneActionDeleteEFI
	default:
		return ""
	}
}

func (h *vmActionHandler) dismissInsufficientResourceQuota(name, namespace string) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return fmt.Errorf("cannot get vm %s/%s, err: %w", namespace, name, err)
	}

	if !canDismissInsufficientResourceQuota(vm) {
		return errors.New("cannot dismiss insufficient resource quota message")
	}

	vmCpy := vm.DeepCopy()
	delete(vmCpy.Annotations, util.AnnotationInsufficientResourceQuota)
	if _, err = h.vmClient.Update(vmCpy); err != nil {
		return fmt.Errorf("failed to update vm %s/%s, error: %v", vm.Namespace, vm.Name, err)
	}
	return nil
}

// removeMacAddresses replaces the mac address of each device interface with an empty string.
// This is because macAddresses are unique, and should not reuse the original's.
func removeMacAddresses(vm *kubevirtv1.VirtualMachine) *kubevirtv1.VirtualMachine {
	sanitizedVM := vm.DeepCopy()
	for index := range sanitizedVM.Spec.Template.Spec.Domain.Devices.Interfaces {
		sanitizedVM.Spec.Template.Spec.Domain.Devices.Interfaces[index].MacAddress = ""
	}
	return sanitizedVM
}

// getSSHKeysFromVMITemplateSpec first checks the given VirtualMachineInstanceTemplateSpec
// for ssh key annotation. If found, it attempts to parse it into a string slice and return
// it.
func getSSHKeysFromVMITemplateSpec(vmitSpec *kubevirtv1.VirtualMachineInstanceTemplateSpec) ([]string, error) {
	if vmitSpec == nil {
		return nil, nil
	}
	annos := vmitSpec.ObjectMeta.Annotations
	if annos == nil {
		return nil, nil
	}
	var sshKeys []string
	if err := json.Unmarshal([]byte(annos[sshAnnotation]), &sshKeys); err != nil {
		return nil, err
	}
	return sshKeys, nil
}

func getTemplateVersionUserDataSecretName(templateVersionName, volumeName string) string {
	return wranglername.SafeConcatName("templateversion", templateVersionName, volumeName, "userdata")
}

func getTemplateVersionNetworkDataSecretName(templateVersionName, volumeName string) string {
	return wranglername.SafeConcatName("templateversion", templateVersionName, volumeName, "networkdata")
}

func getTemplateVersionPvcName(templateVersionName string, diskIndex int) string {
	return wranglername.SafeConcatName("templateversion", templateVersionName, fmt.Sprintf("disk-%d", diskIndex))
}

func getTemplateVersionVMImageName(templateVersionName string, imageIndex int) string {
	return wranglername.SafeConcatName("templateversion", templateVersionName, fmt.Sprintf("image-%d", imageIndex))
}

func getTemplateVersionSSHPublicKeySecretName(templateVersionName string, credentialIndex int) string {
	return wranglername.SafeConcatName("templateversion", templateVersionName, fmt.Sprintf("credential-%d", credentialIndex), "sshpublickey")
}

func getTemplateVersionUserPasswordSecretName(templateVersionName string, credentialIndex int) string {
	return wranglername.SafeConcatName("templateversion", templateVersionName, fmt.Sprintf("credential-%d", credentialIndex), "userpassword")
}

func getClonedVMYamlFromSourceVM(input CloneInput, sourceVM *kubevirtv1.VirtualMachine) *kubevirtv1.VirtualMachine {
	newVM := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        input.TargetVM,
			Namespace:   sourceVM.Namespace,
			Annotations: map[string]string{},
			Labels:      sourceVM.Labels,
		},
		Spec: *sourceVM.Spec.DeepCopy(),
	}
	for _, cloneVMAnnoKey := range cloneVMAnnotationKeys {
		if sourceAnnoValue, keyExist := sourceVM.Annotations[cloneVMAnnoKey]; keyExist {
			newVM.Annotations[cloneVMAnnoKey] = sourceAnnoValue
		}
	}

	runStrategy := kubevirtv1.VirtualMachineRunStrategy(input.RunStrategy)
	if runStrategy != kubevirtv1.RunStrategyUnknown {
		newVM.Spec.RunStrategy = &runStrategy
	}
	newVM.Spec.Template.Spec.Hostname = newVM.Name
	newVM.Spec.Template.ObjectMeta.Labels[builder.LabelKeyVirtualMachineName] = newVM.Name
	for i := range newVM.Spec.Template.Spec.Domain.Devices.Interfaces {
		newVM.Spec.Template.Spec.Domain.Devices.Interfaces[i].MacAddress = ""
	}
	return newVM
}

func (h *vmActionHandler) updateResourceQuota(namespace, name string, input UpdateResourceQuotaInput) error {
	totalSnapshotSizeQuotaQuantity, err := resource.ParseQuantity(input.TotalSnapshotSizeQuota)
	if err != nil {
		return apierror.NewAPIError(validation.InvalidBodyContent, fmt.Sprintf("Failed to parse totalSnapshotSizeQuota: %v", err))
	}
	totalSnapshotSizeQuotaInt64, ok := totalSnapshotSizeQuotaQuantity.AsInt64()
	if !ok {
		return apierror.NewAPIError(validation.InvalidBodyContent, "Failed to parse totalSnapshotSizeQuota as int64")
	}

	resourceQuota, err := h.resourceQuotaClient.Get(namespace, util.DefaultResourceQuotaName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			if totalSnapshotSizeQuotaInt64 == 0 {
				return nil
			}
			resourceQuota = &harvesterv1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
					Name:      util.DefaultResourceQuotaName,
				},
				Spec: harvesterv1.ResourceQuotaSpec{
					SnapshotLimit: harvesterv1.SnapshotLimit{
						VMTotalSnapshotSizeQuota: map[string]int64{
							name: totalSnapshotSizeQuotaInt64,
						},
					},
				},
			}
			_, err = h.resourceQuotaClient.Create(resourceQuota)
			return err
		}
		return err
	}

	resourceQuotaCopy := resourceQuota.DeepCopy()
	if resourceQuotaCopy.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota == nil {
		resourceQuotaCopy.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota = map[string]int64{}
	}
	resourceQuotaCopy.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota[name] = totalSnapshotSizeQuotaInt64
	if !reflect.DeepEqual(resourceQuota, resourceQuotaCopy) {
		_, err = h.resourceQuotaClient.Update(resourceQuotaCopy)
		return err
	}
	return nil
}

func (h *vmActionHandler) deleteResourceQuota(namespace, name string) error {
	resourceQuota, err := h.resourceQuotaClient.Get(namespace, util.DefaultResourceQuotaName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	resourceQuotaCopy := resourceQuota.DeepCopy()
	if resourceQuotaCopy.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota == nil {
		return nil
	}
	delete(resourceQuotaCopy.Spec.SnapshotLimit.VMTotalSnapshotSizeQuota, name)
	if !reflect.DeepEqual(resourceQuota, resourceQuotaCopy) {
		_, err = h.resourceQuotaClient.Update(resourceQuotaCopy)
		return err
	}
	return nil
}

func (h *vmActionHandler) cpuAndMemoryHotplug(namespace, name string, input CPUAndMemoryHotplugInput) error {
	if input.Sockets == 0 && input.Memory == "" {
		return nil
	}

	patchOps := []string{}
	if input.Sockets != 0 {
		patchOps = append(patchOps, fmt.Sprintf(`{"op": "replace", "path": "/spec/template/spec/domain/cpu/sockets", "value": %d}`, input.Sockets))
	}

	if input.Memory != "" {
		memory, err := resource.ParseQuantity(input.Memory)
		if err != nil {
			return fmt.Errorf("failed to parse memory quantity: %v", err)
		}

		patchOps = append(patchOps, fmt.Sprintf(`{"op": "replace", "path": "/spec/template/spec/domain/memory/guest", "value": "%s"}`, memory.String()))
	}

	if len(patchOps) == 0 {
		return nil
	}

	logrus.WithFields(logrus.Fields{
		"namespace": namespace,
		"name":      name,
		"patchOps":  patchOps,
	}).Info("patch cpu and memory hotplug")
	patchData := fmt.Sprintf("[%s]", strings.Join(patchOps, ","))
	_, err := h.vmClient.Patch(namespace, name, k8stypes.JSONPatchType, []byte(patchData))
	return err
}

func (h *vmActionHandler) storageMigration(namespace, name string, input StorageMigrationInput) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	annStr := vm.Annotations[util.AnnotationVolumeClaimTemplates]
	entries, err := util.UnmarshalVolumeClaimTemplates(annStr)
	if err != nil {
		return fmt.Errorf("failed to unmarshal volumeClaimTemplates annotation: %w", err)
	}

	found := false
	for i, entry := range entries {
		if entry.Name == input.SourceVolume {
			entries[i].TargetVolume = input.TargetVolume
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("source volume %s not found in volumeClaimTemplates annotation", input.SourceVolume)
	}

	newAnn, err := util.MarshalVolumeClaimTemplates(entries)
	if err != nil {
		return fmt.Errorf("failed to marshal volumeClaimTemplates annotation: %w", err)
	}

	vmCopy := vm.DeepCopy()
	vmCopy.Annotations[util.AnnotationVolumeClaimTemplates] = newAnn
	_, err = h.vmClient.Update(vmCopy)
	return err
}

func (h *vmActionHandler) cancelStorageMigration(namespace, name string) error {
	vm, err := h.vmCache.Get(namespace, name)
	if err != nil {
		return err
	}

	annStr := vm.Annotations[util.AnnotationVolumeClaimTemplates]
	entries, err := util.UnmarshalVolumeClaimTemplates(annStr)
	if err != nil {
		return fmt.Errorf("failed to unmarshal volumeClaimTemplates annotation: %w", err)
	}

	// Build a map of targetVolume -> sourceVolume from entries that have active migrations
	targetToSource := map[string]string{}
	for i, entry := range entries {
		if entry.TargetVolume != "" {
			targetToSource[entry.TargetVolume] = entry.Name
			entries[i].TargetVolume = ""
		}
	}
	if len(targetToSource) == 0 {
		return fmt.Errorf("no active storage migration found")
	}

	newAnn, err := util.MarshalVolumeClaimTemplates(entries)
	if err != nil {
		return fmt.Errorf("failed to marshal volumeClaimTemplates annotation: %w", err)
	}

	vmCopy := vm.DeepCopy()
	vmCopy.Annotations[util.AnnotationVolumeClaimTemplates] = newAnn

	// Restore VM spec volumes that were swapped to target back to source
	for i, vol := range vmCopy.Spec.Template.Spec.Volumes {
		if vol.PersistentVolumeClaim == nil {
			continue
		}

		sourceName, ok := targetToSource[vol.PersistentVolumeClaim.ClaimName]
		if !ok {
			continue
		}

		vmCopy.Spec.Template.Spec.Volumes[i].VolumeSource = kubevirtv1.VolumeSource{
			PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
				PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: sourceName,
				},
				Hotpluggable: vol.PersistentVolumeClaim.Hotpluggable,
			},
		}
	}

	delete(vmCopy.Annotations, util.AnnotationWaitingStorageMigration)
	vmCopy.Spec.UpdateVolumesStrategy = nil
	if _, err = h.vmClient.Update(vmCopy); err != nil {
		return err
	}
	return nil
}
