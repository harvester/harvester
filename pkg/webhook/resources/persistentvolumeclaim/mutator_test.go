package persistentvolumeclaim

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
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
			name:   "missing storage class",
			setup:  func(p *corev1.PersistentVolumeClaim) { p.Spec.StorageClassName = ptr.To("removed") },
			errMsg: "failed to get storage class",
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
			name: "zero request",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("0")
			},
		},
		{
			name: "negative request",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("-1")
			},
		},
		{
			name: "negative request outside int64 range",
			setup: func(p *corev1.PersistentVolumeClaim) {
				p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("-18446744073709551615")
			},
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

func TestLVMRequestUpdate(t *testing.T) {
	mutator := newPVCMutator(&harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{Name: "volume", Namespace: "default"},
		Spec:       harvesterv1.VirtualMachineImageSpec{Backend: harvesterv1.VMIBackendCDI},
	})
	assert.Contains(t, mutator.Resource().OperationTypes, admissionregv1.Update)

	tests := []struct {
		name     string
		old      string
		capacity string
		new      string
		class    string
		limit    string
		want     int64
		errMsg   string
	}{
		{name: "unaligned expansion", old: "1G", capacity: "1G", new: "1000000001", class: "local", want: 1000000512},
		{name: "one byte past a sector", old: "1Gi", capacity: "1Gi", new: "1073742337", class: "local", want: 1073742848},
		{name: "aligned expansion", old: "1G", capacity: "1G", new: "1Gi", class: "local"},
		{name: "increase while pending", old: "1Gi", new: "1073742337", class: "local"},
		{name: "increase with zero capacity", old: "1Gi", capacity: "0", new: "1073742337", class: "local"},
		{name: "reapply while pending", old: "500000256", new: "500M", class: "local", want: 500000256},
		{
			name: "reapply original manifest with label", old: "500000256", capacity: "500000256",
			new: "500M", class: "local", want: 500000256,
		},
		{
			name: "retry failed expansion", old: "2Gi", capacity: "1Gi",
			new: "1500M", class: "local", want: 1500000256,
		},
		{
			name: "retry rounds past a legacy target", old: "500000001", capacity: "400Mi",
			new: "500M", class: "local", want: 500000256,
		},
		{name: "aligned retry", old: "2Gi", capacity: "1Gi", new: "1536Mi", class: "local"},
		{name: "retry below capacity", old: "2Gi", capacity: "1Gi", new: "500M", class: "local"},
		{name: "shrink below capacity", old: "2Gi", capacity: "2Gi", new: "1500M", class: "local"},
		{name: "increase below capacity", old: "1Gi", capacity: "2Gi", new: "1500M", class: "local"},
		{name: "retry on another provisioner", old: "2Gi", capacity: "1Gi", new: "1500M", class: "other"},
		{name: "decrease with zero capacity", old: "2Gi", capacity: "0", new: "1500M", class: "local"},
		{
			name: "retry exceeds limit", old: "2Gi", capacity: "1Gi",
			new: "1500M", class: "local", limit: "1500000255", errMsg: "exceeds storage limit",
		},
		{
			name: "reapply after expansion", old: "2500000256", capacity: "2500000256",
			new: "2.5G", class: "local", want: 2500000256,
		},
		{name: "reapply on another provisioner", old: "500000256", new: "500M", class: "other"},
		{name: "unchanged legacy request", old: "1000000001", new: "1000000001", class: "local"},
		{name: "decrease from unaligned legacy request", old: "500000001", new: "500M", class: "local"},
		{name: "metadata update after class deletion", old: "1Gi", new: "1073741824", class: "removed"},
		{name: "decreased request", old: "1Gi", new: "1000000001", class: "local"},
		{
			name: "decrease after class deletion", old: "1Gi", new: "500M",
			class: "removed", errMsg: "failed to get storage class",
		},
		{
			name: "shrink after class deletion", old: "2Gi", capacity: "2Gi",
			new: "1500M", class: "removed", errMsg: "failed to get storage class",
		},
		{
			name: "aligned expansion after class deletion", old: "1Gi", capacity: "1Gi",
			new: "2Gi", class: "removed", errMsg: "failed to get storage class",
		},
		{
			name: "unaligned expansion after class deletion", old: "1Gi", capacity: "1Gi",
			new: "1500M", class: "removed", errMsg: "failed to get storage class",
		},
		{name: "another provisioner", old: "1G", capacity: "1G", new: "1000000001", class: "other"},
		{name: "overflow on another provisioner", old: "1Gi", new: "9223372036854775807", class: "other"},
		{
			name: "reapply exceeds limit", old: "500000256", new: "500M", class: "local",
			limit: "500000255", errMsg: "exceeds storage limit",
		},
		{
			name: "rounding exceeds limit", old: "1G", capacity: "1G", new: "1000000001", class: "local",
			limit: "1000000511", errMsg: "exceeds storage limit",
		},
		{
			name: "rounding would overflow", old: "1Gi", capacity: "1Gi", new: "9223372036854775807", class: "local",
			errMsg: "exceeds the largest aligned LVM size",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldPVC := newLVMPVC(resource.MustParse(tc.old))
			oldPVC.Spec.StorageClassName = ptr.To(tc.class)
			oldPVC.Status.Phase = corev1.ClaimPending
			if tc.capacity != "" {
				oldPVC.Status.Phase = corev1.ClaimBound
				oldPVC.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(tc.capacity)}
			}
			newPVC := oldPVC.DeepCopy()
			newPVC.Labels = map[string]string{"test": "updated"}
			newPVC.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(tc.new)
			if tc.limit != "" {
				newPVC.Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(tc.limit)}
			}

			ops, err := mutator.Update(nil, oldPVC, newPVC)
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
			patched := applyPVCPatches(t, newPVC, ops)
			assert.Equal(t, tc.want, patched.Spec.Resources.Requests.Storage().Value())
			assert.Equal(t, newPVC.Labels, patched.Labels)
			assert.Equal(t, newPVC.Annotations, patched.Annotations)

			ops, err = mutator.Update(nil, oldPVC, patched)
			require.NoError(t, err)
			assert.Empty(t, ops)
		})
	}
}
