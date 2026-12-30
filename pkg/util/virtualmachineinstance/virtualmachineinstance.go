package virtualmachineinstance

import (
	"fmt"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	schedulingcorev1 "k8s.io/component-helpers/scheduling/corev1"
	kubevirtv1 "kubevirt.io/api/core/v1"

	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	"github.com/harvester/harvester/pkg/util"
)

// GetAllNonLiveMigratableVMINames returns the namespaced names (namespace/name) of VMIs that will not be
// moved off their node by live migration when the node is drained, so they have to be shut down instead.
// clusterEvictionStrategy is the cluster-wide eviction strategy from the KubeVirt CR
// (spec.configuration.evictionStrategy); it applies to VMIs that do not set their own.
func GetAllNonLiveMigratableVMINames(vmis []*kubevirtv1.VirtualMachineInstance, nodes []*corev1.Node, clusterEvictionStrategy *kubevirtv1.EvictionStrategy) ([]string, error) {
	var nonLiveMigratableVMINames []string

	nonWitnessNodes := util.ExcludeWitnessNodes(nodes)

	// If there is only one node, all VMs are non-migratable
	if len(nonWitnessNodes) == 1 {
		for _, vmi := range vmis {
			vmiNamespacedName := fmt.Sprintf("%s/%s", vmi.Namespace, vmi.Name)
			nonLiveMigratableVMINames = append(nonLiveMigratableVMINames, vmiNamespacedName)
		}
		return nonLiveMigratableVMINames, nil
	}

	for _, vmi := range vmis {
		vmiNamespacedName := fmt.Sprintf("%s/%s", vmi.Namespace, vmi.Name)

		// Node selectors
		if vmi.Spec.NodeSelector != nil {
			logrus.Infof("%s considered non-live migratable due to node selectors", vmiNamespacedName)
			nonLiveMigratableVMINames = append(nonLiveMigratableVMINames, vmiNamespacedName)
			continue
		}

		// PCIe devices
		// Starting from v1.8.0, vGPU is moved to HostDevices, so we only need to check HostDevices here
		if len(vmi.Spec.Domain.Devices.HostDevices) != 0 {
			logrus.Infof("%s considered non-live migratable due to pcie, usb or vgpu devices", vmiNamespacedName)
			nonLiveMigratableVMINames = append(nonLiveMigratableVMINames, vmiNamespacedName)
			continue
		}

		// Node affinities
		migratable, err := migratableByNodeAffinity(vmi, nonWitnessNodes)
		if err != nil {
			return nonLiveMigratableVMINames, err
		}
		if !migratable {
			logrus.Infof("%s considered non-live migratable due to node affinities", vmiNamespacedName)
			nonLiveMigratableVMINames = append(nonLiveMigratableVMINames, vmiNamespacedName)
			continue
		}

		// KubeVirt only evacuates a VMI from a drained node when its eviction strategy asks for live migration
		// and the VMI is live-migratable. Any other VMI stays on the node and blocks the drain.
		if reason := notEvacuatedReason(vmi, clusterEvictionStrategy); reason != "" {
			logrus.Infof("%s considered non-live migratable as KubeVirt will not evacuate it: %s", vmiNamespacedName, reason)
			nonLiveMigratableVMINames = append(nonLiveMigratableVMINames, vmiNamespacedName)
			continue
		}
	}

	return nonLiveMigratableVMINames, nil
}

// notEvacuatedReason returns why KubeVirt will not live-migrate the VMI away from a drained node,
// or an empty string if it will. It follows KubeVirt's evacuation controller: the VMI's eviction
// strategy (falling back to the cluster-wide one, then None) must be LiveMigrate or
// LiveMigrateIfPossible, and the VMI must not report LiveMigratable=False.
func notEvacuatedReason(vmi *kubevirtv1.VirtualMachineInstance, clusterEvictionStrategy *kubevirtv1.EvictionStrategy) string {
	strategy := kubevirtv1.EvictionStrategyNone
	if vmi.Spec.EvictionStrategy != nil {
		strategy = *vmi.Spec.EvictionStrategy
	} else if clusterEvictionStrategy != nil {
		strategy = *clusterEvictionStrategy
	}

	if strategy != kubevirtv1.EvictionStrategyLiveMigrate && strategy != kubevirtv1.EvictionStrategyLiveMigrateIfPossible {
		return fmt.Sprintf("eviction strategy is %s", strategy)
	}

	for _, cond := range vmi.Status.Conditions {
		if cond.Type == kubevirtv1.VirtualMachineInstanceIsMigratable && cond.Status == corev1.ConditionFalse {
			return fmt.Sprintf("LiveMigratable condition is False (reason: %s)", cond.Reason)
		}
	}

	return ""
}

func ValidateVMMigratable(vmi *kubevirtv1.VirtualMachineInstance) error {
	vmiNamespacedName := fmt.Sprintf("%s/%s", vmi.Namespace, vmi.Name)

	if !vmi.IsRunning() {
		return fmt.Errorf("VM %s is not live migratable as it is not running", vmiNamespacedName)
	}

	// The VM is already in migrating state
	if vmi.Annotations[util.AnnotationMigrationUID] != "" {
		return fmt.Errorf("VM %s is not live migratable as it is already in a migrating state", vmiNamespacedName)
	}

	// Node selectors
	if vmi.Spec.NodeSelector != nil && vmi.Spec.NodeSelector[corev1.LabelHostname] != "" {
		return fmt.Errorf("VM %s is not live migratable as node selector is set", vmiNamespacedName)
	}

	// PCIe devices
	if len(vmi.Spec.Domain.Devices.HostDevices) != 0 {
		return fmt.Errorf("VM %s is not live migratable as PCIe or USB devices are attached", vmiNamespacedName)
	}

	// vGPU devices
	if len(vmi.Spec.Domain.Devices.GPUs) != 0 {
		return fmt.Errorf("VM %s is not live migratable as vGPU devices are attached", vmiNamespacedName)
	}

	// Lastly, check the condition reported by KubeVirt
	for _, cond := range vmi.Status.Conditions {
		if cond.Type == kubevirtv1.VirtualMachineInstanceIsMigratable {
			if cond.Status != corev1.ConditionFalse {
				break
			}
			return fmt.Errorf("VM %s is not live migratable as the condition reported with reason: %s", vmiNamespacedName, cond.Reason)
		}
	}

	return nil
}

func migratableByNodeAffinity(vmi *kubevirtv1.VirtualMachineInstance, nodes []*corev1.Node) (bool, error) {
	migratabilityMap := make(map[string]bool, len(nodes)-1)
	for _, node := range nodes {
		// Skip the node the VM currently run on
		if vmi.Status.NodeName == node.Name {
			continue
		}

		migratabilityMap[node.Name] = true

		if node.Spec.Unschedulable {
			migratabilityMap[node.Name] = false
			continue
		}

		if vmi.Spec.Affinity != nil && vmi.Spec.Affinity.NodeAffinity != nil && vmi.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			nodeSelectorTerms := vmi.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution

			var err error
			migratabilityMap[node.Name], err = schedulingcorev1.MatchNodeSelectorTerms(node, nodeSelectorTerms)
			if err != nil {
				return false, err
			}
		}
	}

	var migratable bool
	for _, isMigratable := range migratabilityMap {
		if isMigratable {
			migratable = true
			break
		}
	}

	return migratable, nil
}

// ListByNode Get a list of VMIs that are running on the specified node
// and that match the specified labels.
func ListByNode(node *corev1.Node, selector labels.Selector, cache ctlkubevirtv1.VirtualMachineInstanceCache) ([]*kubevirtv1.VirtualMachineInstance, error) {
	req, err := labels.NewRequirement(util.LabelNodeNameKey, selection.Equals, []string{node.Name})
	if err != nil {
		return nil, err
	}
	selector = selector.Add(*req)
	list, err := cache.List(corev1.NamespaceAll, selector)
	if err != nil {
		return nil, fmt.Errorf("failed to list VMIs on node %s: %w", node.Name, err)
	}
	return list, nil
}
