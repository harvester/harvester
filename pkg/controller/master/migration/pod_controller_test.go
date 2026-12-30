//go:build linux && amd64

package migration

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/rancher/wrangler/v3/pkg/generic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	kubevirtv1 "kubevirt.io/api/core/v1"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"

	fakegenerated "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/indexeres"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

type fakePodController struct {
	ctlcorev1.PodController
	enqueued []string
}

func (f *fakePodController) Enqueue(namespace, name string) {
	f.enqueued = append(f.enqueued, namespace+"/"+name)
}

type indexedVMIMCache struct {
	indexer cache.Indexer
	err     error
}

func newIndexedVMIMCache(t *testing.T, vmims ...*kubevirtv1.VirtualMachineInstanceMigration) *indexedVMIMCache {
	t.Helper()
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		indexeres.VMIMByStorageMigrationSourcePodIndex: func(obj interface{}) ([]string, error) {
			return indexeres.VMIMByStorageMigrationSourcePod(obj.(*kubevirtv1.VirtualMachineInstanceMigration))
		},
	})
	for _, vmim := range vmims {
		require.NoError(t, idx.Add(vmim))
	}
	return &indexedVMIMCache{indexer: idx}
}

func (c *indexedVMIMCache) Get(namespace, name string) (*kubevirtv1.VirtualMachineInstanceMigration, error) {
	obj, exists, err := c.indexer.GetByKey(namespace + "/" + name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: kubevirtv1.GroupVersion.Group, Resource: "virtualmachineinstancemigrations"}, name)
	}
	return obj.(*kubevirtv1.VirtualMachineInstanceMigration), nil
}

func (c *indexedVMIMCache) List(_ string, _ labels.Selector) ([]*kubevirtv1.VirtualMachineInstanceMigration, error) {
	panic("not implemented")
}

func (c *indexedVMIMCache) AddIndexer(_ string, _ generic.Indexer[*kubevirtv1.VirtualMachineInstanceMigration]) {
	panic("not implemented")
}

func (c *indexedVMIMCache) GetByIndex(indexName, key string) ([]*kubevirtv1.VirtualMachineInstanceMigration, error) {
	if c.err != nil {
		return nil, c.err
	}
	objs, err := c.indexer.ByIndex(indexName, key)
	if err != nil {
		return nil, err
	}
	res := make([]*kubevirtv1.VirtualMachineInstanceMigration, 0, len(objs))
	for _, obj := range objs {
		res = append(res, obj.(*kubevirtv1.VirtualMachineInstanceMigration))
	}
	return res, nil
}

func newTestSourceLauncherPod(ns, name string, podUID types.UID, vmi *kubevirtv1.VirtualMachineInstance, phase corev1.PodPhase, createdAt metav1.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			UID:               podUID,
			CreationTimestamp: createdAt,
			Labels: map[string]string{
				kubevirtv1.AppLabel:       virtLauncherAppLabelValue,
				kubevirtv1.CreatedByLabel: string(vmi.UID),
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(vmi, kubevirtv1.VirtualMachineInstanceGroupVersionKind),
			},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func newTestStorageMigrationVMIM(ns, name, vmiName string, vmimUIDVal types.UID, sourcePod, targetPod string, endTime *metav1.Time) *kubevirtv1.VirtualMachineInstanceMigration {
	return &kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			UID:       vmimUIDVal,
			Labels:    map[string]string{kubevirtv1.VolumesUpdateMigration: vmiName},
		},
		Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: vmiName},
		Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
			Phase: kubevirtv1.MigrationSucceeded,
			MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
				Completed:    true,
				SourcePod:    sourcePod,
				TargetPod:    targetPod,
				EndTimestamp: endTime,
			},
		},
	}
}

func TestHandler_OnVmimChanged_EnqueueStorageMigrationSourcePod(t *testing.T) {
	const (
		ns            = "default"
		vmName        = "vm1"
		vmimName      = "vmim-storage"
		sourcePodName = "virt-launcher-vm1-source"
		targetPodName = "virt-launcher-vm1-target"
		sourcePodUID  = types.UID("source-pod-uid")
	)

	now := metav1.Now()
	baseVMI := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: ns, UID: uid},
	}

	tests := []struct {
		name           string
		vmim           *kubevirtv1.VirtualMachineInstanceMigration
		expectEnqueued []string
	}{
		{
			name:           "enqueue source pod when storage migration succeeds",
			vmim:           newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &now),
			expectEnqueued: []string{ns + "/" + sourcePodName},
		},
		{
			name: "do not enqueue for regular migration without volume update label",
			vmim: func() *kubevirtv1.VirtualMachineInstanceMigration {
				m := newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &now)
				m.Labels = nil
				return m
			}(),
		},
		{
			name: "do not enqueue for failed storage migration",
			vmim: func() *kubevirtv1.VirtualMachineInstanceMigration {
				m := newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &now)
				m.Status.Phase = kubevirtv1.MigrationFailed
				m.Status.MigrationState.Failed = true
				return m
			}(),
		},
		{
			name: "do not enqueue when target pod is empty",
			vmim: newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, "", &now),
		},
		{
			name: "do not enqueue when migrationState Completed is false",
			vmim: func() *kubevirtv1.VirtualMachineInstanceMigration {
				m := newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &now)
				m.Status.MigrationState.Completed = false
				return m
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fakecore.NewSimpleClientset()
			harvFakeClient := fakegenerated.NewSimpleClientset()

			podDeleteCalled := false
			harvFakeClient.PrependReactor("delete", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				podDeleteCalled = true
				return false, nil, nil
			})

			pod := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, baseVMI, corev1.PodSucceeded, metav1.NewTime(now.Add(-time.Minute)))
			require.NoError(t, harvFakeClient.Tracker().Add(baseVMI.DeepCopy()))
			require.NoError(t, harvFakeClient.Tracker().Add(tt.vmim))
			require.NoError(t, harvFakeClient.Tracker().Add(pod))

			fakePodCtrl := &fakePodController{}
			h := &Handler{
				rqs:           fakeclients.ResourceQuotaClient(clientset.CoreV1().ResourceQuotas),
				rqCache:       fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
				nsCache:       fakeclients.NamespaceCache(clientset.CoreV1().Namespaces),
				vmiCache:      fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
				vmCache:       fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
				pods:          fakeclients.PodClient(harvFakeClient.CoreV1().Pods),
				podCache:      fakeclients.PodCache(harvFakeClient.CoreV1().Pods),
				podController: fakePodCtrl,
			}

			_, err := h.OnVmimChanged("", tt.vmim)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectEnqueued, fakePodCtrl.enqueued)
			assert.False(t, podDeleteCalled, "OnVmimChanged must only enqueue the pod, never delete it directly")
		})
	}

	t.Run("enqueue source pod even when restoreResourceQuota fails", func(t *testing.T) {
		clientset := fakecore.NewSimpleClientset()
		clientset.PrependReactor("list", "resourcequotas", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("temporary rq list error")
		})
		harvFakeClient := fakegenerated.NewSimpleClientset()
		vmim := newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &now)
		require.NoError(t, harvFakeClient.Tracker().Add(baseVMI.DeepCopy()))
		require.NoError(t, harvFakeClient.Tracker().Add(vmim))

		fakePodCtrl := &fakePodController{}
		h := &Handler{
			rqs:           fakeclients.ResourceQuotaClient(clientset.CoreV1().ResourceQuotas),
			rqCache:       fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
			nsCache:       fakeclients.NamespaceCache(clientset.CoreV1().Namespaces),
			vmiCache:      fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
			vmCache:       fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
			podController: fakePodCtrl,
		}

		_, err := h.OnVmimChanged("", vmim)
		assert.Error(t, err)
		assert.Equal(t, []string{ns + "/" + sourcePodName}, fakePodCtrl.enqueued)
	})
}

func TestHandler_OnPodChanged_CleanupStorageMigrationSourcePod(t *testing.T) {
	const (
		ns            = "default"
		vmName        = "vm1"
		vmimName      = "vmim-storage"
		sourcePodName = "virt-launcher-vm1-source"
		targetPodName = "virt-launcher-vm1-target"
		sourcePodUID  = types.UID("source-pod-uid")
		targetPodUID  = types.UID("target-pod-uid")
	)

	endTime := metav1.Now()
	createdBeforeEnd := metav1.NewTime(endTime.Add(-time.Minute))
	createdAfterEnd := metav1.NewTime(endTime.Add(time.Minute))

	newVMI := func(vmiUID types.UID, activePods map[types.UID]string) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: ns, UID: vmiUID},
			Status:     kubevirtv1.VirtualMachineInstanceStatus{ActivePods: activePods},
		}
	}

	tests := []struct {
		name             string
		vmi              *kubevirtv1.VirtualMachineInstance
		vmims            []*kubevirtv1.VirtualMachineInstanceMigration
		indexErr         error
		pod              *corev1.Pod
		expectPodDeleted bool
		expectErr        bool
	}{
		{
			name:             "delete completed source launcher pod with UID precondition",
			vmi:              newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: true,
		},
		{
			name:             "delete completed source pod even when still listed in VMI ActivePods",
			vmi:              newVMI(uid, map[types.UID]string{sourcePodUID: "node-1", targetPodUID: "node-2"}),
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: true,
		},
		{
			name: "keep source pod for normal migration without volume update label",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: func() []*kubevirtv1.VirtualMachineInstanceMigration {
				m := newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)
				m.Labels = nil
				return []*kubevirtv1.VirtualMachineInstanceMigration{m}
			}(),
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: false,
		},
		{
			name:             "keep running source pod",
			vmi:              newVMI(uid, map[types.UID]string{sourcePodUID: "node-1", targetPodUID: "node-2"}),
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodRunning, createdBeforeEnd),
			expectPodDeleted: false,
		},
		{
			name:             "keep failed source pod for troubleshooting",
			vmi:              newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodFailed, createdBeforeEnd),
			expectPodDeleted: false,
		},
		{
			name: "skip pod already being deleted",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: []*kubevirtv1.VirtualMachineInstanceMigration{
				newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime),
			},
			pod: func() *corev1.Pod {
				p := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd)
				p.DeletionTimestamp = &endTime
				return p
			}(),
			expectPodDeleted: false,
		},
		{
			name: "skip non virt-launcher pod such as hotplug attachment pod",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: []*kubevirtv1.VirtualMachineInstanceMigration{
				newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime),
			},
			pod: func() *corev1.Pod {
				p := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd)
				p.Labels[kubevirtv1.AppLabel] = "hotplug-disk"
				return p
			}(),
			expectPodDeleted: false,
		},
		{
			name: "skip pod with mismatched CreatedByLabel",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: []*kubevirtv1.VirtualMachineInstanceMigration{
				newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime),
			},
			pod: func() *corev1.Pod {
				p := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd)
				p.Labels[kubevirtv1.CreatedByLabel] = "different-vmi-uid"
				return p
			}(),
			expectPodDeleted: false,
		},
		{
			name: "skip pod with wrong owner API group",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: []*kubevirtv1.VirtualMachineInstanceMigration{
				newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime),
			},
			pod: func() *corev1.Pod {
				p := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd)
				p.OwnerReferences[0].APIVersion = "other.group/v1"
				return p
			}(),
			expectPodDeleted: false,
		},
		{
			name: "skip pod without controller owner reference",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: []*kubevirtv1.VirtualMachineInstanceMigration{
				newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime),
			},
			pod: func() *corev1.Pod {
				p := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd)
				p.OwnerReferences = nil
				return p
			}(),
			expectPodDeleted: false,
		},
		{
			name:             "skip pod when VMI is already gone",
			vmi:              nil,
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: false,
		},
		{
			name:             "skip pod when same-name VMI has been recreated with a new UID",
			vmi:              newVMI("recreated-vmi-uid", map[types.UID]string{targetPodUID: "node-2"}),
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: false,
		},
		{
			name:             "skip pod created after migration EndTimestamp",
			vmi:              newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims:            []*kubevirtv1.VirtualMachineInstanceMigration{newTestStorageMigrationVMIM(ns, vmimName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdAfterEnd),
			expectPodDeleted: false,
		},
		{
			name: "skip pod conservatively when multiple eligible VMIMs match",
			vmi:  newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			vmims: []*kubevirtv1.VirtualMachineInstanceMigration{
				newTestStorageMigrationVMIM(ns, "vmim-storage-1", vmName, types.UID("vmim-uid-1"), sourcePodName, targetPodName, &endTime),
				newTestStorageMigrationVMIM(ns, "vmim-storage-2", vmName, types.UID("vmim-uid-2"), sourcePodName, "virt-launcher-vm1-target-2", &endTime),
			},
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: false,
		},
		{
			name:             "propagate index lookup errors instead of silently skipping",
			vmi:              newVMI(uid, map[types.UID]string{targetPodUID: "node-2"}),
			indexErr:         errors.New("indexer not registered"),
			pod:              newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, newVMI(uid, nil), corev1.PodSucceeded, createdBeforeEnd),
			expectPodDeleted: false,
			expectErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			harvFakeClient := fakegenerated.NewSimpleClientset()
			if tt.vmi != nil {
				require.NoError(t, harvFakeClient.Tracker().Add(tt.vmi))
			}
			require.NoError(t, harvFakeClient.Tracker().Add(tt.pod))

			var capturedPreconditionUID types.UID
			deleteCalled := false
			harvFakeClient.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deleteCalled = true
				delAction := action.(k8stesting.DeleteAction)
				opts := delAction.GetDeleteOptions()
				if opts.Preconditions != nil && opts.Preconditions.UID != nil {
					capturedPreconditionUID = *opts.Preconditions.UID
				}
				return false, nil, nil
			})

			vmimCache := newIndexedVMIMCache(t, tt.vmims...)
			vmimCache.err = tt.indexErr

			h := &Handler{
				vmiCache:  fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
				pods:      fakeclients.PodClient(harvFakeClient.CoreV1().Pods),
				podCache:  fakeclients.PodCache(harvFakeClient.CoreV1().Pods),
				vmimCache: vmimCache,
			}

			_, err := h.OnPodChanged("", tt.pod)
			if tt.expectErr {
				assert.ErrorIs(t, err, tt.indexErr)
				assert.False(t, deleteCalled, "must not delete source pod on index error")
				return
			}
			assert.NoError(t, err)

			if tt.expectPodDeleted {
				assert.True(t, deleteCalled)
				assert.Equal(t, tt.pod.UID, capturedPreconditionUID, "DELETE must pass the cached pod UID precondition")
				_, getErr := h.podCache.Get(ns, sourcePodName)
				assert.True(t, apierrors.IsNotFound(getErr))
			} else {
				assert.False(t, deleteCalled)
				_, getErr := h.podCache.Get(ns, sourcePodName)
				assert.NoError(t, getErr)
			}
		})
	}
}

func TestHandler_OnPodChanged_DeleteConflictAndRetryIsolation(t *testing.T) {
	const (
		ns            = "default"
		vmName        = "vm1"
		oldVMIMName   = "vmim-storage-old"
		newVMIMUID    = types.UID("new-vmim-uid")
		sourcePodName = "virt-launcher-vm1-source"
		targetPodName = "virt-launcher-vm1-target"
		sourcePodUID  = types.UID("source-pod-uid")
		replacedUID   = types.UID("replaced-pod-uid")
	)

	endTime := metav1.Now()
	createdBeforeEnd := metav1.NewTime(endTime.Add(-time.Minute))

	t.Run("404 NotFound on DELETE is treated as idempotent success", func(t *testing.T) {
		harvFakeClient := fakegenerated.NewSimpleClientset()
		vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: ns, UID: uid}}
		vmim := newTestStorageMigrationVMIM(ns, oldVMIMName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)
		pod := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, vmi, corev1.PodSucceeded, createdBeforeEnd)
		require.NoError(t, harvFakeClient.Tracker().Add(vmi))
		// Pod intentionally omitted from tracker so DELETE returns 404 NotFound.
		deleteCalls := 0
		harvFakeClient.PrependReactor("delete", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			deleteCalls++
			return false, nil, nil
		})

		h := &Handler{
			vmiCache:  fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
			pods:      fakeclients.PodClient(harvFakeClient.CoreV1().Pods),
			vmimCache: newIndexedVMIMCache(t, vmim),
		}

		_, err := h.OnPodChanged("", pod)
		assert.NoError(t, err)
		assert.Equal(t, 1, deleteCalls, "expected exactly one DELETE attempt hitting 404 NotFound")
	})

	t.Run("409 Conflict returns error for pod controller retry and subsequent reconcile skips replacement pod", func(t *testing.T) {
		harvFakeClient := fakegenerated.NewSimpleClientset()
		vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: ns, UID: uid}}
		vmim := newTestStorageMigrationVMIM(ns, oldVMIMName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)
		cachedOldPod := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, vmi, corev1.PodSucceeded, createdBeforeEnd)
		liveReplacementPod := newTestSourceLauncherPod(ns, sourcePodName, replacedUID, vmi, corev1.PodRunning, metav1.NewTime(endTime.Add(time.Second)))

		require.NoError(t, harvFakeClient.Tracker().Add(vmi))
		require.NoError(t, harvFakeClient.Tracker().Add(liveReplacementPod))

		deleteCalls := 0
		harvFakeClient.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			delAction, ok := action.(k8stesting.DeleteAction)
			if !ok {
				return false, nil, nil
			}
			opts := delAction.GetDeleteOptions()
			if delAction.GetNamespace() == ns &&
				delAction.GetName() == sourcePodName &&
				opts.Preconditions != nil &&
				opts.Preconditions.UID != nil &&
				*opts.Preconditions.UID == sourcePodUID {
				deleteCalls++
				return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, sourcePodName, errors.New("UID precondition failed"))
			}
			return false, nil, nil
		})

		h := &Handler{
			vmiCache:  fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
			pods:      fakeclients.PodClient(harvFakeClient.CoreV1().Pods),
			vmimCache: newIndexedVMIMCache(t, vmim),
		}

		// Stale cached pod hits 409 Conflict from UID precondition and returns error to requeue.
		_, err := h.OnPodChanged("", cachedOldPod)
		assert.Error(t, err)
		assert.Equal(t, 1, deleteCalls)

		// Once informer cache catches up to the replacement pod (Running or even Succeeded after EndTimestamp),
		// reconcile skips it without calling DELETE.
		_, err = h.OnPodChanged("", liveReplacementPod)
		assert.NoError(t, err)
		assert.Equal(t, 1, deleteCalls, "must not delete running replacement pod")

		completedReplacementPod := liveReplacementPod.DeepCopy()
		completedReplacementPod.Status.Phase = corev1.PodSucceeded
		_, err = h.OnPodChanged("", completedReplacementPod)
		assert.NoError(t, err)
		assert.Equal(t, 1, deleteCalls, "must not delete completed replacement pod created after EndTimestamp")

		gotPod, getErr := h.pods.Get(ns, sourcePodName, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.Equal(t, replacedUID, gotPod.UID)
	})

	t.Run("429 retry on pod key never writes RQ, VMI, or VM even after a newer migration starts", func(t *testing.T) {
		clientset := fakecore.NewSimpleClientset()
		harvFakeClient := fakegenerated.NewSimpleClientset()

		rqKey := util.GenerateAnnotationKeyMigratingVMUID(uid)
		rqVal := fmt.Sprintf(vmResourceLimitStr, memory1Gi)
		rq := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   ns,
				Name:        resourceQuotaName,
				Labels:      map[string]string{util.LabelManagementDefaultResourceQuota: "true"},
				Annotations: map[string]string{rqKey: rqVal},
			},
			Spec: corev1.ResourceQuotaSpec{
				Hard: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceLimitsCPU:    *resource.NewQuantity(2, resource.DecimalSI),
					corev1.ResourceLimitsMemory: *resource.NewQuantity(memory1Gi*4, resource.BinarySI),
				},
			},
		}
		vmi := &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      vmName,
				Namespace: ns,
				UID:       uid,
				Annotations: map[string]string{
					util.AnnotationMigrationUID:    string(newVMIMUID),
					util.AnnotationMigrationState:  StateMigrating,
					util.AnnotationMigrationTarget: "node-3",
				},
			},
		}
		vm := &kubevirtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: ns},
		}
		oldVMIM := newTestStorageMigrationVMIM(ns, oldVMIMName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)
		pod := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, vmi, corev1.PodSucceeded, createdBeforeEnd)

		require.NoError(t, clientset.Tracker().Add(rq))
		require.NoError(t, harvFakeClient.Tracker().Add(vmi))
		require.NoError(t, harvFakeClient.Tracker().Add(vm))
		require.NoError(t, harvFakeClient.Tracker().Add(pod))

		rqWrites := 0
		clientset.PrependReactor("update", "resourcequotas", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			rqWrites++
			return false, nil, nil
		})
		vmWrites := 0
		harvFakeClient.PrependReactor("update", "virtualmachines", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			vmWrites++
			return false, nil, nil
		})
		vmiWrites := 0
		harvFakeClient.PrependReactor("update", "virtualmachineinstances", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			vmiWrites++
			return false, nil, nil
		})

		attempt := 0
		harvFakeClient.PrependReactor("delete", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			attempt++
			if attempt == 1 {
				return true, nil, apierrors.NewTooManyRequests("rate limited", 1)
			}
			return false, nil, nil
		})

		h := &Handler{
			rqs:       fakeclients.ResourceQuotaClient(clientset.CoreV1().ResourceQuotas),
			rqCache:   fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
			nsCache:   fakeclients.NamespaceCache(clientset.CoreV1().Namespaces),
			vmiCache:  fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
			vms:       fakeclients.VirtualMachineClient(harvFakeClient.KubevirtV1().VirtualMachines),
			vmCache:   fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
			pods:      fakeclients.PodClient(harvFakeClient.CoreV1().Pods),
			podCache:  fakeclients.PodCache(harvFakeClient.CoreV1().Pods),
			vmimCache: newIndexedVMIMCache(t, oldVMIM),
		}

		// First attempt hits 429; controller returns 429 to retry on the pod key while leaving the pod present.
		_, err := h.OnPodChanged("", pod)
		assert.True(t, apierrors.IsTooManyRequests(err), "expected 429 TooManyRequests error, got %v", err)
		assert.Equal(t, 1, attempt)
		_, getPodErr := h.podCache.Get(ns, sourcePodName)
		assert.NoError(t, getPodErr, "source pod must remain present after first 429")

		// Second attempt succeeds on pod key retry.
		_, err = h.OnPodChanged("", pod)
		assert.NoError(t, err)
		assert.Equal(t, 2, attempt)

		_, getPodErr = h.podCache.Get(ns, sourcePodName)
		assert.True(t, apierrors.IsNotFound(getPodErr), "source pod must be deleted on retry")

		assert.Zero(t, rqWrites, "pod cleanup retry must never write ResourceQuota")
		assert.Zero(t, vmWrites, "pod cleanup retry must never write VirtualMachine")
		assert.Zero(t, vmiWrites, "pod cleanup retry must never write VirtualMachineInstance")

		gotRQ, err := h.rqCache.Get(ns, resourceQuotaName)
		require.NoError(t, err)
		assert.Equal(t, rqVal, gotRQ.Annotations[rqKey])

		gotVMI, err := h.vmiCache.Get(ns, vmName)
		require.NoError(t, err)
		assert.Equal(t, string(newVMIMUID), gotVMI.Annotations[util.AnnotationMigrationUID])
		assert.Equal(t, StateMigrating, gotVMI.Annotations[util.AnnotationMigrationState])
		assert.Equal(t, "node-3", gotVMI.Annotations[util.AnnotationMigrationTarget])
	})

	t.Run("dual-watch ordering: pod succeeds before VMIM becomes eligible, then VMIM enqueues pod", func(t *testing.T) {
		clientset := fakecore.NewSimpleClientset()
		harvFakeClient := fakegenerated.NewSimpleClientset()

		vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: ns, UID: uid}}
		pod := newTestSourceLauncherPod(ns, sourcePodName, sourcePodUID, vmi, corev1.PodSucceeded, createdBeforeEnd)
		runningVMIM := newTestStorageMigrationVMIM(ns, oldVMIMName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)
		runningVMIM.Status.Phase = kubevirtv1.MigrationRunning
		runningVMIM.Status.MigrationState.Completed = false

		require.NoError(t, harvFakeClient.Tracker().Add(vmi))
		require.NoError(t, harvFakeClient.Tracker().Add(pod))

		vmimCache := newIndexedVMIMCache(t, runningVMIM)
		fakePodCtrl := &fakePodController{}
		h := &Handler{
			rqs:           fakeclients.ResourceQuotaClient(clientset.CoreV1().ResourceQuotas),
			rqCache:       fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
			nsCache:       fakeclients.NamespaceCache(clientset.CoreV1().Namespaces),
			vmiCache:      fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
			vmCache:       fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
			pods:          fakeclients.PodClient(harvFakeClient.CoreV1().Pods),
			podCache:      fakeclients.PodCache(harvFakeClient.CoreV1().Pods),
			podController: fakePodCtrl,
			vmimCache:     vmimCache,
		}

		// Step 1: Pod turns Succeeded before VMIM becomes eligible -> nothing deleted yet.
		_, err := h.OnPodChanged("", pod)
		assert.NoError(t, err)
		_, getErr := h.podCache.Get(ns, sourcePodName)
		assert.NoError(t, getErr)

		// Step 2: VMIM becomes eligible and updates index; OnVmimChanged enqueues source pod.
		succeededVMIM := newTestStorageMigrationVMIM(ns, oldVMIMName, vmName, vmimUID, sourcePodName, targetPodName, &endTime)
		require.NoError(t, vmimCache.indexer.Update(succeededVMIM))
		_, err = h.OnVmimChanged("", succeededVMIM)
		assert.NoError(t, err)
		assert.Equal(t, []string{ns + "/" + sourcePodName}, fakePodCtrl.enqueued)

		// Step 3: Enqueued pod is reconciled and deleted.
		_, err = h.OnPodChanged("", pod)
		assert.NoError(t, err)
		_, getErr = h.podCache.Get(ns, sourcePodName)
		assert.True(t, apierrors.IsNotFound(getErr))
	})
}
