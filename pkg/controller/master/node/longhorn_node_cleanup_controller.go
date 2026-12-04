package node

import (
	"context"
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
)

// longhornNodeCleanupHandler removes the Longhorn node of a host that was removed from the cluster.
//
// Longhorn tries to delete its node when the Kubernetes node is deleted, but its validator only
// allows it when node scheduling is disabled, which is not the default. Longhorn keeps such a node
// on purpose, so that a node that left the cluster temporarily can come back with its disks.
// In Harvester, deleting a Kubernetes node means that the host is removed (Hosts > Delete), so this
// handler disables scheduling on the Longhorn node of a deleted host and makes sure it is deleted.
// Otherwise a host that joins again with the same name gets the stale Longhorn node, whose
// recorded disk UUIDs do not match its disks.
// Longhorn's validator still rejects the deletion while replicas or engines are on the node.
//
// fix https://github.com/harvester/harvester/issues/12534
type longhornNodeCleanupHandler struct {
	lhNodes      longhornNodeWriter
	nodes        nodeGetter
	enqueueAfter func(namespace, name string, duration time.Duration)
}

// longhornNodeWriter is the part of the Longhorn Node client used by longhornNodeCleanupHandler
type longhornNodeWriter interface {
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

	if !isKubernetesNodeGone(lhNode) {
		return lhNode, nil
	}

	// Longhorn sets the condition from its own cache: ask the API server, so that a host that is
	// joining again with the same name is never touched.
	if _, err := h.nodes.Get(lhNode.Name, metav1.GetOptions{}); err == nil {
		return lhNode, nil
	} else if !apierrors.IsNotFound(err) {
		return lhNode, err
	}

	logger := logrus.WithField("node", lhNode.Name)

	if lhNode.Spec.AllowScheduling {
		// Longhorn's kubernetes-node controller deletes the node once scheduling is disabled.
		logger.Info("Disabling scheduling on the Longhorn node of a removed host, so that Longhorn can delete it")
		toUpdate := lhNode.DeepCopy()
		toUpdate.Spec.AllowScheduling = false
		return h.lhNodes.Update(toUpdate)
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
