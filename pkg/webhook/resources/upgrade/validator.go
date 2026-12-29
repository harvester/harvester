package upgrade

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	fleetv1alpha1 "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	v1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/sirupsen/logrus"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	kubeletconfigv1 "k8s.io/kubelet/config/v1beta1"
	kubeletstatsv1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
	kubevirtv1 "kubevirt.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade"
	ctlclusterv1 "github.com/harvester/harvester/pkg/generated/controllers/cluster.x-k8s.io/v1beta1"
	ctldiscoveryv1 "github.com/harvester/harvester/pkg/generated/controllers/discovery.k8s.io/v1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	ctllhv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	addonutil "github.com/harvester/harvester/pkg/util/addon"
	"github.com/harvester/harvester/pkg/util/drainhelper"
	"github.com/harvester/harvester/pkg/util/virtualmachineinstance"
	werror "github.com/harvester/harvester/pkg/webhook/error"
	"github.com/harvester/harvester/pkg/webhook/indexeres"
	"github.com/harvester/harvester/pkg/webhook/types"
)

const (
	upgradeStateLabel                         = "harvesterhci.io/upgradeState"
	upgradeCleanupLabel                       = "harvesterhci.io/upgradeCleanup"
	skipWebhookAnnotation                     = "harvesterhci.io/skipWebhook"
	skipSingleReplicaDetachedVol              = "harvesterhci.io/skipSingleReplicaDetachedVol"
	rkeInternalIPAnnotation                   = "rke2.io/internal-ip"
	managedChartNamespace                     = util.FleetLocalNamespaceName
	defaultNewImageSize                uint64 = 13 * 1024 * 1024 * 1024 // 13GB, this value aggregates all tarball image sizes. It may change in the future.
	defaultImageGCHighThresholdPercent        = 85.0                    // default value in kubelet config
	defaultMinCertsExpirationInDay            = 7
	noProvisioner                             = "kubernetes.io/no-provisioner"
	localPathProvisioner                      = "rancher.io/local-path"
)

func NewValidator(
	upgrades ctlharvesterv1.UpgradeCache,
	addons ctlharvesterv1.AddonCache,
	nodes v1.NodeCache,
	lhVolumes ctllhv1.VolumeCache,
	clusters ctlclusterv1.ClusterCache,
	machines ctlclusterv1.MachineCache,
	managedChartCache mgmtv3.ManagedChartCache,
	versionCache ctlharvesterv1.VersionCache,
	vmBackupCache ctlharvesterv1.VirtualMachineBackupCache,
	svmbackupCache ctlharvesterv1.ScheduleVMBackupCache,
	settingCache ctlharvesterv1.SettingCache,
	vmCache ctlkubevirtv1.VirtualMachineCache,
	vmiCache ctlkubevirtv1.VirtualMachineInstanceCache,
	endpointSliceCache ctldiscoveryv1.EndpointSliceCache,
	scCache ctlstoragev1.StorageClassCache,
	httpClient *http.Client,
) types.Validator {
	return &upgradeValidator{
		upgrades:           upgrades,
		addons:             addons,
		nodes:              nodes,
		lhVolumes:          lhVolumes,
		clusters:           clusters,
		machines:           machines,
		managedChartCache:  managedChartCache,
		versionCache:       versionCache,
		vmBackupCache:      vmBackupCache,
		svmbackupCache:     svmbackupCache,
		vmCache:            vmCache,
		vmiCache:           vmiCache,
		endpointSliceCache: endpointSliceCache,
		settingCache:       settingCache,
		storageClassCache:  scCache,
		httpClient:         httpClient,
	}
}

type upgradeValidator struct {
	types.DefaultValidator

	upgrades           ctlharvesterv1.UpgradeCache
	addons             ctlharvesterv1.AddonCache
	nodes              v1.NodeCache
	lhVolumes          ctllhv1.VolumeCache
	clusters           ctlclusterv1.ClusterCache
	machines           ctlclusterv1.MachineCache
	managedChartCache  mgmtv3.ManagedChartCache
	versionCache       ctlharvesterv1.VersionCache
	vmBackupCache      ctlharvesterv1.VirtualMachineBackupCache
	svmbackupCache     ctlharvesterv1.ScheduleVMBackupCache
	vmCache            ctlkubevirtv1.VirtualMachineCache
	vmiCache           ctlkubevirtv1.VirtualMachineInstanceCache
	endpointSliceCache ctldiscoveryv1.EndpointSliceCache
	settingCache       ctlharvesterv1.SettingCache
	storageClassCache  ctlstoragev1.StorageClassCache
	httpClient         *http.Client
}

func (v *upgradeValidator) Resource() types.Resource {
	return types.Resource{
		Names:      []string{v1beta1.UpgradeResourceName},
		Scope:      admissionregv1.NamespacedScope,
		APIGroup:   v1beta1.SchemeGroupVersion.Group,
		APIVersion: v1beta1.SchemeGroupVersion.Version,
		ObjectType: &v1beta1.Upgrade{},
		OperationTypes: []admissionregv1.OperationType{
			admissionregv1.Create,
			admissionregv1.Update,
			admissionregv1.Delete,
		},
	}
}

// checkVersionFlavor rejects a community Version on a Prime cluster before the ISO
// is downloaded. Only an explicit community label is rejected: Versions without the
// label, such as ones made by hand for dev ISOs, are left to the upgrade
// controller, which checks the flavor recorded in the ISO.
func (v *upgradeValidator) checkVersionFlavor(version *v1beta1.Version) error {
	if version.Labels[util.LabelServerFlavor] != settings.ServerFlavorCommunity {
		return nil
	}
	setting, err := v.settingCache.Get(settings.ServerFlavorSettingName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't get setting %s, err: %v", settings.ServerFlavorSettingName, err))
	}
	flavor := setting.Value
	if flavor == "" {
		flavor = setting.Default
	}
	if flavor == settings.ServerFlavorPrime {
		return werror.NewBadRequest(fmt.Sprintf("version %s is a community release; upgrading from a Prime release to a community release is not supported", version.Name))
	}
	return nil
}

func (v *upgradeValidator) Create(_ *types.Request, newObj runtime.Object) error {
	newUpgrade := newObj.(*v1beta1.Upgrade)

	if newUpgrade.Spec.Version == "" && newUpgrade.Spec.Image == "" {
		return werror.NewBadRequest("version or image field are not specified.")
	}

	if newUpgrade.Spec.Version != "" && newUpgrade.Spec.Image == "" {
		version, err := v.versionCache.Get(newUpgrade.Namespace, newUpgrade.Spec.Version)
		if err != nil {
			return werror.NewBadRequest(fmt.Sprintf("version %s is not found", newUpgrade.Spec.Version))
		}
		if err := v.checkVersionFlavor(version); err != nil {
			return err
		}
	}

	req, err := labels.NewRequirement(upgradeStateLabel, selection.NotIn, []string{upgrade.StateSucceeded, upgrade.StateFailed})
	if err != nil {
		return werror.NewBadRequest(fmt.Sprintf("%s label is already set as %s or %s", upgradeStateLabel, upgrade.StateSucceeded, upgrade.StateFailed))
	}

	upgrades, err := v.upgrades.List(newUpgrade.Namespace, labels.NewSelector().Add(*req))
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list upgrades, err: %+v", err))
	}
	if len(upgrades) > 0 {
		msg := fmt.Sprintf("cannot proceed until previous upgrade %q completes", upgrades[0].Name)
		return werror.NewConflict(msg)
	}

	reqCleanup, err := labels.NewRequirement(upgradeCleanupLabel, selection.In, []string{upgrade.StatePending})
	if err != nil {
		return werror.NewBadRequest(fmt.Sprintf("failed to create the '%s' resource selection label: %s", upgradeCleanupLabel, err))
	}
	upgrades, err = v.upgrades.List(newUpgrade.Namespace, labels.NewSelector().Add(*reqCleanup))
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list upgrades, err: %+v", err))
	}
	if len(upgrades) > 0 {
		msg := "cannot proceed until the following upgrades completed their cleanup process: "
		for _, u := range upgrades {
			msg += fmt.Sprintf("%s,", u.Name)
		}
		return werror.NewConflict(msg[:len(msg)-1])
	}

	if newUpgrade.Annotations != nil {
		if skipWebhook, ok := newUpgrade.Annotations[skipWebhookAnnotation]; ok && strings.ToLower(skipWebhook) == "true" {
			return nil
		}
	}

	if err := v.validatePauseMapAnnotation(newUpgrade); err != nil {
		return err
	}

	return v.checkResources(newUpgrade)
}

func (v *upgradeValidator) Update(_ *types.Request, _, newObj runtime.Object) error {
	newUpgrade := newObj.(*v1beta1.Upgrade)
	return v.validatePauseMapAnnotation(newUpgrade)
}

func (v *upgradeValidator) validatePauseMapAnnotation(upgrade *v1beta1.Upgrade) error {
	value, ok := upgrade.Annotations[util.AnnotationNodeUpgradePauseMap]
	if !ok {
		return nil
	}

	pauseMap := map[string]string{}
	if err := json.Unmarshal([]byte(value), &pauseMap); err != nil {
		return werror.NewBadRequest(fmt.Sprintf("fail to unmarshal %s annotation, err: %+v", util.AnnotationNodeUpgradePauseMap, err))
	}

	nodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("fail to list nodes, err: %+v", err))
	}

	existingNodeNames := make([]string, len(nodes))
	for _, node := range nodes {
		existingNodeNames = append(existingNodeNames, node.Name)
	}

	for nodeName, desiredAction := range pauseMap {
		if desiredAction != util.NodePause && desiredAction != util.NodeUnpause {
			return werror.NewBadRequest(fmt.Sprintf("desired action for node %s must be either %q or %q", nodeName, util.NodePause, util.NodeUnpause))
		}
		if !slices.Contains(existingNodeNames, nodeName) {
			return werror.NewBadRequest(fmt.Sprintf("node %s does not exist", nodeName))
		}
	}

	return nil
}

func (v *upgradeValidator) checkResources(upgrade *v1beta1.Upgrade) error {
	hasDegradedVolume, err := v.hasDegradedVolume()
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if hasDegradedVolume {
		return werror.NewBadRequest("there are degraded volumes, please check all volumes are healthy")
	}

	cluster, err := v.clusters.Get(util.FleetLocalNamespaceName, util.LocalClusterName)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't find %s/%s cluster, err: %+v", util.FleetLocalNamespaceName, util.LocalClusterName, err))
	}

	if cluster.Status.Phase != string(clusterv1.ClusterPhaseProvisioned) {
		return werror.NewBadRequest(fmt.Sprintf("cluster %s/%s status is %s, please wait for it to be provisioned", util.FleetLocalNamespaceName, util.LocalClusterName, cluster.Status.Phase))
	}

	if err := v.checkVMBackups(); err != nil {
		return err
	}

	if err := v.checkScheduleVMBackups(); err != nil {
		return err
	}

	if err := v.checkManagedCharts(); err != nil {
		return err
	}

	if err := v.checkAddons(); err != nil {
		return err
	}

	if err := v.checkNodes(upgrade); err != nil {
		return err
	}

	if err := v.checkMachines(); err != nil {
		return err
	}

	if err := v.checkNodeMachineMatching(); err != nil {
		return err
	}

	if err := v.checkSingleReplicaVolumes(upgrade); err != nil {
		return err
	}

	restoreVM, err := util.IsRestoreVM(v.settingCache)
	if err != nil {
		return err
	}
	if !restoreVM {
		if err := v.checkNonLiveMigratableVMs(); err != nil {
			return err
		}

		if err := v.checkStaleHotplugVolumes(); err != nil {
			return err
		}
	}

	if err := v.checkStorageClass(upgrade); err != nil {
		return err
	}

	return v.checkCerts(upgrade)
}

func (v *upgradeValidator) checkStorageClass(upgrade *v1beta1.Upgrade) error {
	// When spec.image is set the PVC already exists; no SC selection is needed.
	if upgrade.Spec.Image != "" {
		return nil
	}

	var targetSC *storagev1.StorageClass
	if scName := upgrade.Annotations[util.AnnotationUpgradeStorageClass]; scName != "" {
		sc, err := v.storageClassCache.Get(scName)
		if err != nil {
			return werror.NewBadRequest(fmt.Sprintf("annotation %s: StorageClass %q: %v", util.AnnotationUpgradeStorageClass, scName, err))
		}
		targetSC = sc
	} else {
		targetSC = util.GetDefaultSC(v.storageClassCache)
		if targetSC == nil {
			return werror.NewBadRequest("no default StorageClass found; configure one before upgrading")
		}
	}

	nodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list nodes, err: %+v", err))
	}
	// Single-node upgrades do not need to reschedule the repository pod onto another node.
	if len(nodes) <= 1 {
		return nil
	}

	if ok, reason := isNodeLocalStorageClass(targetSC); ok {
		return werror.NewBadRequest(fmt.Sprintf(
			"StorageClass %q cannot be used for the upgrade repository on a multi-node cluster (%s): the repository pod cannot be rescheduled when its node is drained; set annotation %s to a shared or replicated StorageClass or change the cluster default StorageClass",
			targetSC.Name, reason, util.AnnotationUpgradeStorageClass,
		))
	}
	return nil
}

func isNodeLocalStorageClass(sc *storagev1.StorageClass) (bool, string) {
	switch sc.Provisioner {
	case util.CSIProvisionerLVM, noProvisioner, localPathProvisioner:
		return true, fmt.Sprintf("provisioner %q creates node-local volumes", sc.Provisioner)
	case util.CSIProvisionerLonghorn:
		if lhv1beta2.DataLocality(sc.Parameters[util.LonghornDataLocality]) == lhv1beta2.DataLocalityStrictLocal {
			return true, fmt.Sprintf("Longhorn dataLocality %q binds volumes to a single node", lhv1beta2.DataLocalityStrictLocal)
		}
	}

	for _, term := range sc.AllowedTopologies {
		if len(term.MatchLabelExpressions) > 0 {
			return true, "allowedTopologies restricts volume placement to specific nodes or disks"
		}
	}

	return false, ""
}

func (v *upgradeValidator) hasDegradedVolume() (bool, error) {
	nodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return false, err
	}

	if len(nodes) < 3 {
		return false, nil
	}

	volumes, err := v.lhVolumes.List(util.LonghornSystemNamespaceName, labels.Everything())
	if err != nil {
		return false, err
	}

	for _, volume := range volumes {
		if volume.Status.Robustness == lhv1beta2.VolumeRobustnessDegraded {
			return true, nil
		}
	}

	return false, nil
}

func (v *upgradeValidator) checkManagedCharts() error {
	managedCharts, err := v.managedChartCache.List(managedChartNamespace, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list managed charts, err: %+v", err))
	}

	for _, managedChart := range managedCharts {
		for _, condition := range managedChart.Status.Conditions {
			if condition.Type == fleetv1alpha1.BundleConditionReady {
				if condition.Status != corev1.ConditionTrue {
					return werror.NewBadRequest(fmt.Sprintf("managed chart %s is not ready, please wait for it to be ready or fix it", managedChart.Name))
				}
				break
			}
		}
	}

	return nil
}

func (v *upgradeValidator) checkAddons() error {
	addons, err := v.addons.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list addons, err: %+v", err))
	}

	for _, addon := range addons {
		if msg, ok := addonutil.IsAddonOnProcessing(addon); ok {
			return werror.NewBadRequest(fmt.Sprintf("%s, please wait for it to be ready or fix it", msg))
		}
	}

	return nil
}

// Since volume snapshot/backup will hold one additional LH VA tickets, it can block VM live migration.
// We should check if there is any vmbackup under processing before upgrade
func (v *upgradeValidator) checkVMBackups() error {
	vmBackups, err := v.vmBackupCache.GetByIndex(indexeres.VMBackupByIsProgressing, strconv.FormatBool(true))
	if err != nil {
		return err
	}

	if len(vmBackups) == 0 {
		return nil
	}

	return werror.NewBadRequest(fmt.Sprintf("please wait until all vmbackups are stopped, for example %s/%s is under processing",
		vmBackups[0].Namespace, vmBackups[0].Name))
}

// Since volume snapshot/backup will hold one additional LH VA tickets, it can block VM live migration,
// and an active schedule could start a vmbackup at any time.
// we should check if there is any running schedule before upgrade
func (v *upgradeValidator) checkScheduleVMBackups() error {
	svmbackups, err := v.svmbackupCache.GetByIndex(indexeres.ScheduleVMBackupBySuspended, strconv.FormatBool(false))
	if err != nil {
		return err
	}

	if len(svmbackups) == 0 {
		return nil
	}

	return werror.NewBadRequest(fmt.Sprintf("please suspend all backup/snapshot schedule, for example %s/%s is running",
		svmbackups[0].Namespace, svmbackups[0].Name))
}

func (v *upgradeValidator) checkNodes(upgrade *v1beta1.Upgrade) error {
	nodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list nodes, err: %+v", err))
	}

	skipGarbageCollection := false
	if value, ok := upgrade.Annotations[util.AnnotationSkipGarbageCollectionThresholdCheck]; ok {
		v, err := strconv.ParseBool(value)
		if err != nil {
			return werror.NewBadRequest(fmt.Sprintf("invalid value %s for %s annotation", value, util.AnnotationSkipGarbageCollectionThresholdCheck))
		}
		skipGarbageCollection = v
	}

	for _, node := range nodes {
		// Maintenance must be resolved before an upgrade. This includes a
		// False/Error pre-check result, which the user must clear explicitly.
		if condition := util.GetMaintenanceModeCondition(node); condition != nil {
			return werror.NewBadRequest(fmt.Sprintf("node %s has maintenance mode state %s/%s; disable or clear maintenance mode before upgrading", node.Name, condition.Status, condition.Reason))
		}

		// A pending request is not yet visible as a condition.
		if drainhelper.HasDrainRequest(node) {
			return werror.NewBadRequest(fmt.Sprintf("node %s has a pending maintenance mode request; wait for it to finish or disable maintenance mode before upgrading", node.Name))
		}

		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady {
				if condition.Status != corev1.ConditionTrue {
					return werror.NewBadRequest(fmt.Sprintf("node %s is not ready, please wait for it to be ready", node.Name))
				}
				break
			}
		}

		if node.Spec.Unschedulable {
			return werror.NewBadRequest(fmt.Sprintf("node %s is unschedulable, please wait for it to be schedulable", node.Name))
		}

		if !skipGarbageCollection {
			if err := v.checkDiskSpace(node); err != nil {
				return err
			}
		}
	}

	return nil
}

func (v *upgradeValidator) checkDiskSpace(node *corev1.Node) error {
	internalIP, ok := node.Annotations[rkeInternalIPAnnotation]
	if !ok {
		return werror.NewInternalError(fmt.Sprintf("node %s doesn't have %s annotation", node.Name, rkeInternalIPAnnotation))
	}

	kubeletPort := node.Status.DaemonEndpoints.KubeletEndpoint.Port
	kubeletURL := fmt.Sprintf("https://%s:%d", internalIP, kubeletPort)
	summary, err := v.getKubeletStatsSummary(node.Name, kubeletURL)
	if err != nil {
		return err
	}

	if summary.Node.Fs == nil || summary.Node.Fs.AvailableBytes == nil || summary.Node.Fs.CapacityBytes == nil || summary.Node.Fs.UsedBytes == nil {
		return werror.NewInternalError(fmt.Sprintf("can't get node %s filesystem stats from %s, err: %+v", node.Name, kubeletURL, err))
	}

	kubeletConfiguration, err := v.getKubeletConfigz(node.Name, kubeletURL)
	if err != nil {
		return err
	}

	imageGCHighThresholdPercent := defaultImageGCHighThresholdPercent
	if kubeletConfiguration.ImageGCHighThresholdPercent != nil {
		imageGCHighThresholdPercent = float64(*kubeletConfiguration.ImageGCHighThresholdPercent)
	}
	usedPercent := (float64(*summary.Node.Fs.UsedBytes+defaultNewImageSize) / float64(*summary.Node.Fs.CapacityBytes)) * 100.0
	logrus.Debugf("node %s uses %.3f%% storage space, kubelet image garbage collection threshold is %.3f%%", node.Name, usedPercent, imageGCHighThresholdPercent)

	if usedPercent > imageGCHighThresholdPercent {
		// Using strconv.FormatFloat to show imageGCHighThresholdPercent to trim zeros, because the default value is 0.85.
		return werror.NewBadRequest(fmt.Sprintf("Node %q will reach %.2f%% storage space after loading new images. It's higher than kubelet image garbage collection threshold %s%%.",
			node.Name, usedPercent, strconv.FormatFloat(imageGCHighThresholdPercent, 'f', -1, 64)))
	}

	return nil
}

func (v *upgradeValidator) checkMachines() error {
	machines, err := v.machines.List(util.FleetLocalNamespaceName, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't list machines, err: %+v", err))
	}

	for _, machine := range machines {
		if machine.Status.GetTypedPhase() != clusterv1.MachinePhaseRunning {
			return werror.NewInternalError(fmt.Sprintf("machine %s/%s is not running", machine.Namespace, machine.Name))
		}
	}

	return nil
}

func (v *upgradeValidator) checkNodeMachineMatching() error {
	nodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return werror.NewInternalErrorFromErr(fmt.Errorf("can't list nodes, err: %w", err))
	}

	machines, err := v.machines.List(util.FleetLocalNamespaceName, labels.Everything())
	if err != nil {
		return werror.NewInternalErrorFromErr(fmt.Errorf("can't list machines, err: %w", err))
	}

	return isNodeMachineMatching(nodes, machines)
}

func isNodeMachineMatching(nodes []*corev1.Node, machines []*clusterv1.Machine) error {
	if len(nodes) == 0 {
		return werror.NewInternalError("no node was listed, this shall not happen")
	}

	if len(nodes) != len(machines) {
		return werror.NewInternalError(fmt.Sprintf("nodes(%v) and machines(%v) do not match, check the cluster provision", len(nodes), len(machines)))
	}

	// machine refers to node via .Status.NodeRef
	machineMap := make(map[string]string, len(nodes))
	for _, m := range machines {
		if m.Status.NodeRef == nil {
			return werror.NewInternalError(fmt.Sprintf("machine %v has empty NodeRef, check the cluster provision", m.Name))
		}
		machineMap[m.Name] = m.Status.NodeRef.Name
	}

	for _, node := range nodes {
		if node.Labels == nil {
			return werror.NewInternalError(fmt.Sprintf("node %v has no labels", node.Name))
		}

		// each node should have this
		if node.Labels[util.HarvesterManagedNodeLabelKey] != "true" {
			return werror.NewInternalError(fmt.Sprintf("node %v has no expected label %v", node.Name, util.HarvesterManagedNodeLabelKey))
		}

		if node.Annotations == nil {
			return werror.NewInternalError(fmt.Sprintf("node %v has no nnnotations", node.Name))
		}

		// each node should have this when it is correctly provisioned
		mc := node.Annotations[clusterv1.MachineAnnotation]
		if mc == "" {
			return werror.NewInternalError(fmt.Sprintf("node %v has no expected annotation %v, check the cluster provision", node.Name, clusterv1.MachineAnnotation))
		}

		nRef, ok := machineMap[mc]
		if !ok {
			return werror.NewInternalError(fmt.Sprintf("node %v refers to machine %v, but the machine does not exist", node.Name, mc))
		}

		if node.Name != nRef {
			return werror.NewInternalError(fmt.Sprintf("node %v refers to machine %v, but the machine refers to another node %v", node.Name, mc, nRef))
		}
	}

	return nil
}

func skipSingleReplicaDetachedVolCheck(upgrade *v1beta1.Upgrade) bool {
	var annotations = upgrade.GetAnnotations()
	if annotations == nil || annotations[skipSingleReplicaDetachedVol] == "" {
		return false
	}
	return true
}

func checkActiveSingleReplicaVols(singleReplicaVols []*lhv1beta2.Volume) error {
	volumeNames := make([]string, 0, len(singleReplicaVols))
	for _, volume := range singleReplicaVols {
		switch volume.Status.State {
		case lhv1beta2.VolumeStateCreating, lhv1beta2.VolumeStateAttached, lhv1beta2.VolumeStateAttaching:
			pvcNamespace := volume.Status.KubernetesStatus.Namespace
			pvcName := volume.Status.KubernetesStatus.PVCName
			volumeNames = append(volumeNames, pvcNamespace+"/"+pvcName)
		}
	}

	if len(volumeNames) > 0 {
		return werror.NewInvalidError(
			fmt.Sprintf("Following PVCs with active single-replica volume, please consider shutdown the corresponding workload before upgrade: %s", strings.Join(volumeNames, ", ")), "",
		)
	}
	return nil
}

func checkAllSingleReplicaVols(singleReplicaVols []*lhv1beta2.Volume) error {
	volumeNames := make([]string, 0, len(singleReplicaVols))
	for _, volume := range singleReplicaVols {
		// If the pvc is bound only until it's used, the related volume can be never created,
		// in this case, we will not iterate such pvc,
		// so it's still safe to directly access `volume.Status.KubernetesStatus` fields
		pvcNamespace := volume.Status.KubernetesStatus.Namespace
		pvcName := volume.Status.KubernetesStatus.PVCName
		volumeNames = append(volumeNames, pvcNamespace+"/"+pvcName)
	}

	if len(volumeNames) > 0 {
		return werror.NewInvalidError(
			fmt.Sprintf("Following PVCs with single-replica volume, even the volume is detached, upgrade may have potential data integrity concerns: %s", strings.Join(volumeNames, ", ")), "",
		)
	}
	return nil
}

func (v *upgradeValidator) checkSingleReplicaVolumes(upgrade *v1beta1.Upgrade) error {
	// Upgrade should be rejected if any single-replica volume exists
	nodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return err
	}

	// Skip for single-node cluster
	if len(nodes) == 1 {
		return nil
	}

	// Find all single-replica volumes
	singleReplicaVolumes, err := v.lhVolumes.GetByIndex(indexeres.VolumeByReplicaCountIndex, "1")
	if err != nil {
		return err
	}

	checkFunc := checkAllSingleReplicaVols
	if skipSingleReplicaDetachedVolCheck(upgrade) {
		checkFunc = checkActiveSingleReplicaVols
	}

	return checkFunc(singleReplicaVolumes)
}

func (v *upgradeValidator) checkNonLiveMigratableVMs() error {
	allNodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return err
	}

	// all VMs are non-migratable if there is only one available node in the cluster
	// and VMs will be shut down during the upgrade process
	if len(util.ExcludeWitnessNodes(allNodes)) == 1 {
		return nil
	}

	allVMIs, err := v.vmiCache.List(corev1.NamespaceAll, labels.Everything())
	if err != nil {
		return err
	}

	nonLiveMigratableVMNames, err := virtualmachineinstance.GetAllNonLiveMigratableVMINames(allVMIs, allNodes)
	if err != nil {
		return err
	}

	if len(nonLiveMigratableVMNames) > 0 {
		return werror.NewInvalidError(
			fmt.Sprintf("There are non-live migratable VMs that need to be shut off before initiating the upgrade: %s", strings.Join(nonLiveMigratableVMNames, ", ")), "",
		)
	}

	return nil
}

// checkStaleHotplugVolumes detects hotplug state left behind by the legacy
// HotplugVolumes flow that breaks once the cluster runs with the
// DeclarativeHotplugVolumes feature gate only:
//   - a VM with pending status.volumeRequests never reconciles again because
//     virt-controller keeps replaying the VMI-level AddVolume/RemoveVolume
//     subresource call, which is rejected for VM-owned VMIs.
//   - a hotpluggable volume that exists in a running VMI but not in the VM
//     spec (ephemeral hotplug) is automatically hot-unplugged by the
//     declarative hotplug handler.
//
// Both cases converge once the VM is stopped, so like
// checkNonLiveMigratableVMs this check is skipped when all VMs are shut down
// during the upgrade anyway (single-node cluster or restore-vm mode).
func (v *upgradeValidator) checkStaleHotplugVolumes() error {
	allNodes, err := v.nodes.List(labels.Everything())
	if err != nil {
		return err
	}

	// VMs will be shut down during the upgrade process, which resolves both
	// kinds of stale hotplug state
	if len(util.ExcludeWitnessNodes(allNodes)) == 1 {
		return nil
	}

	vms, err := v.vmCache.List(corev1.NamespaceAll, labels.Everything())
	if err != nil {
		return err
	}

	var pendingRequestVMs []string
	for _, vm := range vms {
		if len(vm.Status.VolumeRequests) > 0 {
			pendingRequestVMs = append(pendingRequestVMs, fmt.Sprintf("%s/%s", vm.Namespace, vm.Name))
		}
	}
	if len(pendingRequestVMs) > 0 {
		return werror.NewInvalidError(
			fmt.Sprintf("There are VMs with pending volume hotplug requests (status.volumeRequests) which are no longer processed with the DeclarativeHotplugVolumes feature gate and block the VM reconciliation. Stop and start these VMs before initiating the upgrade: %s", strings.Join(pendingRequestVMs, ", ")), "",
		)
	}

	vmis, err := v.vmiCache.List(corev1.NamespaceAll, labels.Everything())
	if err != nil {
		return err
	}

	var ephemeralHotplugVMIs []string
	for _, vmi := range vmis {
		if !vmi.IsRunning() {
			continue
		}

		vm, err := v.vmCache.Get(vmi.Namespace, vmi.Name)
		if apierrors.IsNotFound(err) {
			// a standalone VMI is not reconciled by the declarative hotplug handler
			continue
		} else if err != nil {
			return err
		}

		vmVolumes := make(map[string]struct{})
		if vm.Spec.Template != nil {
			for _, vol := range vm.Spec.Template.Spec.Volumes {
				vmVolumes[vol.Name] = struct{}{}
			}
		}

		for i := range vmi.Spec.Volumes {
			vol := &vmi.Spec.Volumes[i]
			if !isHotpluggableVolume(vol) {
				continue
			}
			if _, ok := vmVolumes[vol.Name]; !ok {
				ephemeralHotplugVMIs = append(ephemeralHotplugVMIs, fmt.Sprintf("%s/%s (volume %s)", vmi.Namespace, vmi.Name, vol.Name))
			}
		}
	}
	if len(ephemeralHotplugVMIs) > 0 {
		return werror.NewInvalidError(
			fmt.Sprintf("There are running VMs with hot-plugged volumes that exist in the VMI but not in the VM spec. Such volumes are hot-unplugged automatically with the DeclarativeHotplugVolumes feature gate. Remove the volumes or make them persistent before initiating the upgrade: %s", strings.Join(ephemeralHotplugVMIs, ", ")), "",
		)
	}

	return nil
}

func isHotpluggableVolume(vol *kubevirtv1.Volume) bool {
	if vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.Hotpluggable {
		return true
	}
	if vol.DataVolume != nil && vol.DataVolume.Hotpluggable {
		return true
	}
	return false
}

func (v *upgradeValidator) Delete(_ *types.Request, oldObj runtime.Object) error {
	oldUpgrade := oldObj.(*v1beta1.Upgrade)
	if oldUpgrade.Annotations != nil {
		if skipWebhook, ok := oldUpgrade.Annotations[skipWebhookAnnotation]; ok && strings.ToLower(skipWebhook) == "true" {
			return nil
		}
	}

	cluster, err := v.clusters.Get(util.FleetLocalNamespaceName, util.LocalClusterName)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't find %s/%s cluster, err: %+v", util.FleetLocalNamespaceName, util.LocalClusterName, err))
	}

	if cluster.Status.Phase == string(clusterv1.ClusterPhaseProvisioning) {
		return werror.NewBadRequest(fmt.Sprintf("cluster %s/%s status is provisioning, please wait for it to be provisioned", util.FleetLocalNamespaceName, util.LocalClusterName))
	}

	// If fleet-local/local cluster.provisioning.cattle.io is upgrading, deny removing upgrade CR request.
	// If upgrade is removed, the cluster may have different RKE2 version nodes. It will make next upgrade fail.
	if v1beta1.NodesUpgraded.IsUnknown(oldUpgrade) {
		return werror.NewBadRequest("node upgrade is in progressing, please wait for it to be provisioned")
	}

	return nil
}

func (v *upgradeValidator) getKubeletConfigz(nodeName, kubeletURL string) (*kubeletconfigv1.KubeletConfiguration, error) {
	url := fmt.Sprintf("%s/configz", kubeletURL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't make http.NewRequest to get %s, err: %+v", nodeName, url, err))
	}

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't make http request to get %s, err: %+v", nodeName, url, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, http response from %s is %d", nodeName, url, resp.StatusCode))
	}

	kubeletConfiguration := &kubeletconfigv1.KubeletConfiguration{}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't read response from %s, err: %+v", nodeName, url, err))
	}
	if err = json.Unmarshal(body, kubeletConfiguration); err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't parse json response %s, err: %+v", nodeName, string(body), err))
	}
	return kubeletConfiguration, nil
}

func (v *upgradeValidator) getKubeletStatsSummary(nodeName, kubeletURL string) (*kubeletstatsv1.Summary, error) {
	url := fmt.Sprintf("%s/stats/summary", kubeletURL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't make http.NewRequest to get %s, err: %+v", nodeName, url, err))
	}

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't make http request to get %s, err: %+v", nodeName, url, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, http response from %s is %d", nodeName, url, resp.StatusCode))
	}

	summary := &kubeletstatsv1.Summary{}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't read response from %s, err: %+v", nodeName, url, err))
	}
	if err = json.Unmarshal(body, summary); err != nil {
		return nil, werror.NewInternalError(fmt.Sprintf("node %s, can't parse json response %s, err: %+v", nodeName, string(body), err))
	}
	return summary, nil
}

func (v *upgradeValidator) checkCerts(upgrade *v1beta1.Upgrade) error {
	kubernetesIPs, err := util.GetKubernetesIps(v.endpointSliceCache)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't get list of kubernetes ip, err: %+v", err))
	}
	if len(kubernetesIPs) == 0 {
		err = fmt.Errorf("cluster ip is empty")
		logrus.WithFields(logrus.Fields{
			"namespace": metav1.NamespaceDefault,
			"name":      "kubernetes",
		}).WithError(err).Error("cluster ip is empty in the endpoint slices")
		return werror.NewInternalError(fmt.Sprintf("can't get kubernetes ip, err: %+v", err))
	}

	earliestExpiringCert, err := util.GetAddrsEarliestExpiringCert(kubernetesIPs)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("can't get earliest expiring cert, err: %+v", err))
	}

	minCertsExpirationInDay := defaultMinCertsExpirationInDay
	if value, ok := upgrade.Annotations[util.AnnotationMinCertsExpirationInDay]; ok {
		minCertsExpirationInDay, err = strconv.Atoi(value)
		if err != nil {
			return werror.NewBadRequest(fmt.Sprintf("invalid value %s for annotation %s", value, util.AnnotationMinCertsExpirationInDay))
		} else if minCertsExpirationInDay <= 0 {
			return werror.NewBadRequest(fmt.Sprintf("invalid value %s for annotation %s, it should be greater than 0", value, util.AnnotationMinCertsExpirationInDay))
		}
	}

	expirationDate := time.Now().AddDate(0, 0, minCertsExpirationInDay)
	if earliestExpiringCert.NotAfter.Before(expirationDate) {
		return werror.NewBadRequest(fmt.Sprintf(
			"earliest expiring cert for default/kubernetes ClusterIP is %s, it will expire in %s days. Please rotate RKE2 certificates.", earliestExpiringCert.NotAfter, strconv.Itoa(minCertsExpirationInDay)))
	}
	return nil
}
