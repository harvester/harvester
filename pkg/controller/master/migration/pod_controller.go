package migration

import (
	"fmt"
	"strings"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/harvester/harvester/pkg/indexeres"
	"github.com/harvester/harvester/pkg/util"
)

const virtLauncherAppLabelValue = "virt-launcher"

// OnPodChanged cleans up completed source virt-launcher pods left behind after a live
// storage migration succeeds, preventing kubernetes.io/pvc-protection from blocking source PVC deletion.
func (h *Handler) OnPodChanged(_ string, pod *corev1.Pod) (*corev1.Pod, error) {
	if pod == nil || pod.DeletionTimestamp != nil || pod.UID == "" {
		return pod, nil
	}
	if pod.Status.Phase != corev1.PodSucceeded {
		return pod, nil
	}
	if pod.Labels[kubevirtv1.AppLabel] != virtLauncherAppLabelValue {
		return pod, nil
	}

	candidates, err := h.vmimCache.GetByIndex(indexeres.VMIMByStorageMigrationSourcePodIndex, util.NamespacedName(pod.Namespace, pod.Name))
	if err != nil {
		return pod, fmt.Errorf("failed to look up storage migration for source pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	if len(candidates) == 0 {
		return pod, nil
	}

	var matched []*kubevirtv1.VirtualMachineInstanceMigration
	for _, vmim := range candidates {
		ok, err := h.matchesStorageMigrationSourcePod(pod, vmim)
		if err != nil {
			return pod, err
		}
		if ok {
			matched = append(matched, vmim)
		}
	}

	if len(matched) == 0 {
		return pod, nil
	}
	if len(matched) > 1 {
		candidateDescs := make([]string, 0, len(matched))
		for _, vmim := range matched {
			candidateDescs = append(candidateDescs, fmt.Sprintf("%s(%s)", vmim.Name, vmim.UID))
		}
		logrus.Warnf("skip deleting completed source pod %s/%s (uid=%s): matched multiple storage migrations [%s]",
			pod.Namespace, pod.Name, pod.UID, strings.Join(candidateDescs, ", "))
		return pod, nil
	}

	if err := h.deleteStorageMigrationSourcePod(pod, matched[0]); err != nil {
		return pod, err
	}
	return pod, nil
}

func (h *Handler) matchesStorageMigrationSourcePod(pod *corev1.Pod, vmim *kubevirtv1.VirtualMachineInstanceMigration) (bool, error) {
	sourcePod, ok := indexeres.EligibleStorageMigrationSourcePod(vmim)
	if !ok {
		return false, nil
	}
	if vmim.Namespace != pod.Namespace || sourcePod != pod.Name {
		return false, nil
	}

	if endTime := vmim.Status.MigrationState.EndTimestamp; endTime != nil && !pod.CreationTimestamp.IsZero() && pod.CreationTimestamp.After(endTime.Time) {
		return false, nil
	}

	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.UID == "" || owner.Name != vmim.Spec.VMIName {
		return false, nil
	}
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil || gv.Group != kubevirtv1.VirtualMachineInstanceGroupVersionKind.Group || owner.Kind != kubevirtv1.VirtualMachineInstanceGroupVersionKind.Kind {
		return false, nil
	}

	vmi, err := h.vmiCache.Get(vmim.Namespace, vmim.Spec.VMIName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get vmi %s/%s while validating storage migration source pod %s: %w", vmim.Namespace, vmim.Spec.VMIName, pod.Name, err)
	}
	if vmi.UID == "" || vmi.UID != owner.UID {
		return false, nil
	}
	if pod.Labels[kubevirtv1.CreatedByLabel] != string(vmi.UID) {
		return false, nil
	}

	return true, nil
}

func (h *Handler) deleteStorageMigrationSourcePod(pod *corev1.Pod, vmim *kubevirtv1.VirtualMachineInstanceMigration) error {
	logrus.Infof("deleting completed source pod %s/%s (uid=%s) after storage migration %s succeeded", pod.Namespace, pod.Name, pod.UID, vmim.Name)
	uid := pod.UID
	if err := h.pods.Delete(pod.Namespace, pod.Name, &metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete storage migration source pod %s/%s (uid=%s): %w", pod.Namespace, pod.Name, pod.UID, err)
	}
	return nil
}
