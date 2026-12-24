package node

import (
	"testing"
	"time"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

// newUpgradePlan returns a minimal unstructured UpgradePlan with the given
// name and status.currentPhase. An empty phase mimics a freshly created plan
// whose status has not yet been reconciled.
func newUpgradePlan(name, phase string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   upgradePlanGVR.Group,
		Version: upgradePlanGVR.Version,
		Kind:    "UpgradePlan",
	})
	u.SetName(name)
	if phase != "" {
		_ = unstructured.SetNestedField(u.Object, phase, "status", "currentPhase")
	}
	return u
}

func newFakeDynamicClientWithPlans(plans ...*unstructured.Unstructured) *fakedynamic.FakeDynamicClient {
	gvrToListKind := map[schema.GroupVersionResource]string{
		upgradePlanGVR: "UpgradePlanList",
	}
	objs := make([]runtime.Object, 0, len(plans))
	for _, p := range plans {
		objs = append(objs, p)
	}
	return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, objs...)
}

func TestIsOnUpgradeV2(t *testing.T) {
	tests := []struct {
		name   string
		client func() dynamic.Interface
		want   bool
	}{
		{
			name:   "nil dynamic client returns false",
			client: func() dynamic.Interface { return nil },
			want:   false,
		},
		{
			name:   "no UpgradePlan exists returns false",
			client: func() dynamic.Interface { return newFakeDynamicClientWithPlans() },
			want:   false,
		},
		{
			name: "UpgradePlan in non-terminal phase returns true",
			client: func() dynamic.Interface {
				return newFakeDynamicClientWithPlans(newUpgradePlan("test-plan", "NodeUpgrading"))
			},
			want: true,
		},
		{
			name: "UpgradePlan with empty currentPhase (just created) returns true",
			client: func() dynamic.Interface {
				return newFakeDynamicClientWithPlans(newUpgradePlan("test-plan", ""))
			},
			want: true,
		},
		{
			name: "UpgradePlan with currentPhase=Succeeded returns false",
			client: func() dynamic.Interface {
				return newFakeDynamicClientWithPlans(newUpgradePlan("test-plan", upgradePlanPhaseSucceeded))
			},
			want: false,
		},
		{
			name: "UpgradePlan with currentPhase=Failed returns false",
			client: func() dynamic.Interface {
				return newFakeDynamicClientWithPlans(newUpgradePlan("test-plan", upgradePlanPhaseFailed))
			},
			want: false,
		},
		{
			name: "mix of terminal and non-terminal UpgradePlans returns true",
			client: func() dynamic.Interface {
				return newFakeDynamicClientWithPlans(
					newUpgradePlan("old-plan", upgradePlanPhaseSucceeded),
					newUpgradePlan("new-plan", "ImagePreloading"),
				)
			},
			want: true,
		},
		{
			name: "all UpgradePlans terminal returns false",
			client: func() dynamic.Interface {
				return newFakeDynamicClientWithPlans(
					newUpgradePlan("a", upgradePlanPhaseSucceeded),
					newUpgradePlan("b", upgradePlanPhaseFailed),
				)
			},
			want: false,
		},
		{
			name: "UpgradePlan CRD not registered (NoKindMatchError) returns false",
			client: func() dynamic.Interface {
				c := newFakeDynamicClientWithPlans()
				c.PrependReactor("list", "upgradeplans", func(_ k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, &meta.NoKindMatchError{
						GroupKind:        schema.GroupKind{Group: upgradePlanGVR.Group, Kind: "UpgradePlan"},
						SearchedVersions: []string{upgradePlanGVR.Version},
					}
				})
				return c
			},
			want: false,
		},
		{
			name: "UpgradePlan list returns NotFound returns false",
			client: func() dynamic.Interface {
				c := newFakeDynamicClientWithPlans()
				c.PrependReactor("list", "upgradeplans", func(_ k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewNotFound(upgradePlanGVR.GroupResource(), "")
				})
				return c
			},
			want: false,
		},
		{
			name: "UpgradePlan list returns transient error returns false (fail-open)",
			client: func() dynamic.Interface {
				c := newFakeDynamicClientWithPlans()
				c.PrependReactor("list", "upgradeplans", func(_ k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("temporary glitch")
				})
				return c
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isOnUpgradeV2(tt.client())
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestIsOnUpgradeV2DoesNotPanicOnEmptyList ensures the fake's required
// list-kind registration is wired correctly and List succeeds even when no
// UpgradePlans exist.
func TestIsOnUpgradeV2DoesNotPanicOnEmptyList(t *testing.T) {
	c := newFakeDynamicClientWithPlans()
	assert.NotPanics(t, func() {
		_, err := c.Resource(upgradePlanGVR).List(t.Context(), metav1.ListOptions{})
		assert.NoError(t, err)
	})
}

// fakeNodes is a NodeController that only keeps the last status update and notes requeues.
type fakeNodes struct {
	ctlcorev1.NodeController
	node     *corev1.Node           // as of the last status update
	drained  corev1.ConditionStatus // status of its Drained condition
	requeued bool
}

func (f *fakeNodes) UpdateStatus(node *corev1.Node) (*corev1.Node, error) {
	f.node = node
	if cond := util.FindNodeStatusCondition(node.Status.Conditions, HarvesterNodeCondDrained); cond != nil {
		f.drained = cond.Status
	}
	return node, nil
}

func (f *fakeNodes) EnqueueAfter(string, time.Duration) { f.requeued = true }

// noUpgrades is an UpgradeClient that finds no Upgrade.
type noUpgrades struct{ ctlharvesterv1.UpgradeClient }

func (noUpgrades) List(string, metav1.ListOptions) (*harvesterv1.UpgradeList, error) {
	return &harvesterv1.UpgradeList{}, nil
}

// Regression test for harvester/harvester#12361: checkNodeReady panicked on a
// Ready=Unknown node that has the drain taint but no Drained condition.
func TestCheckNodeReadyCreatesMissingDrainedCondition(t *testing.T) {
	tests := []struct {
		name        string
		taints      []corev1.Taint
		wantDrained corev1.ConditionStatus // created by the first reconcile, kept by the second
		wantRequeue bool
	}{
		{name: "drain taint", taints: []corev1.Taint{kubevirtDrainTaint}, wantDrained: corev1.ConditionFalse, wantRequeue: true},
		{name: "drain and out-of-service taints", taints: []corev1.Taint{kubevirtDrainTaint, nonGracefulTaint}, wantDrained: corev1.ConditionTrue},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{Spec: corev1.NodeSpec{Taints: tt.taints}}
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
			nodes := &fakeNodes{}
			h := &nodeDownHandler{nodes: nodes, upgrades: noUpgrades{}}

			// first reconcile: no panic, the missing condition is created
			require.NoError(t, h.checkNodeReady(node))
			require.Equal(t, tt.wantDrained, nodes.drained)

			// second reconcile: waits for the VM migration timeout, or has nothing left to do
			require.NoError(t, h.checkNodeReady(nodes.node))
			assert.Equal(t, tt.wantDrained, nodes.drained)
			assert.Equal(t, tt.wantRequeue, nodes.requeued)
		})
	}
}

// A node that already has the drain taint is still given the period to come back.
func TestCheckNodeReadyWaitsForPeriod(t *testing.T) {
	node := &corev1.Node{Spec: corev1.NodeSpec{Taints: []corev1.Taint{kubevirtDrainTaint}}}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: metav1.Now()}}
	nodes := &fakeNodes{}
	h := &nodeDownHandler{nodes: nodes, upgrades: noUpgrades{}}

	require.NoError(t, h.checkNodeReady(node))
	assert.Empty(t, nodes.drained, "the condition must not be created before the period has passed")
	assert.True(t, nodes.requeued)
}
