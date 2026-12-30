package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	hversion "github.com/harvester/go-common/version"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	provisioningv1 "github.com/rancher/rancher/pkg/apis/provisioning.cattle.io/v1"
	rkev1 "github.com/rancher/rancher/pkg/apis/rke.cattle.io/v1"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	provisioningctrl "github.com/rancher/rancher/pkg/generated/controllers/provisioning.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/condition"
	ctlappsv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/apps/v1"
	v1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/batch/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	kubevirtv1 "kubevirt.io/api/core/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	kubevirtctrl "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	ctllhv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	upgradectlv1 "github.com/harvester/harvester/pkg/generated/controllers/upgrade.cattle.io/v1"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/upgradehelper/versionguard"
	"github.com/harvester/harvester/pkg/util"
)

var (
	upgradeControllerLock sync.Mutex
	rke2DrainNodes        = true
	manifestsToSkip       = []string{"rke2-multus.yaml"}
	repoInterface         RepoInterface
)

const (
	// system upgrade controller is deployed in cattle-system namespace
	upgradeNamespace               = util.HarvesterSystemNamespaceName // refer public defined harvester-system
	sucNamespace                   = util.CattleSystemNamespaceName    // refer public defined cattle-system
	upgradeServiceAccount          = "system-upgrade-controller"
	harvesterSystemNamespace       = util.HarvesterSystemNamespaceName
	harvesterUpgradeLabel          = util.LabelHarvesterUpgrade
	harvesterManagedLabel          = util.HarvesterManagedNodeLabelKey
	harvesterLatestUpgradeLabel    = util.LabelHarvesterLatestUpgrade
	harvesterUpgradeComponentLabel = util.LabelHarvesterUpgradeComponent
	harvesterNodeLabel             = "harvesterhci.io/node"

	harvesterNodePendingOSImage = "harvesterhci.io/pendingOSImage"

	preDrainAnnotation  = "harvesterhci.io/pre-hook"
	postDrainAnnotation = "harvesterhci.io/post-hook"

	rke2PreDrainAnnotation  = "rke.cattle.io/pre-drain"
	rke2PostDrainAnnotation = "rke.cattle.io/post-drain"

	upgradeComponentRepo = util.HarvesterUpgradeComponentRepo

	replicaReplenishmentWaitIntervalSetting  = "replica-replenishment-wait-interval"
	replicaReplenishmentAnnotation           = "harvesterhci.io/" + replicaReplenishmentWaitIntervalSetting
	extendedReplicaReplenishmentWaitInterval = 1800

	autoCleanupSystemGeneratedSnapshotSetting    = "auto-cleanup-system-generated-snapshot"
	autoCleanupSystemGeneratedSnapshotAnnotation = "harvesterhci.io/" + autoCleanupSystemGeneratedSnapshotSetting

	longhornSettingsRestoredAnnotation         = "harvesterhci.io/longhorn-settings-restored"
	skipManifestsApplyPlanCompletedAnnotation  = "harvesterhci.io/apply-skip-rke2-manifests-plan-completed"
	skipManifestsRemovePlanCompletedAnnotation = "harvesterhci.io/remove-skip-rke2-manifests-plan-completed"
	imageCleanupPlanCompletedAnnotation        = "harvesterhci.io/image-cleanup-plan-completed"
	skipVersionCheckAnnotation                 = "harvesterhci.io/skip-version-check"
	reenableDeschedulerAddonAnnotation         = "harvesterhci.io/reenable-descheduler-addon"
	kubevirtWorkloadUpdateMethodsAnnotation    = "harvesterhci.io/kubevirt-workload-update-methods"
	shutdownVMOnMigrationFailureAnnotation     = "harvesterhci.io/shutdown-vm-on-migration-failure"
	UpgradeInstructionsAnnotation              = "harvesterhci.io/upgrade-instructions"

	// allowSameVersionFlavorSwitchAnnotation on a Version lets a community
	// cluster switch to Prime at its current version. Internal use only.
	allowSameVersionFlavorSwitchAnnotation = "harvesterhci.io/allow-same-version-flavor-switch"

	defaultImagePreloadConcurrency = 1

	vmReady           condition.Cond = "Ready"
	skipImagesMessage                = "skipping images due to instructions"
)

// upgradeHandler Creates Plan CRDs to trigger upgrades
type upgradeHandler struct {
	ctx               context.Context
	namespace         string
	nodeCache         ctlcorev1.NodeCache
	jobClient         v1.JobClient
	jobCache          v1.JobCache
	upgradeClient     ctlharvesterv1.UpgradeClient
	upgradeCache      ctlharvesterv1.UpgradeCache
	upgradeController ctlharvesterv1.UpgradeController
	upgradeLogClient  ctlharvesterv1.UpgradeLogClient
	upgradeLogCache   ctlharvesterv1.UpgradeLogCache
	versionClient     ctlharvesterv1.VersionClient
	versionCache      ctlharvesterv1.VersionCache
	planClient        upgradectlv1.PlanClient
	planCache         upgradectlv1.PlanCache
	addonClient       ctlharvesterv1.AddonClient
	addonCache        ctlharvesterv1.AddonCache

	managedChartCache  mgmtv3.ManagedChartCache
	managedChartClient mgmtv3.ManagedChartClient

	vmImageClient    ctlharvesterv1.VirtualMachineImageClient
	vmImageCache     ctlharvesterv1.VirtualMachineImageCache
	vmClient         kubevirtctrl.VirtualMachineClient
	vmCache          kubevirtctrl.VirtualMachineCache
	kubevirtClient   kubevirtctrl.KubeVirtClient
	kubevirtCache    kubevirtctrl.KubeVirtCache
	serviceClient    ctlcorev1.ServiceClient
	pvcClient        ctlcorev1.PersistentVolumeClaimClient
	deploymentClient ctlappsv1.DeploymentClient
	deploymentCache  ctlappsv1.DeploymentCache

	clusterClient provisioningctrl.ClusterClient
	clusterCache  provisioningctrl.ClusterCache

	lhSettingClient ctllhv1.SettingClient
	lhSettingCache  ctllhv1.SettingCache

	vmRestClient rest.Interface
	scClient     ctlstoragev1.StorageClassClient
	scCache      ctlstoragev1.StorageClassCache
}

func (h *upgradeHandler) OnChanged(_ string, upgrade *harvesterv1.Upgrade) (*harvesterv1.Upgrade, error) {
	if upgrade == nil || upgrade.DeletionTimestamp != nil {
		return upgrade, nil
	}

	upgradeControllerLock.Lock()
	defer upgradeControllerLock.Unlock()

	// lookup custom upggradeInstructions from the annotations
	// these can be used to skip specific steps in the upgrade path if needed
	upgradeInstructions := &harvesterv1.Instructions{}
	if val, ok := upgrade.Annotations[UpgradeInstructionsAnnotation]; ok {
		err := json.Unmarshal([]byte(val), upgradeInstructions)
		if err != nil {
			return nil, fmt.Errorf("Failed to parse upgrade instructions: %v", err)
		}
	}
	logrus.Debugf("found upgrade instructions %v", upgradeInstructions)

	// no UpgradeCompleted condition, so initialize the upgrade
	if harvesterv1.UpgradeCompleted.GetStatus(upgrade) == "" {
		logrus.Infof("Initialize upgrade %s/%s", upgrade.Namespace, upgrade.Name)

		if err := h.resetLatestUpgradeLabel(upgrade.Name); err != nil {
			return nil, err
		}

		toUpdate := upgrade.DeepCopy()
		// set UpgradeCompleted to unknown
		initStatus(toUpdate)

		if !upgrade.Spec.LogEnabled {
			logrus.Info("Upgrade observability is administratively disabled")
			setLogReadyCondition(toUpdate, corev1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled")
			toUpdate.Labels[upgradeStateLabel] = StateLoggingInfraPrepared
			return h.upgradeClient.Update(toUpdate)
		}
		logrus.Info("Enabling upgrade observability")
		upgradeLog, err := h.upgradeLogClient.Create(prepareUpgradeLog(upgrade))
		if err != nil && !apierrors.IsAlreadyExists(err) {
			logrus.Warn("Failed to create the upgradeLog resource")
			setLogReadyCondition(toUpdate, corev1.ConditionFalse, err.Error(), "")
		} else {
			toUpdate.Status.UpgradeLog = upgradeLog.Name
		}
		harvesterv1.LogReady.CreateUnknownIfNotExists(toUpdate)
		harvesterv1.LogReady.LastUpdated(toUpdate, time.Now().UTC().Format(time.RFC3339))
		return h.upgradeClient.Update(toUpdate)
	}

	if upgrade.Spec.LogEnabled && harvesterv1.LogReady.IsUnknown(upgrade) {
		return h.checkLogReadyCondition(upgrade)
	}

	// Upgrade has been initialized as UpgradeCompleted is Unknown and ImageReady is not set
	if harvesterv1.UpgradeCompleted.IsUnknown(upgrade) && harvesterv1.ImageReady.GetStatus(upgrade) == "" {
		logrus.Info("Creating upgrade repo image")
		toUpdate := upgrade.DeepCopy()

		if upgrade.Spec.Image == "" {
			version, err := h.versionCache.Get(h.namespace, upgrade.Spec.Version)
			if err != nil {
				setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
				return h.upgradeClient.Update(toUpdate)
			}

			// changed to repoInterface based implementation to simplify unit tests
			image, err := repoInterface.CreateImageFromISO(version.Spec.ISOURL, version.Spec.ISOChecksum, upgrade)
			if err != nil && apierrors.IsAlreadyExists(err) {
				image, err = h.vmImageClient.Get(harvesterSystemNamespace, upgrade.Name, metav1.GetOptions{})
				if err != nil {
					setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
					return h.upgradeClient.Update(toUpdate)
				}
				logrus.Infof("Reuse the existing image: %s/%s", image.Namespace, image.Name)
			} else if err != nil && !apierrors.IsAlreadyExists(err) {
				setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
				return h.upgradeClient.Update(toUpdate)
			}
			toUpdate.Status.ImageID = fmt.Sprintf("%s/%s", image.Namespace, image.Name)
		} else {
			image, err := repoInterface.GetImage(upgrade.Spec.Image)
			if err != nil {
				setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
				return h.upgradeClient.Update(toUpdate)
			}
			toUpdate.Status.ImageID = fmt.Sprintf("%s/%s", image.Namespace, image.Name)

			// The image might not be imported yet. Set upgrade label and let
			// vmImageHandler deal with it.
			imageUpdate := image.DeepCopy()
			if imageUpdate.Labels == nil {
				imageUpdate.Labels = map[string]string{}
			}
			imageUpdate.Labels[harvesterUpgradeLabel] = upgrade.Name
			if _, err := h.vmImageClient.Update(imageUpdate); err != nil {
				return nil, err
			}
		}
		harvesterv1.ImageReady.CreateUnknownIfNotExists(toUpdate)
		return h.upgradeClient.Update(toUpdate)
	}

	logrus.Infof("handle upgrade %s/%s with labels %v", upgrade.Namespace, upgrade.Name, upgrade.Labels)

	// only run further operations for latest upgrade
	if upgrade.Labels == nil || upgrade.Labels[harvesterLatestUpgradeLabel] != "true" {
		return upgrade, nil
	}

	// clean upgrade repo VMs and images if a upgrade succeeds.
	if harvesterv1.UpgradeCompleted.IsTrue(upgrade) {
		logrus.Infof("starting post-upgrade cleanup")

		if _, exists := upgrade.Annotations[skipManifestsApplyPlanCompletedAnnotation]; exists {
			if waiting, err := h.ensureSkipManifestPlanCompleted(upgrade, false); err != nil || waiting {
				return upgrade, err
			}
		}

		// try to clean up images before purging the repo VM
		_, exists := upgrade.Annotations[imageCleanupPlanCompletedAnnotation]
		if exists {
			if upgrade.Labels[upgradeCleanupLabel] == StateSucceeded {
				logrus.Infof("post-upgrade cleanup already completed")
				return upgrade, nil
			}

			if err := h.deleteUsedVersion(upgrade); err != nil {
				return nil, err
			}
			latest, err := h.cleanup(upgrade, harvesterv1.UpgradeCompleted.IsTrue(upgrade))
			if err != nil {
				return nil, err
			}
			logrus.Infof("successfully completed post-upgrade cleanup")
			latest.Labels[upgradeCleanupLabel] = StateSucceeded
			return h.upgradeClient.Update(latest)
		}

		vm, errVM := h.vmCache.Get(repoInterface.GetVMNamespace(), repoInterface.GetVMName(upgrade))
		_, errDeployment := h.deploymentCache.Get(repoInterface.GetVMNamespace(), repoInterface.GetVMName(upgrade))
		if errVM != nil && !apierrors.IsNotFound(errVM) {
			return nil, fmt.Errorf("failed to get repo VM %s/%s from cache: %w", repoInterface.GetVMNamespace(), repoInterface.GetVMName(upgrade), errVM)
		}
		if errDeployment != nil && !apierrors.IsNotFound(errDeployment) {
			return nil, fmt.Errorf("failed to get repo deployment %s/%s from cache: %w", repoInterface.GetVMNamespace(), repoInterface.GetVMName(upgrade), errDeployment)
		}

		// Check if both VM and Deployment are missing for backward compatibility:
		// - versions before v1.7.0: Uses VM for preload stage
		// - v1.7.0+: Uses Deployment only
		// - v1.6.x to v1.7.x upgrade: Still requires VM during transition
		vmNotFound := errVM != nil && apierrors.IsNotFound(errVM)
		deploymentNotFound := errDeployment != nil && apierrors.IsNotFound(errDeployment)
		if vmNotFound && deploymentNotFound {
			return nil, fmt.Errorf("both repo VM and Deployment %s/%s not found", repoInterface.GetVMNamespace(), repoInterface.GetVMName(upgrade))
		}

		if !vmNotFound && !vmReady.IsTrue(vm) {
			// repo VM is required for the image cleaning procedure, bring it up if it's down
			logrus.Info("Try to start repo VM for image pruning")
			if err := h.startVM(context.Background(), vm); err != nil {
				return nil, fmt.Errorf("failed to start repo vm %s/%s for image pruning: %w", vm.Namespace, vm.Name, err)
			}
		}

		if err := h.cleanupImages(upgrade, repoInterface); err != nil {
			logrus.Warningf("Failed to cleanup images: %s", err.Error())
			toUpdate := upgrade.DeepCopy()
			if toUpdate.Annotations == nil {
				toUpdate.Annotations = make(map[string]string)
			}
			// in fail case, book it as false
			toUpdate.Annotations[imageCleanupPlanCompletedAnnotation] = strconv.FormatBool(false)
			// the update may fail due to update by others, and cleanupImages runs multi-times
			return h.upgradeClient.Update(toUpdate)
		}

		return upgrade, nil
	}

	// upgrade failed
	if harvesterv1.UpgradeCompleted.IsFalse(upgrade) {
		logrus.Infof("upgrade failed... starting post-upgrade cleanup")

		if _, exists := upgrade.Annotations[skipManifestsApplyPlanCompletedAnnotation]; exists {
			if waiting, err := h.ensureSkipManifestPlanCompleted(upgrade, false); err != nil || waiting {
				return upgrade, err
			}
		}

		if upgrade.Labels[upgradeCleanupLabel] == StateSucceeded {
			logrus.Infof("post-upgrade cleanup already completed")
			return upgrade, nil
		}
		// clean upgrade repo VMs.
		latest, err := h.cleanup(upgrade, harvesterv1.UpgradeCompleted.IsTrue(upgrade))
		if err != nil {
			return nil, err
		}
		logrus.Infof("successfully completed post-upgrade cleanup")
		latest.Labels[upgradeCleanupLabel] = StateSucceeded
		return h.upgradeClient.Update(latest)
	}

	// Upgrade is initalized, ImageReady condition is true and Repo has not been provisioned
	if harvesterv1.ImageReady.IsTrue(upgrade) && harvesterv1.RepoProvisioned.GetStatus(upgrade) == "" {
		logrus.Info("Starting upgrade repo")
		toUpdate := upgrade.DeepCopy()
		if err := repoInterface.Bootstrap(upgrade); err != nil && !apierrors.IsAlreadyExists(err) {
			setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
			return h.upgradeClient.Update(toUpdate)
		}
		toUpdate.Labels[upgradeStateLabel] = StatePreparingRepo
		harvesterv1.RepoProvisioned.CreateUnknownIfNotExists(toUpdate)
		return h.upgradeClient.Update(toUpdate)
	}

	// Upgrade is initialized and Repo is provisioned, prepare nodes
	if harvesterv1.RepoProvisioned.IsTrue(upgrade) && harvesterv1.NodesPrepared.GetStatus(upgrade) == "" {
		logrus.Debugf("evaluating nodes prepare logic")
		toUpdate := upgrade.DeepCopy()
		singleNode, err := h.isSingleNodeCluster()
		if err != nil {
			return nil, err
		}
		toUpdate.Status.SingleNode = singleNode

		// Upgrade Repo Info Retrieval
		backoff := wait.Backoff{
			Steps:    30,
			Duration: 10 * time.Second,
			Factor:   1.0,
			Jitter:   0.1,
		}
		var repoInfo *repoinfo.RepoInfo
		if err := retry.OnError(backoff, util.IsRetriableNetworkError, func() error {
			repoInfo, err = repoInterface.getInfo(upgrade)
			if err != nil {
				logrus.Warnf("Repo info retrieval failed with: %s", err)
				return err
			}
			return nil
		}); err != nil {
			setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
			return h.upgradeClient.Update(toUpdate)
		}

		repoInfoStr, err := repoInfo.Marshall()
		if err != nil {
			setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
			return h.upgradeClient.Update(toUpdate)
		}
		toUpdate.Status.RepoInfo = repoInfoStr

		// Upgrade Eligibility Check
		isEligible, reason := upgradeEligibilityCheck(toUpdate, h.allowsSameVersionFlavorSwitch(toUpdate))

		if !isEligible {
			setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, reason, "")
			return h.upgradeClient.Update(toUpdate)
		}

		// reviewUpgradeInstructions and skip image preloading if needed
		return h.prepareNodesForUpgrade(toUpdate, repoInfoStr, upgradeInstructions)
	}

	if harvesterv1.NodesPrepared.IsTrue(upgrade) && harvesterv1.SystemServicesUpgraded.GetStatus(upgrade) == "" {
		toUpdate := upgrade.DeepCopy()
		repoInfo, err := getCachedRepoInfo(upgrade)
		if err != nil {
			setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, err.Error(), "")
			return h.upgradeClient.Update(toUpdate)
		}

		// UpgradeInstructions requested to skip manifests
		if upgradeInstructions.SkipManifests {
			toUpdate.Labels[upgradeStateLabel] = StateUpgradingSystemServices
			setHelmChartUpgradeStatus(toUpdate, corev1.ConditionTrue, "", "manifests skipped due to instructions")
			return h.upgradeClient.Update(toUpdate)
		}

		if _, err := h.jobClient.Create(applyManifestsJob(upgrade, repoInfo)); err != nil && !apierrors.IsAlreadyExists(err) {
			return upgrade, fmt.Errorf("failed to create apply-manifests job: %w", err)
		}
		toUpdate.Labels[upgradeStateLabel] = StateUpgradingSystemServices
		setHelmChartUpgradeStatus(toUpdate, corev1.ConditionUnknown, "", "")
		return h.upgradeClient.Update(toUpdate)
	}

	// SystemServices are upgrade, proceed with RKE2 upgrade
	if harvesterv1.SystemServicesUpgraded.IsTrue(upgrade) && harvesterv1.NodesUpgraded.GetStatus(upgrade) == "" {
		toUpdate := upgrade.DeepCopy()
		// if RKE2 and OS upgrades are skipped then we just mark the upgrade as completed
		if upgradeInstructions.SkipHarvesterOS && upgradeInstructions.SkipRKE2 {
			// ensure NodesUpgraded is marked as complete with correct reason
			// upgrade is marked as completed
			logrus.Debugf("Skipping RKE2 and OS upgrade")
			harvesterv1.NodesUpgraded.SetStatus(toUpdate, "True")
			markComplete(toUpdate)
			return h.upgradeClient.Update(toUpdate)
		}

		info, err := getCachedRepoInfo(upgrade)
		if err != nil {
			return nil, err
		}

		singleNodeName := upgrade.Status.SingleNode
		if singleNodeName != "" {
			if upgrade.Status.NodeStatuses[singleNodeName].State == nodeStateUpgradePaused {
				if shouldPauseNodeUpgrade(upgrade, singleNodeName) {
					logrus.Debugf("Continue pausing node-upgrade job creation for node %s", singleNodeName)
					return upgrade, nil
				}
				logrus.Infof("Unpause node-upgrade job creation for node %s", singleNodeName)
				setNodeUpgradeStatus(toUpdate, singleNodeName, nodeStateImagesPreloaded, "", "")
				return h.upgradeClient.Update(toUpdate)
			}

			if shouldPauseNodeUpgrade(upgrade, singleNodeName) {
				logrus.Infof("Pause node-upgrade job creation for node %s", singleNodeName)
				setNodeUpgradeStatus(toUpdate, singleNodeName, nodeStateUpgradePaused, "AdministrativelyPaused", "Node upgrade paused as requested by the user")
				return h.upgradeClient.Update(toUpdate)
			}

			logrus.Info("Start single node upgrade job")
			if _, err = h.jobClient.Create(applyNodeJob(upgrade, info, singleNodeName, upgradeJobTypeSingleNodeUpgrade)); err != nil && !apierrors.IsAlreadyExists(err) {
				return upgrade, fmt.Errorf("failed to create single-node upgrade job for node %s: %w", singleNodeName, err)
			}
		} else {
			if waiting, err := h.ensureSkipManifestPlanCompleted(upgrade, true); err != nil || waiting {
				return upgrade, err
			}

			// save the original value of replica-replenishment-wait-interval setting and extend it with a longer value
			// skip if the value is already larger than extendedReplicaReplenishmentWaitInterval
			replicaReplenishmentWaitIntervalValue, err := h.getReplicaReplenishmentValue()
			if err != nil {
				return nil, err
			}
			if replicaReplenishmentWaitIntervalValue < extendedReplicaReplenishmentWaitInterval {
				if err := h.saveReplicaReplenishmentToUpgradeAnnotation(toUpdate); err != nil {
					return nil, err
				}
				if err := h.setReplicaReplenishmentValue(extendedReplicaReplenishmentWaitInterval); err != nil {
					return nil, err
				}
			}

			if err := h.addUpgradeLabelToDeschedulerAddons(toUpdate); err != nil {
				return nil, err
			}

			saveShutdownVMOnMigrationFailureToUpgradeAnnotation(toUpdate)

			// Persist the in-memory annotations set above (replica-replenishment-wait-interval
			// and reenable-descheduler-addon) before attempting upgradeKubernetes. Both are
			// read later during cleanup; if upgradeKubernetes fails and we returned without
			// persisting, the next reconcile would skip the save block (the live values are
			// already mutated) and lose the original state we need to restore.
			// shutdown-vm-on-migration-failure is persisted here too, as the pre-drain jobs
			// created after upgradeKubernetes read it.
			persisted, err := h.upgradeClient.Update(toUpdate)
			if err != nil {
				return nil, err
			}
			toUpdate = persisted.DeepCopy()

			// go with RKE2 pre-drain/post-drain hooks
			logrus.Infof("Start upgrading Kubernetes runtime to %s", info.Release.Kubernetes)
			if err := h.upgradeKubernetes(info.Release.Kubernetes); err != nil {
				return upgrade, err
			}
		}

		toUpdate.Labels[upgradeStateLabel] = StateUpgradingNodes
		harvesterv1.NodesUpgraded.CreateUnknownIfNotExists(toUpdate)
		return h.upgradeClient.Update(toUpdate)
	}

	if harvesterv1.UpgradeCompleted.IsUnknown(upgrade) {
		logrus.Debugf("Upgrade %s/%s is in-progress, scheduling heartbeat re-check in %s",
			upgrade.Namespace, upgrade.Name, upgradeHeartbeatInterval)
		h.upgradeController.EnqueueAfter(upgrade.Namespace, upgrade.Name, upgradeHeartbeatInterval)
	}

	return upgrade, nil
}

func (h *upgradeHandler) OnRemove(_ string, upgrade *harvesterv1.Upgrade) (*harvesterv1.Upgrade, error) {
	if upgrade == nil {
		return nil, nil
	}

	if _, exists := upgrade.Annotations[skipManifestsApplyPlanCompletedAnnotation]; exists {
		if waiting, err := h.ensureSkipManifestPlanCompleted(upgrade, false); err != nil || waiting {
			return upgrade, err
		}
	}

	logrus.Debugf("Deleting upgrade %s", upgrade.Name)
	return h.cleanup(upgrade, true)
}

// ensureSkipManifestPlanCompleted creates a Plan to apply/remove .skip files
// and returns (true, nil) if still waiting, or (false, nil) if done.
func (h *upgradeHandler) ensureSkipManifestPlanCompleted(upgrade *harvesterv1.Upgrade, skip bool) (bool, error) {
	annotation := skipManifestsRemovePlanCompletedAnnotation
	component := skipManifestsRemoveComponent
	if skip {
		annotation = skipManifestsApplyPlanCompletedAnnotation
		component = skipManifestsApplyComponent
	}

	if _, exists := upgrade.Annotations[annotation]; exists {
		return false, nil
	}

	if _, err := h.planClient.Create(prepareSkipManifestPlan(upgrade, manifestsToSkip, skip)); err != nil && !apierrors.IsAlreadyExists(err) {
		return false, err
	}

	logrus.Debugf("Waiting for %s plan to finish for upgrade %s", component, upgrade.Name)
	return true, nil
}

func (h *upgradeHandler) cleanupImages(upgrade *harvesterv1.Upgrade, repo RepoInterface) error {
	toBePurgedImageList, err := repo.getImagesDiffList(upgrade)
	if err != nil {
		return err
	}

	// if controller run cleanupImages multi-times, the list can be empty
	if len(toBePurgedImageList) == 0 {
		logrus.Infof("No images to be purged, skip")
		return nil
	}

	logrus.Info("Start purging unneeded container images on the nodes")
	if _, err := h.planClient.Create(prepareCleanupPlan(upgrade, toBePurgedImageList)); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

func (h *upgradeHandler) cleanup(upgrade *harvesterv1.Upgrade, cleanJobs bool) (*harvesterv1.Upgrade, error) {
	// delete repo related resources like vm, image and service

	if err := repoInterface.Cleanup(upgrade); err != nil {
		return nil, err
	}

	// remove rkeConfig in fleet-local/local cluster
	cluster, err := h.clusterCache.Get(util.FleetLocalNamespaceName, util.LocalClusterName)
	if err != nil {
		return nil, err
	}
	clusterToUpdate := cluster.DeepCopy()
	provisionGeneration := clusterToUpdate.Spec.RKEConfig.ProvisionGeneration
	clusterToUpdate.Spec.RKEConfig = &provisioningv1.RKEConfig{
		RKEClusterSpecCommon: rkev1.RKEClusterSpecCommon{
			ProvisionGeneration: provisionGeneration,
			Registries:          clusterToUpdate.Spec.RKEConfig.Registries,
		},
	}
	logrus.Infof("Reset RKEConfig and set provisionGeneration to %d", provisionGeneration)
	if !reflect.DeepEqual(clusterToUpdate, cluster) {
		logrus.Info("Update cluster fleet-local/local")
		if _, err := h.clusterClient.Update(clusterToUpdate); err != nil {
			return nil, err
		}
	}

	// SUC plans are in other namespaces, we need to delete them manually.
	sets := labels.Set{
		harvesterUpgradeLabel: upgrade.Name,
	}
	plans, err := h.planCache.List(sucNamespace, sets.AsSelector())
	if err != nil {
		return nil, err
	}

	// clean jobs and plans
	for _, plan := range plans {
		if cleanJobs {
			set := labels.Set{
				upgradePlanLabel: plan.Name,
			}
			jobs, err := h.jobCache.List(plan.Namespace, set.AsSelector())
			if err != nil {
				return nil, err
			}
			for _, job := range jobs {
				if job.DeletionTimestamp == nil {
					logrus.Debugf("Deleting job %s/%s", job.Namespace, job.Name)
					if err := h.jobClient.Delete(job.Namespace, job.Name, &metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
						return nil, err
					}
				}
			}
		}

		if plan.DeletionTimestamp == nil {
			logrus.Debugf("Deleting plan %s/%s", plan.Namespace, plan.Name)
			if err := h.planClient.Delete(plan.Namespace, plan.Name, &metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return nil, err
			}
		}
	}

	// restore Longhorn replica-replenishment-wait-interval and
	// auto-cleanup-system-generated-snapshot settings (multi-node cluster only)
	if upgrade.Status.SingleNode == "" {
		_, exists := upgrade.Annotations[longhornSettingsRestoredAnnotation]
		if !exists {
			toUpdate := upgrade.DeepCopy()
			if err := h.loadReplicaReplenishmentFromUpgradeAnnotation(upgrade); err != nil {
				return nil, err
			}
			if toUpdate.Annotations == nil {
				toUpdate.Annotations = make(map[string]string)
			}
			toUpdate.Annotations[longhornSettingsRestoredAnnotation] = strconv.FormatBool(true)
			if upgrade, err = h.upgradeClient.Update(toUpdate); err != nil {
				return upgrade, err
			}
		}
	}

	// tear down logging infra if any
	if harvesterv1.LogReady.IsTrue(upgrade) && upgrade.Status.UpgradeLog != "" {
		upgradeLog, err := h.upgradeLogCache.Get(upgradeNamespace, upgrade.Status.UpgradeLog)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
		} else {
			upgradeLogToUpdate := upgradeLog.DeepCopy()
			harvesterv1.UpgradeEnded.SetStatus(upgradeLogToUpdate, string(corev1.ConditionTrue))
			harvesterv1.UpgradeEnded.Reason(upgradeLogToUpdate, "")
			harvesterv1.UpgradeEnded.Message(upgradeLogToUpdate, "")
			if !reflect.DeepEqual(upgradeLogToUpdate, upgradeLog) {
				logrus.Infof("Update upgradeLog %s/%s", upgradeLog.Namespace, upgradeLog.Name)
				if _, err := h.upgradeLogClient.Update(upgradeLogToUpdate); err != nil {
					return nil, err
				}
			}
		}
	}

	if upgrade, err = h.reenableAddons(upgrade); err != nil {
		return upgrade, err
	}

	if upgrade, err = h.enableKubevirtWorkloadLiveMigrate(upgrade); err != nil {
		return upgrade, err
	}

	return upgrade, h.resumeManagedCharts()
}

func (h *upgradeHandler) resumeManagedCharts() error {
	managedCharts, err := h.managedChartCache.List(util.FleetLocalNamespaceName, labels.Everything())
	if err != nil {
		return nil
	}

	// those managedcharts might be paused by the upgrade script, resume them if they are not un-paused
	targetManagedcharts := map[string]struct{}{util.HarvesterCRDManagedChart: {}, util.HarvesterManagedChart: {}, util.RancherLoggingCRDManagedChart: {}, util.RancherMonitoringCRDManagedChart: {}}

	for _, managedChart := range managedCharts {
		if !managedChart.Spec.Paused {
			continue
		}
		if _, ok := targetManagedcharts[managedChart.Name]; !ok {
			continue
		}
		mc := managedChart.DeepCopy()
		mc.Spec.Paused = false
		if _, err := h.managedChartClient.Update(mc); err != nil {
			return fmt.Errorf("failed to resume managedchart %v %w", mc.Name, err)
		}
		logrus.Infof("managedchart %v is resumed", mc.Name)
	}

	return nil
}

func (h *upgradeHandler) isSingleNodeCluster() (string, error) {
	nodes, err := h.nodeCache.List(labels.Everything())
	if err != nil {
		return "", err
	}
	if len(nodes) == 1 {
		return nodes[0].Name, nil

	}
	return "", nil
}

func initStatus(upgrade *harvesterv1.Upgrade) {
	harvesterv1.UpgradeCompleted.CreateUnknownIfNotExists(upgrade)
	if upgrade.Labels == nil {
		upgrade.Labels = make(map[string]string)
	}
	upgrade.Labels[upgradeStateLabel] = StatePreparingLoggingInfra
	upgrade.Labels[harvesterLatestUpgradeLabel] = "true"
	upgrade.Status.PreviousVersion = settings.ServerVersion.Get()
	// The setting follows the running Harvester image, which changes to the target's during the upgrade,
	// so record the running version's upgrade image now. For example, when a v1.9.1 build for registry-a.example.com
	// upgrades to a v1.10.1 build for registry-b.example.com, the setting turns to registry-b.example.com once the
	// Harvester chart is upgraded, and resolving the previous image then would give
	// registry-b.example.com/harvester/harvester-upgrade:v1.9.1, which the nodes never preloaded.
	if upgrade.Annotations == nil {
		upgrade.Annotations = make(map[string]string)
	}
	upgrade.Annotations[util.AnnotationPreviousUpgradeImage] = util.GetHarvesterUpgradeImage(
		settings.HarvesterSystemDefaultRegistry.Get(), upgrade.Status.PreviousVersion)
}

func (h *upgradeHandler) resetLatestUpgradeLabel(latestUpgradeName string) error {
	sets := labels.Set{
		harvesterLatestUpgradeLabel: "true",
	}
	upgrades, err := h.upgradeCache.List(h.namespace, sets.AsSelector())
	if err != nil {
		return err
	}
	for _, upgrade := range upgrades {
		if upgrade.Name == latestUpgradeName {
			continue
		}
		toUpdate := upgrade.DeepCopy()
		delete(toUpdate.Labels, harvesterLatestUpgradeLabel)
		if _, err := h.upgradeClient.Update(toUpdate); err != nil {
			return err
		}
	}
	return nil
}

func (h *upgradeHandler) upgradeKubernetes(kubernetesVersion string) error {
	cluster, err := h.clusterCache.Get("fleet-local", "local")
	if err != nil {
		return fmt.Errorf("failed to get fleet-local/local cluster from cache: %w", err)
	}

	toUpdate := cluster.DeepCopy()
	toUpdate.Spec.KubernetesVersion = kubernetesVersion

	if toUpdate.Spec.RKEConfig == nil {
		toUpdate.Spec.RKEConfig = &provisioningv1.RKEConfig{}
	}

	toUpdate.Spec.RKEConfig.ProvisionGeneration++
	toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneConcurrency = "1"
	toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerConcurrency = "1"
	toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneDrainOptions.DeleteEmptyDirData = rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneDrainOptions.Enabled = rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneDrainOptions.Force = rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneDrainOptions.IgnoreDaemonSets = &rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerDrainOptions.DeleteEmptyDirData = rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerDrainOptions.Enabled = rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerDrainOptions.Force = rke2DrainNodes
	toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerDrainOptions.IgnoreDaemonSets = &rke2DrainNodes

	updateDrainHooks(&toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneDrainOptions.PreDrainHooks, preDrainAnnotation)
	updateDrainHooks(&toUpdate.Spec.RKEConfig.UpgradeStrategy.ControlPlaneDrainOptions.PostDrainHooks, postDrainAnnotation)
	updateDrainHooks(&toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerDrainOptions.PreDrainHooks, preDrainAnnotation)
	updateDrainHooks(&toUpdate.Spec.RKEConfig.UpgradeStrategy.WorkerDrainOptions.PostDrainHooks, postDrainAnnotation)

	if _, err := h.clusterClient.Update(toUpdate); err != nil {
		return fmt.Errorf("failed to update fleet-local/local cluster to kubernetes version %s: %w", kubernetesVersion, err)
	}
	return nil
}

func updateDrainHooks(hooks *[]rkev1.DrainHook, annotation string) {
	for _, hook := range *hooks {
		if hook.Annotation == annotation {
			return
		}
	}

	*hooks = append(*hooks, rkev1.DrainHook{
		Annotation: annotation,
	})
}

func ensureSingleUpgrade(namespace string, upgradeCache ctlharvesterv1.UpgradeCache) (*harvesterv1.Upgrade, error) {
	sets := labels.Set{
		harvesterLatestUpgradeLabel: "true",
	}

	onGoingUpgrades, err := upgradeCache.List(namespace, sets.AsSelector())
	if err != nil {
		return nil, err
	}

	if len(onGoingUpgrades) != 1 {
		return nil, fmt.Errorf("there are %d on-going upgrades", len(onGoingUpgrades))
	}

	return onGoingUpgrades[0], nil
}

func getCachedRepoInfo(upgrade *harvesterv1.Upgrade) (*repoinfo.RepoInfo, error) {
	repoInfo := &repoinfo.RepoInfo{}
	if err := repoInfo.Load(upgrade.Status.RepoInfo); err != nil {
		return nil, err
	}
	return repoInfo, nil
}

func validateUpgradeRepo(currentFlavor, currentVersion string, allowSameVersion bool, repoInfo *repoinfo.RepoInfo) error {
	if err := validateRegistry("rancherSystemDefaultRegistry", repoInfo.Release.RancherSystemDefaultRegistry); err != nil {
		return err
	}
	if err := validateRegistry("harvesterSystemDefaultRegistry", repoInfo.Release.HarvesterSystemDefaultRegistry); err != nil {
		return err
	}

	return validateUpgradeFlavor(currentFlavor, currentVersion, repoInfo.Release.ServerFlavor, repoInfo.Release.Harvester, allowSameVersion)
}

// validateRegistry checks an optional registry host/path prefix.
func validateRegistry(name, registry string) error {
	if registry == "" {
		return nil
	}
	if strings.Contains(registry, "://") {
		return fmt.Errorf("%s must not include a URL scheme", name)
	}
	if strings.HasSuffix(registry, "/") {
		return fmt.Errorf("%s must not end with '/'", name)
	}
	return nil
}

// validateUpgradeFlavor rejects Prime to community upgrades, and community to
// Prime upgrades that don't move to a newer version. allowSameVersion also lets a
// community to Prime upgrade keep the version.
func validateUpgradeFlavor(currentFlavor, currentVersion, targetFlavor, targetVersion string, allowSameVersion bool) error {
	if currentFlavor == "" {
		currentFlavor = settings.ServerFlavorCommunity
	}
	if targetFlavor == "" {
		targetFlavor = settings.ServerFlavorCommunity
	}

	if currentFlavor != settings.ServerFlavorCommunity && currentFlavor != settings.ServerFlavorPrime {
		return fmt.Errorf("unsupported current server flavor %q", currentFlavor)
	}
	if targetFlavor != settings.ServerFlavorCommunity && targetFlavor != settings.ServerFlavorPrime {
		return fmt.Errorf("unsupported target server flavor %q", targetFlavor)
	}
	if currentFlavor == settings.ServerFlavorPrime && targetFlavor == settings.ServerFlavorCommunity {
		return errors.New("upgrading from a Prime release to a community release is not supported")
	}
	if currentFlavor == settings.ServerFlavorCommunity && targetFlavor == settings.ServerFlavorPrime {
		return validateFlavorSwitchVersion(currentVersion, targetVersion, allowSameVersion)
	}

	return nil
}

// validateFlavorSwitchVersion requires a community to Prime switch to move to a
// newer version, or to keep the version if allowSameVersion is set. It runs before
// skip-version-check is honored, so the switch can't be a downgrade. Dev versions
// on either side are exempt and left to versionguard, which can't compare them either.
func validateFlavorSwitchVersion(currentVersion, targetVersion string, allowSameVersion bool) error {
	target, err := hversion.NewHarvesterVersion(targetVersion)
	if err != nil {
		return fmt.Errorf("invalid target version %q: %w", targetVersion, err)
	}
	current, err := hversion.NewHarvesterVersion(currentVersion)
	if err != nil {
		return fmt.Errorf("invalid current version %q: %w", currentVersion, err)
	}
	if isDevVersion(target) || isDevVersion(current) {
		return nil
	}

	same, err := target.IsEqual(current)
	if err != nil {
		return err
	}
	if same {
		if allowSameVersion {
			return nil
		}
		return fmt.Errorf("switching from community to Prime at the same version is not supported (version %s)", currentVersion)
	}

	newer, err := target.IsNewer(current)
	if err != nil {
		return err
	}
	if !newer {
		return fmt.Errorf("switching from community to Prime requires a newer version (current %s, target %s)",
			currentVersion, targetVersion)
	}
	return nil
}

// isDevVersion reports whether go-common treats v as a dev version, that is, not a
// strict semantic version. go-common doesn't export this, but any comparison
// involving a dev version fails with ErrIncomparableVersion.
func isDevVersion(v *hversion.HarvesterVersion) bool {
	_, err := v.IsNewer(v)
	return errors.Is(err, hversion.ErrIncomparableVersion)
}

// deleteUsedVersion deletes the user-created Version the upgrade used. It doesn't
// check the upgrade's outcome: call it only after the upgrade completes, so a
// failed upgrade keeps its Version for a retry. The version syncer never deletes
// user-created Versions, so it would otherwise stay listed, pointing at the
// version the cluster now runs. Synced Versions are left to the syncer, and an
// upgrade by image didn't use its Version.
func (h *upgradeHandler) deleteUsedVersion(upgrade *harvesterv1.Upgrade) error {
	if upgrade.Spec.Image != "" || upgrade.Spec.Version == "" {
		return nil
	}
	version, err := h.versionCache.Get(h.namespace, upgrade.Spec.Version)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if version.Labels[versionSourceLabel] == versionSourceUpgradeChecker {
		return nil
	}

	logrus.Infof("Deleting version %s/%s used by upgrade %s", version.Namespace, version.Name, upgrade.Name)
	if err := h.versionClient.Delete(version.Namespace, version.Name, &metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// allowsSameVersionFlavorSwitch reports whether the Version the upgrade uses
// allows a community to Prime switch at the current version. An upgrade by image
// can't allow it: its ISO comes from the image, not from a Version.
func (h *upgradeHandler) allowsSameVersionFlavorSwitch(upgrade *harvesterv1.Upgrade) bool {
	if upgrade.Spec.Image != "" || upgrade.Spec.Version == "" {
		return false
	}
	version, err := h.versionCache.Get(h.namespace, upgrade.Spec.Version)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logrus.WithError(err).Warnf("failed to get version %s/%s", h.namespace, upgrade.Spec.Version)
		}
		return false
	}
	allow, err := strconv.ParseBool(version.Annotations[allowSameVersionFlavorSwitchAnnotation])
	return err == nil && allow
}

func upgradeEligibilityCheck(upgrade *harvesterv1.Upgrade, allowSameVersionFlavorSwitch bool) (bool, string) {
	repoInfo, err := getCachedRepoInfo(upgrade)
	if err != nil {
		return false, err.Error()
	}

	if err := validateUpgradeRepo(settings.ServerFlavor.Get(), upgrade.Status.PreviousVersion, allowSameVersionFlavorSwitch, repoInfo); err != nil {
		return false, err.Error()
	}

	skipVersionCheckStr, ok := upgrade.Annotations[skipVersionCheckAnnotation]
	if ok {
		skipVersionCheck, err := strconv.ParseBool(skipVersionCheckStr)
		if err == nil && skipVersionCheck {
			logrus.Info("Skip minimum upgradable version check")
			return true, ""
		}
	}

	if err := versionguard.Check(upgrade, true, ""); err != nil {
		return false, err.Error()
	}

	return true, ""
}

func (h *upgradeHandler) prepareNodesForUpgrade(upgrade *harvesterv1.Upgrade, repoInfoStr string, upgradeInstructions *harvesterv1.Instructions) (*harvesterv1.Upgrade, error) {
	logrus.Debugf("preparing nodes for upgrade with instructions %v", upgradeInstructions)
	upgradeConfig, err := settings.DecodeConfig[settings.UpgradeConfig](settings.UpgradeConfigSet.Get())
	if err != nil {
		return upgrade, err
	}
	logrus.WithFields(logrus.Fields{
		"namespace":      upgrade.Namespace,
		"name":           upgrade.Name,
		"upgrade_config": fmt.Sprintf("%+v", upgradeConfig),
	}).Info("start preparing nodes for upgrade")

	nodes, err := h.nodeCache.List(labels.Everything())
	if err != nil {
		return upgrade, err
	}

	skipNodes := func(upgrade *harvesterv1.Upgrade, repoInfoStr string, message string) (*harvesterv1.Upgrade, error) {
		for _, node := range nodes {
			setNodeUpgradeStatus(upgrade, node.Name, nodeStateImagesPreloaded, "", message)
		}

		upgrade.Labels[upgradeStateLabel] = StatePreparingNodes
		upgrade.Status.RepoInfo = repoInfoStr
		setNodesPreparedCondition(upgrade, corev1.ConditionTrue, "", message)
		return h.upgradeClient.Update(upgrade)
	}

	// UpgradeInstructions requested skipping Image preloading as it is likely there
	// are not actual image updates needed as part of the upgrade
	if upgradeInstructions.SkipImages {
		logrus.Info("Skipping image preloading")
		return skipNodes(upgrade, repoInfoStr, skipImagesMessage)
	}

	var imagePreloadConcurrency int
	switch upgradeConfig.PreloadOption.Strategy.Type {
	case settings.SkipType:
		return skipNodes(upgrade, repoInfoStr, "")
	case settings.SequentialType:
		imagePreloadConcurrency = defaultImagePreloadConcurrency
	case settings.ParallelType:
		// Concurrency setting matters only when the strategy type is "parallel"
		imagePreloadConcurrency = upgradeConfig.PreloadOption.Strategy.Concurrency
		if imagePreloadConcurrency < 0 {
			return upgrade, fmt.Errorf("invalid image preload strategy concurrency: %d", imagePreloadConcurrency)
		} else if imagePreloadConcurrency == 0 || imagePreloadConcurrency > len(nodes) {
			// imagePreloadConcurrency is capped to the cluster's node count
			// setting the concurrency to 0 is a convenient way to always track the cluster's size
			imagePreloadConcurrency = len(nodes)
		}
	default:
		return upgrade, fmt.Errorf("invalid image preload strategy type: %s", upgradeConfig.PreloadOption.Strategy.Type)
	}

	if _, err := h.planClient.Create(preparePlan(upgrade, imagePreloadConcurrency)); err != nil && !apierrors.IsAlreadyExists(err) {
		setUpgradeCompletedCondition(upgrade, StateFailed, corev1.ConditionFalse, err.Error(), "")
		return h.upgradeClient.Update(upgrade)
	}

	upgrade.Labels[upgradeStateLabel] = StatePreparingNodes
	upgrade.Status.RepoInfo = repoInfoStr
	harvesterv1.NodesPrepared.CreateUnknownIfNotExists(upgrade)
	return h.upgradeClient.Update(upgrade)
}

// saveShutdownVMOnMigrationFailureToUpgradeAnnotation fixes the value for all nodes of
// this upgrade. It's saved here rather than when the upgrade starts because an upgrade
// is started by the controller of the previous version, which doesn't know the setting.
// It saves false if the upgrade-config setting can't be decoded, so that no VM is shut
// down without the user asking for it.
func saveShutdownVMOnMigrationFailureToUpgradeAnnotation(upgrade *harvesterv1.Upgrade) {
	if _, exists := upgrade.Annotations[shutdownVMOnMigrationFailureAnnotation]; exists {
		return
	}

	shutdown := false
	upgradeConfig, err := settings.DecodeConfig[settings.UpgradeConfig](settings.UpgradeConfigSet.Get())
	if err != nil {
		logrus.WithError(err).Warn("Failed to decode setting upgrade-config, VMs won't be shut down on migration failure")
	} else {
		shutdown = upgradeConfig.ShutdownVMOnMigrationFailure
	}

	if upgrade.Annotations == nil {
		upgrade.Annotations = make(map[string]string)
	}
	upgrade.Annotations[shutdownVMOnMigrationFailureAnnotation] = strconv.FormatBool(shutdown)
}

func (h *upgradeHandler) getReplicaReplenishmentValue() (int, error) {
	replicaReplenishmentWaitInterval, err := h.lhSettingCache.Get(util.LonghornSystemNamespaceName, replicaReplenishmentWaitIntervalSetting)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(replicaReplenishmentWaitInterval.Value)
}

func (h *upgradeHandler) saveReplicaReplenishmentToUpgradeAnnotation(upgrade *harvesterv1.Upgrade) error {
	replicaReplenishmentWaitIntervalValue, err := h.getReplicaReplenishmentValue()
	if err != nil {
		return err
	}
	if upgrade.Annotations == nil {
		upgrade.Annotations = make(map[string]string)
	}
	upgrade.Annotations[replicaReplenishmentAnnotation] = strconv.Itoa(replicaReplenishmentWaitIntervalValue)
	return nil
}

func (h *upgradeHandler) loadReplicaReplenishmentFromUpgradeAnnotation(upgrade *harvesterv1.Upgrade) error {
	str, ok := upgrade.Annotations[replicaReplenishmentAnnotation]
	if !ok {
		logrus.Warn("no original replica-replenishment-wait-interval value set")
		return nil
	}
	value, err := strconv.Atoi(str)
	if err != nil {
		return err
	}
	return h.setReplicaReplenishmentValue(value)
}

func (h *upgradeHandler) setReplicaReplenishmentValue(value int) error {
	replicaReplenishmentWaitInterval, err := h.lhSettingCache.Get(util.LonghornSystemNamespaceName, replicaReplenishmentWaitIntervalSetting)
	if err != nil {
		return err
	}
	toUpdate := replicaReplenishmentWaitInterval.DeepCopy()
	toUpdate.Value = strconv.Itoa(value)
	if !reflect.DeepEqual(toUpdate, replicaReplenishmentWaitInterval) {
		if _, err := h.lhSettingClient.Update(toUpdate); err != nil {
			return err
		}
	}
	return nil
}

func (h *upgradeHandler) startVM(ctx context.Context, vm *kubevirtv1.VirtualMachine) error {
	body, err := json.Marshal(kubevirtv1.StartOptions{})
	if err != nil {
		return err
	}

	res := h.vmRestClient.Put().
		Namespace(vm.Namespace).
		Resource("virtualmachines").
		Name(vm.Name).
		SubResource("start").
		Body(body).
		Do(ctx)
	return res.Error()
}

// checkLogReadyCondition times out LogReady condition, and fails the Upgrade, if UpgradeConfig.LogReadyTimeout
// time has passed since UpgradeLog's logging infrastructure setup started
func (h *upgradeHandler) checkLogReadyCondition(upgrade *harvesterv1.Upgrade) (*harvesterv1.Upgrade, error) {
	upgradeConfig, err := settings.DecodeConfig[settings.UpgradeConfig](settings.UpgradeConfigSet.Get())
	if err != nil {
		logrus.Errorf("Failed to get UpgradeConfig")
		return upgrade, err
	}

	timeoutStr := upgradeConfig.LogReadyTimeout
	timeout, err := strconv.Atoi(timeoutStr)
	if err != nil {
		return upgrade, fmt.Errorf("invalid value for image preload timeout: %s", timeoutStr)
	}
	timeoutDuration := time.Duration(timeout) * time.Minute

	if timeoutStr == "" || timeoutDuration < util.MinUpgradeLogReadyTimeout || timeoutDuration > util.MaxUpgradeLogReadyTimeout {
		logrus.Warnf("invalid logReadyTimeout must be between %s to %s minutes, given: %s", util.MinUpgradeLogReadyTimeout, util.MaxUpgradeLogReadyTimeout, timeoutStr)
		logrus.Infof("Using default timeoutStr: %v", util.DefaultUpgradeLogReadyTimeout)
		timeoutDuration = util.DefaultUpgradeLogReadyTimeout
	}

	ts := harvesterv1.LogReady.GetLastUpdated(upgrade)
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		logrus.Errorf("Failed to parse last updated time: %v", err)
		return upgrade, nil
	}
	if time.Since(t) >= timeoutDuration {
		toUpdate := upgrade.DeepCopy()
		message := "Timed out creating upgrade logging infrastructure"
		upgradeLog, err := h.upgradeLogCache.Get(util.HarvesterSystemNamespaceName, upgrade.Status.UpgradeLog)
		if err != nil {
			logrus.Errorf("Failed to get upgrade log: %v", err)
			setLogReadyCondition(toUpdate, corev1.ConditionFalse, "UpgradeLogGetFailed", "Failed to get upgrade log")
			setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, "Timeout", message)
			return h.upgradeClient.Update(toUpdate)
		}
		logrus.Infof("Timed out waiting for UpgradeLog %s's %s condition to pass", upgradeLog.Name, harvesterv1.LogReady)

		toUpdateUpgradeLog := upgradeLog.DeepCopy()
		harvesterv1.InfraReady.SetStatus(toUpdateUpgradeLog, string(metav1.ConditionFalse))
		harvesterv1.InfraReady.Reason(toUpdateUpgradeLog, "Timeout")
		harvesterv1.InfraReady.Message(toUpdateUpgradeLog, message)
		_, err = h.upgradeLogClient.Update(toUpdateUpgradeLog)
		if err != nil {
			return upgrade, fmt.Errorf("Failed to update upgradeLog: %v", err)
		}
		setLogReadyCondition(toUpdate, corev1.ConditionFalse, "Timeout", message)
		setUpgradeCompletedCondition(toUpdate, StateFailed, corev1.ConditionFalse, "Timeout", message)
		return h.upgradeClient.Update(toUpdate)
	}

	logrus.Debug("Waiting for LogReady condition to be set")
	h.upgradeController.EnqueueAfter(upgrade.Namespace, upgrade.Name, time.Second*5)
	return upgrade, nil
}

func (h *upgradeHandler) addUpgradeLabelToDeschedulerAddons(upgrade *harvesterv1.Upgrade) error {
	addon, err := h.addonCache.Get(util.KubeSystemNamespace, util.DeschedulerName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	if addon != nil && addon.Spec.Enabled {
		logrus.Info("Adding upgrade label to descheduler addon")
		upgrade.Annotations[reenableDeschedulerAddonAnnotation] = "true"

		toUpdate := addon.DeepCopy()
		if toUpdate.Labels == nil {
			toUpdate.Labels = make(map[string]string)
		}
		toUpdate.Labels[harvesterUpgradeLabel] = upgrade.Name
		if _, err := h.addonClient.Update(toUpdate); err != nil {
			return err
		}
	}
	return nil
}

// enableKubevirtWorkloadLiveMigrate enable KubeVirt workload live migration for cpu/mem hotplugging after upgrade.
// This brings back vCPU/memory hotplug features by restoring spec.values.kubevirt.spec.workloadUpdateStrategy.workloadUpdateMethods
// in the harvester ManagedChart (the value was set to [] during the upgrade manifest phase).
func (h *upgradeHandler) enableKubevirtWorkloadLiveMigrate(upgrade *harvesterv1.Upgrade) (*harvesterv1.Upgrade, error) {
	logrus.Info("Restoring KubeVirt workload update methods after upgrade")

	managedChart, err := h.managedChartCache.Get(util.FleetLocalNamespaceName, util.HarvesterManagedChart)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logrus.Info("harvester managedchart not found, skip restoring kubevirt workload update methods")
			return upgrade, nil
		}
		return nil, fmt.Errorf("failed to get harvester managedchart: %w", err)
	}

	backupJSON, hasAnnotation := upgrade.Annotations[kubevirtWorkloadUpdateMethodsAnnotation]

	mcToUpdate := managedChart.DeepCopy()
	restored, err := restoreKubevirtWorkloadUpdateMethodsInValues(mcToUpdate.Spec.Values, backupJSON, hasAnnotation)
	if err != nil {
		return nil, fmt.Errorf("failed to restore kubevirt workload update methods: %w", err)
	}
	if restored && !reflect.DeepEqual(managedChart.Spec.Values, mcToUpdate.Spec.Values) {
		logrus.Infof("Restoring KubeVirt workloadUpdateMethods from backup annotation (value: %q)", backupJSON)
		if _, err := h.managedChartClient.Update(mcToUpdate); err != nil {
			return nil, fmt.Errorf("failed to update harvester managedchart: %w", err)
		}
	}

	return upgrade, nil
}

// restoreKubevirtWorkloadUpdateMethodsInValues restores spec.values.kubevirt.spec.workloadUpdateStrategy.workloadUpdateMethods
// in the managedchart values based on the backup annotation saved before the upgrade:
//   - no annotation (hasAnnotation=false): fall back to setting ["LiveMigrate"] if the key exists (pre-backup-feature behaviour)
//   - annotation value "null": key was absent before the upgrade → delete it from values
//   - any other annotation value: unmarshal the JSON and restore it
//
// Returns (true, nil) when a change was made, (false, nil) when nothing to do.
func restoreKubevirtWorkloadUpdateMethodsInValues(values *fleet.GenericMap, backupJSON string, hasAnnotation bool) (bool, error) {
	if values == nil || values.Data == nil {
		logrus.Info("managedchart has no values, skip restoring kubevirt workload update methods")
		return false, nil
	}

	keys := []string{"kubevirt", "spec", "workloadUpdateStrategy", "workloadUpdateMethods"}

	if !hasAnnotation {
		// No backup annotation: use legacy behaviour — restore to ["LiveMigrate"] if the key is present.
		if _, exists := util.GetValue(values.Data, keys...); !exists {
			logrus.Info("managedchart values kubevirt.spec.workloadUpdateStrategy.workloadUpdateMethods not found, skip restoring")
			return false, nil
		}
		logrus.Info("No backup annotation found; restoring kubevirt workloadUpdateMethods to [LiveMigrate] (legacy behaviour)")
		util.PutValue(values.Data, []interface{}{string(kubevirtv1.WorkloadUpdateMethodLiveMigrate)}, keys...)
		return true, nil
	}

	if backupJSON == "null" {
		// Key was absent before the upgrade; remove it if it is now present.
		if _, exists := util.GetValue(values.Data, keys...); !exists {
			return false, nil
		}
		logrus.Info("Removing kubevirt workloadUpdateMethods from managedchart values (key was absent before upgrade)")
		parentKeys := keys[:len(keys)-1]
		lastKey := keys[len(keys)-1]
		if parent, ok := util.GetValue(values.Data, parentKeys...); ok {
			if parentMap, ok := parent.(map[string]interface{}); ok {
				delete(parentMap, lastKey)
			}
		}
		return true, nil
	}

	// Unmarshal and restore to the original value.
	var backupValue interface{}
	if err := json.Unmarshal([]byte(backupJSON), &backupValue); err != nil {
		return false, fmt.Errorf("failed to unmarshal kubevirt workload update methods backup %q: %w", backupJSON, err)
	}
	util.PutValue(values.Data, backupValue, keys...)
	return true, nil
}

func (h *upgradeHandler) reenableAddons(upgrade *harvesterv1.Upgrade) (*harvesterv1.Upgrade, error) {
	reenableStr, ok := upgrade.Annotations[reenableDeschedulerAddonAnnotation]
	if !ok {
		return upgrade, nil
	}

	if reenableStr != "true" {
		return upgrade, nil
	}

	addon, err := h.addonCache.Get(util.KubeSystemNamespace, util.DeschedulerName)
	if err != nil && !apierrors.IsNotFound(err) {
		return upgrade, err
	}

	if addon != nil && !addon.Spec.Enabled {
		logrus.Info("Re-enabling descheduler addon after upgrade")
		toUpdate := addon.DeepCopy()
		if toUpdate.Labels != nil {
			delete(toUpdate.Labels, harvesterUpgradeLabel)
		}
		toUpdate.Spec.Enabled = true
		if _, err := h.addonClient.Update(toUpdate); err != nil {
			return upgrade, err
		}
	}

	toUpdate := upgrade.DeepCopy()
	delete(toUpdate.Annotations, reenableDeschedulerAddonAnnotation)
	if upgrade, err = h.upgradeClient.Update(toUpdate); err != nil {
		return upgrade, err
	}
	return upgrade, nil
}
