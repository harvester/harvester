package backup

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	backupcommon "github.com/harvester/harvester/pkg/backup/common"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	restorecommon "github.com/harvester/harvester/pkg/restore/common"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

// A restore replaces dataVolume references with the restored PVCs. The matching
// dataVolumeTemplates must go away, otherwise KubeVirt rejects the VM.
func TestRestoreVMWithDataVolumes(t *testing.T) {
	sourceSpec := kubevirtv1.VirtualMachineSpec{
		RunStrategy: ptr.To(kubevirtv1.RunStrategyRerunOnFailure),
		DataVolumeTemplates: []kubevirtv1.DataVolumeTemplateSpec{
			{ObjectMeta: metav1.ObjectMeta{Name: "root-dv"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "data-dv"}},
		},
		Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
			Spec: kubevirtv1.VirtualMachineInstanceSpec{Volumes: []kubevirtv1.Volume{
				{Name: "root", VolumeSource: kubevirtv1.VolumeSource{
					DataVolume: &kubevirtv1.DataVolumeSource{Name: "root-dv"},
				}},
				// KubeVirt also accepts templates that are referenced as a PVC.
				{Name: "data", VolumeSource: kubevirtv1.VolumeSource{
					PersistentVolumeClaim: newClaimSource("data-dv"),
				}},
			}},
		},
	}
	vmb := &harvesterv1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "backup"},
		Status: harvesterv1.VirtualMachineBackupStatus{
			SourceSpec: &harvesterv1.VirtualMachineSourceSpec{Spec: sourceSpec},
		},
	}

	for _, newVM := range []bool{true, false} {
		name := "replace existing VM"
		if newVM {
			name = "new VM"
		}
		t.Run(name, func(t *testing.T) {
			vmr := &harvesterv1.VirtualMachineRestore{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "restore"},
				Spec: harvesterv1.VirtualMachineRestoreSpec{
					NewVM: newVM,
					Target: corev1.TypedLocalObjectReference{
						Kind: kubevirtv1.VirtualMachineGroupVersionKind.Kind,
						Name: "vm",
					},
				},
				Status: harvesterv1.VirtualMachineRestoreStatus{
					VolumeRestores: []harvesterv1.VolumeRestore{
						newVolumeRestore("root", "restored-root"),
						newVolumeRestore("data", "restored-data"),
					},
				},
			}
			clientset := fake.NewSimpleClientset(newPVC("restored-root"), newPVC("restored-data"))
			if !newVM {
				require.NoError(t, clientset.Tracker().Add(&kubevirtv1.VirtualMachine{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm"},
					Spec:       *sourceSpec.DeepCopy(),
				}))
			}
			handler := &RestoreHandler{
				vmClient: fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
				pvcCache: fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
				vmbo:     backupcommon.NewVMBackupOperatorBuilder().Build(),
				vmro: restorecommon.NewVMRestoreOperatorBuilder().
					WithVMCache(fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines)).
					Build(),
			}

			vm, err := handler.reconcileVM(vmr, vmb)
			require.NoError(t, err)
			require.Empty(t, vm.Spec.DataVolumeTemplates)
			require.Equal(t, []kubevirtv1.Volume{
				{Name: "root", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: newClaimSource("restored-root")}},
				{Name: "data", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: newClaimSource("restored-data")}},
			}, vm.Spec.Template.Spec.Volumes)
			require.Equal(t, kubevirtv1.RunStrategyHalted, *vm.Spec.RunStrategy)
			// The backup itself must stay unchanged.
			require.Len(t, vmb.Status.SourceSpec.Spec.DataVolumeTemplates, 2)
		})
	}
}

func TestReferencedDataVolumeTemplates(t *testing.T) {
	templates := []kubevirtv1.DataVolumeTemplateSpec{
		{ObjectMeta: metav1.ObjectMeta{Name: "restored"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "kept"}},
	}
	volumes := []kubevirtv1.Volume{
		{Name: "a", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: newClaimSource("new-pvc")}},
		{Name: "b", VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: "kept"}}},
	}
	require.Equal(t, templates[1:], referencedDataVolumeTemplates(templates, volumes))
}

func newClaimSource(name string) *kubevirtv1.PersistentVolumeClaimVolumeSource {
	return &kubevirtv1.PersistentVolumeClaimVolumeSource{
		PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{ClaimName: name},
	}
}

func newVolumeRestore(volumeName, pvcName string) harvesterv1.VolumeRestore {
	return harvesterv1.VolumeRestore{
		VolumeName: volumeName,
		PersistentVolumeClaim: harvesterv1.PersistentVolumeClaimSourceSpec{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: pvcName},
		},
	}
}

func newPVC(name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
	}
}
