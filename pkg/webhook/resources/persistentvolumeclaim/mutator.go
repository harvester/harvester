package persistentvolumeclaim

import (
	"fmt"
	"math"

	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/sirupsen/logrus"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"kubevirt.io/kubevirt/pkg/apimachinery/patch"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
	werror "github.com/harvester/harvester/pkg/webhook/error"
	"github.com/harvester/harvester/pkg/webhook/types"
)

const (
	lvmSectorBytes      int64 = 512
	storageRequestField       = "spec.resources.requests.storage"
)

func NewMutator(scCache ctlstoragev1.StorageClassCache,
	imageCache ctlharvesterv1.VirtualMachineImageCache) types.Mutator {
	return &pvcMutator{
		scCache:      scCache,
		vmImageCache: imageCache,
	}
}

type pvcMutator struct {
	types.DefaultMutator
	scCache      ctlstoragev1.StorageClassCache
	vmImageCache ctlharvesterv1.VirtualMachineImageCache
}

func (m *pvcMutator) Resource() types.Resource {
	return types.Resource{
		Names:      []string{"persistentvolumeclaims"},
		Scope:      admissionregv1.NamespacedScope,
		APIGroup:   corev1.SchemeGroupVersion.Group,
		APIVersion: corev1.SchemeGroupVersion.Version,
		ObjectType: &corev1.PersistentVolumeClaim{},
		OperationTypes: []admissionregv1.OperationType{
			admissionregv1.Create,
			admissionregv1.Update,
		},
	}
}

func (m *pvcMutator) Create(_ *types.Request, newObj runtime.Object) (types.PatchOps, error) {
	pvc := newObj.(*corev1.PersistentVolumeClaim)

	logrus.Debugf("create PVC %s/%s with mutator", pvc.Namespace, pvc.Name)

	patches := patch.New()
	if err := m.patchGoldenImageAnnotation(pvc, patches); err != nil {
		return nil, err
	}
	if err := m.alignLVMRequest(nil, pvc, patches); err != nil {
		return nil, err
	}
	return patches.ToSlice()
}

func (m *pvcMutator) Update(_ *types.Request, oldObj, newObj runtime.Object) (types.PatchOps, error) {
	oldPVC := oldObj.(*corev1.PersistentVolumeClaim)
	newPVC := newObj.(*corev1.PersistentVolumeClaim)
	oldSize := oldPVC.Spec.Resources.Requests.Storage()
	newSize := newPVC.Spec.Resources.Requests.Storage()
	if newSize.Equal(*oldSize) {
		return nil, nil
	}

	patches := patch.New()
	if err := m.alignLVMRequest(oldPVC, newPVC, patches); err != nil {
		return nil, err
	}
	return patches.ToSlice()
}

func (m *pvcMutator) patchGoldenImageAnnotation(pvc *corev1.PersistentVolumeClaim, patches *patch.PatchSet) error {
	if pvc.Annotations[util.AnnotationGoldenImage] == "true" {
		return nil
	}
	imgObj, err := m.vmImageCache.Get(pvc.Namespace, pvc.Name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if imgObj.Spec.Backend == v1beta1.VMIBackendBackingImage {
		return nil
	}

	if len(pvc.Annotations) == 0 {
		patches.AddOption(patch.WithAdd("/metadata/annotations", map[string]string{util.AnnotationGoldenImage: "true"}))
		return nil
	}
	path := "/metadata/annotations/" + patch.EscapeJSONPointer(util.AnnotationGoldenImage)
	patches.AddOption(patch.WithAdd(path, "true"))
	return nil
}

func (m *pvcMutator) alignLVMRequest(oldPVC, pvc *corev1.PersistentVolumeClaim, patches *patch.PatchSet) error {
	isLVM, err := m.usesLVM(pvc.Spec.StorageClassName)
	if err != nil {
		return err
	}
	if !isLVM {
		return nil
	}

	aligned, err := roundedLVMSize(pvc.Spec.Resources.Requests.Storage())
	if err != nil {
		return err
	}
	if aligned == 0 {
		return nil
	}
	if oldPVC != nil && !shouldAlignUpdate(oldPVC, aligned) {
		return nil
	}

	if limit, ok := pvc.Spec.Resources.Limits[corev1.ResourceStorage]; ok && limit.CmpInt64(aligned) < 0 {
		msg := fmt.Sprintf("aligned LVM request of %d bytes exceeds storage limit %s", aligned, limit.String())
		return werror.NewInvalidError(msg, storageRequestField)
	}
	quantity := resource.NewQuantity(aligned, resource.DecimalSI)
	patches.AddOption(patch.WithReplace("/spec/resources/requests/storage", quantity))
	return nil
}

func (m *pvcMutator) usesLVM(scName *string) (bool, error) {
	if scName == nil || *scName == "" {
		return false, nil
	}
	sc, err := m.scCache.Get(*scName)
	if err != nil {
		return false, fmt.Errorf("failed to get storage class %q: %w", *scName, err)
	}
	return sc.Provisioner == util.CSIProvisionerLVM, nil
}

func shouldAlignUpdate(oldPVC *corev1.PersistentVolumeClaim, aligned int64) bool {
	// After a failed expansion, the stored request can exceed capacity.
	// Align retries above capacity and reapplications that round back to it.
	// Leave requests below capacity to Kubernetes validation.
	capacity := oldPVC.Status.Capacity.Storage()
	if capacity.Sign() > 0 {
		return capacity.CmpInt64(aligned) <= 0
	}

	// Before binding, a reapply can still restore the stored request.
	oldSize := oldPVC.Spec.Resources.Requests.Storage()
	return oldSize.CmpInt64(aligned) == 0
}

// roundedLVMSize rounds up to the whole 512-byte sectors required by lvcreate
// and lvextend. It returns zero when the request needs no alignment patch.
func roundedLVMSize(request *resource.Quantity) (int64, error) {
	if request.Sign() <= 0 {
		return 0, nil
	}
	if request.CmpInt64(math.MaxInt64-(lvmSectorBytes-1)) > 0 {
		return 0, werror.NewInvalidError("storage request exceeds the largest aligned LVM size", storageRequestField)
	}
	size := request.Value()
	remainder := size % lvmSectorBytes
	if remainder == 0 {
		return 0, nil
	}
	return size + (lvmSectorBytes - remainder), nil
}
