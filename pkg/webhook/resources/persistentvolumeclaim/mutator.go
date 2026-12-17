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
	if err := m.alignLVMRequest(pvc, patches); err != nil {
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

func (m *pvcMutator) alignLVMRequest(pvc *corev1.PersistentVolumeClaim, patches *patch.PatchSet) error {
	scName := pvc.Spec.StorageClassName
	if scName == nil || *scName == "" {
		return nil
	}
	sc, err := m.scCache.Get(*scName)
	if err != nil {
		return fmt.Errorf("failed to get storage class %q: %w", *scName, err)
	}
	if sc.Provisioner != util.CSIProvisionerLVM {
		return nil
	}

	// lvcreate accepts byte sizes only in whole 512-byte sectors.
	return alignStorageRequest(pvc, patches)
}

func alignStorageRequest(pvc *corev1.PersistentVolumeClaim, patches *patch.PatchSet) error {
	const sectorBytes int64 = 512
	const field = "spec.resources.requests.storage"
	request := pvc.Spec.Resources.Requests.Storage()
	if request.CmpInt64(math.MaxInt64-(sectorBytes-1)) > 0 {
		return werror.NewInvalidError("storage request exceeds the largest aligned LVM size", field)
	}
	size := request.Value()
	remainder := size % sectorBytes
	if size <= 0 || remainder == 0 {
		return nil
	}
	aligned := size + (sectorBytes - remainder)
	if limit, ok := pvc.Spec.Resources.Limits[corev1.ResourceStorage]; ok && limit.CmpInt64(aligned) < 0 {
		msg := fmt.Sprintf("aligned LVM request of %d bytes exceeds storage limit %s", aligned, limit.String())
		return werror.NewInvalidError(msg, field)
	}
	quantity := resource.NewQuantity(aligned, resource.DecimalSI)
	patches.AddOption(patch.WithReplace("/spec/resources/requests/storage", quantity))
	return nil
}
