package virtualmachine

import (
	"fmt"
	"time"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	kubevirtv1 "kubevirt.io/api/core/v1"

	vmv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	"github.com/harvester/harvester/pkg/util"
)

const (
	// labelMigrationReason marks the migrations that Harvester starts on its own, so it can tell them apart from
	// migrations started by users or by KubeVirt.
	labelMigrationReason = "harvesterhci.io/migrationReason"
	// migrationReasonNodeScheduling is set on migrations started because the VM no longer matches the node it runs on
	// after its node scheduling (node selector or required node affinity) was changed.
	migrationReasonNodeScheduling = "node-scheduling"

	// nodeSchedulingMigrationBackoff is the time to wait after a failed node scheduling migration before starting
	// another one for the same VM, so a migration that keeps failing doesn't start new migrations in a loop.
	nodeSchedulingMigrationBackoff = 10 * time.Minute
	// pendingMigrationRecheckInterval is the time to wait before checking a VMI again when another migration of it
	// hasn't finished yet. Nothing else enqueues the VMI when that migration fails.
	pendingMigrationRecheckInterval = 30 * time.Second

	eventReasonMigratingForNodeScheduling = "MigratingForNodeScheduling"
	eventReasonNoNodeForNodeScheduling    = "NoNodeForNodeScheduling"

	kubevirtCreatedByLabel = "kubevirt.io/created-by"
)

// VMINodeSchedulingController live-migrates running VMs whose node scheduling was changed so that the node they run
// on no longer matches.
//
// KubeVirt (with the LiveUpdate VM rollout strategy) syncs node selector and node affinity changes of a VM to its
// running VMI without requiring a restart, but it doesn't move the VMI: the virt-launcher pod keeps running on a
// node that the VM's rules now exclude, until the next migration or restart.
type VMINodeSchedulingController struct {
	nodeCache     ctlcorev1.NodeCache
	podCache      ctlcorev1.PodCache
	vmCache       vmv1.VirtualMachineCache
	vmiController vmv1.VirtualMachineInstanceController
	vmimCache     vmv1.VirtualMachineInstanceMigrationCache
	vmimClient    vmv1.VirtualMachineInstanceMigrationClient
	recorder      record.EventRecorder

	now func() time.Time
}

// MigrateOnNodeSchedulingChange starts a live migration of a running VMI when the node it runs on doesn't match the
// node selector or required node affinity of the VMI anymore, while it still matches the ones of the virt-launcher
// pod (the rules the VMI was scheduled with). A node that matches neither had its labels changed, which is not a
// change of the VM and is ignored, like the "IgnoredDuringExecution" of the Kubernetes scheduler.
func (h *VMINodeSchedulingController) MigrateOnNodeSchedulingChange(id string, vmi *kubevirtv1.VirtualMachineInstance) (*kubevirtv1.VirtualMachineInstance, error) {
	if id == "" || vmi == nil || vmi.DeletionTimestamp != nil {
		return vmi, nil
	}

	if !vmi.IsRunning() || vmi.Status.NodeName == "" || !vmi.IsMigratable() || isVMIMigrating(vmi) {
		return vmi, nil
	}

	node, err := h.nodeCache.Get(vmi.Status.NodeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return vmi, nil
		}
		return vmi, err
	}

	match, err := nodeMatchesScheduling(node, vmi.Spec.NodeSelector, vmi.Spec.Affinity)
	if err != nil {
		// an invalid node selector term won't become valid by retrying
		logrus.WithError(err).Warnf("failed to match the node scheduling of VMI %s/%s", vmi.Namespace, vmi.Name)
		return vmi, nil
	}
	if match {
		return vmi, nil
	}

	pod, err := h.getLauncherPod(vmi)
	if err != nil || pod == nil {
		return vmi, err
	}

	podMatch, err := nodeMatchesScheduling(node, pod.Spec.NodeSelector, pod.Spec.Affinity)
	if err != nil || !podMatch {
		// the node labels changed, not the node scheduling of the VM
		return vmi, nil
	}

	wait, err := h.migrationPendingOrBackingOff(vmi)
	if err != nil {
		return vmi, err
	}
	if wait > 0 {
		h.vmiController.EnqueueAfter(vmi.Namespace, vmi.Name, wait)
		return vmi, nil
	}
	if wait < 0 {
		h.vmiController.EnqueueAfter(vmi.Namespace, vmi.Name, pendingMigrationRecheckInterval)
		return vmi, nil
	}

	hasTarget, err := h.hasMatchingTargetNode(vmi)
	if err != nil {
		return vmi, err
	}
	if !hasTarget {
		h.recordEvent(vmi, corev1.EventTypeWarning, eventReasonNoNodeForNodeScheduling,
			"VM runs on node %s, which no longer matches its node scheduling rules, and no other schedulable node matches them. The VM keeps running on node %s.",
			vmi.Status.NodeName, vmi.Status.NodeName)
		return vmi, nil
	}

	vmim := &kubevirtv1.VirtualMachineInstanceMigration{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: vmi.Name + "-",
			Namespace:    vmi.Namespace,
			Labels: map[string]string{
				labelMigrationReason: migrationReasonNodeScheduling,
			},
		},
		Spec: kubevirtv1.VirtualMachineInstanceMigrationSpec{
			VMIName: vmi.Name,
		},
	}
	created, err := h.vmimClient.Create(vmim)
	if err != nil {
		return vmi, fmt.Errorf("failed to create migration for VMI %s/%s: %w", vmi.Namespace, vmi.Name, err)
	}

	logrus.Infof("VMI %s/%s runs on node %s, which no longer matches its node scheduling rules, started migration %s",
		vmi.Namespace, vmi.Name, vmi.Status.NodeName, created.Name)
	h.recordEvent(vmi, corev1.EventTypeNormal, eventReasonMigratingForNodeScheduling,
		"VM runs on node %s, which no longer matches its node scheduling rules. Started live migration %s to a matching node.",
		vmi.Status.NodeName, created.Name)

	return vmi, nil
}

func isVMIMigrating(vmi *kubevirtv1.VirtualMachineInstance) bool {
	if vmi.Annotations[util.AnnotationMigrationUID] != "" {
		return true
	}
	state := vmi.Status.MigrationState
	return state != nil && state.StartTimestamp != nil && !state.Completed && !state.Failed
}

// nodeMatchesScheduling returns whether a node matches a node selector and the required node affinity.
// Preferred node affinity is ignored: it never makes a node unsuitable.
func nodeMatchesScheduling(node *corev1.Node, nodeSelector map[string]string, affinity *corev1.Affinity) (bool, error) {
	if len(nodeSelector) > 0 && !labels.SelectorFromSet(nodeSelector).Matches(labels.Set(node.Labels)) {
		return false, nil
	}

	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true, nil
	}

	selector, err := nodeaffinity.NewNodeSelector(affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
	if err != nil {
		return false, err
	}

	return selector.Match(node), nil
}

// getLauncherPod returns the virt-launcher pod of the VMI on the node the VMI runs on.
func (h *VMINodeSchedulingController) getLauncherPod(vmi *kubevirtv1.VirtualMachineInstance) (*corev1.Pod, error) {
	pods, err := h.podCache.List(vmi.Namespace, labels.SelectorFromSet(labels.Set{kubevirtCreatedByLabel: string(vmi.UID)}))
	if err != nil {
		return nil, err
	}

	for _, pod := range pods {
		if pod.Spec.NodeName == vmi.Status.NodeName && pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
			return pod, nil
		}
	}

	return nil, nil
}

// migrationPendingOrBackingOff returns a negative duration when a migration of the VMI hasn't finished yet, a
// positive duration when a node scheduling migration of the VMI failed less than nodeSchedulingMigrationBackoff
// ago (the time left, counted from the failure), and zero when a new migration can start. Succeeded migrations
// don't delay a new one: the node scheduling may have been changed again since.
func (h *VMINodeSchedulingController) migrationPendingOrBackingOff(vmi *kubevirtv1.VirtualMachineInstance) (time.Duration, error) {
	vmims, err := h.vmimCache.List(vmi.Namespace, labels.Everything())
	if err != nil {
		return 0, err
	}

	var wait time.Duration
	for _, vmim := range vmims {
		if vmim.Spec.VMIName != vmi.Name {
			continue
		}

		if !vmim.IsFinal() {
			return -1, nil
		}

		if vmim.Labels[labelMigrationReason] != migrationReasonNodeScheduling || vmim.Status.Phase != kubevirtv1.MigrationFailed {
			continue
		}

		if left := migrationFailedTime(vmim).Add(nodeSchedulingMigrationBackoff).Sub(h.now()); left > wait {
			wait = left
		}
	}

	return wait, nil
}

// migrationFailedTime returns when a failed migration reached the Failed phase, or its creation time when KubeVirt
// didn't record the transition.
func migrationFailedTime(vmim *kubevirtv1.VirtualMachineInstanceMigration) time.Time {
	for _, transition := range vmim.Status.PhaseTransitionTimestamps {
		if transition.Phase == kubevirtv1.MigrationFailed && !transition.PhaseTransitionTimestamp.IsZero() {
			return transition.PhaseTransitionTimestamp.Time
		}
	}
	return vmim.CreationTimestamp.Time
}

// hasMatchingTargetNode returns whether a schedulable node other than the current one matches the node scheduling
// of the VMI, so a migration has somewhere to go.
func (h *VMINodeSchedulingController) hasMatchingTargetNode(vmi *kubevirtv1.VirtualMachineInstance) (bool, error) {
	nodes, err := h.nodeCache.List(labels.Everything())
	if err != nil {
		return false, err
	}

	for _, node := range nodes {
		if node.Name == vmi.Status.NodeName || node.Spec.Unschedulable {
			continue
		}

		if match, err := nodeMatchesScheduling(node, vmi.Spec.NodeSelector, vmi.Spec.Affinity); err == nil && match {
			return true, nil
		}
	}

	return false, nil
}

func (h *VMINodeSchedulingController) recordEvent(vmi *kubevirtv1.VirtualMachineInstance, eventType, reason, messageFmt string, args ...interface{}) {
	if h.recorder == nil {
		return
	}

	vm, err := h.vmCache.Get(vmi.Namespace, vmi.Name)
	if err != nil {
		h.recorder.Eventf(vmi, eventType, reason, messageFmt, args...)
		return
	}

	h.recorder.Eventf(vm, eventType, reason, messageFmt, args...)
}
