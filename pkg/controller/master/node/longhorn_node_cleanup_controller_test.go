package node

import (
	"context"
	"testing"
	"time"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const testLonghornNodeName = "node-1"

func newTestLonghornNode(allowScheduling bool, readyStatus lhv1beta2.ConditionStatus, readyReason string) *lhv1beta2.Node {
	return &lhv1beta2.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testLonghornNodeName,
			Namespace: util.LonghornSystemNamespaceName,
		},
		Spec: lhv1beta2.NodeSpec{
			AllowScheduling: allowScheduling,
		},
		Status: lhv1beta2.NodeStatus{
			Conditions: []lhv1beta2.Condition{
				{
					Type:   lhv1beta2.NodeConditionTypeReady,
					Status: readyStatus,
					Reason: readyReason,
				},
			},
		},
	}
}

func newTestMarkedLonghornNode(allowScheduling bool, readyStatus lhv1beta2.ConditionStatus, readyReason string) *lhv1beta2.Node {
	lhNode := newTestLonghornNode(allowScheduling, readyStatus, readyReason)
	lhNode.Generation = 2
	lhNode.Annotations = map[string]string{longhornNodeSchedulingDisabledAnnotation: "2"}
	return lhNode
}

// newTestOverriddenLonghornNode returns a node on which the controller disabled scheduling and an
// administrator then enabled and disabled it again: the spec is the same, but the generation is higher.
func newTestOverriddenLonghornNode() *lhv1beta2.Node {
	lhNode := newTestMarkedLonghornNode(false, lhv1beta2.ConditionStatusTrue, "")
	lhNode.Generation = 4
	return lhNode
}

func newTestKubernetesNode() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testLonghornNodeName}}
}

func newTestDeletingKubernetesNode() *corev1.Node {
	node := newTestKubernetesNode()
	now := metav1.Now()
	node.DeletionTimestamp = &now
	node.Finalizers = []string{"wrangler.cattle.io/" + nodeRemoveControllerName}
	return node
}

type enqueueRecorder struct {
	calls []time.Duration
}

func (r *enqueueRecorder) enqueueAfter(_, _ string, duration time.Duration) {
	r.calls = append(r.calls, duration)
}

func newTestLonghornNodeCleanupHandler(clientset *fake.Clientset, recorder *enqueueRecorder) *longhornNodeCleanupHandler {
	return &longhornNodeCleanupHandler{
		lhNodes:      fakeclients.LonghornNodeClient(clientset.LonghornV1beta2().Nodes),
		nodes:        fakeclients.NodeClient(clientset.CoreV1().Nodes),
		enqueueAfter: recorder.enqueueAfter,
	}
}

// rejectLonghornNodeDeletion makes the fake clientset reject the deletion of Longhorn nodes,
// like Longhorn's validator does while replicas or engines are on the node.
func rejectLonghornNodeDeletion(clientset *fake.Clientset) {
	clientset.PrependReactor("delete", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetResource().Group != lhv1beta2.SchemeGroupVersion.Group {
			return false, nil, nil
		}
		return true, nil, apierrors.NewBadRequest("could not delete node node-1 with node ready condition is False, reason is KubernetesNodeGone, node schedulable false, and 1 replica, 0 engine running on it")
	})
}

func getTestLonghornNode(t *testing.T, clientset *fake.Clientset) (*lhv1beta2.Node, error) {
	t.Helper()
	return clientset.LonghornV1beta2().Nodes(util.LonghornSystemNamespaceName).Get(context.TODO(), testLonghornNodeName, metav1.GetOptions{})
}

func TestLonghornNodeCleanup(t *testing.T) {
	tests := []struct {
		name              string
		lhNode            *lhv1beta2.Node
		kubernetesNode    *corev1.Node
		rejectDeletion    bool
		wantDeleted       bool
		wantAllowSchedule bool
		wantEnqueuedRetry bool
		wantMarked        bool
	}{
		{
			name:              "ready node is not touched",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: true,
		},
		{
			name:              "node down for another reason is not touched",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonManagerPodDown),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: true,
		},
		{
			name:              "node is not touched while the Kubernetes node exists",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: true,
		},
		{
			name:              "scheduling is disabled when the Kubernetes node is gone",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone),
			wantAllowSchedule: false,
			wantMarked:        true,
		},
		{
			name:        "node with scheduling disabled is deleted when the Kubernetes node is gone",
			lhNode:      newTestLonghornNode(false, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone),
			wantDeleted: true,
		},
		{
			name:              "deletion is retried while Longhorn rejects it",
			lhNode:            newTestMarkedLonghornNode(false, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone),
			rejectDeletion:    true,
			wantAllowSchedule: false,
			wantEnqueuedRetry: true,
			wantMarked:        true,
		},
		{
			name:              "scheduling disabled by the controller is enabled again when the host joins again",
			lhNode:            newTestMarkedLonghornNode(false, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: true,
		},
		{
			name:              "scheduling disabled by the controller is enabled again while Longhorn still reports the node gone",
			lhNode:            newTestMarkedLonghornNode(false, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: true,
		},
		{
			name:              "scheduling disabled by the controller stays disabled while the Kubernetes node is being deleted",
			lhNode:            newTestMarkedLonghornNode(false, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestDeletingKubernetesNode(),
			wantAllowSchedule: false,
			wantMarked:        true,
		},
		{
			name:              "scheduling disabled by an administrator stays disabled when the host joins again",
			lhNode:            newTestLonghornNode(false, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: false,
		},
		{
			name:              "scheduling enabled and disabled again by an administrator stays disabled when the host joins again",
			lhNode:            newTestOverriddenLonghornNode(),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: false,
			wantMarked:        true, // the outdated marker is ignored
		},
		{
			name:              "marked node is not touched while Longhorn has not reported the Kubernetes node gone",
			lhNode:            newTestMarkedLonghornNode(false, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonManagerPodDown),
			wantAllowSchedule: false,
			wantMarked:        true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := []runtime.Object{tc.lhNode}
			if tc.kubernetesNode != nil {
				objs = append(objs, tc.kubernetesNode)
			}
			clientset := fake.NewSimpleClientset(objs...)
			if tc.rejectDeletion {
				rejectLonghornNodeDeletion(clientset)
			}
			recorder := &enqueueRecorder{}
			handler := newTestLonghornNodeCleanupHandler(clientset, recorder)

			_, err := handler.OnLonghornNodeChanged(tc.lhNode.Name, tc.lhNode)
			require.NoError(t, err)

			lhNode, err := getTestLonghornNode(t, clientset)
			if tc.wantDeleted {
				assert.True(t, apierrors.IsNotFound(err), "Longhorn node should be deleted, got %v", err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantAllowSchedule, lhNode.Spec.AllowScheduling)
				_, marked := lhNode.Annotations[longhornNodeSchedulingDisabledAnnotation]
				assert.Equal(t, tc.wantMarked, marked)
			}

			if tc.wantEnqueuedRetry {
				assert.Equal(t, []time.Duration{longhornNodeCleanupRetryInterval}, recorder.calls)
			} else {
				assert.Empty(t, recorder.calls)
			}
		})
	}
}

func TestLonghornNodeCleanupIgnoresOtherObjects(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	handler := newTestLonghornNodeCleanupHandler(clientset, &enqueueRecorder{})

	_, err := handler.OnLonghornNodeChanged("", nil)
	assert.NoError(t, err)

	deleting := newTestLonghornNode(true, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	_, err = handler.OnLonghornNodeChanged(deleting.Name, deleting)
	assert.NoError(t, err)

	otherNamespace := newTestLonghornNode(true, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone)
	otherNamespace.Namespace = "other"
	_, err = handler.OnLonghornNodeChanged(otherNamespace.Name, otherNamespace)
	assert.NoError(t, err)

	assert.Empty(t, clientset.Actions(), "no API call expected")
}

func TestLonghornNodeCleanupReturnsKubernetesNodeLookupErrors(t *testing.T) {
	lhNode := newTestLonghornNode(true, lhv1beta2.ConditionStatusFalse, lhv1beta2.NodeConditionReasonKubernetesNodeGone)
	clientset := fake.NewSimpleClientset(lhNode)
	clientset.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetResource().Group != "" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewServiceUnavailable("API server unavailable")
	})
	handler := newTestLonghornNodeCleanupHandler(clientset, &enqueueRecorder{})

	_, err := handler.OnLonghornNodeChanged(lhNode.Name, lhNode)
	assert.Error(t, err)

	stored, err := getTestLonghornNode(t, clientset)
	require.NoError(t, err)
	assert.True(t, stored.Spec.AllowScheduling, "scheduling must stay enabled when the Kubernetes node cannot be checked")
}

func TestNodeRemoveDisablesLonghornNodeScheduling(t *testing.T) {
	tests := []struct {
		name              string
		lhNode            *lhv1beta2.Node
		kubernetesNode    *corev1.Node
		updateErr         error
		wantErr           bool
		wantAllowSchedule bool
		wantMarked        bool
	}{
		{
			name:              "scheduling is disabled when the Kubernetes node is being deleted",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestDeletingKubernetesNode(),
			wantAllowSchedule: false,
			wantMarked:        true,
		},
		{
			name:              "scheduling disabled by an administrator is not marked",
			lhNode:            newTestLonghornNode(false, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestDeletingKubernetesNode(),
			wantAllowSchedule: false,
		},
		{
			name:              "node that is not being deleted is not touched",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestKubernetesNode(),
			wantAllowSchedule: true,
		},
		{
			name:           "missing Longhorn node does not block the removal",
			kubernetesNode: newTestDeletingKubernetesNode(),
		},
		{
			name:              "conflict is retried",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestDeletingKubernetesNode(),
			updateErr:         apierrors.NewConflict(lhv1beta2.Resource("nodes"), testLonghornNodeName, nil),
			wantErr:           true,
			wantAllowSchedule: true,
		},
		{
			name:              "rejected update does not block the removal",
			lhNode:            newTestLonghornNode(true, lhv1beta2.ConditionStatusTrue, ""),
			kubernetesNode:    newTestDeletingKubernetesNode(),
			updateErr:         apierrors.NewForbidden(lhv1beta2.Resource("nodes"), testLonghornNodeName, nil),
			wantAllowSchedule: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := []runtime.Object{tc.kubernetesNode}
			if tc.lhNode != nil {
				objs = append(objs, tc.lhNode)
			}
			clientset := fake.NewSimpleClientset(objs...)
			if tc.updateErr != nil {
				clientset.PrependReactor("update", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.GetResource().Group != lhv1beta2.SchemeGroupVersion.Group {
						return false, nil, nil
					}
					return true, nil, tc.updateErr
				})
			}
			handler := &nodeRemoveHandler{
				lhNodes: fakeclients.LonghornNodeClient(clientset.LonghornV1beta2().Nodes),
			}

			_, err := handler.OnNodeRemoved(tc.kubernetesNode.Name, tc.kubernetesNode)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			if tc.lhNode == nil {
				return
			}
			lhNode, err := getTestLonghornNode(t, clientset)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAllowSchedule, lhNode.Spec.AllowScheduling)
			_, marked := lhNode.Annotations[longhornNodeSchedulingDisabledAnnotation]
			assert.Equal(t, tc.wantMarked, marked)
		})
	}
}
