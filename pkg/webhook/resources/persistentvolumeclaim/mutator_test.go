package persistentvolumeclaim

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	cdicommon "kubevirt.io/containerized-data-importer/pkg/controller/common"
	cdiutil "kubevirt.io/containerized-data-importer/pkg/util"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/harvester/harvester/pkg/webhook/types"
)

func newLVMPVC(size resource.Quantity) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "volume", Namespace: "default"},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To("local"),
			VolumeMode:       ptr.To(corev1.PersistentVolumeFilesystem),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
}

func newPVCMutator(objects ...runtime.Object) types.Mutator {
	objects = append(objects,
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "local"}, Provisioner: util.CSIProvisionerLVM},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Provisioner: util.CSIProvisionerLonghorn},
	)
	client := fake.NewSimpleClientset(objects...)
	return NewMutator(
		fakeclients.StorageClassCache(client.StorageV1().StorageClasses),
		fakeclients.VirtualMachineImageCache(client.HarvesterhciV1beta1().VirtualMachineImages),
	)
}

func applyPVCPatches(t *testing.T, pvc *corev1.PersistentVolumeClaim, ops types.PatchOps) *corev1.PersistentVolumeClaim {
	t.Helper()
	data, err := json.Marshal(pvc)
	require.NoError(t, err)
	patches, err := jsonpatch.DecodePatch([]byte("[" + strings.Join(ops, ",") + "]"))
	require.NoError(t, err)
	data, err = patches.Apply(data)
	require.NoError(t, err)
	var patched corev1.PersistentVolumeClaim
	require.NoError(t, json.Unmarshal(data, &patched))
	return &patched
}

func TestGoldenImageImport(t *testing.T) {
	size := cdiutil.GetRequiredSpace(0.06, 130*1024*1024)
	pvc := newLVMPVC(*resource.NewQuantity(size, resource.DecimalSI))
	dv := &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvc.Name, Namespace: pvc.Namespace, UID: "dv-uid"},
	}
	owner := metav1.NewControllerRef(dv, cdiv1.SchemeGroupVersion.WithKind(util.DVObjectName))
	pvc.OwnerReferences = []metav1.OwnerReference{*owner}
	pvc.Annotations = map[string]string{cdicommon.AnnCreatedForDataVolume: string(dv.UID)}
	pvc.Spec.DataSourceRef = &corev1.TypedObjectReference{
		APIGroup: ptr.To(cdiv1.SchemeGroupVersion.Group),
		Kind:     cdiv1.VolumeImportSourceRef,
		Name:     "import-source",
	}
	mutator := newPVCMutator(&harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{Name: pvc.Name, Namespace: pvc.Namespace},
		Spec:       harvesterv1.VirtualMachineImageSpec{Backend: harvesterv1.VMIBackendCDI},
	})

	original := pvc.DeepCopy()
	ops, err := mutator.Create(nil, pvc)
	require.NoError(t, err)
	assert.Equal(t, original, pvc)
	patched := applyPVCPatches(t, pvc, ops)
	assert.Equal(t, "true", patched.Annotations[util.AnnotationGoldenImage])
	assert.Equal(t, "dv-uid", patched.Annotations[cdicommon.AnnCreatedForDataVolume])
	assert.Equal(t, int64(144494080), patched.Spec.Resources.Requests.Storage().Value())

	ops, err = mutator.Create(nil, patched)
	require.NoError(t, err)
	assert.Empty(t, ops)
}

func TestLVMRequestAlignment(t *testing.T) {
	mutator := newPVCMutator()
	tests := []struct {
		name   string
		setup  func(*corev1.PersistentVolumeClaim)
		want   int64
		errMsg string
	}{
		{
			name: "ordinary filesystem PVC",
			want: 1000000512,
		},
		{
			name: "block PVC with golden image annotation",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Annotations = map[string]string{util.AnnotationGoldenImage: "true"}
				p.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeBlock)
				p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("8829681009")
			},
			want: 8829681152,
		},
		{
			name: "PVC clone",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.DataSource = &corev1.TypedLocalObjectReference{
					Kind: util.PVCObjectName,
					Name: "source",
				}
			},
			want: 1000000512,
		},
		{
			name: "snapshot restore",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.DataSource = &corev1.TypedLocalObjectReference{
					APIGroup: ptr.To("snapshot.storage.k8s.io"),
					Kind:     "VolumeSnapshot",
					Name:     "snapshot",
				}
			},
			want: 1000000512,
		},
		{
			name: "CDI clone",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.DataSourceRef = &corev1.TypedObjectReference{
					APIGroup: ptr.To(cdiv1.SchemeGroupVersion.Group),
					Kind:     cdiv1.VolumeCloneSourceRef,
					Name:     "clone-source",
				}
			},
			want: 1000000512,
		},
		{
			name:  "another provisioner",
			setup: func(p *corev1.PersistentVolumeClaim) { p.Spec.StorageClassName = ptr.To("other") },
		},
		{
			name:  "no storage class",
			setup: func(p *corev1.PersistentVolumeClaim) { p.Spec.StorageClassName = nil },
		},
		{
			name:  "explicitly empty storage class",
			setup: func(p *corev1.PersistentVolumeClaim) { p.Spec.StorageClassName = ptr.To("") },
		},
		{
			name: "aligned request",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("1Gi")
			},
		},
		{
			name:  "missing request",
			setup: func(p *corev1.PersistentVolumeClaim) { p.Spec.Resources.Requests = nil },
		},
		{
			name: "limit at the next sector",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1000000512")}
			},
			want: 1000000512,
		},
		{
			name: "limit below the next sector",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1000000511")}
			},
			errMsg: "exceeds storage limit",
		},
		{
			name: "rounding would overflow",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("9223372036854775807")
			},
			errMsg: "exceeds the largest aligned LVM size",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pvc := newLVMPVC(resource.MustParse("1000000001"))
			if tc.setup != nil {
				tc.setup(pvc)
			}
			ops, err := mutator.Create(nil, pvc)
			if tc.errMsg != "" {
				require.ErrorContains(t, err, tc.errMsg)
				assert.Empty(t, ops)
				return
			}
			require.NoError(t, err)
			if tc.want == 0 {
				assert.Empty(t, ops)
				return
			}
			patched := applyPVCPatches(t, pvc, ops)
			assert.Equal(t, tc.want, patched.Spec.Resources.Requests.Storage().Value())
			assert.Equal(t, pvc.Spec.DataSource, patched.Spec.DataSource)
			assert.Equal(t, pvc.Spec.DataSourceRef, patched.Spec.DataSourceRef)
		})
	}
}
