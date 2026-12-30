package virtualmachine

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	vmv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const (
	testNS      = "default"
	testVMName  = "vm-a"
	testVMIUID  = "vmi-uid-a"
	nodeCurrent = "node-1"
	nodeOther   = "node-2"
)

var testNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// fakeVMIController records EnqueueAfter calls; other methods are not used by the controller.
type fakeVMIController struct {
	vmv1.VirtualMachineInstanceController
	enqueuedAfter time.Duration
}

func (c *fakeVMIController) EnqueueAfter(_, _ string, d time.Duration) {
	c.enqueuedAfter = d
}

func newTestNode(name string, labels map[string]string, unschedulable bool) *corev1.Node {
	l := map[string]string{corev1.LabelHostname: name}
	for k, v := range labels {
		l[k] = v
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
	}
}

func hostnameAffinity(hosts ...string) *corev1.Affinity {
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      corev1.LabelHostname,
						Operator: corev1.NodeSelectorOpIn,
						Values:   hosts,
					}},
				}},
			},
		},
	}
}

func newTestVMI(nodeSelector map[string]string, affinity *corev1.Affinity) *kubevirtv1.VirtualMachineInstance {
	return &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: testVMName, UID: testVMIUID},
		Spec: kubevirtv1.VirtualMachineInstanceSpec{
			NodeSelector: nodeSelector,
			Affinity:     affinity,
		},
		Status: kubevirtv1.VirtualMachineInstanceStatus{
			Phase:    kubevirtv1.Running,
			NodeName: nodeCurrent,
			Conditions: []kubevirtv1.VirtualMachineInstanceCondition{{
				Type:   kubevirtv1.VirtualMachineInstanceIsMigratable,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

// newTestPod returns the virt-launcher pod, scheduled with the given rules on the current node.
func newTestPod(nodeSelector map[string]string, affinity *corev1.Affinity) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS,
			Name:      "virt-launcher-" + testVMName + "-abcde",
			Labels:    map[string]string{kubevirtCreatedByLabel: testVMIUID},
		},
		Spec: corev1.PodSpec{
			NodeName:     nodeCurrent,
			NodeSelector: nodeSelector,
			Affinity:     affinity,
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func newTestVMIM(name string, phase kubevirtv1.VirtualMachineInstanceMigrationPhase, ours bool, created time.Time) *kubevirtv1.VirtualMachineInstanceMigration {
	vmim := &kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         testNS,
			Name:              name,
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec:   kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: testVMName},
		Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{Phase: phase},
	}
	if ours {
		vmim.Labels = map[string]string{labelMigrationReason: migrationReasonNodeScheduling}
	}
	return vmim
}

func TestMigrateOnNodeSchedulingChange(t *testing.T) {
	pinOther := hostnameAffinity(nodeOther)
	pinCurrent := hostnameAffinity(nodeCurrent)
	selectorOther := map[string]string{corev1.LabelHostname: nodeOther}
	defaultNodes := []runtime.Object{
		newTestNode(nodeCurrent, nil, false),
		newTestNode(nodeOther, nil, false),
	}

	testCases := []struct {
		name            string
		vmi             *kubevirtv1.VirtualMachineInstance
		objects         []runtime.Object
		expectMigration bool
		expectEnqueue   time.Duration
		expectEvent     string
	}{
		{
			name:            "affinity changed to exclude the current node: migrate",
			vmi:             newTestVMI(nil, pinOther),
			objects:         append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
			expectMigration: true,
			expectEvent:     eventReasonMigratingForNodeScheduling,
		},
		{
			name:            "node selector changed to another node (Run VM on specific node): migrate",
			vmi:             newTestVMI(selectorOther, nil),
			objects:         append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
			expectMigration: true,
			expectEvent:     eventReasonMigratingForNodeScheduling,
		},
		{
			name:    "current node still matches: no migration",
			vmi:     newTestVMI(nil, pinCurrent),
			objects: append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
		},
		{
			name: "only preferred affinity changed: no migration",
			vmi: newTestVMI(nil, &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
					Weight:     10,
					Preference: pinOther.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0],
				}},
			}}),
			objects: append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
		},
		{
			name: "node labels changed, not the VM rules: no migration",
			vmi:  newTestVMI(map[string]string{"zone": "a"}, nil),
			objects: []runtime.Object{
				newTestPod(map[string]string{"zone": "a"}, nil),
				newTestNode(nodeCurrent, map[string]string{"zone": "b"}, false),
				newTestNode(nodeOther, map[string]string{"zone": "a"}, false),
			},
		},
		{
			name:        "no other node matches: warning event, no migration",
			vmi:         newTestVMI(nil, hostnameAffinity("does-not-exist")),
			objects:     append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
			expectEvent: eventReasonNoNodeForNodeScheduling,
		},
		{
			name: "only matching node is cordoned: warning event, no migration",
			vmi:  newTestVMI(nil, pinOther),
			objects: []runtime.Object{
				newTestPod(nil, nil),
				newTestNode(nodeCurrent, nil, false),
				newTestNode(nodeOther, nil, true),
			},
			expectEvent: eventReasonNoNodeForNodeScheduling,
		},
		{
			name: "VMI not live-migratable: no migration",
			vmi: func() *kubevirtv1.VirtualMachineInstance {
				vmi := newTestVMI(nil, pinOther)
				vmi.Status.Conditions[0].Status = corev1.ConditionFalse
				return vmi
			}(),
			objects: append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
		},
		{
			name: "VMI not running: no migration",
			vmi: func() *kubevirtv1.VirtualMachineInstance {
				vmi := newTestVMI(nil, pinOther)
				vmi.Status.Phase = kubevirtv1.Scheduling
				return vmi
			}(),
			objects: append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
		},
		{
			name: "VMI already migrating (Harvester annotation): no migration",
			vmi: func() *kubevirtv1.VirtualMachineInstance {
				vmi := newTestVMI(nil, pinOther)
				vmi.Annotations = map[string]string{util.AnnotationMigrationUID: "some-uid"}
				return vmi
			}(),
			objects: append([]runtime.Object{newTestPod(nil, nil)}, defaultNodes...),
		},
		{
			name: "unfinished migration of the VMI exists: no migration, check again later",
			vmi:  newTestVMI(nil, pinOther),
			objects: append([]runtime.Object{
				newTestPod(nil, nil),
				newTestVMIM("user-migration", kubevirtv1.MigrationScheduling, false, testNow.Add(-time.Minute)),
			}, defaultNodes...),
			expectEnqueue: pendingMigrationRecheckInterval,
		},
		{
			name: "recent node scheduling migration finished: back off and requeue",
			vmi:  newTestVMI(nil, pinOther),
			objects: append([]runtime.Object{
				newTestPod(nil, nil),
				newTestVMIM("ours-failed", kubevirtv1.MigrationFailed, true, testNow.Add(-2*time.Minute)),
			}, defaultNodes...),
			expectEnqueue: 8 * time.Minute,
		},
		{
			name: "old node scheduling migration failed recently: back off from the failure",
			vmi:  newTestVMI(nil, pinOther),
			objects: append([]runtime.Object{
				newTestPod(nil, nil),
				func() *kubevirtv1.VirtualMachineInstanceMigration {
					vmim := newTestVMIM("ours-failed-late", kubevirtv1.MigrationFailed, true, testNow.Add(-20*time.Minute))
					vmim.Status.PhaseTransitionTimestamps = []kubevirtv1.VirtualMachineInstanceMigrationPhaseTransitionTimestamp{
						{Phase: kubevirtv1.MigrationScheduling, PhaseTransitionTimestamp: metav1.NewTime(testNow.Add(-20 * time.Minute))},
						{Phase: kubevirtv1.MigrationFailed, PhaseTransitionTimestamp: metav1.NewTime(testNow.Add(-time.Minute))},
					}
					return vmim
				}(),
			}, defaultNodes...),
			expectEnqueue: 9 * time.Minute,
		},
		{
			name: "old node scheduling migration failed: migrate again",
			vmi:  newTestVMI(nil, pinOther),
			objects: append([]runtime.Object{
				newTestPod(nil, nil),
				newTestVMIM("ours-failed", kubevirtv1.MigrationFailed, true, testNow.Add(-time.Hour)),
			}, defaultNodes...),
			expectMigration: true,
			expectEvent:     eventReasonMigratingForNodeScheduling,
		},
		{
			name: "recent node scheduling migration succeeded (scheduling changed again): migrate",
			vmi:  newTestVMI(nil, pinOther),
			objects: append([]runtime.Object{
				newTestPod(nil, nil),
				newTestVMIM("ours-done", kubevirtv1.MigrationSucceeded, true, testNow.Add(-2*time.Minute)),
			}, defaultNodes...),
			expectMigration: true,
			expectEvent:     eventReasonMigratingForNodeScheduling,
		},
		{
			name: "recent finished migration by a user: migrate",
			vmi:  newTestVMI(nil, pinOther),
			objects: append([]runtime.Object{
				newTestPod(nil, nil),
				newTestVMIM("user-done", kubevirtv1.MigrationSucceeded, false, testNow.Add(-time.Minute)),
			}, defaultNodes...),
			expectMigration: true,
			expectEvent:     eventReasonMigratingForNodeScheduling,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(append(tc.objects, tc.vmi)...)
			recorder := record.NewFakeRecorder(10)
			vmiController := &fakeVMIController{}

			h := &VMINodeSchedulingController{
				nodeCache:     fakeclients.NodeCache(clientset.CoreV1().Nodes),
				podCache:      fakeclients.PodCache(clientset.CoreV1().Pods),
				vmCache:       fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
				vmiController: vmiController,
				vmimCache:     fakeclients.VirtualMachineInstanceMigrationCache(clientset.KubevirtV1().VirtualMachineInstanceMigrations),
				vmimClient:    fakeclients.VirtualMachineInstanceMigrationClient(clientset.KubevirtV1().VirtualMachineInstanceMigrations),
				recorder:      recorder,
				now:           func() time.Time { return testNow },
			}

			before, err := clientset.KubevirtV1().VirtualMachineInstanceMigrations(testNS).List(context.TODO(), metav1.ListOptions{})
			require.NoError(t, err)

			_, err = h.MigrateOnNodeSchedulingChange(testNS+"/"+testVMName, tc.vmi)
			require.NoError(t, err)

			after, err := clientset.KubevirtV1().VirtualMachineInstanceMigrations(testNS).List(context.TODO(), metav1.ListOptions{})
			require.NoError(t, err)

			if tc.expectMigration {
				require.Len(t, after.Items, len(before.Items)+1, "expected a new migration")
				var created *kubevirtv1.VirtualMachineInstanceMigration
				for i := range after.Items {
					if after.Items[i].Labels[labelMigrationReason] == migrationReasonNodeScheduling && after.Items[i].GenerateName != "" {
						created = &after.Items[i]
					}
				}
				require.NotNil(t, created)
				assert.Equal(t, testVMName, created.Spec.VMIName)
				assert.Equal(t, testVMName+"-", created.GenerateName)
				assert.Empty(t, created.Spec.AddedNodeSelector, "the scheduler picks the target node")
			} else {
				assert.Len(t, after.Items, len(before.Items), "expected no new migration")
			}

			assert.Equal(t, tc.expectEnqueue, vmiController.enqueuedAfter)

			select {
			case event := <-recorder.Events:
				assert.NotEmpty(t, tc.expectEvent, "unexpected event %q", event)
				assert.Contains(t, event, tc.expectEvent)
			default:
				assert.Empty(t, tc.expectEvent, "expected an event")
			}
		})
	}
}

func TestNodeMatchesScheduling(t *testing.T) {
	node := newTestNode(nodeCurrent, map[string]string{"zone": "a"}, false)

	testCases := []struct {
		name         string
		nodeSelector map[string]string
		affinity     *corev1.Affinity
		expected     bool
	}{
		{name: "no rules", expected: true},
		{name: "matching node selector", nodeSelector: map[string]string{"zone": "a"}, expected: true},
		{name: "non-matching node selector", nodeSelector: map[string]string{"zone": "b"}},
		{name: "matching required affinity", affinity: hostnameAffinity(nodeCurrent, nodeOther), expected: true},
		{name: "non-matching required affinity", affinity: hostnameAffinity(nodeOther)},
		{name: "matching selector, non-matching affinity", nodeSelector: map[string]string{"zone": "a"}, affinity: hostnameAffinity(nodeOther)},
		{name: "affinity without node affinity", affinity: &corev1.Affinity{}, expected: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			match, err := nodeMatchesScheduling(node, tc.nodeSelector, tc.affinity)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, match)
		})
	}
}
