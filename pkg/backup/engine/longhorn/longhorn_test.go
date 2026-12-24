package longhorn

import (
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/backup/common"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestOnLHBackupChangedMissingVolumeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		missingAt int
	}{
		{"missing during owner lookup", 1},
		{"deleted before backup update", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lhBackup := &lhv1beta2.Backup{}
			lhBackup.Status.SnapshotName = "snapshot-test"
			vsc := &snapshotv1.VolumeSnapshotContent{}
			vsc.Name = "snapcontent-test"
			vsc.Spec.VolumeSnapshotRef.Namespace = "default"
			vsc.Spec.VolumeSnapshotRef.Name = "vs-test"
			vmb := &harvesterv1.VirtualMachineBackup{}
			vmb.Namespace, vmb.Name, vmb.UID = "default", "backup", "backup-uid"
			vmb.Status.BackupTarget = &harvesterv1.BackupTarget{}

			client := fake.NewSimpleClientset(vsc, vmb)
			reads := 0
			client.PrependReactor("get", "volumesnapshots", func(action clienttesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads == tc.missingAt {
					// Fall through to the empty snapshot tracker for a real NotFound error.
					return false, nil, nil
				}
				vs := &snapshotv1.VolumeSnapshot{}
				vs.Namespace, vs.Name = vsc.Spec.VolumeSnapshotRef.Namespace, vsc.Spec.VolumeSnapshotRef.Name
				vs.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(vmb, vmBackupKind)}
				return true, vs, nil
			})
			op := common.NewVMBackupOperatorBuilder().Build()
			le := &LonghornEngine{
				vmbo:     op,
				vmbCache: fakeclients.VMBackupCache(client.HarvesterhciV1beta1().VirtualMachineBackups),
				vsHelper: common.NewVolumeSnapshotHelper(
					fakeclients.VolumeSnapshotCache(client.SnapshotV1().VolumeSnapshots), nil,
					fakeclients.VolumeSnapshotContentCache(client.SnapshotV1().VolumeSnapshotContents), nil, op, nil, nil),
			}
			result, err := le.onLHBackupChanged(lhBackup, func(string, string) { t.Fatal("unexpected VM backup enqueue") })
			require.NoError(t, err)
			require.Nil(t, result)
			require.Equal(t, tc.missingAt, reads)
		})
	}
}
