package common

import (
	"fmt"
	"net/url"
	"reflect"
	"strings"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctllhv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	"github.com/harvester/harvester/pkg/util"
	werror "github.com/harvester/harvester/pkg/webhook/error"
	"github.com/harvester/harvester/pkg/webhook/indexeres"
	"github.com/harvester/harvester/pkg/webhook/types"
)

const (
	fieldDisplayName = "spec.displayName"
)

type VMIValidator interface {
	GetStatusSC(vmi *v1beta1.VirtualMachineImage) string

	CheckDisplayName(vmi *v1beta1.VirtualMachineImage) error
	CheckUpdateDisplayName(oldVMI, newVMI *v1beta1.VirtualMachineImage) error
	CheckURL(vmi *v1beta1.VirtualMachineImage) error
	CheckImagePVC(request *types.Request, vmi *v1beta1.VirtualMachineImage) error
	CheckPVCInUse(vmi *v1beta1.VirtualMachineImage) error

	IsExportVolume(vmi *v1beta1.VirtualMachineImage) bool

	SCConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error
	SCParametersConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error
	SourceTypeConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error
	PVCConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error
	URLConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error
	SecurityParameterConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error

	VMTemplateVersionOccupation(vmi *v1beta1.VirtualMachineImage) error
	VMBackupOccupation(vmi *v1beta1.VirtualMachineImage) error
	CheckBackingImageName(vmi *v1beta1.VirtualMachineImage) error
}

type vmiValidator struct {
	vmiCache               ctlharvesterv1.VirtualMachineImageCache
	scCache                ctlstoragev1.StorageClassCache
	sar                    authorizationv1client.SubjectAccessReviewInterface
	podCache               ctlcorev1.PodCache
	pvcCache               ctlcorev1.PersistentVolumeClaimCache
	vmTemplateVersionCache ctlharvesterv1.VirtualMachineTemplateVersionCache
	vmBackupCache          ctlharvesterv1.VirtualMachineBackupCache
	biCache                ctllhv1.BackingImageCache
}

func GetVMIValidator(vmiCache ctlharvesterv1.VirtualMachineImageCache,
	scCache ctlstoragev1.StorageClassCache,
	podCache ctlcorev1.PodCache,
	pvcCache ctlcorev1.PersistentVolumeClaimCache,
	vmTemplateVersionCache ctlharvesterv1.VirtualMachineTemplateVersionCache,
	vmBackupCache ctlharvesterv1.VirtualMachineBackupCache,
	biCache ctllhv1.BackingImageCache,
	sar authorizationv1client.SubjectAccessReviewInterface) VMIValidator {
	vmiv := &vmiValidator{
		vmiCache:               vmiCache,
		scCache:                scCache,
		sar:                    sar,
		podCache:               podCache,
		pvcCache:               pvcCache,
		vmTemplateVersionCache: vmTemplateVersionCache,
		vmBackupCache:          vmBackupCache,
		biCache:                biCache,
	}
	vmiv.podCache.AddIndexer(util.IndexPodByPVC, util.IndexPodByPVCFunc)
	vmiv.vmiCache.AddIndexer(util.IndexVMIByBackingImageName, util.IndexVMIByBackingImageNameFunc)
	return vmiv
}

func (v *vmiValidator) GetStatusSC(vmi *v1beta1.VirtualMachineImage) string {
	return vmi.Status.StorageClassName
}

// commonCheckDisplayName performs several validations on the `DisplayName` field.
func (v *vmiValidator) commonCheckDisplayName(vmi *v1beta1.VirtualMachineImage) error {
	if vmi.Spec.DisplayName == "" {
		return werror.NewInvalidError("displayName is required", fieldDisplayName)
	}

	sameDisplayNameImages, err := v.vmiCache.List(vmi.Namespace, labels.SelectorFromSet(map[string]string{
		util.LabelImageDisplayName: vmi.Spec.DisplayName,
	}))
	if err != nil {
		return err
	}
	for _, image := range sameDisplayNameImages {
		if vmi.UID == image.UID {
			continue
		}
		return werror.NewConflict("A resource with the same name exists")
	}

	return nil
}

func (v *vmiValidator) CheckDisplayName(vmi *v1beta1.VirtualMachineImage) error {
	// The `displayName` field is later used as a Kubernetes label value.
	// This check in only performed on new `VirtualMachineImage` resources
	// to do not break existing resources.
	if errs := validation.IsValidLabelValue(vmi.Spec.DisplayName); len(errs) > 0 {
		return werror.NewInvalidError(fmt.Sprintf("displayName is not a valid Kubernetes label value: %s", strings.Join(errs, "; ")), fieldDisplayName)
	}

	return v.commonCheckDisplayName(vmi)
}

func (v *vmiValidator) CheckUpdateDisplayName(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if oldVMI.Spec.DisplayName != newVMI.Spec.DisplayName {
		return werror.NewInvalidError("displayName cannot be modified", fieldDisplayName)
	}

	return v.commonCheckDisplayName(newVMI)
}

func (v *vmiValidator) CheckURL(vmi *v1beta1.VirtualMachineImage) error {
	shouldHaveURL := false
	if vmi.Spec.SourceType == v1beta1.VirtualMachineImageSourceTypeDownload || vmi.Spec.SourceType == v1beta1.VirtualMachineImageSourceTypeRestore {
		shouldHaveURL = true
	}

	if shouldHaveURL {
		if vmi.Spec.URL == "" {
			return werror.NewInvalidError("url is required", "spec.url")
		}

		if _, err := url.Parse(vmi.Spec.URL); err != nil {
			return werror.NewInvalidError(fmt.Sprintf("url is invalid: %s", err.Error()), "spec.url")
		}
		return nil
	}

	// means !shouldHaveURL
	if vmi.Spec.URL != "" {
		return werror.NewInvalidError(fmt.Sprintf(`url should be empty when image source type is "%s"`, vmi.Spec.SourceType), "spec.url")
	}
	return nil
}

// CheckPVCInUse checks if the PVC is in use by any pods, this is only used to CDI backend
func (v *vmiValidator) CheckPVCInUse(vmi *v1beta1.VirtualMachineImage) error {
	if vmi.Spec.Backend != v1beta1.VMIBackendCDI {
		return nil
	}
	index := fmt.Sprintf("%s-%s", vmi.Spec.PVCNamespace, vmi.Spec.PVCName)
	if pods, err := v.podCache.GetByIndex(util.IndexPodByPVC, index); err == nil && len(pods) > 0 {
		podList := []string{}
		for _, pod := range pods {
			indexedPod := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
			podList = append(podList, indexedPod)
		}
		return fmt.Errorf("PVC %s is used by Pods %v, cannot export volume when it's running", vmi.Spec.PVCName, podList)
	}
	return nil
}

func (v *vmiValidator) CheckImagePVC(request *types.Request, vmi *v1beta1.VirtualMachineImage) error {
	if vmi.Spec.SourceType != v1beta1.VirtualMachineImageSourceTypeExportVolume {
		return nil
	}

	if vmi.Spec.PVCNamespace == "" {
		return werror.NewInvalidError(`pvcNamespace is required when image source type is "export-from-volume"`, "spec.pvcNamespace")
	}
	if vmi.Spec.PVCName == "" {
		return werror.NewInvalidError(`pvcName is required when image source type is "export-from-volume"`, "spec.pvcName")
	}

	allowed, err := util.CheckObjectAccess(request.Context, util.ResourceAccessCheck{
		SAR:       v.sar,
		Username:  request.UserInfo.Username,
		Groups:    request.UserInfo.Groups,
		Verb:      util.VerbGet,
		GVR:       util.PVCGVR,
		Namespace: vmi.Spec.PVCNamespace,
		Name:      vmi.Spec.PVCName,
	})
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("failed to check user permission for pvc %s/%s: %v", vmi.Spec.PVCNamespace, vmi.Spec.PVCName, err))
	}
	if !allowed {
		return werror.NewForbidden(fmt.Sprintf("user %q is not authorized to access PVC %s/%s", request.UserInfo.Username, vmi.Spec.PVCNamespace, vmi.Spec.PVCName), "")
	}

	_, err = v.pvcCache.Get(vmi.Spec.PVCNamespace, vmi.Spec.PVCName)
	if err != nil {
		message := fmt.Sprintf("failed to get pvc %s/%s, error: %s", vmi.Spec.PVCName, vmi.Spec.PVCNamespace, err.Error())
		return werror.NewInvalidError(message, "")
	}

	return nil
}

func (v *vmiValidator) IsExportVolume(vmi *v1beta1.VirtualMachineImage) bool {
	return vmi.Spec.SourceType == v1beta1.VirtualMachineImageSourceTypeExportVolume
}

func (v *vmiValidator) SCParametersConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if !reflect.DeepEqual(oldVMI.Spec.StorageClassParameters, newVMI.Spec.StorageClassParameters) {
		return werror.NewInvalidError("storageClassParameters of the VM Image cannot be modified", "spec.storageClassParameters")
	}
	return nil
}

func (v *vmiValidator) SourceTypeConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if oldVMI.Spec.SourceType != newVMI.Spec.SourceType {
		return werror.NewInvalidError("sourceType cannot be modified", "spec.sourceType")
	}
	return nil
}

func (v *vmiValidator) PVCConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if oldVMI.Spec.PVCNamespace != newVMI.Spec.PVCNamespace {
		return werror.NewInvalidError("pvcNamespace cannot be modified", "spec.pvcNamespace")
	}

	if oldVMI.Spec.PVCName != newVMI.Spec.PVCName {
		return werror.NewInvalidError("pvcName cannot be modified", "spec.pvcName")
	}

	return nil
}

func (v *vmiValidator) URLConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if oldVMI.Spec.URL != newVMI.Spec.URL {
		return werror.NewInvalidError("url cannot be modified", "spec.url")
	}
	return nil
}

func (v *vmiValidator) SecurityParameterConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if !reflect.DeepEqual(oldVMI.Spec.SecurityParameters, newVMI.Spec.SecurityParameters) {
		return werror.NewInvalidError("securityParameters cannot be modified", "spec.securityParameters")
	}
	return nil
}

func (v *vmiValidator) VMTemplateVersionOccupation(vmi *v1beta1.VirtualMachineImage) error {
	for _, ownerRef := range vmi.GetOwnerReferences() {
		if ownerRef.Kind == "VirtualMachineTemplateVersion" {
			_, err := v.vmTemplateVersionCache.Get(vmi.Namespace, ownerRef.Name)
			if err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return werror.NewInternalError(err.Error())
			}
			message := fmt.Sprintf("Cannot delete image %s/%s: being used by VMTemplateVersion %s", vmi.Namespace, vmi.Spec.DisplayName, ownerRef.Name)
			return werror.NewInvalidError(message, "")
		}
	}
	return nil
}

func (v *vmiValidator) VMBackupOccupation(vmi *v1beta1.VirtualMachineImage) error {
	vmBackups, err := v.vmBackupCache.GetByIndex(indexeres.VMBackupByStorageClassNameIndex, vmi.Status.StorageClassName)
	if err != nil {
		message := fmt.Sprintf("Failed to get VMBackups by storageClassName %s: %v", vmi.Status.StorageClassName, err)
		return werror.NewInternalError(message)
	}

	if len(vmBackups) > 0 {
		vmBackupNamespaceAndNames := []string{}
		for _, vmBackup := range vmBackups {
			vmBackupNamespaceAndNames = append(vmBackupNamespaceAndNames, fmt.Sprintf("%s/%s", vmBackup.Namespace, vmBackup.Name))
		}
		return werror.NewInvalidError(fmt.Sprintf("Cannot delete image %s/%s: being used by VMBackups %s", vmi.Namespace, vmi.Spec.DisplayName, strings.Join(vmBackupNamespaceAndNames, ",")), "")
	}
	return nil
}

func scConsistencyCreation(newVMI *v1beta1.VirtualMachineImage) error {
	scInAnnotations := ""
	if v, find := newVMI.Annotations[util.AnnotationStorageClassName]; find {
		scInAnnotations = v
	}
	if scInAnnotations != "" && newVMI.Spec.TargetStorageClassName != "" && scInAnnotations != newVMI.Spec.TargetStorageClassName {
		return werror.NewInvalidError("storageClassName should keep the consistency", "spec.targetStorageClassName")
	}

	return nil
}

func (v *vmiValidator) SCConsistency(oldVMI, newVMI *v1beta1.VirtualMachineImage) error {
	if oldVMI == nil {
		return scConsistencyCreation(newVMI)
	}
	oldSCInAnnotations := ""
	if v, find := oldVMI.Annotations[util.AnnotationStorageClassName]; find {
		oldSCInAnnotations = v
	}

	// we should leave the capability to add the StorageClassName if previously it was empty
	if oldSCInAnnotations == "" && oldVMI.Spec.TargetStorageClassName == "" {
		return nil
	}

	if oldSCInAnnotations != "" {
		if v, find := newVMI.Annotations[util.AnnotationStorageClassName]; find {
			if oldSCInAnnotations != v {
				return werror.NewInvalidError("storageClassName cannot be modified", "metadata.annotations[harvesterhci.io/storageClassName]")
			}
		} else {
			return werror.NewInvalidError("storageClassName cannot be modified", "metadata.annotations[harvesterhci.io/storageClassName]")
		}
	}

	if oldVMI.Spec.TargetStorageClassName != "" {
		if oldVMI.Spec.TargetStorageClassName != newVMI.Spec.TargetStorageClassName {
			return werror.NewInvalidError("storageClassName cannot be modified", "spec.targetStorageClassName")
		}
	}

	// Only check consistency if these two fields are not empty
	if oldSCInAnnotations != "" && newVMI.Spec.TargetStorageClassName != "" && oldSCInAnnotations != newVMI.Spec.TargetStorageClassName {
		return werror.NewInvalidError("storageClassName cannot be modified", "spec.targetStorageClassName")
	}
	return nil
}

// CheckBackingImageName checks that spec.backingImageName is not in use yet. The
// name is used for both the backing image and the storage class, so it must not be
//   - the spec.backingImageName of another VirtualMachineImage, whose backing image
//     and storage class may not have been created yet
//   - the name of a backing image of another VirtualMachineImage
//   - the name of an existing storage class
func (v *vmiValidator) CheckBackingImageName(vmi *v1beta1.VirtualMachineImage) error {
	if vmi.Spec.BackingImageName == "" {
		return nil
	}

	vmiObjs, err := v.vmiCache.GetByIndex(util.IndexVMIByBackingImageName, vmi.Spec.BackingImageName)
	if err != nil {
		return err
	}
	if len(vmiObjs) > 0 {
		return werror.NewInvalidError(fmt.Sprintf("storageClassName is already referred by another VirtualMachineImage: %v", vmiObjs[0].Name), "spec.backingImageName")
	}

	// VirtualMachineImages without spec.backingImageName are not in the index
	// above, so look for the backing image itself.
	bi, err := v.biCache.Get(util.LonghornSystemNamespaceName, vmi.Spec.BackingImageName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && !util.IsBackingImageOwnedBy(bi, vmi) {
		return werror.NewInvalidError(fmt.Sprintf("backing image %q already exists and does not belong to this image, please choose a different backingImageName", vmi.Spec.BackingImageName), "spec.backingImageName")
	}

	// check if StorageClass referred to by BackingImageName already exists
	// return error if that is the case
	_, err = v.scCache.Get(vmi.Spec.BackingImageName)

	if err != nil {
		if apierrors.IsNotFound(err) {
			// StorageClass does not exist, return nil
			return nil
		}
		return err
	}

	return werror.NewInvalidError(fmt.Sprintf("storageClassName already exists: %v", vmi.Spec.BackingImageName), "spec.backingImageName")
}
