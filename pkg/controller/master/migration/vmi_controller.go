package migration

import (
	"context"
	"fmt"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	kubevirtv1 "kubevirt.io/api/core/v1"

	ctlharvcorev1 "github.com/harvester/harvester/pkg/generated/controllers/core/v1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctlvirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	"github.com/harvester/harvester/pkg/util"
)

// Handler resets vmi annotations and nodeSelector when a migration completes
type Handler struct {
	namespace      string
	nsCache        ctlcorev1.NamespaceCache
	rqs            ctlharvcorev1.ResourceQuotaClient
	rqCache        ctlharvcorev1.ResourceQuotaCache
	vmiCache       ctlvirtv1.VirtualMachineInstanceCache
	vmiController  ctlvirtv1.VirtualMachineInstanceController
	vms            ctlvirtv1.VirtualMachineClient
	vmCache        ctlvirtv1.VirtualMachineCache
	vmimController ctlvirtv1.VirtualMachineInstanceMigrationController
	vmimCache      ctlvirtv1.VirtualMachineInstanceMigrationCache
	podCache       ctlcorev1.PodCache
	pods           ctlcorev1.PodClient
	settingCache   ctlharvesterv1.SettingCache
	restClient     rest.Interface
}

func (h *Handler) OnVmiChanged(_ string, vmi *kubevirtv1.VirtualMachineInstance) (*kubevirtv1.VirtualMachineInstance, error) {
	if vmi == nil || vmi.DeletionTimestamp != nil || vmi.Annotations == nil {
		return vmi, nil
	}

	if reset, err := h.resetOrphanedMigrationState(vmi); err != nil {
		return vmi, err
	} else if reset {
		// the VMI was updated, so this copy is stale; the update event triggers the next reconcile
		return vmi, nil
	}

	if vmi.Status.MigrationState == nil {
		return vmi, nil
	}

	if vmi.Annotations[util.AnnotationMigrationUID] == string(vmi.Status.MigrationState.MigrationUID) &&
		vmi.Status.MigrationState.Completed {
		if err := h.resetHarvesterMigrationStateInVmiAndSyncVM(vmi); err != nil {
			logrus.Infof("vmi %s/%s finished migration but fail to reset state %s", vmi.Namespace, vmi.Name, err.Error())
			return vmi, err
		}
	}

	if vmi.Status.MigrationState.Completed && vmi.Status.MigrationState.AbortStatus == kubevirtv1.MigrationAbortSucceeded {
		// clean up leftover pod on abortion success
		// https://github.com/kubevirt/kubevirt/issues/5373
		sets := labels.Set{
			kubevirtv1.MigrationJobLabel: string(vmi.Status.MigrationState.MigrationUID),
		}
		pods, err := h.podCache.List(vmi.Namespace, sets.AsSelector())
		if err != nil {
			return vmi, err
		}
		if len(pods) > 0 {
			if err := h.pods.Delete(vmi.Namespace, pods[0].Name, &metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return vmi, err
			}
		}
	}

	return vmi, nil
}

// resetOrphanedMigrationState resets the migration state of a VMI whose migration no longer exists.
// The state is normally reset when the migration finishes, but if that last update is lost (for example,
// a conflict while the migration object is being deleted), nothing would ever reset it again and the VM
// would look like it is still migrating.
// It returns true when the state was reset and the VMI object was updated.
func (h *Handler) resetOrphanedMigrationState(vmi *kubevirtv1.VirtualMachineInstance) (bool, error) {
	migrationUID := vmi.Annotations[util.AnnotationMigrationUID]
	if migrationUID == "" || h.vmimCache == nil {
		return false, nil
	}

	vmims, err := h.vmimCache.List(vmi.Namespace, labels.Everything())
	if err != nil {
		return false, err
	}
	for _, vmim := range vmims {
		if string(vmim.UID) == migrationUID {
			return false, nil
		}
	}

	logrus.WithFields(logrus.Fields{
		"namespace":    vmi.Namespace,
		"name":         vmi.Name,
		"migrationUID": migrationUID,
		"state":        vmi.Annotations[util.AnnotationMigrationState],
	}).Warn("The migration of the VMI no longer exists, resetting the VMI migration state")

	if exist, err := h.isNamespaceManagedByResourceQuota(vmi.Namespace); err != nil {
		return false, fmt.Errorf("failed to check if the namespace is managed by the resource quota: %w", err)
	} else if exist {
		if err := h.restoreResourceQuotaWithVMI(vmi); err != nil {
			return false, fmt.Errorf("failed to restore resource quota of vmi %s/%s: %w", vmi.Namespace, vmi.Name, err)
		}
	}

	if err := h.resetHarvesterMigrationStateInVmiAndSyncVM(vmi); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Handler) resetHarvesterMigrationStateInVMI(vmi *kubevirtv1.VirtualMachineInstance) error {
	toUpdate := vmi.DeepCopy()

	initialLen := len(toUpdate.Annotations)
	delete(toUpdate.Annotations, util.AnnotationMigrationUID)
	delete(toUpdate.Annotations, util.AnnotationMigrationState)
	delete(toUpdate.Annotations, util.AnnotationMigrationTarget)

	// skip unnecessary update
	// also for the convenience of unit test code, it can bypass following call upon VirtClient
	if initialLen == len(toUpdate.Annotations) {
		return nil
	}

	if err := util.VirtClientUpdateVmi(context.Background(), h.restClient, h.namespace, vmi.Namespace, vmi.Name, toUpdate); err != nil {
		return err
	}
	return nil
}
