package migration

import (
	"context"
	"fmt"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/harvester/harvester/pkg/util"
	rqutils "github.com/harvester/harvester/pkg/util/resourcequota"
)

const (
	// StateMigrating represents kubevirt MigrationScheduling, MigrationScheduled, MigrationPreparingTarget, MigrationTargetReady, MigrationRunning
	StateMigrating = "Migrating"

	StateAbortingMigration = "Aborting migration"

	// StatePending represents kubevirt MigrationPhaseUnset, MigrationPending
	StatePending = "Pending migration"
)

// The handler adds the AnnotationMigrationUID annotation to the VMI when vmim starts.
// And also adjusts the ResourceQuota per vmim phase
func (h *Handler) OnVmimChanged(key string, vmim *kubevirtv1.VirtualMachineInstanceMigration) (*kubevirtv1.VirtualMachineInstanceMigration, error) {
	if vmim == nil {
		// the migration is gone; let the VMI handler reset any migration state that still points at it
		return nil, h.enqueueVMIsWithMigrationState(key)
	}

	vmi, err := h.vmiCache.Get(vmim.Namespace, vmim.Spec.VMIName)
	if err != nil {
		// the vmim might be a leftover object when its parent vmi object was deleted
		if apierrors.IsNotFound(err) {
			return vmim, nil
		}
		return nil, err
	}

	// when a migration is aborted, the phase will transfer to kubevirtv1.MigrationFailed finally
	abortRequested := isAbortRequest(vmim)
	phase := vmim.Status.Phase
	// debug log shows, after vmim was deleted, the OnChange here may be called two times
	logrus.Debugf("syncing vmim %s/%s/%s phase %v abortRequested %v deleted %t", vmim.Namespace, vmim.Name, vmi.Name, phase, abortRequested, vmim.DeletionTimestamp != nil)

	// A migration that is deleted before it finishes (for example, when a storage migration is cancelled)
	// never reaches Failed or Succeeded. Clean up its state here, otherwise the VMI keeps the migration
	// annotations and the VM looks like it is still migrating.
	if vmim.DeletionTimestamp != nil {
		return h.handleDeletedMigration(vmi, vmim)
	}

	switch phase {
	case kubevirtv1.MigrationPhaseUnset:
		if abortRequested {
			return vmim, h.setVmiMigrationUIDAnnotation(vmi, string(vmim.UID), StateAbortingMigration)
		}
		return vmim, h.setVmiMigrationUIDAnnotation(vmi, string(vmim.UID), StatePending)
	case kubevirtv1.MigrationPending:
		if abortRequested {
			return vmim, h.setVmiMigrationUIDAnnotation(vmi, string(vmim.UID), StateAbortingMigration)
		}
		return h.handlePendingMigration(vmi, vmim)
	case kubevirtv1.MigrationScheduling,
		kubevirtv1.MigrationScheduled,
		kubevirtv1.MigrationPreparingTarget,
		kubevirtv1.MigrationTargetReady,
		kubevirtv1.MigrationRunning:
		if abortRequested {
			return vmim, h.setVmiMigrationUIDAnnotation(vmi, string(vmim.UID), StateAbortingMigration)
		}
		return vmim, h.setVmiMigrationUIDAnnotation(vmi, string(vmim.UID), StateMigrating)
	case kubevirtv1.MigrationFailed, kubevirtv1.MigrationSucceeded:
		// restore the resource quota and clear vmi migration related information
		return h.handleFinishedMigration(vmi, vmim)
	}

	return vmim, nil
}

// when vmim is pending
func (h *Handler) handlePendingMigration(vmi *kubevirtv1.VirtualMachineInstance, vmim *kubevirtv1.VirtualMachineInstanceMigration) (*kubevirtv1.VirtualMachineInstanceMigration, error) {
	err := h.setVmiMigrationUIDAnnotation(vmi, string(vmim.UID), StatePending)
	if err != nil {
		return nil, err
	}

	// scale ResourceQuota through VMI resource specifications
	if err := h.scaleResourceQuota(vmi); err != nil {
		return nil, fmt.Errorf("failed to scale resource quota with vmi %s/%s: %w", vmi.Namespace, vmi.Name, err)
	}

	// if vmim is blocked by RQ, it is on phase MigrationPending
	err = h.compensatePendingMigration(vmim, vmi)
	if err != nil {
		return nil, fmt.Errorf("failed to compensate resource quota with vmi %s/%s: %w", vmi.Namespace, vmi.Name, err)
	}
	return vmim, nil
}

// when vmim is finished
func (h *Handler) handleFinishedMigration(vmi *kubevirtv1.VirtualMachineInstance, vmim *kubevirtv1.VirtualMachineInstanceMigration) (*kubevirtv1.VirtualMachineInstanceMigration, error) {
	// restore the resource quota when the migration is completed
	if err := h.restoreResourceQuota(vmim, vmi); err != nil {
		logrus.Infof("vmim %s/%s is on phase %s but fail to restore vmi %s on resource quota %s", vmim.Namespace, vmim.Name, vmim.Status.Phase, vmi.Name, err.Error())
		return nil, err
	}
	if err := h.resetHarvesterMigrationStateInVmiAndSyncVM(vmi); err != nil {
		logrus.Infof("vmim %s/%s is on phase %s but fail to reset vmi %s state %s", vmim.Namespace, vmim.Name, vmim.Status.Phase, vmi.Name, err.Error())
		return nil, err
	}
	return vmim, nil
}

// enqueueVMIsWithMigrationState enqueues the VMIs in the namespace of a removed migration that still
// carry a migration state, so resetOrphanedMigrationState can check them
func (h *Handler) enqueueVMIsWithMigrationState(key string) error {
	if h.vmiController == nil {
		return nil
	}
	namespace, _, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil
	}
	vmis, err := h.vmiCache.List(namespace, labels.Everything())
	if err != nil {
		return err
	}
	for _, vmi := range vmis {
		if vmi.Annotations[util.AnnotationMigrationUID] != "" {
			h.vmiController.Enqueue(vmi.Namespace, vmi.Name)
		}
	}
	return nil
}

// when vmim is deleted
func (h *Handler) handleDeletedMigration(vmi *kubevirtv1.VirtualMachineInstance, vmim *kubevirtv1.VirtualMachineInstanceMigration) (*kubevirtv1.VirtualMachineInstanceMigration, error) {
	finished := vmim.Status.Phase == kubevirtv1.MigrationFailed || vmim.Status.Phase == kubevirtv1.MigrationSucceeded
	annotatedUID := vmi.Annotations[util.AnnotationMigrationUID]

	// the annotations belong to another migration, leave them alone
	if annotatedUID != "" && annotatedUID != string(vmim.UID) {
		return vmim, nil
	}

	if finished {
		// An empty annotation means the VMI handler already cleared it when the migration completed, possibly
		// before the quota was restored. Restoring is safe to repeat: it only removes the entry of this VMI if present.
		return h.handleFinishedMigration(vmi, vmim)
	}

	// no annotation and the migration is not finished: there is no state to clean up
	if annotatedUID == "" {
		return vmim, nil
	}

	// KubeVirt keeps aborting a migration that was handed off to the source node after the vmim is deleted.
	// Keep the state and the quota until the migration reaches Failed or Succeeded.
	if isMigrationHandedOff(vmi, vmim) {
		logrus.Debugf("vmim %s/%s was deleted in phase %s but is handed off, keep the migration state of vmi %s until it finishes", vmim.Namespace, vmim.Name, vmim.Status.Phase, vmi.Name)
		return vmim, nil
	}

	// restoreResourceQuota only acts on finished migrations, but the quota was already scaled when the migration was pending
	if exist, err := h.isNamespaceManagedByResourceQuota(vmi.Namespace); err != nil {
		return nil, fmt.Errorf("failed to check if the namespace is managed by the resource quota: %w", err)
	} else if exist {
		if err := h.restoreResourceQuotaWithVMI(vmi); err != nil {
			return nil, fmt.Errorf("failed to restore resource quota of deleted vmim %s/%s: %w", vmim.Namespace, vmim.Name, err)
		}
	}

	if err := h.resetHarvesterMigrationStateInVmiAndSyncVM(vmi); err != nil {
		return nil, fmt.Errorf("failed to reset migration state of vmi %s/%s after vmim %s was deleted: %w", vmi.Namespace, vmi.Name, vmim.Name, err)
	}

	logrus.Infof("vmim %s/%s was deleted in phase %s, reset the migration state of vmi %s", vmim.Namespace, vmim.Name, vmim.Status.Phase, vmi.Name)
	return vmim, nil
}

// isMigrationHandedOff reports whether KubeVirt has handed the migration to the source node. In that case
// a deleted vmim is aborted by the source and only becomes final after the abort finishes.
func isMigrationHandedOff(vmi *kubevirtv1.VirtualMachineInstance, vmim *kubevirtv1.VirtualMachineInstanceMigration) bool {
	if vmim.Status.Phase == kubevirtv1.MigrationRunning {
		return true
	}
	state := vmi.Status.MigrationState
	return state != nil && state.MigrationUID == vmim.UID && !state.Completed
}

func (h *Handler) setVmiMigrationUIDAnnotation(vmi *kubevirtv1.VirtualMachineInstance, UID string, state string) error {
	if vmi.Annotations[util.AnnotationMigrationUID] == UID &&
		vmi.Annotations[util.AnnotationMigrationState] == state {
		return nil
	}
	toUpdate := vmi.DeepCopy()
	if toUpdate.Annotations == nil {
		toUpdate.Annotations = make(map[string]string)
	}
	if UID != "" {
		toUpdate.Annotations[util.AnnotationMigrationUID] = UID
		toUpdate.Annotations[util.AnnotationMigrationState] = state
	} else {
		delete(toUpdate.Annotations, util.AnnotationMigrationUID)
		delete(toUpdate.Annotations, util.AnnotationMigrationState)
	}
	if err := util.VirtClientUpdateVmi(context.Background(), h.restClient, h.namespace, vmi.Namespace, vmi.Name, toUpdate); err != nil {
		return err
	}
	return h.syncVM(vmi)
}

// syncVM update vm so that UI gets websocket message with updated actions
func (h *Handler) syncVM(vmi *kubevirtv1.VirtualMachineInstance) error {
	vm, err := h.vmCache.Get(vmi.Namespace, vmi.Name)
	if err != nil {
		// headless vmi
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	toUpdateVM := vm.DeepCopy()
	if toUpdateVM.Annotations == nil {
		toUpdateVM.Annotations = make(map[string]string)
	}
	toUpdateVM.Annotations[util.AnnotationTimestamp] = time.Now().Format(time.RFC3339)

	_, err = h.vms.Update(toUpdateVM)
	return err
}

// scaleResourceQuota scales the ResourceQuota of the namespace to allow the migration to succeed
func (h *Handler) scaleResourceQuota(vmi *kubevirtv1.VirtualMachineInstance) error {
	// If the namespace is not managed by the resource quota, skip scaling
	if exist, err := h.isNamespaceManagedByResourceQuota(vmi.Namespace); !exist && err == nil {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to check if the namespace is managed by the resource quota: %v", err)
	}

	// Scale ResourceQuota through VMI resource specifications
	if err := h.scaleResourceQuotaWithVMI(vmi); err != nil {
		return fmt.Errorf("failed to scale resource quota with vmi: %v", err)
	}

	return nil
}

// isNamespaceManagedByResourceQuota checks if the namespace is managed by the resource quota
func (h *Handler) isNamespaceManagedByResourceQuota(namespace string) (bool, error) {
	rqs, err := h.rqCache.List(namespace, labels.Everything())
	if err != nil {
		return false, err
	}

	// If there is any resource quota in the namespace,
	// return true check it if finding cpu or memory limit.
	for _, v := range rqs {
		if v.Spec.Hard.Cpu() != nil || v.Spec.Hard.Memory() != nil {
			return true, nil
		}
	}

	return false, nil
}

// scaleResourceQuotaWithVMI scales ResourceQuota through VMI resource specifications
func (h *Handler) scaleResourceQuotaWithVMI(vmi *kubevirtv1.VirtualMachineInstance) error {

	// in this case, current code can do nothing
	if vmi.Spec.Domain.Resources.Limits.Memory().IsZero() && vmi.Spec.Domain.Resources.Limits.Cpu().IsZero() {
		logrus.Warnf("scaleResourceQuotaWithVMI: there is no cpu, memory limits on vmi %s/%s, but there is resourcequota, something might be wrong", vmi.Namespace, vmi.Name)
		return nil
	}

	selector := labels.Set{util.LabelManagementDefaultResourceQuota: "true"}.AsSelector()
	rqs, err := h.rqCache.List(vmi.Namespace, selector)
	if err != nil {
		return err
	} else if len(rqs) == 0 {
		logrus.Debugf("scaleResourceQuotaWithVMI: can't find any default resource quota, skip updating namespace %s", vmi.Namespace)
		return nil
	}
	rq := rqs[0]
	// resourcequota_controller check this
	// vmim_controller also adds the check to stop the auto-scaling asap.
	if rqutils.IsResourceQuotaAutoScalingDisabled(rq) {
		logrus.Debugf("scaleResourceQuotaWithVMI: resourcequota %s/%s annotation %s is set, skip scaling", rq.Namespace, rq.Name, util.AnnotationSkipResourceQuotaAutoScaling)
		return nil
	}

	// ensure all parameters are set
	ns, err := h.nsCache.Get(vmi.Namespace)
	if err != nil {
		return fmt.Errorf("scaleResourceQuotaWithVMI: failed to get vmi's namespace object %s: %w", vmi.Namespace, err)
	}
	managed, err := rqutils.IsResourceQuotaManagedByNamespaceAnnotation(rq, ns.Annotations[util.CattleAnnotationResourceQuota])
	if err != nil {
		return fmt.Errorf("scaleResourceQuotaWithVMI: failed to get all parameters to decide if this resourcequota %s/%s is managed: %w", rq.Namespace, rq.Name, err)
	}
	// not managed
	if !managed {
		return nil
	}

	rqCpy := rq.DeepCopy()
	if ok := rqutils.ContainsMigratingVM(rqCpy, vmi.Name, string(vmi.UID)); ok {
		logrus.Debugf("scaleResourceQuotaWithVMI: the resource quota in the namespace %s and vm %s is already scaled, skip updating", vmi.Namespace, vmi.Name)
		return nil
	}

	// only update to ResourceQuota annotation, do not change ResourceQuota spec directly in this step
	needUpdate, rqToUpdate, rl := rqutils.CalculateScaleResourceQuotaWithVMI(rqCpy, vmi, util.GetAdditionalGuestMemoryOverheadRatioWithoutError(h.settingCache))
	if !needUpdate {
		logrus.Debugf("scaleResourceQuotaWithVMI: no need to update resource quota, skip updating namespace %s and vm %s", vmi.Namespace, vmi.Name)
		return nil
	}

	// add migrating vmi information to ResourceQuota
	if err := rqutils.AddMigratingVM(rqToUpdate, vmi.Name, string(vmi.UID), rl); err != nil {
		return err
	}
	// set the flag until ResourceQuota controller clears it
	rqutils.SetAnnotationMigratingScalingResyncNeeded(rqToUpdate)
	_, err = h.rqs.Update(rqToUpdate)
	return err
}

// restoreResourceQuota restores the ResourceQuota when the migration is completed
func (h *Handler) restoreResourceQuota(vmim *kubevirtv1.VirtualMachineInstanceMigration, vmi *kubevirtv1.VirtualMachineInstance) error {
	if vmim.Status.Phase != kubevirtv1.MigrationFailed && vmim.Status.Phase != kubevirtv1.MigrationSucceeded {
		return nil
	}

	// If the namespace is not managed by the ResourceQuota, skip scaling
	if exist, err := h.isNamespaceManagedByResourceQuota(vmi.Namespace); !exist && err == nil {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to check if the namespace is managed by the resource quota: %v", err)
	}

	// restore ResourceQuota through vmi resource specifications
	if err := h.restoreResourceQuotaWithVMI(vmi); err != nil {
		return fmt.Errorf("failed to restore resource quota with vmi: %v", err)
	}

	return nil
}

// restoreResourceQuotaWithVMI restores the ResourceQuota when the migration is completed
func (h *Handler) restoreResourceQuotaWithVMI(vmi *kubevirtv1.VirtualMachineInstance) error {
	selector := labels.Set{util.LabelManagementDefaultResourceQuota: "true"}.AsSelector()
	rqs, err := h.rqCache.List(vmi.Namespace, selector)
	if err != nil {
		return err
	} else if len(rqs) == 0 {
		logrus.Debugf("restoreResourceQuotaWithVMI: can't find any default resource quota, skip updating namespace %s", vmi.Namespace)
		return nil
	}

	// restore does not care IsResourceQuotaAutoScalingDisabled to ensure any before-disabling-added scaling is still removed

	rqCpy := rqs[0].DeepCopy()

	// delete migrating vmi information from ResourceQuota annotation, then the ResourceQuota controller will re-calculate the final value
	if rqutils.DeleteMigratingVM(rqCpy, vmi.Name, string(vmi.UID)) {
		// when there is compensation, no matter for which vmim, delete it
		// after the ResourceQuota is updated, kubevirt will re-schedule all ResourceQuota blocked VMs
		// if some other VM is blocked due to ResourceQuota after the re-schedule,
		// the ResourceQuota controller will compensate accordingly
		_ = rqutils.DeleteMigratingCompensation(rqCpy)
		rqutils.SetAnnotationMigratingScalingResyncNeeded(rqCpy)
		_, err = h.rqs.Update(rqCpy)
		return err
	}
	return nil
}

func isAbortRequest(vmim *kubevirtv1.VirtualMachineInstanceMigration) bool {
	abortCond := kubevirtv1.VirtualMachineInstanceMigrationAbortRequested
	for _, cond := range vmim.Status.Conditions {
		if cond.Type == abortCond && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// https://github.com/harvester/harvester/issues/6193
// The UI VM page is anchored on VM object, only when VM object's resorceVersion is changed
// then UI will update the VM action menu
// VM's migration is done mainly between vmi and vmim
// Propagate the changes to VM when necessary to keep UI updated
func (h *Handler) resetHarvesterMigrationStateInVmiAndSyncVM(vmi *kubevirtv1.VirtualMachineInstance) error {
	if err := h.resetHarvesterMigrationStateInVMI(vmi); err != nil {
		return fmt.Errorf("fail to reset vmi migration %w", err)
	}
	// without syncing VM, the UI may still show the actions deduced from old VM/VMI status combination
	if err := h.syncVM(vmi); err != nil {
		return fmt.Errorf("fail to reset vmi migration to vm %w", err)
	}
	return nil
}

// compensate the ResourceQuota when the migration is blocked due to quota exceeds limit
func (h *Handler) compensatePendingMigration(vmim *kubevirtv1.VirtualMachineInstanceMigration, vmi *kubevirtv1.VirtualMachineInstance) error {
	if vmim.Status.Conditions == nil {
		return nil
	}
	for _, cond := range vmim.Status.Conditions {
		if cond.Type != kubevirtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota {
			continue
		}
		// when condition is kubevirtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota
		if cond.Status != corev1.ConditionTrue {
			return nil
		}
		// vmim is blocked due to quota, compensate if necessary
		return h.compensateResourceQuotaBase(vmim, vmi)
	}

	return nil
}

// compute the real usage of VM's Pod, if it exceeds the hard limit, then compensate the delta
// when user changes the global setting additional-guest-memory-overhead-ratio after the VM is up and then migrates the vm
// the RQ usage can exceed the hard limit
// this function will ensure the already running VMs can still migrate
func (h *Handler) compensateResourceQuotaBase(vmim *kubevirtv1.VirtualMachineInstanceMigration, vmi *kubevirtv1.VirtualMachineInstance) error {
	// in this case, current code can do nothing
	if vmi.Spec.Domain.Resources.Limits.Memory().IsZero() {
		logrus.Warnf("compensateResourceQuotaBase: the vmim %s/%s is blocked due to resource quota, but there is no memory limits on vmi %s, might due to CPU limits", vmim.Namespace, vmim.Name, vmi.Name)
		return nil
	}

	selector := labels.Set{util.LabelManagementDefaultResourceQuota: "true"}.AsSelector()
	rqs, err := h.rqCache.List(vmi.Namespace, selector)
	if err != nil {
		return err
	} else if len(rqs) == 0 {
		logrus.Debugf("compensateResourceQuotaBase: can't find any default resource quota, skip updating namespace %s", vmi.Namespace)
		return nil
	}
	rq := rqs[0]

	// as there is EnqueueAfter operation, it is essential to check this flag
	// to avoid: vmim_controller keeps updating but resourcequota_controller do nothing
	if rqutils.IsResourceQuotaAutoScalingDisabled(rq) {
		logrus.Debugf("compensateResourceQuotaBase: resourcequota %s/%s annotation %s is set, skip compensation", rq.Namespace, rq.Name, util.AnnotationSkipResourceQuotaAutoScaling)
		return nil
	}

	// ensure all parameters are set
	ns, err := h.nsCache.Get(vmi.Namespace)
	if err != nil {
		return fmt.Errorf("compensateResourceQuotaBase: failed to get vmi's namespace object %s: %w", vmi.Namespace, err)
	}
	managed, err := rqutils.IsResourceQuotaManagedByNamespaceAnnotationWithMemoryLimits(rq, ns.Annotations[util.CattleAnnotationResourceQuota])
	if err != nil {
		return fmt.Errorf("compensateResourceQuotaBase: failed to get all parameters to decide if this resourcequota %s/%s is managed: %w", rq.Namespace, rq.Name, err)
	}
	// not managed
	if !managed {
		return nil
	}

	// first, wait until auto-scaling has been applied to resource quota annotations
	if ok := rqutils.ContainsMigratingVM(rq, vmi.Name, string(vmi.UID)); !ok {
		logrus.Debugf("compensateResourceQuotaBase: the resource quota in the namespace %s does not include migrating vm %s resource scaling info, don't compensate, wait", vmi.Namespace, vmi.Name)
		h.vmimController.EnqueueAfter(vmim.Namespace, vmim.Name, 1*time.Second)
		return nil
	}

	// second, wait until the resourcequota_controller has calculated the base + annotation to update the quota limits
	// note: after resourcequota_controller sets the rq.Spec to increase the quota, kubevirt controller will action upon it to reschedule all RQ blocked vmims
	// there is still a lower chance that the compensation is done before kubevirt finishes the rescheduling
	// it is taken care on containsEnoughResourceQuotaToStartVM
	if rqutils.IsMigratingScalingResyncNeeded(rq) {
		logrus.Debugf("compensateResourceQuotaBase: the resource quota in the namespace %s is not synced by controller, don't compensate, wait", vmi.Namespace)
		h.vmimController.EnqueueAfter(vmim.Namespace, vmim.Name, 1*time.Second)
		return nil
	}

	rqToUpdate := rq.DeepCopy()
	needUpdate, rl := rqutils.CalculateCompensationResourceQuotaWithVMI(rqToUpdate, vmi, util.GetAdditionalGuestMemoryOverheadRatioWithoutError(h.settingCache))
	if !needUpdate {
		logrus.Debugf("compensateResourceQuotaBase: no need to update resource quota, skip updating namespace %s and vm %s", vmi.Namespace, vmi.Name)
		return nil
	}

	logrus.Infof("compensateResourceQuotaBase: compensate resource quota %s in namespace %s for vm %s : %v", rq.Name, vmi.Namespace, vmi.Name, rl)
	// add compensation information to ResourceQuota annotation, do not change ResourceQuota spec directly in this step
	if err := rqutils.AddMigratingCompensation(rqToUpdate, rl); err != nil {
		return err
	}
	rqutils.SetAnnotationMigratingScalingResyncNeeded(rqToUpdate)
	_, err = h.rqs.Update(rqToUpdate)
	return err
}
