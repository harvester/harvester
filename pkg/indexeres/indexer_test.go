package indexeres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

func TestEligibleStorageMigrationSourcePod(t *testing.T) {
	tests := []struct {
		name      string
		vmim      *kubevirtv1.VirtualMachineInstanceMigration
		wantPod   string
		wantOK    bool
		wantIndex []string
	}{
		{
			name:   "nil vmim",
			vmim:   nil,
			wantOK: false,
		},
		{
			name: "succeeded storage migration with VM name label value",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-1",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						SourcePod: "virt-launcher-vm1-src",
						TargetPod: "virt-launcher-vm1-dst",
					},
				},
			},
			wantPod:   "virt-launcher-vm1-src",
			wantOK:    true,
			wantIndex: []string{"default/virt-launcher-vm1-src"},
		},
		{
			name: "succeeded storage migration with UID fallback label value",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-uid-label",
					Namespace: "ns-a",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "6afcf4d9-b8a7-464a-a4e9-abe81fc7eacd"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						SourcePod: "virt-launcher-long-src",
						TargetPod: "virt-launcher-long-dst",
					},
				},
			},
			wantPod:   "virt-launcher-long-src",
			wantOK:    true,
			wantIndex: []string{"ns-a/virt-launcher-long-src"},
		},
		{
			name: "normal migration without volume update label",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{Name: "vmim-normal", Namespace: "default"},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						SourcePod: "virt-launcher-vm1-src",
						TargetPod: "virt-launcher-vm1-dst",
					},
				},
			},
			wantOK: false,
		},
		{
			name: "failed storage migration",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-failed",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationFailed,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						Failed:    true,
						SourcePod: "virt-launcher-vm1-src",
						TargetPod: "virt-launcher-vm1-dst",
					},
				},
			},
			wantOK: false,
		},
		{
			name: "succeeded phase with nil migrationState",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-nil-state",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
				},
			},
			wantOK: false,
		},
		{
			name: "succeeded phase before migrationState Completed is copied",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-incomplete",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: false,
						SourcePod: "virt-launcher-vm1-src",
						TargetPod: "virt-launcher-vm1-dst",
					},
				},
			},
			wantOK: false,
		},
		{
			name: "empty source pod",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-no-src",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						TargetPod: "virt-launcher-vm1-dst",
					},
				},
			},
			wantOK: false,
		},
		{
			name: "empty target pod",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-no-dst",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						SourcePod: "virt-launcher-vm1-src",
					},
				},
			},
			wantOK: false,
		},
		{
			name: "source pod equals target pod",
			vmim: &kubevirtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmim-same-pod",
					Namespace: "default",
					Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
				},
				Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
					Phase: kubevirtv1.MigrationSucceeded,
					MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
						Completed: true,
						SourcePod: "virt-launcher-vm1-same",
						TargetPod: "virt-launcher-vm1-same",
					},
				},
			},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podName, ok := EligibleStorageMigrationSourcePod(tt.vmim)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantPod, podName)

			keys, err := VMIMByStorageMigrationSourcePod(tt.vmim)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantIndex, keys)
		})
	}
}

func TestVMIMByStorageMigrationSourcePod_IndexerLifecycle(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		VMIMByStorageMigrationSourcePodIndex: func(obj interface{}) ([]string, error) {
			return VMIMByStorageMigrationSourcePod(obj.(*kubevirtv1.VirtualMachineInstanceMigration))
		},
	})

	vmim := &kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vmim-storage",
			Namespace: "ns-1",
			UID:       types.UID("vmim-uid-1"),
			Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: "vm1"},
		},
		Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: "vm1"},
		Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
			Phase: kubevirtv1.MigrationRunning,
		},
	}

	// Initially ineligible while Running.
	require.NoError(t, indexer.Add(vmim))
	items, err := indexer.ByIndex(VMIMByStorageMigrationSourcePodIndex, "ns-1/virt-launcher-vm1-src")
	require.NoError(t, err)
	assert.Empty(t, items)

	// Phase becomes Succeeded before final MigrationState is copied -> still not indexed.
	phaseOnly := vmim.DeepCopy()
	phaseOnly.Status.Phase = kubevirtv1.MigrationSucceeded
	require.NoError(t, indexer.Update(phaseOnly))
	items, err = indexer.ByIndex(VMIMByStorageMigrationSourcePodIndex, "ns-1/virt-launcher-vm1-src")
	require.NoError(t, err)
	assert.Empty(t, items)

	// Final MigrationState is populated -> indexed under ns-1/virt-launcher-vm1-src only.
	completed := phaseOnly.DeepCopy()
	completed.Status.MigrationState = &kubevirtv1.VirtualMachineInstanceMigrationState{
		Completed: true,
		SourcePod: "virt-launcher-vm1-src",
		TargetPod: "virt-launcher-vm1-dst",
	}
	require.NoError(t, indexer.Update(completed))

	items, err = indexer.ByIndex(VMIMByStorageMigrationSourcePodIndex, "ns-1/virt-launcher-vm1-src")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "vmim-storage", items[0].(*kubevirtv1.VirtualMachineInstanceMigration).Name)

	// Cross-namespace isolation for identical pod name.
	otherNSItems, err := indexer.ByIndex(VMIMByStorageMigrationSourcePodIndex, "ns-2/virt-launcher-vm1-src")
	require.NoError(t, err)
	assert.Empty(t, otherNSItems)

	// Deleting VMIM removes the index entry.
	require.NoError(t, indexer.Delete(completed))
	items, err = indexer.ByIndex(VMIMByStorageMigrationSourcePodIndex, "ns-1/virt-launcher-vm1-src")
	require.NoError(t, err)
	assert.Empty(t, items)
}
