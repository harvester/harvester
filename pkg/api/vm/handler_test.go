package vm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8suser "k8s.io/apiserver/pkg/authentication/user"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	kubevirtutil "kubevirt.io/kubevirt/pkg/virt-operator/util"

	cniv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/migration"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestIsDrainedMaintenanceCondition(t *testing.T) {
	tests := []struct {
		name    string
		status  corev1.ConditionStatus
		reason  string
		drained bool
	}{
		{name: "validating", status: corev1.ConditionTrue, reason: util.NodeConditionReasonValidating, drained: true},
		{name: "completed", status: corev1.ConditionTrue, reason: util.NodeConditionReasonCompleted, drained: true},
		{name: "timeout error", status: corev1.ConditionTrue, reason: util.NodeConditionReasonError, drained: true},
		{name: "pre-check error", status: corev1.ConditionFalse, reason: util.NodeConditionReasonError, drained: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := &corev1.Node{}
			util.SetMaintenanceModeCondition(node, test.status, test.reason, test.name)
			assert.Equal(t, test.drained, isDrained(node))
		})
	}
}

func TestMigrateAction(t *testing.T) {
	type input struct {
		namespace  string
		name       string
		nodeName   string
		vmInstance *kubevirtv1.VirtualMachineInstance
		kubeVirt   *kubevirtv1.KubeVirt
	}
	type output struct {
		vmInstanceMigrations []*kubevirtv1.VirtualMachineInstanceMigration
		err                  error
	}
	var testCases = []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "VMI not found",
			given: input{
				namespace:  "default",
				name:       "test",
				vmInstance: nil,
				kubeVirt:   nil,
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  apierrors.NewNotFound(kubevirtv1.Resource("virtualmachineinstances"), "test"),
			},
		},
		{
			name: "VMI is not running",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Pending,
					},
				},
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  errors.New("The VM is not in running state"),
			},
		},
		{
			name: "VMI's ready status is false",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Running,
						Conditions: []kubevirtv1.VirtualMachineInstanceCondition{
							{
								Type:   kubevirtv1.VirtualMachineInstanceReady,
								Status: corev1.ConditionFalse,
							},
						},
					},
				},
				kubeVirt: nil,
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  errors.New("Can't migrate the VM, the VM is not in ready status"),
			},
		},
		{
			name: "VMI's ready status is unknown",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Running,
						Conditions: []kubevirtv1.VirtualMachineInstanceCondition{
							{
								Type:   kubevirtv1.VirtualMachineInstanceReady,
								Status: corev1.ConditionUnknown,
							},
						},
					},
				},
				kubeVirt: nil,
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  errors.New("Can't migrate the VM, the VM is not in ready status"),
			},
		},
		{
			name: "kubevirt not found",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Running,
						Conditions: []kubevirtv1.VirtualMachineInstanceCondition{
							{
								Type:   kubevirtv1.VirtualMachineInstanceReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
				kubeVirt: nil,
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  apierrors.NewNotFound(kubevirtv1.Resource("kubevirts"), "kubevirt"),
			},
		},
		{
			name: "kubevirt condition not found",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Running,
						Conditions: []kubevirtv1.VirtualMachineInstanceCondition{
							{
								Type:   kubevirtv1.VirtualMachineInstanceReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
				kubeVirt: &kubevirtv1.KubeVirt{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "harvester-system",
						Name:      "kubevirt",
					},
					Status: kubevirtv1.KubeVirtStatus{},
				},
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  errors.New("KubeVirt is not ready"),
			},
		},
		{
			name: "Migration is triggered",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Running,
						Conditions: []kubevirtv1.VirtualMachineInstanceCondition{
							{
								Type:   kubevirtv1.VirtualMachineInstanceReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
				kubeVirt: &kubevirtv1.KubeVirt{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "harvester-system",
						Name:      "kubevirt",
					},
					Status: kubevirtv1.KubeVirtStatus{
						Conditions: []kubevirtv1.KubeVirtCondition{
							{
								Type:   kubevirtv1.KubeVirtConditionAvailable,
								Status: corev1.ConditionTrue,
								Reason: kubevirtutil.ConditionReasonDeploymentReady,
							},
						},
					},
				},
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{
					{
						ObjectMeta: metav1.ObjectMeta{
							Namespace:    "default",
							GenerateName: "test-",
						},
						Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
							VMIName: "test",
						},
					},
				},
				err: nil,
			},
		},
	}

	fakeNodeList := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "fake-node1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "fake-node2",
			},
		},
	}

	for _, tc := range testCases {
		var clientset = fake.NewSimpleClientset()
		if tc.given.vmInstance != nil {
			err := clientset.Tracker().Add(tc.given.vmInstance)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}
		if tc.given.kubeVirt != nil {
			err := clientset.Tracker().Add(tc.given.kubeVirt)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}
		for _, node := range fakeNodeList {
			err := clientset.Tracker().Add(node)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}

		var handler = &vmActionHandler{
			nodeCache:     fakeclients.NodeCache(clientset.CoreV1().Nodes),
			kubevirtCache: fakeclients.KubeVirtCache(clientset.KubevirtV1().KubeVirts),
			vmiClient:     fakeclients.VirtualMachineInstanceClient(clientset.KubevirtV1().VirtualMachineInstances),
			vmiCache:      fakeclients.VirtualMachineInstanceCache(clientset.KubevirtV1().VirtualMachineInstances),
			vmimClient:    fakeclients.VirtualMachineInstanceMigrationClient(clientset.KubevirtV1().VirtualMachineInstanceMigrations),
			vmimCache:     fakeclients.VirtualMachineInstanceMigrationCache(clientset.KubevirtV1().VirtualMachineInstanceMigrations),
		}

		var actual output
		var err error
		actual.err = handler.migrate(context.Background(), tc.given.namespace, tc.given.name, tc.given.nodeName)
		actual.vmInstanceMigrations, err = handler.vmimCache.List(tc.given.namespace, labels.Everything())
		assert.Nil(t, err, "List should return no error")

		assert.Equal(t, tc.expected.vmInstanceMigrations, actual.vmInstanceMigrations, "case %q", tc.name)
		if tc.expected.err != nil && actual.err != nil {
			//errors from pkg/errors track stacks so we only compare the error string here
			assert.Equal(t, tc.expected.err.Error(), actual.err.Error(), "case %q", tc.name)
		} else {
			assert.Equal(t, tc.expected.err, actual.err, "case %q", tc.name)
		}
	}

}

func TestAbortMigrateAction(t *testing.T) {
	type input struct {
		namespace           string
		name                string
		vmInstance          *kubevirtv1.VirtualMachineInstance
		vmInstanceMigration *kubevirtv1.VirtualMachineInstanceMigration
	}
	type output struct {
		vmInstanceMigrations []*kubevirtv1.VirtualMachineInstanceMigration
		err                  error
	}
	createVMIMigration := func(phase kubevirtv1.VirtualMachineInstanceMigrationPhase) *kubevirtv1.VirtualMachineInstanceMigration {
		return &kubevirtv1.VirtualMachineInstanceMigration{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-migration",
				UID:       "test-uid",
			},
			Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
				VMIName: "test",
			},
			Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
				Phase: phase,
			},
		}
	}
	createVMI := func(annotations map[string]string) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "default",
				Name:        "test",
				Annotations: annotations,
			},
			Status: kubevirtv1.VirtualMachineInstanceStatus{
				Phase: kubevirtv1.Running,
				MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
					Completed:    false,
					MigrationUID: "test-uid",
				},
			},
		}
	}

	var testCases = []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "VMI migration is not started",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase:          kubevirtv1.Pending,
						MigrationState: nil,
					},
				},
				vmInstanceMigration: nil,
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  errors.New("The VM is not in migrating state"),
			},
		},
		{
			name: "VMI migration is completed",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Pending,
						MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
							Completed: true,
						},
					},
				},
				vmInstanceMigration: &kubevirtv1.VirtualMachineInstanceMigration{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test-migration",
					},
					Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
						VMIName: "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
						Phase: kubevirtv1.MigrationSucceeded,
					},
				},
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{
					{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "default",
							Name:      "test-migration",
						},
						Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
							VMIName: "test",
						},
						Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
							Phase: kubevirtv1.MigrationSucceeded,
						},
					},
				},
				err: errors.New("The VM is not in migrating state"),
			},
		},
		{
			name: "Abort VMI migration successfully",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: createVMI(map[string]string{
					util.AnnotationMigrationTarget: "test-uid",
					util.AnnotationMigrationState:  migration.StateMigrating,
				}),
				vmInstanceMigration: createVMIMigration(kubevirtv1.MigrationRunning),
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  nil,
			},
		},
		{
			name: "Abort VMI migration successfully in pending state",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
						Annotations: map[string]string{
							util.AnnotationMigrationTarget: "test-uid",
							util.AnnotationMigrationState:  migration.StatePending,
						},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						Phase: kubevirtv1.Running,
						MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
							Completed:    false,
							MigrationUID: "test-uid",
						},
					},
				},
				vmInstanceMigration: &kubevirtv1.VirtualMachineInstanceMigration{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test-migration",
						UID:       "test-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
						VMIName: "test",
					},
					Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{
						Phase: kubevirtv1.MigrationPending,
					},
				},
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{},
				err:                  nil,
			},
		},
		{
			name: "Cannot abort VMI migration in failed state",
			given: input{
				namespace: "default",
				name:      "test",
				vmInstance: createVMI(map[string]string{
					util.AnnotationMigrationTarget: "test-uid",
					util.AnnotationMigrationState:  migration.StateMigrating,
				}),
				vmInstanceMigration: createVMIMigration(kubevirtv1.MigrationFailed),
			},
			expected: output{
				vmInstanceMigrations: []*kubevirtv1.VirtualMachineInstanceMigration{
					createVMIMigration(kubevirtv1.MigrationFailed),
				},
				err: errors.New("cannot abort the migration as it is in \"Failed\" phase"),
			},
		},
	}

	for _, tc := range testCases {
		var clientset = fake.NewSimpleClientset()
		if tc.given.vmInstance != nil {
			err := clientset.Tracker().Add(tc.given.vmInstance)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}
		if tc.given.vmInstanceMigration != nil {
			err := clientset.Tracker().Add(tc.given.vmInstanceMigration)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}

		var handler = &vmActionHandler{
			vmiClient:  fakeclients.VirtualMachineInstanceClient(clientset.KubevirtV1().VirtualMachineInstances),
			vmiCache:   fakeclients.VirtualMachineInstanceCache(clientset.KubevirtV1().VirtualMachineInstances),
			vmimClient: fakeclients.VirtualMachineInstanceMigrationClient(clientset.KubevirtV1().VirtualMachineInstanceMigrations),
			vmimCache:  fakeclients.VirtualMachineInstanceMigrationCache(clientset.KubevirtV1().VirtualMachineInstanceMigrations),
		}

		var actual output
		var err error
		actual.err = handler.abortMigration(tc.given.namespace, tc.given.name)
		actual.vmInstanceMigrations, err = handler.vmimCache.List(tc.given.namespace, labels.Everything())
		assert.Nil(t, err, "List should return no error")

		assert.Equal(t, tc.expected.vmInstanceMigrations, actual.vmInstanceMigrations, "case %q", tc.name)
		if tc.expected.err != nil && actual.err != nil {
			//errors from pkg/errors track stacks so we only compare the error string here
			assert.Equal(t, tc.expected.err.Error(), actual.err.Error(), "case %q", tc.name)
		} else {
			assert.Equal(t, tc.expected.err, actual.err, "case %q", tc.name)
		}
	}

}

func TestAddVolume(t *testing.T) {
	type input struct {
		namespace string
		name      string
		input     AddVolumeInput
		pvc       *corev1.PersistentVolumeClaim
	}
	type output struct {
		err error
	}
	var testCases = []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "Volume source not found",
			given: input{
				namespace: "default",
				name:      "test",
				input: AddVolumeInput{
					DiskName:         "disk",
					VolumeSourceName: "not-exist",
				},
			},
			expected: output{
				err: errors.New("persistentvolumeclaims \"not-exist\" not found"),
			},
		},
	}

	for _, tc := range testCases {
		var clientset = fake.NewSimpleClientset()
		if tc.given.pvc != nil {
			err := clientset.Tracker().Add(tc.given.pvc)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}

		var handler = &vmActionHandler{
			pvcCache: fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
		}

		var actual output
		actual.err = handler.addVolume(context.Background(), tc.given.namespace, tc.given.namespace, tc.given.input)

		if tc.expected.err != nil && actual.err != nil {
			//errors from pkg/errors track stacks so we only compare the error string here
			assert.Equal(t, tc.expected.err.Error(), actual.err.Error(), "case %q", tc.name)
		} else {
			assert.Equal(t, tc.expected.err, actual.err, "case %q", tc.name)
		}
	}
}

func TestRemoveVolume(t *testing.T) {
	type input struct {
		namespace string
		name      string
		input     RemoveVolumeInput
		vm        *kubevirtv1.VirtualMachine
	}
	type output struct {
		err error
	}
	var testCases = []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "VM instance not found",
			given: input{
				namespace: "default",
				name:      "test",
				input: RemoveVolumeInput{
					DiskName: "test",
				},
			},
			expected: output{
				err: errors.New("virtualmachines.kubevirt.io \"test\" not found"),
			},
		},
		{
			name: "Hotplug disk not found",
			given: input{
				namespace: "default",
				name:      "test",
				input: RemoveVolumeInput{
					DiskName: "not-exist",
				},
				vm: &kubevirtv1.VirtualMachine{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test",
					},
					Spec: kubevirtv1.VirtualMachineSpec{
						Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
							Spec: kubevirtv1.VirtualMachineInstanceSpec{
								Volumes: nil,
							},
						},
					},
				},
			},
			expected: output{
				err: errors.New("disk `not-exist` not found in virtual machine `default/test`"),
			},
		},
	}

	for _, tc := range testCases {
		var clientset = fake.NewSimpleClientset()
		if tc.given.vm != nil {
			err := clientset.Tracker().Add(tc.given.vm)
			assert.Nil(t, err, "Mock resource should add into fake controller tracker")
		}

		var handler = &vmActionHandler{
			vmCache:  fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
			pvcCache: fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
		}

		var actual output
		actual.err = handler.removeVolume(context.Background(), tc.given.namespace, tc.given.name, tc.given.input)

		if tc.expected.err != nil && actual.err != nil {
			//errors from pkg/errors track stacks so we only compare the error string here
			assert.Equal(t, tc.expected.err.Error(), actual.err.Error(), "case %q", tc.name)
		} else {
			assert.Equal(t, tc.expected.err, actual.err, "case %q", tc.name)
		}
	}
}

func Test_vmActionHandler_findMigratableNodesByVMI(t *testing.T) {
	type args struct {
		vmi      *kubevirtv1.VirtualMachineInstance
		pods     []*corev1.Pod
		kubeVirt *kubevirtv1.KubeVirt
	}
	tests := []struct {
		name string
		args args
		want []string
		err  error
	}{
		{
			name: "Get migratable nodes by network selector from pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-network",
						Namespace: "default",
						UID:       "vmi-network-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{
							"network": "a",
						},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-network-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "virt-launcher-test-network",
						Namespace: "default",
						UID:       "pod-network-uid",
						Labels: map[string]string{
							kubevirtv1.CreatedByLabel: "vmi-network-uid",
						},
					},
					Spec: corev1.PodSpec{
						NodeName: "node1",
						NodeSelector: map[string]string{
							"network":                  "a",
							kubevirtv1.NodeSchedulable: "true",
						},
					},
				}},
			},
			want: []string{
				"node2",
			},
		},
		{
			name: "Get migratable nodes by network and zone selectors from pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-zone",
						Namespace: "default",
						UID:       "vmi-zone-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{
							"network": "a",
							"zone":    "zone2",
						},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-zone-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-zone",
							Namespace: "default",
							UID:       "pod-zone-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-zone-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node1",
							NodeSelector: map[string]string{
								"network":                  "a",
								"zone":                     "zone2",
								kubevirtv1.NodeSchedulable: "true",
							},
						},
					},
				},
			},
			want: []string{
				"node2",
			},
		},
		{
			name: "User defined custom selector from pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-custom",
						Namespace: "default",
						UID:       "vmi-custom-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{
							"user.custom/label": "a",
						},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-custom-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "virt-launcher-test-custom",
						Namespace: "default",
						UID:       "pod-custom-uid",
						Labels: map[string]string{
							kubevirtv1.CreatedByLabel: "vmi-custom-uid",
						},
					},
					Spec: corev1.PodSpec{
						NodeName: "node1",
						NodeSelector: map[string]string{
							"user.custom/label":        "a",
							kubevirtv1.NodeSchedulable: "true",
						},
					},
				}},
			},
			want: []string{
				"node3",
			},
		},
		{
			name: "Get migratable nodes by CPU model and features from pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cpu",
						Namespace: "default",
						UID:       "vmi-cpu-uid",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node4",
						ActivePods: map[types.UID]string{
							"pod-cpu-uid": "node4",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-cpu",
							Namespace: "default",
							UID:       "pod-cpu-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-cpu-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node4",
							NodeSelector: map[string]string{
								kubevirtv1.CPUModelLabel + "EPYC-Rome": "true",
								kubevirtv1.CPUFeatureLabel + "xsaves":  "true",
								kubevirtv1.NodeSchedulable:             "true",
							},
						},
					},
				},
			},
			want: []string{},
		},
		{
			name: "No pod found returns error when no active pods",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-no-pod",
						Namespace: "default",
						UID:       "vmi-no-pod-uid",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
					},
				},
				pods: nil,
			},
			want: nil,
			err:  errors.New("there are no active pods for VMI: default/test-no-pod, migration target cannot be picked unless only 1 pod is active"),
		},
		{
			name: "Multiple active pods returns error during migration",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-multi-pod",
						Namespace: "default",
						UID:       "vmi-multi-pod-uid",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-multi-pod-1",
							Namespace: "default",
							UID:       "pod-multi-1-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-multi-pod-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node1",
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-multi-pod-2",
							Namespace: "default",
							UID:       "pod-multi-2-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-multi-pod-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node2",
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
						},
					},
				},
			},
			want: nil,
			err:  errors.New("there are multiple active pods for VMI: default/test-multi-pod, migration target can be picked only when at most 1 pod is active"),
		},
		{
			name: "Hostname label should be skipped from pod node selector",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-hostname-skip",
						Namespace: "default",
						UID:       "vmi-hostname-skip-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{
							"network": "a",
						},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-hostname-skip-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-hostname-skip",
							Namespace: "default",
							UID:       "pod-hostname-skip-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-hostname-skip-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node1",
							NodeSelector: map[string]string{
								corev1.LabelHostname:       "node1",
								"network":                  "a",
								kubevirtv1.NodeSchedulable: "true",
							},
						},
					},
				},
			},
			want: []string{
				"node2",
			},
		},
		{
			name: "Get migratable nodes by NodeAffinity with zone requirement",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-affinity-zone",
						Namespace: "default",
						UID:       "vmi-affinity-zone-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"zone2"}}}}}}}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-affinity-zone-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-affinity-zone",
							Namespace: "default",
							UID:       "pod-affinity-zone-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-affinity-zone-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node1",
							NodeSelector: map[string]string{
								kubevirtv1.NodeSchedulable: "true",
							},
							Affinity: &corev1.Affinity{
								NodeAffinity: &corev1.NodeAffinity{
									RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
										NodeSelectorTerms: []corev1.NodeSelectorTerm{
											{
												MatchExpressions: []corev1.NodeSelectorRequirement{
													{
														Key:      "zone",
														Operator: corev1.NodeSelectorOpIn,
														Values:   []string{"zone2"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			want: []string{
				"node2",
			},
		},
		{
			name: "Get migratable nodes by NodeAffinity with NotIn operator",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-affinity-notin",
						Namespace: "default",
						UID:       "vmi-affinity-notin-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"zone1"}}}}}}}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-affinity-notin-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-affinity-notin",
							Namespace: "default",
							UID:       "pod-affinity-notin-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-affinity-notin-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node1",
							NodeSelector: map[string]string{
								kubevirtv1.NodeSchedulable: "true",
							},
							Affinity: &corev1.Affinity{
								NodeAffinity: &corev1.NodeAffinity{
									RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
										NodeSelectorTerms: []corev1.NodeSelectorTerm{
											{
												MatchExpressions: []corev1.NodeSelectorRequirement{
													{
														Key:      "zone",
														Operator: corev1.NodeSelectorOpNotIn,
														Values:   []string{"zone1"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			want: []string{
				"node2", "node3", "node4", "node5",
			},
		},
		{
			name: "Get migratable nodes combining NodeSelector and NodeAffinity",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-combined",
						Namespace: "default",
						UID:       "vmi-combined-uid",
					},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{
							"network": "a",
						},
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "user.custom/label", Operator: corev1.NodeSelectorOpExists}}}}}}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node1",
						ActivePods: map[types.UID]string{
							"pod-combined-uid": "node1",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-combined",
							Namespace: "default",
							UID:       "pod-combined-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-combined-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node1",
							NodeSelector: map[string]string{
								"network":                  "a",
								kubevirtv1.NodeSchedulable: "true",
							},
							Affinity: &corev1.Affinity{
								NodeAffinity: &corev1.NodeAffinity{
									RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
										NodeSelectorTerms: []corev1.NodeSelectorTerm{
											{
												MatchExpressions: []corev1.NodeSelectorRequirement{
													{
														Key:      "user.custom/label",
														Operator: corev1.NodeSelectorOpExists,
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			want: []string{},
		},
		{
			name: "Get migratable nodes with host-model CPU features from pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-host-model",
						Namespace: "default",
						UID:       "vmi-host-model-uid",
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{
						NodeName: "node4",
						ActivePods: map[types.UID]string{
							"pod-host-model-uid": "node4",
						},
					},
				},
				pods: []*corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "virt-launcher-test-host-model",
							Namespace: "default",
							UID:       "pod-host-model-uid",
							Labels: map[string]string{
								kubevirtv1.CreatedByLabel: "vmi-host-model-uid",
							},
						},
						Spec: corev1.PodSpec{
							NodeName: "node4",
							NodeSelector: map[string]string{
								kubevirtv1.CPUFeatureLabel + "spec-ctrl": "true",
								kubevirtv1.CPUFeatureLabel + "ssbd":      "true",
								kubevirtv1.CPUModelLabel + "EPYC-Rome":   "true",
								kubevirtv1.NodeSchedulable:               "true",
							},
						},
					},
				},
			},
			want: []string{
				"node5",
			},
		},
		{
			name: "Node affinity changed live on the VMI wins over the running pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-live-pin", Namespace: "default", UID: "vmi-live-pin-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
								{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"node1"}},
							}}},
						}}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-live-pin", Namespace: "default", UID: "pod-live-pin-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-live-pin-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{kubevirtv1.NodeSchedulable: "true"}},
				}},
			},
			want: []string{},
		},
		{
			name: "Node selector changed live on the VMI replaces the value on the running pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-live-zone", Namespace: "default", UID: "vmi-live-zone-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{"zone": "zone3"},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-live-zone", Namespace: "default", UID: "pod-live-zone-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-live-zone-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{"zone": "zone2", kubevirtv1.NodeSchedulable: "true"}},
				}},
			},
			want: []string{"node3"},
		},
		{
			name: "Hostname node selector on the VMI leaves no migration target",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-vmi-hostname", Namespace: "default", UID: "vmi-vmi-hostname-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						NodeSelector: map[string]string{corev1.LabelHostname: "node1"},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-vmi-hostname", Namespace: "default", UID: "pod-vmi-hostname-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-vmi-hostname-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{corev1.LabelHostname: "node1", kubevirtv1.NodeSchedulable: "true"}},
				}},
			},
			want: []string{},
		},
		{
			name: "Node selector terms are ORed",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-or-terms", Namespace: "default", UID: "vmi-or-terms-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"zone2"}}}},
								{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"zone3"}}}},
							},
						}}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-or-terms", Namespace: "default", UID: "pod-or-terms-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-or-terms-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{kubevirtv1.NodeSchedulable: "true"}},
				}},
			},
			want: []string{"node2", "node3"},
		},
		{
			name: "Cluster-wide node selectors from the KubeVirt configuration are kept",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-wide", Namespace: "default", UID: "vmi-cluster-wide-uid"},
					Status:     kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-cluster-wide", Namespace: "default", UID: "pod-cluster-wide-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-cluster-wide-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{"network": "a", kubevirtv1.NodeSchedulable: "true"}},
				}},
				kubeVirt: &kubevirtv1.KubeVirt{
					ObjectMeta: metav1.ObjectMeta{Name: util.KubeVirtObjectName, Namespace: util.HarvesterSystemNamespaceName},
					Spec: kubevirtv1.KubeVirtSpec{Configuration: kubevirtv1.KubeVirtConfiguration{
						DeveloperConfiguration: &kubevirtv1.DeveloperConfiguration{NodeSelectors: map[string]string{"network": "a"}},
					}},
				},
			},
			want: []string{"node2"},
		},
		{
			name: "Architecture node selector from the VMI architecture is kept",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-arch", Namespace: "default", UID: "vmi-arch-uid"},
					Spec:       kubevirtv1.VirtualMachineInstanceSpec{Architecture: "amd64"},
					Status:     kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-arch", Namespace: "default", UID: "pod-arch-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-arch-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{corev1.LabelArchStable: "amd64", kubevirtv1.NodeSchedulable: "true"}},
				}},
			},
			want: []string{"node2", "node3"},
		},
		{
			name: "Forbidden CPU features are rejected in every node selector term",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-forbid", Namespace: "default", UID: "vmi-forbid-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Domain: kubevirtv1.DomainSpec{CPU: &kubevirtv1.CPU{
							Model:    "EPYC-Rome",
							Features: []kubevirtv1.CPUFeature{{Name: "ssbd", Policy: "forbid"}},
						}},
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: kubevirtv1.CPUFeatureLabel + "xsaves", Operator: corev1.NodeSelectorOpExists}}},
								{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: kubevirtv1.CPUFeatureLabel + "spec-ctrl", Operator: corev1.NodeSelectorOpExists}}},
							},
						}}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-forbid", Namespace: "default", UID: "pod-forbid-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-forbid-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{
						kubevirtv1.CPUModelLabel + "EPYC-Rome": "true",
						kubevirtv1.NodeSchedulable:             "true",
					}},
				}},
			},
			want: []string{"node4"},
		},
		{
			name: "Obsolete host model nodes are rejected for host-model VMIs",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-obsolete", Namespace: "default", UID: "vmi-obsolete-uid"},
					Spec:       kubevirtv1.VirtualMachineInstanceSpec{NodeSelector: map[string]string{"zone": "zone6"}},
					Status:     kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-obsolete", Namespace: "default", UID: "pod-obsolete-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-obsolete-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{"zone": "zone1"}},
				}},
			},
			want: []string{},
		},
		{
			name: "Obsolete host model nodes are kept for VMIs with a named CPU model",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-named-model", Namespace: "default", UID: "vmi-named-model-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Domain:       kubevirtv1.DomainSpec{CPU: &kubevirtv1.CPU{Model: "Skylake-Server"}},
						NodeSelector: map[string]string{"zone": "zone6"},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-named-model", Namespace: "default", UID: "pod-named-model-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-named-model-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{"zone": "zone1"}},
				}},
			},
			want: []string{"node6"},
		},
		{
			name: "User selector removed from the VMI is not restored from the running pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-removed-selector", Namespace: "default", UID: "vmi-removed-selector-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Domain: kubevirtv1.DomainSpec{CPU: &kubevirtv1.CPU{Model: "EPYC-Rome"}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-removed-selector", Namespace: "default", UID: "pod-removed-selector-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-removed-selector-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{
						kubevirtv1.CPUModelLabel + "EPYC-Rome": "true",
						kubevirtv1.CPUFeatureLabel + "avx2":    "true",
						kubevirtv1.NodeSchedulable:             "true",
					}},
				}},
			},
			want: []string{"node4", "node5"},
		},
		{
			name: "KubeVirt generated selectors of the VMI CPU features are restored from the running pod",
			args: args{
				vmi: &kubevirtv1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{Name: "test-generated-selector", Namespace: "default", UID: "vmi-generated-selector-uid"},
					Spec: kubevirtv1.VirtualMachineInstanceSpec{
						Domain: kubevirtv1.DomainSpec{CPU: &kubevirtv1.CPU{
							Model:    "EPYC-Rome",
							Features: []kubevirtv1.CPUFeature{{Name: "xsaves", Policy: "require"}},
						}},
					},
					Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node1"},
				},
				pods: []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "virt-launcher-test-generated-selector", Namespace: "default", UID: "pod-generated-selector-uid",
						Labels: map[string]string{kubevirtv1.CreatedByLabel: "vmi-generated-selector-uid"},
					},
					Spec: corev1.PodSpec{NodeName: "node1", NodeSelector: map[string]string{
						kubevirtv1.CPUModelLabel + "EPYC-Rome": "true",
						kubevirtv1.CPUFeatureLabel + "xsaves":  "true",
						kubevirtv1.NodeSchedulable:             "true",
					}},
				}},
			},
			want: []string{"node4"},
		},
	}

	fakeNodeList := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
				Labels: map[string]string{
					"user.custom/label":        "a",
					"network":                  "a",
					"zone":                     "zone1",
					kubevirtv1.NodeSchedulable: "true",
					kubevirtv1.CPUModelLabel + "EPYC-Rome-default": "true",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
				Labels: map[string]string{
					corev1.LabelArchStable:     "amd64",
					"network":                  "a",
					"zone":                     "zone2",
					kubevirtv1.NodeSchedulable: "true",
					kubevirtv1.CPUModelLabel + "EPYC-Rome-default": "true",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node3",
				Labels: map[string]string{
					corev1.LabelArchStable:     "amd64",
					"user.custom/label":        "a",
					"network":                  "b",
					"zone":                     "zone3",
					kubevirtv1.NodeSchedulable: "true",
					kubevirtv1.CPUModelLabel + "EPYC-Rome-default": "true",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node4",
				Labels: map[string]string{
					kubevirtv1.NodeSchedulable:             "true",
					kubevirtv1.CPUModelLabel + "EPYC-Rome": "true",
					kubevirtv1.CPUFeatureLabel + "xsaves":  "true",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node5",
				Labels: map[string]string{
					kubevirtv1.NodeSchedulable:               "true",
					kubevirtv1.CPUModelLabel + "EPYC-Rome":   "true",
					kubevirtv1.CPUFeatureLabel + "spec-ctrl": "true",
					kubevirtv1.CPUFeatureLabel + "ssbd":      "true",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node6",
				Labels: map[string]string{
					"zone":                                  "zone6",
					kubevirtv1.NodeHostModelIsObsoleteLabel: "true",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "unschedulable-node",
				Labels: map[string]string{
					"network": "a",
					"zone":    "zone2",
				},
			},
			Spec: corev1.NodeSpec{
				Unschedulable: true,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "unschedulable-node2",
				Labels: map[string]string{
					"user.custom/label": "a",
					"network":           "a",
					"zone":              "zone2",
				},
			},
			Spec: corev1.NodeSpec{
				Taints: []corev1.Taint{
					{Key: corev1.TaintNodeUnschedulable},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "unreachable-node",
				Labels: map[string]string{
					"user.custom/label": "a",
					"network":           "a",
					"zone":              "zone2",
				},
			},
			Spec: corev1.NodeSpec{
				Taints: []corev1.Taint{
					{Key: corev1.TaintNodeUnreachable},
				},
			},
		},
	}

	var clientset = fake.NewSimpleClientset()
	for _, node := range fakeNodeList {
		err := clientset.Tracker().Add(node)
		assert.Nil(t, err, "Mock resource should add into fake controller tracker")
	}
	var nodeCache = fakeclients.NodeCache(clientset.CoreV1().Nodes)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fresh clientset for each test to avoid pod interference
			clientset := fake.NewSimpleClientset()
			for _, pod := range tt.args.pods {
				err := clientset.Tracker().Add(pod)
				assert.Nil(t, err, "Mock pod should add into fake controller tracker")
			}

			if tt.args.kubeVirt != nil {
				err := clientset.Tracker().Add(tt.args.kubeVirt)
				assert.Nil(t, err, "Mock KubeVirt should add into fake controller tracker")
			}

			var podCache = fakeclients.PodCache(clientset.CoreV1().Pods)

			h := &vmActionHandler{
				nodeCache:     nodeCache,
				podCache:      podCache,
				kubevirtCache: fakeclients.KubeVirtCache(clientset.KubevirtV1().KubeVirts),
			}
			got, err := h.findMigratableNodesByVMI(tt.args.vmi)
			if tt.err != nil && err != nil {
				assert.Equal(t, tt.err.Error(), err.Error(), "case %q", tt.name)
			}
			assert.Equalf(t, tt.want, got, "findMigratableNodesByVMI(%v)", tt.args.vmi)
		})
	}
}

func Test_isVmNetworkHotpluggable(t *testing.T) {
	type input struct {
		nad *cniv1.NetworkAttachmentDefinition
	}
	type output struct {
		isHotpluggable bool
	}
	testCases := []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "L2VlanNetwork is hot-pluggable",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","name":"vlan1","type":"bridge","bridge":"mgmt-br","promiscMode":true,"vlan":1,"ipam":{}}`,
					},
				},
			},
			expected: output{
				isHotpluggable: true,
			},
		},
		{
			name: "L2VlanTrunkNetwork is hot-pluggable",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","name":"vlan1-10","type":"bridge","bridge":"mgmt-br","promiscMode":true,"vlan":0,"ipam":{},"vlanTrunk":[{"minID":1,"maxID":10}]}`,
					},
				},
			},
			expected: output{
				isHotpluggable: true,
			},
		},
		{
			name: "UntaggedNetwork is hot-pluggable",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","name":"untagged","type":"bridge","bridge":"mgmt-br","promiscMode":true,"ipam":{}}`,
					},
				},
			},
			expected: output{
				isHotpluggable: true,
			},
		},
		{
			name: "OverlayNetwork isn't hot-pluggable",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","name":"overlay","type":"kube-ovn","provider":"overlay.default.ovn","server_socket":"/run/openvswitch/kube-ovn-daemon.sock"}`,
					},
				},
			},
			expected: output{
				isHotpluggable: false,
			},
		},
		{
			name: "migration network isn't hot-pluggable, although it's already filtered out from FE",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vm-migration-network-rqmmg",
						Namespace: "harvester-system",
						Annotations: map[string]string{
							"vm-migration-network.settings.harvesterhci.io": "true",
						},
						Labels: map[string]string{
							"network.harvesterhci.io/clusternetwork":             "migration",
							"network.harvesterhci.io/ready":                      "true",
							"network.harvesterhci.io/type":                       "L2VlanNetwork",
							"network.harvesterhci.io/vlan-id":                    "1",
							"vm-migration-network.settings.harvesterhci.io/hash": "194c07126764f0ebcd996eee3c7c4c0735fa3145",
						},
					},
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","type":"bridge","bridge":"migration-br","promiscMode":true,"vlan":1,"ipam":{"type":"whereabouts","range":"172.16.0.0/24"}}`,
					},
				},
			},
			expected: output{
				isHotpluggable: false,
			},
		},
		{
			name: "storage network isn't hot-pluggable, although it's already filtered out from FE",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "storagenetwork-bz9vj",
						Namespace: "harvester-system",
						Annotations: map[string]string{
							"storage-network.settings.harvesterhci.io": "true",
						},
						Labels: map[string]string{
							"network.harvesterhci.io/clusternetwork":        "storage",
							"network.harvesterhci.io/ready":                 "true",
							"network.harvesterhci.io/type":                  "L2VlanNetwork",
							"network.harvesterhci.io/vlan-id":               "99",
							"storage-network.settings.harvesterhci.io/hash": "c8c41cfbdc1a85e7cbd0d3204b441fd13cc109e3",
						},
					},
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","type":"bridge","bridge":"storage-br","promiscMode":true,"vlan":99,"ipam":{"type":"whereabouts","range":"10.0.99.0/24"}}`,
					},
				},
			},
			expected: output{
				isHotpluggable: false,
			},
		},
		{
			name: "deletion requested NAD is not hot-pluggable",
			given: input{
				nad: &cniv1.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: cniv1.NetworkAttachmentDefinitionSpec{
						Config: `{"cniVersion":"0.3.1","name":"untagged","type":"bridge","bridge":"mgmt-br","promiscMode":true,"ipam":{}}`,
					},
				},
			},
			expected: output{
				isHotpluggable: false,
			},
		},
	}

	for _, tc := range testCases {
		result, err := isVmNetworkHotpluggable(tc.given.nad)
		assert.Nil(t, err, "case %q", tc.name)
		assert.Equal(t, tc.expected.isHotpluggable, result, tc.name)
	}

}

func TestInsertCdRomVolumeAction(t *testing.T) {
	vmName := "vm1"
	vmNamespace := "test"
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmName,
			Namespace: vmNamespace,
			Annotations: map[string]string{
				util.AnnotationVolumeClaimTemplates: `[]`,
			},
		},
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						Devices: kubevirtv1.Devices{
							Disks: []kubevirtv1.Disk{
								{
									Name: "cdrom1",
									DiskDevice: kubevirtv1.DiskDevice{
										CDRom: &kubevirtv1.CDRomTarget{
											Bus: kubevirtv1.DiskBusSATA,
										},
									},
								},
							},
						},
					},
					Volumes: nil,
				},
			},
		},
	}

	vmImageName := "image-8jpqp"
	vmImageNamespace := "default"
	vmImage := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmImageName,
			Namespace: vmImageNamespace,
		},
		Status: harvesterv1.VirtualMachineImageStatus{
			VirtualSize:      25165824,
			StorageClassName: "longhorn-image-cn2w6",
		},
	}

	newHandler := func(sarAllowed bool) *vmActionHandler {
		clientset := fake.NewSimpleClientset(vm.DeepCopy(), vmImage.DeepCopy())

		return &vmActionHandler{
			clientSet:    fakeclients.SARClientSet(sarAllowed),
			vmClient:     fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
			vmCache:      fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
			vmImageCache: fakeclients.VirtualMachineImageCache(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		}
	}

	input := InsertCdRomVolumeActionInput{
		DeviceName: "cdrom1",
		ImageName:  vmImageNamespace + "/" + vmImageName,
	}
	requester := &k8suser.DefaultInfo{
		Name:   "test-user",
		Groups: []string{"test-group"},
	}

	handler := newHandler(true)
	err := handler.insertCdRomVolume(context.Background(), requester, vmName, vmNamespace, input)
	assert.Nil(t, err, "insertCdRomVolume shouldn't return error")

	vmUpdated, err := handler.vmCache.Get(vmNamespace, vmName)
	assert.Nil(t, err, "Should get the updated VM")

	assert.Len(t, vmUpdated.Spec.Template.Spec.Volumes, 1, "Should have hot-plug new volume")

	volumeClaimTemplates := vmUpdated.ObjectMeta.Annotations[util.AnnotationVolumeClaimTemplates]
	entries, err := util.UnmarshalVolumeClaimTemplates(volumeClaimTemplates)
	assert.Nil(t, err, "Should unmarshal volumeClaimTemplates annotation correctly")
	assert.Len(t, entries, 1, "Should add to volumeClaimTemplates annotation")

	handler = newHandler(false)
	err = handler.insertCdRomVolume(context.Background(), requester, vmName, vmNamespace, input)
	assert.NotNil(t, err, "insertCdRomVolume should fail when the user cannot access the image")
	assert.Contains(t, err.Error(), `user "test-user" is not allowed to access image default/image-8jpqp`)

	vmUpdated, err = handler.vmCache.Get(vmNamespace, vmName)
	assert.Nil(t, err, "Should get the unchanged VM")
	assert.Len(t, vmUpdated.Spec.Template.Spec.Volumes, 0, "Should not hot-plug a volume without image access")
}

func TestEjectCdRomVolumeAction(t *testing.T) {
	vmName := "vm1"
	vmNamespace := "default"

	pvcName := "vm1-cdrom1-52h6j"
	pvcNamespace := "default"
	vm := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmName,
			Namespace: vmNamespace,
			Annotations: map[string]string{
				util.AnnotationVolumeClaimTemplates: fmt.Sprintf(`[{"metadata":{"name":"%s","creationTimestamp":null,"annotations":{"harvesterhci.io/imageId":"default/image-8jpqp"}},"spec":{"accessModes":["ReadWriteMany"],"resources":{"requests":{"storage":"24Mi"}},"storageClassName":"longhorn-image-cn2w6","volumeMode":"Block"},"status":{}}]`, pvcName),
			},
		},
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						Devices: kubevirtv1.Devices{
							Disks: []kubevirtv1.Disk{
								{
									Name: "cdrom1",
									DiskDevice: kubevirtv1.DiskDevice{
										CDRom: &kubevirtv1.CDRomTarget{
											Bus: kubevirtv1.DiskBusSATA,
										},
									},
								},
							},
						},
					},
					Volumes: []kubevirtv1.Volume{
						{
							Name: "cdrom1",
							VolumeSource: kubevirtv1.VolumeSource{
								PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
									PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: pvcName,
									},
									Hotpluggable: true,
								},
							},
						},
					},
				},
			},
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: pvcNamespace,
		},
	}

	tests := []struct {
		name string
		// vmUpdateConflicts is the number of VM updates failing with a conflict.
		vmUpdateConflicts int
		// pvcDeleteConflicts is the number of PVC deletions failing with a
		// conflict, like the PVC webhook does while its VM cache still sees the
		// volume. A value above the backoff steps makes the deletion fail for good.
		pvcDeleteConflicts  int
		expectConflictError bool
		expectVMUpdateCalls int
		expectPVCDeleted    bool
	}{
		{
			name:                "eject succeeds",
			expectVMUpdateCalls: 1,
			expectPVCDeleted:    true,
		},
		{
			name:                "VM update conflict is retried",
			vmUpdateConflicts:   1,
			expectVMUpdateCalls: 2,
			expectPVCDeleted:    true,
		},
		{
			name:                "PVC delete conflict is retried without re-running the VM update",
			pvcDeleteConflicts:  3,
			expectVMUpdateCalls: 1,
			expectPVCDeleted:    true,
		},
		{
			name:                "persistent PVC delete conflict is returned with the PVC name",
			pvcDeleteConflicts:  100,
			expectConflictError: true,
			expectVMUpdateCalls: 1,
			expectPVCDeleted:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(vm.DeepCopy(), pvc.DeepCopy())

			vmUpdateCalls := 0
			pvcDeleteCalls := 0
			clientset.PrependReactor("update", "virtualmachines", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				vmUpdateCalls++
				if vmUpdateCalls <= tc.vmUpdateConflicts {
					return true, nil, apierrors.NewConflict(kubevirtv1.Resource("virtualmachines"), vmName, errors.New("object has been modified"))
				}
				return false, nil, nil
			})
			clientset.PrependReactor("delete", "persistentvolumeclaims", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				pvcDeleteCalls++
				if pvcDeleteCalls <= tc.pvcDeleteConflicts {
					return true, nil, apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), pvcName, errors.New("volume is currently attached to VM"))
				}
				return false, nil, nil
			})

			handler := &vmActionHandler{
				vmClient:  fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
				vmCache:   fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
				pvcClient: fakeclients.PersistentVolumeClaimClient(clientset.CoreV1().PersistentVolumeClaims),
				pvcCache:  fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
			}

			input := EjectCdRomVolumeActionInput{
				DeviceName: "cdrom1",
			}

			_, err := handler.pvcCache.Get(pvcNamespace, pvcName)
			assert.Nil(t, err, "Should find pvc initially")

			err = handler.ejectCdRomVolume(vmName, vmNamespace, input)
			if tc.expectConflictError {
				assert.True(t, apierrors.IsConflict(err), "ejectCdRomVolume should return the conflict error, got: %v", err)
				assert.Contains(t, err.Error(), pvcName, "the error should name the PVC to delete manually")
			} else {
				assert.Nil(t, err, "ejectCdRomVolume shouldn't return error")
			}

			assert.Equal(t, tc.expectVMUpdateCalls, vmUpdateCalls, "Unexpected number of VM updates")

			vmUpdated, err := handler.vmCache.Get(vmNamespace, vmName)
			assert.Nil(t, err, "Should get the updated VM")

			assert.Len(t, vmUpdated.Spec.Template.Spec.Volumes, 0, "Should have hot-unplug volume")

			volumeClaimTemplates := vmUpdated.ObjectMeta.Annotations[util.AnnotationVolumeClaimTemplates]
			entries, err := util.UnmarshalVolumeClaimTemplates(volumeClaimTemplates)
			assert.Nil(t, err, "Should unmarshal volumeClaimTemplates annotation correctly")
			assert.Len(t, entries, 0, "Should remove from volumeClaimTemplates annotation")

			_, err = handler.pvcCache.Get(pvcNamespace, pvcName)
			if tc.expectPVCDeleted {
				assert.True(t, apierrors.IsNotFound(err), "Should delete pvc")
			} else {
				assert.Nil(t, err, "Should keep pvc")
			}
		})
	}
}

func TestBuildVirtualMachineRestore(t *testing.T) {
	tests := []struct {
		name        string
		vmName      string
		vmNamespace string
		input       RestoreInput
	}{
		{
			name:        "builds restore with default flags",
			vmName:      "vm-default",
			vmNamespace: "ns-default",
			input: RestoreInput{
				Name:       "restore-default",
				BackupName: "backup-default",
			},
		},
		{
			name:        "builds restore with keep mac and halt flags",
			vmName:      "vm-flags",
			vmNamespace: "ns-flags",
			input: RestoreInput{
				Name:             "restore-flags",
				BackupName:       "backup-flags",
				KeepMacAddress:   true,
				HaltAfterRestore: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildVirtualMachineRestore(tt.vmName, tt.vmNamespace, tt.input)
			assert.NotNil(t, got)
			assert.Equal(t, tt.vmName, got.Spec.Target.Name)
			assert.Equal(t, tt.vmNamespace, got.Namespace)
			assert.Equal(t, tt.vmNamespace, got.Spec.VirtualMachineBackupNamespace)
			assert.Equal(t, tt.input.Name, got.Name)
			assert.Equal(t, tt.input.BackupName, got.Spec.VirtualMachineBackupName)
			assert.Equal(t, tt.input.KeepMacAddress, got.Spec.KeepMacAddress)
			assert.Equal(t, tt.input.HaltAfterRestore, got.Spec.HaltAfterRestore)
		})
	}
}

func TestDetermineCloneAction(t *testing.T) {
	tests := []struct {
		name     string
		cloneVM  *kubevirtv1.VirtualMachine
		expected string
	}{
		{
			name: "clone has both EFI and TPM - should rename EFI",
			cloneVM: &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clone-with-efi-and-tpm",
					Namespace: "default",
				},
				Spec: kubevirtv1.VirtualMachineSpec{
					Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
						Spec: kubevirtv1.VirtualMachineInstanceSpec{
							Domain: kubevirtv1.DomainSpec{
								Firmware: &kubevirtv1.Firmware{
									Bootloader: &kubevirtv1.Bootloader{
										EFI: &kubevirtv1.EFI{
											Persistent: ptr.To(true),
										},
									},
								},
								Devices: kubevirtv1.Devices{
									TPM: &kubevirtv1.TPMDevice{
										Persistent: ptr.To(true),
									},
								},
							},
						},
					},
				},
			},
			expected: util.CloneActionRenameEFI,
		},
		{
			name: "clone has EFI only (no TPM) - should delete TPM from cloned PVC",
			cloneVM: &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clone-with-efi-only",
					Namespace: "default",
				},
				Spec: kubevirtv1.VirtualMachineSpec{
					Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
						Spec: kubevirtv1.VirtualMachineInstanceSpec{
							Domain: kubevirtv1.DomainSpec{
								Firmware: &kubevirtv1.Firmware{
									Bootloader: &kubevirtv1.Bootloader{
										EFI: &kubevirtv1.EFI{
											Persistent: ptr.To(true),
										},
									},
								},
							},
						},
					},
				},
			},
			expected: util.CloneActionDeleteTPMRenameEFI,
		},
		{
			name: "clone has TPM only (no EFI) - should delete EFI from cloned PVC",
			cloneVM: &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clone-with-tpm-only",
					Namespace: "default",
				},
				Spec: kubevirtv1.VirtualMachineSpec{
					Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
						Spec: kubevirtv1.VirtualMachineInstanceSpec{
							Domain: kubevirtv1.DomainSpec{
								Devices: kubevirtv1.Devices{
									TPM: &kubevirtv1.TPMDevice{
										Persistent: ptr.To(true),
									},
								},
							},
						},
					},
				},
			},
			expected: util.CloneActionDeleteEFI,
		},
		{
			name: "clone has neither EFI nor TPM - should not create post-clone job",
			cloneVM: &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clone-without-efi-and-tpm",
					Namespace: "default",
				},
				Spec: kubevirtv1.VirtualMachineSpec{
					Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{},
				},
			},
			expected: "",
		},
		{
			name: "clone has CBT only - should not create post-clone job",
			cloneVM: &kubevirtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clone-with-cbt-only",
					Namespace: "default",
				},
				Spec: kubevirtv1.VirtualMachineSpec{
					Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{},
				},
				Status: kubevirtv1.VirtualMachineStatus{
					ChangedBlockTracking: &kubevirtv1.ChangedBlockTrackingStatus{
						State: kubevirtv1.ChangedBlockTrackingEnabled,
					},
				},
			},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &vmActionHandler{}
			got := handler.determineCloneAction(tt.cloneVM)
			assert.Equal(t, tt.expected, got, "case %q", tt.name)
		})
	}
}

func TestCreateVMBackup(t *testing.T) {
	vmName := "vm1"
	vmNamespace := "default"

	testCases := []struct {
		name  string
		input BackupInput
	}{
		{
			name: "Create VM backup w/ FsFreezeDeadline (Infinite)",
			input: BackupInput{
				Name:             "backup1",
				FsFreezeDeadline: ptr.To(metav1.Duration{Duration: 0 * time.Second}),
			},
		},
		{
			name: "Create VM backup w/ FsFreezeDeadline (5m)",
			input: BackupInput{
				Name:             "backup2",
				FsFreezeDeadline: ptr.To(metav1.Duration{Duration: 5 * time.Minute}),
			},
		},
		{
			name: "Create VM backup w/o FsFreezeDeadline",
			input: BackupInput{
				Name: "backup3",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			handler := &vmActionHandler{
				backupClient: fakeclients.VMBackupClient(clientset.HarvesterhciV1beta1().VirtualMachineBackups),
			}

			err := handler.createVMBackup(vmName, vmNamespace, tc.input)
			assert.NoError(t, err)

			backup, err := clientset.HarvesterhciV1beta1().VirtualMachineBackups(vmNamespace).Get(context.TODO(), tc.input.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tc.input.Name, backup.Name)
			assert.Equal(t, vmNamespace, backup.Namespace)
			assert.Equal(t, vmName, backup.Spec.Source.Name)
			assert.Equal(t, harvesterv1.Backup, backup.Spec.Type)
			assert.Equal(t, tc.input.FsFreezeDeadline, backup.Spec.FsFreezeDeadline)
		})
	}
}
