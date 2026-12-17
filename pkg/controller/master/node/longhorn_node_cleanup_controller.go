package node

import (
	"context"
	"strconv"
	"time"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/util"
)

const (
	longhornNodeCleanupControllerName = "longhorn-node-cleanup-controller"
	// longhornNodeCleanupRetryInterval is how often the deletion of a Longhorn node is retried
	// while Longhorn still rejects it, e.g. because failed replicas are waiting for cleanup.
	longhornNodeCleanupRetryInterval = 5 * time.Minute
	// longhornNodeSchedulingDisabledAnnotation marks a Longhorn node on which this controller disabled
	// scheduling, so that scheduling is enabled again if the host joins again before the Longhorn node
	// is deleted. Scheduling that an administrator disabled is never enabled.
	// The value is the metadata.generation that the Longhorn node has after this controller disabled
	// scheduling. Longhorn's CRD has a status subresource, so every later change of the spec by anyone
	// else raises the generation, and the marker no longer matches: the administrator owns the
	// scheduling state from then on, even if the administrator set the same value again.
	longhornNodeSchedulingDisabledAnnotation = "harvesterhci.io/longhorn-node-cleanup-disabled-scheduling"
)

// longhornNodeCleanupHandler removes the Longhorn node of a host that was removed from the cluster.
//
// Longhorn tries to delete its node when the Kubernetes node is deleted, but its validator only
// allows it when node scheduling is disabled, which is not the default. Longhorn keeps such a node
// on purpose, so that a node that left the cluster temporarily can come back with its disks.
// In Harvester, deleting a Kubernetes node means that the host is removed (Hosts > Delete), so
// nodeRemoveHandler disables scheduling on the Longhorn node while the Kubernetes node is being
// deleted, and Longhorn deletes the Longhorn node once the Kubernetes node is gone. This handler is
// the fallback: it disables scheduling if that did not happen, and deletes the Longhorn node.
// Otherwise a host that joins again with the same name gets the stale Longhorn node, whose
// recorded disk UUIDs do not match its disks.
// Longhorn's validator still rejects the deletion while replicas or engines are on the node.
// If the host joins again before the Longhorn node is deleted, the handler enables scheduling again,
// but only when it disabled scheduling itself.
//
// fix https://github.com/harvester/harvester/issues/12534
type longhornNodeCleanupHandler struct {
	lhNodes      longhornNodeWriter
	nodes        nodeGetter
	enqueueAfter func(namespace, name string, duration time.Duration)
}

// longhornNodeWriter is the part of the Longhorn Node client used by longhornNodeCleanupHandler
// and nodeRemoveHandler
type longhornNodeWriter interface {
	Get(namespace, name string, options metav1.GetOptions) (*lhv1beta2.Node, error)
	Update(*lhv1beta2.Node) (*lhv1beta2.Node, error)
	Delete(namespace, name string, options *metav1.DeleteOptions) error
}

// nodeGetter is the part of the Kubernetes Node client used by longhornNodeCleanupHandler
type nodeGetter interface {
	Get(name string, options metav1.GetOptions) (*corev1.Node, error)
}

// LonghornNodeCleanupRegister registers the controller that removes the Longhorn node of a removed host
func LonghornNodeCleanupRegister(ctx context.Context, management *config.Management, _ config.Options) error {
	lhNodes := management.LonghornFactory.Longhorn().V1beta2().Node()
	nodes := management.CoreFactory.Core().V1().Node()
	handler := &longhornNodeCleanupHandler{
		lhNodes:      lhNodes,
		nodes:        nodes,
		enqueueAfter: lhNodes.EnqueueAfter,
	}

	lhNodes.OnChange(ctx, longhornNodeCleanupControllerName, handler.OnLonghornNodeChanged)

	return nil
}

func (h *longhornNodeCleanupHandler) OnLonghornNodeChanged(_ string, lhNode *lhv1beta2.Node) (*lhv1beta2.Node, error) {
	if lhNode == nil || lhNode.DeletionTimestamp != nil || lhNode.Namespace != util.LonghornSystemNamespaceName {
		return lhNode, nil
	}

	gone := isKubernetesNodeGone(lhNode)
	disabledByUs := isSchedulingDisabledByUs(lhNode)
	if !gone && !disabledByUs {
		return lhNode, nil
	}

	// Longhorn sets the condition from its own cache: ask the API server, so that a host that is
	// joining again with the same name is never removed.
	if node, err := h.nodes.Get(lhNode.Name, metav1.GetOptions{}); err == nil {
		if node.DeletionTimestamp != nil {
			// The host is being removed: nodeRemoveHandler disabled scheduling on purpose.
			return lhNode, nil
		}
		if disabledByUs {
			return h.restoreScheduling(lhNode)
		}
		return lhNode, nil
	} else if !apierrors.IsNotFound(err) {
		return lhNode, err
	}

	if !gone {
		return lhNode, nil
	}

	logger := logrus.WithField("node", lhNode.Name)

	if lhNode.Spec.AllowScheduling {
		// Longhorn's kubernetes-node controller deletes the node once scheduling is disabled.
		logger.Info("Disabling scheduling on the Longhorn node of a removed host, so that Longhorn can delete it")
		return h.lhNodes.Update(markSchedulingDisabled(lhNode))
	}

	// Longhorn tries to delete the node only on some events, and gives up when its validator
	// rejects it, so retry until the remaining replicas and engines are gone.
	err := h.lhNodes.Delete(lhNode.Namespace, lhNode.Name, &metav1.DeleteOptions{})
	if err == nil || apierrors.IsNotFound(err) {
		if err == nil {
			logger.Info("Deleted the Longhorn node of a removed host")
		}
		return lhNode, nil
	}

	logger.WithError(err).Infof("Cannot delete the Longhorn node of a removed host yet, retrying in %s", longhornNodeCleanupRetryInterval)
	h.enqueueAfter(lhNode.Namespace, lhNode.Name, longhornNodeCleanupRetryInterval)
	return lhNode, nil
}

// restoreScheduling enables scheduling again on the Longhorn node of a host that joined again before
// the Longhorn node was deleted, and removes the marker set when this controller disabled it.
func (h *longhornNodeCleanupHandler) restoreScheduling(lhNode *lhv1beta2.Node) (*lhv1beta2.Node, error) {
	logrus.WithField("node", lhNode.Name).Info("Enabling scheduling again on the Longhorn node of a host that joined again")
	toUpdate := lhNode.DeepCopy()
	toUpdate.Spec.AllowScheduling = true
	delete(toUpdate.Annotations, longhornNodeSchedulingDisabledAnnotation)
	return h.lhNodes.Update(toUpdate)
}

// disableLonghornNodeSchedulingForRemoval disables scheduling on the Longhorn node of a host that is
// being removed, while its Kubernetes node still exists. Longhorn's validator only allows deleting a
// Longhorn node with scheduling disabled, so Longhorn's kubernetes-node controller can delete the
// Longhorn node as soon as the Kubernetes node is gone, if no replicas or engines are left on it.
// After the Kubernetes node is gone, Longhorn's validator allows no other spec change.
// Longhorn has no condition or setting that marks a node as ready for deletion: the Ready condition
// is computed by Longhorn's node controller.
//
// The removal of the host must not wait for Longhorn, so only conflicts are returned to be retried.
// longhornNodeCleanupHandler disables scheduling after the Kubernetes node is gone if this fails.
func disableLonghornNodeSchedulingForRemoval(lhNodes longhornNodeWriter, nodeName string) error {
	logger := logrus.WithField("node", nodeName)
	lhNode, err := lhNodes.Get(util.LonghornSystemNamespaceName, nodeName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.WithError(err).Warn("Cannot get the Longhorn node of a host that is being removed")
		}
		return nil
	}
	if lhNode.DeletionTimestamp != nil || !lhNode.Spec.AllowScheduling {
		return nil
	}

	logger.Info("Disabling scheduling on the Longhorn node of a host that is being removed, so that Longhorn can delete it")
	if _, err := lhNodes.Update(markSchedulingDisabled(lhNode)); err != nil {
		if apierrors.IsConflict(err) {
			return err
		}
		logger.WithError(err).Warn("Cannot disable scheduling on the Longhorn node of a host that is being removed")
	}
	return nil
}

// isSchedulingDisabledByUs returns true if scheduling is disabled and the spec of the Longhorn node
// was not changed since this controller disabled scheduling.
func isSchedulingDisabledByUs(lhNode *lhv1beta2.Node) bool {
	return !lhNode.Spec.AllowScheduling &&
		lhNode.Annotations[longhornNodeSchedulingDisabledAnnotation] == strconv.FormatInt(lhNode.Generation, 10)
}

// markSchedulingDisabled returns a copy of the Longhorn node with scheduling disabled and the marker
// that allows enabling scheduling again if the host joins again before the Longhorn node is deleted.
// The update changes the spec, so the generation after the update is the current generation plus one.
// The update fails with a conflict if the node changed after it was read, so the prediction holds.
func markSchedulingDisabled(lhNode *lhv1beta2.Node) *lhv1beta2.Node {
	toUpdate := lhNode.DeepCopy()
	toUpdate.Spec.AllowScheduling = false
	if toUpdate.Annotations == nil {
		toUpdate.Annotations = map[string]string{}
	}
	toUpdate.Annotations[longhornNodeSchedulingDisabledAnnotation] = strconv.FormatInt(lhNode.Generation+1, 10)
	return toUpdate
}

// isKubernetesNodeGone returns true if Longhorn reports that the Kubernetes node of this Longhorn node is missing
func isKubernetesNodeGone(lhNode *lhv1beta2.Node) bool {
	for _, condition := range lhNode.Status.Conditions {
		if condition.Type == lhv1beta2.NodeConditionTypeReady {
			return condition.Status == lhv1beta2.ConditionStatusFalse &&
				condition.Reason == lhv1beta2.NodeConditionReasonKubernetesNodeGone
		}
	}
	return false
}
