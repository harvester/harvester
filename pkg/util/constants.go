package util

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	prefix                              = "harvesterhci.io"
	RemovedPVCsAnnotationKey            = prefix + "/removedPersistentVolumeClaims"
	AdditionalCASecretName              = "harvester-additional-ca"
	AdditionalCAFileName                = "additional-ca.pem"
	AnnotationValueTrue                 = "true"
	AnnotationMigrationTarget           = prefix + "/migrationTargetNodeName"
	AnnotationMigrationUID              = prefix + "/migrationUID"
	AnnotationMigrationState            = prefix + "/migrationState"
	AnnotationTimestamp                 = prefix + "/timestamp"
	AnnotationVolumeClaimTemplates      = prefix + "/volumeClaimTemplates"
	AnnotationWaitingStorageMigration   = prefix + "/waitingStorageMigration"
	AnnotationUpgradePatched            = prefix + "/upgrade-patched"
	AnnotationImageID                   = prefix + "/imageId"
	AnnotationReservedMemory            = prefix + "/reservedMemory"
	AnnotationHash                      = prefix + "/hash"
	AnnotationRunStrategy               = prefix + "/vmRunStrategy"
	AnnotationSnapshotFreezeFS          = prefix + "/snapshotFreezeFS"
	AnnotationSnapshotRevise            = prefix + "/snapRevise"
	AnnotationSVMBackupID               = prefix + "/svmbackupId"
	AnnotationSVMBackupSkipCronCheck    = prefix + "/svmbackupSkipCronCheck"
	AnnotationGoldenImage               = prefix + "/goldenImage"
	LabelImageDisplayName               = prefix + "/imageDisplayName"
	LabelSetting                        = prefix + "/setting"
	LabelVMName                         = prefix + "/vmName"
	LabelSVMBackupUID                   = prefix + "/svmbackupUID"
	LabelSVMBackupTimestamp             = prefix + "/svmbackupTimestamp"
	LabelVMCreator                      = prefix + "/creator"
	LabelVMimported                     = "migration.harvesterhci.io/imported"
	LabelNodeNameKey                    = "kubevirt.io/nodeName"
	LabelKubeVirtPersistentState        = "persistent-state-for" // KubeVirt-managed label for persistent state PVCs
	LabelHarvesterUpgrade               = prefix + "/upgrade"
	LabelHarvesterUpgradeState          = prefix + "/upgradeState"
	LabelHarvesterUpgradeComponent      = prefix + "/upgradeComponent"
	LabelHarvesterLatestUpgrade         = prefix + "/latestUpgrade"
	LabelServerFlavor                   = prefix + "/serverFlavor" // flavor of the ISO a Version points to
	AnnotationStorageClassName          = prefix + "/storageClassName"
	AnnotationStorageProvisioner        = prefix + "/storageProvisioner"
	AnnotationIsDefaultStorageClassName = "storageclass.kubernetes.io/is-default-class"
	AnnotationLastRefreshTime           = prefix + "/lastRefreshTime"
	AnnotationMacAddressName            = prefix + "/mac-address"
	AnnotationEnableCPUAndMemoryHotplug = prefix + "/enableCPUAndMemoryHotplug"
	AnnotationAllowNodeJoin             = prefix + "/allow-node-join"

	AnnotationSkipRancherLoggingAddonWebhookCheck       = prefix + "/skipRancherLoggingAddonWebhookCheck"
	AnnotationSkipDeschedulerAddonWebhookCheck          = prefix + "/skipDeschedulerAddonWebhookCheck"
	AnnotationSkipPCIDevicesControllerAddonWebhookCheck = prefix + "/skipPCIDevicesControllerAddonWebhookCheck"
	AnnotationSkipNvidiaDriverToolkitAddonWebhookCheck  = prefix + "/skipNvidiaDriverToolkitAddonWebhookCheck"

	// AnnotationSkipResourceQuotaAutoScaling is used to disable to resourcequota auto scaling
	AnnotationSkipResourceQuotaAutoScaling = prefix + "/skipResourceQuotaAutoScaling"

	// AnnotationMigratingNamePrefix is used to store the migrating vm in the annotation of ResourceQuota
	// eg: harvesterhci.io/migrating-vm1: jsonOfResourceList, harvesterhci.io/migrating-vm2: jsonOfResourceList
	// will be removed after v1.5.0
	AnnotationMigratingNamePrefix = prefix + "/migrating-"

	// replace AnnotationMigratingNamePrefix from v1.5.0
	AnnotationMigratingUIDPrefix = prefix + "/migratingUID-"

	// AnnotationMigratingPrefix is replaced by AnnotationMigratingNamePrefix, and is kept for compatibility
	AnnotationMigratingPrefix = AnnotationMigratingNamePrefix

	// AnnotationMigratingCompensation is used to add compensating quota to help already blocked VMIMs, due to insufficient ResourceQuota, to proceed
	AnnotationMigratingCompensation = prefix + "/migratingCompensation"

	// AnnotationMigratingScalingResyncNeeded is used for ping-pong between vmim_controller and resourcequota_controller
	AnnotationMigratingScalingResyncNeeded = prefix + "/migratingScalingResyncNeeded"

	// AnnotationInsufficientResourceQuota is indicated the resource is insufficient of Namespace
	AnnotationInsufficientResourceQuota = prefix + "/insufficient-resource-quota"

	AnnotationDefaultUserdataSecret = prefix + "/default-userdata-secret"

	// Add to rancher-monitoring addon to record grafana pv name
	AnnotationGrafanaPVName = prefix + "/grafana-pv-name"

	// Add to harvester-longhorn storageclass to protect it
	// For any storageclass created & protected by controller, the controller can utilize this annotation
	AnnotationIsReservedStorageClass = prefix + "/is-reserved-storageclass"

	AnnotationSkipGarbageCollectionThresholdCheck = prefix + "/skipGarbageCollectionThresholdCheck"
	AnnotationMinCertsExpirationInDay             = prefix + "/minCertsExpirationInDay"

	// AnnotationUpgradeImage indicates the VM image used for Harvester upgrades.
	// The UI also uses this annotation during airgap upgrades when uploading images.
	AnnotationUpgradeImage = prefix + "/os-upgrade-image"
	// AnnotationUpgradeStorageClass overrides the StorageClass used for the upgrade repository PVC.
	// When unset, the cluster default StorageClass is used as fallback.
	// This annotation only takes effect when spec.image is empty (normal flow); airgap upgrades
	// (spec.image set) use the SC of the pre-existing PVC and ignore this annotation.
	AnnotationUpgradeStorageClass = prefix + "/upgrade-storage-class"

	// AnnotationPreviousUpgradeImage records the harvester-upgrade image of the version an upgrade starts from.
	AnnotationPreviousUpgradeImage = prefix + "/previous-upgrade-image"

	AnnotationNodeUpgradePauseMap = prefix + "/node-upgrade-pause-map"
	NodePause                     = "pause"
	NodeUnpause                   = "unpause"

	// AnnotationVMDisplayName holds the name that the UI shows instead of the VM name.
	AnnotationVMDisplayName = "harvesterhci.io/vmDisplayName"

	// Annotation for backend storage clone.
	AnnotationBSCloneStatus       = prefix + "/clone-backend-storage-status"
	AnnotationBSCloneSourceVM     = prefix + "/clone-backend-storage-source-vm"
	AnnotationBSCloneRunStrategy  = prefix + "/clone-backend-storage-run-strategy"
	AnnotationBSCloneActions      = prefix + "/clone-backend-storage-actions"
	AnnotationBSCloneRetries      = prefix + "/clone-backend-storage-retries"
	AnnotationBSCloneStartTime    = prefix + "/clone-backend-storage-start-time"
	AnnotationBSCloneStage        = prefix + "/clone-backend-storage-stage"
	LabelGeneratedBy              = prefix + "/generated-by"
	ValueGeneratedByHarvester     = "harvester"
	BackendStorageJobPrefix       = "backend-storage"
	CloneInProgress               = "cloning"
	CloneComplete                 = "cloned"
	CloneFailed                   = "failed"
	CloneStagePreCompleted        = "pre-completed"
	CloneActionRenameEFI          = "rename-efi"
	CloneActionDeleteEFI          = "delete-efi"
	CloneActionDeleteTPMRenameEFI = "delete-tpm-and-rename-efi"

	HarvesterManagedNodeLabelKey = prefix + "/managed"

	HarvesterPromoteNodeLabelKey        = prefix + "/promote-node"
	HarvesterPromoteStatusAnnotationKey = prefix + "/promote-status"

	ContainerdRegistrySecretName = "harvester-containerd-registry"
	ContainerdRegistryFileName   = "registries.yaml"

	BackupTargetSecretName                = "harvester-backup-target-secret"
	InternalTLSSecretName                 = "tls-rancher-internal"
	Rke2IngressNginxAppName               = "rke2-ingress-nginx"
	Rke2TraefikAppName                    = "rke2-traefik"
	RancherExposeIngressName              = "rancher-expose"
	TraefikIngressClassName               = "traefik"
	DefaultTraefikTLSStoreName            = "default"
	AnnotationRancherControllerReconciled = prefix + "/rancher-controller-reconciled"
	NginxIngressClass                     = "nginx"
	CattleSystemNamespaceName             = "cattle-system"
	CattleMonitoringSystemNamespace       = "cattle-monitoring-system"
	LonghornSystemNamespaceName           = "longhorn-system"
	LonghornDefaultManagerURL             = "http://longhorn-backend.longhorn-system:9500/v1"
	KubeSystemNamespace                   = "kube-system"
	FleetLocalNamespaceName               = "fleet-local"
	LocalClusterName                      = "local"
	HarvesterSystemNamespaceName          = "harvester-system"
	RancherLoggingName                    = "rancher-logging"
	DeschedulerName                       = "descheduler"
	PCIDevicesControllerName              = "pcidevices-controller"
	NvidiaDriverToolkitName               = "nvidia-driver-toolkit"
	HarvesterCSIDriverLVMName             = "harvester-csi-driver-lvm"
	RancherMonitoringPrometheus           = "rancher-monitoring-prometheus"
	RancherMonitoringAlertmanager         = "rancher-monitoring-alertmanager"
	RancherMonitoring                     = "rancher-monitoring"
	RancherMonitoringGrafana              = "rancher-monitoring-grafana"
	RancherClusterConfigSecretName        = "rancher-cluster-config"
	CattleLoggingSystemNamespaceName      = "cattle-logging-system"
	HarvesterUpgradeImageRepository       = "rancher/harvester-upgrade"
	GrafanaPVCName                        = "rancher-monitoring-grafana"
	RancherMonitoringName                 = "rancher-monitoring"
	RancherK3KName                        = "rancher-k3k"
	CattleMonitoringSystemNamespaceName   = "cattle-monitoring-system"
	HarvesterVMImportController           = "vm-import-controller-harvester-vm-import-controller"
	KubeOVNOperatorName                   = "kubeovn-operator"
	// kubevirt create a CRD object automatically: type kubevirt, name kubevirt, namespace: harvester-system
	// this object stores all kubevirt related configuration
	KubeVirtObjectName = "kubevirt"
	CDIObjectName      = "cdi"
	DVObjectName       = "DataVolume"
	PVCObjectName      = "PersistentVolumeClaim"

	HTTPProxyEnv  = "HTTP_PROXY"
	HTTPSProxyEnv = "HTTPS_PROXY"
	NoProxyEnv    = "NO_PROXY"

	LonghornOptionBackingImageName           = "backingImage"
	LonghornOptionBackingImageDataSourceName = "backingImageDataSourceType"
	LonghornOptionMigratable                 = "migratable"
	LonghornOptionEncrypted                  = "encrypted"
	AddonValuesAnnotation                    = "harvesterhci.io/addon-defaults"

	// CDI constants
	CDIAdditionalCAConfigMapName = "harvester-additional-ca-cdi"
	CDIAdditionalCAConfigMapKey  = "ca.pem"
	CSIProvisionerLVM            = "lvm.driver.harvesterhci.io"
	CSIProvisionerLonghorn       = "driver.longhorn.io"
	LVMTopologyNodeKey           = "topology.lvm.csi/node"

	// CSI constants
	CSIProvisionerSecretNameKey      = "csi.storage.k8s.io/provisioner-secret-name"
	CSIProvisionerSecretNamespaceKey = "csi.storage.k8s.io/provisioner-secret-namespace"
	CSINodePublishSecretNameKey      = "csi.storage.k8s.io/node-publish-secret-name"
	CSINodePublishSecretNamespaceKey = "csi.storage.k8s.io/node-publish-secret-namespace"
	CSINodeStageSecretNameKey        = "csi.storage.k8s.io/node-stage-secret-name"
	CSINodeStageSecretNamespaceKey   = "csi.storage.k8s.io/node-stage-secret-namespace"
	CSINodeExpandSecretNameKey       = "csi.storage.k8s.io/node-expand-secret-name"
	CSINodeExpandSecretNamespaceKey  = "csi.storage.k8s.io/node-expand-secret-namespace"

	LabelUpgradeReadMessage           = prefix + "/read-message"
	LabelUpgradeState                 = prefix + "/upgradeState"
	UpgradeStatePreparingLoggingInfra = "PreparingLoggingInfra"
	UpgradeStateLoggingInfraPrepared  = "LoggingInfraPrepared"

	AnnotationArchiveName                 = prefix + "/archiveName"
	LabelUpgradeLog                       = prefix + "/upgradeLog"
	LabelUpgradeLogComponent              = prefix + "/upgradeLogComponent"
	UpgradeLogInfraComponent              = "infra"
	UpgradeLogFluentbitAgentComponent     = "agent"
	UpgradeLogShipperComponent            = "shipper"
	UpgradeLogAggregatorComponent         = "aggregator"
	UpgradeLogDownloaderComponent         = "downloader"
	UpgradeLogFlowComponent               = "clusterflow"
	UpgradeLogArchiveComponent            = "log-archive"
	UpgradeLogOperatorComponent           = "operator"
	UpgradeLogOutputComponent             = "clusteroutput"
	UpgradeLogPackagerComponent           = "packager"
	AnnotationUpgradeLogLogArchiveAltName = prefix + "/logArchiveAltName"
	UpgradeLogLoggingOperatorSource       = prefix + "/loggingOperatorSource" // the source of logging operator: addon or managedchart

	UpgradeNodeDrainTaintKey   = "kubevirt.io/drain"
	UpgradeNodeDrainTaintValue = "draining"

	FieldCattlePrefix             = "field.cattle.io"
	CattleAnnotationResourceQuota = FieldCattlePrefix + "/resourceQuota"

	ManagementCattlePrefix                   = "management.cattle.io"
	LabelManagementDefaultResourceQuota      = "resourcequota." + ManagementCattlePrefix + "/default-resource-quota"
	DefaultFleetControllerConfigMapName      = "fleet-controller"
	DefaultFleetControllerConfigMapNamespace = "cattle-fleet-system"
	RancherInternalCASetting                 = "internal-cacerts"
	RancherInternalServerURLSetting          = "internal-server-url"
	APIServerURLKey                          = "apiServerURL"
	APIServerCAKey                           = "apiServerCA"

	RKEControlPlaneRoleLabel = "rke.cattle.io/control-plane-role"

	LabelMaintainModeStrategy              = prefix + "/maintain-mode-strategy"
	AnnotationMaintainModeStrategyNodeName = prefix + "/maintain-mode-strategy-node-name"

	MaintainModeStrategyMigrate                        = "Migrate"
	MaintainModeStrategyShutdownAndRestartAfterEnable  = "ShutdownAndRestartAfterEnable"
	MaintainModeStrategyShutdownAndRestartAfterDisable = "ShutdownAndRestartAfterDisable"
	MaintainModeStrategyShutdown                       = "Shutdown"
	MaintainModeStrategyDefault                        = MaintainModeStrategyMigrate
	HarvesterReportedConditionKey                      = prefix + "/condition"
	HarvesterReportedConditionMessageKey               = prefix + "/condition-message"
	ManagedTapBindingName                              = "managedtap"

	HarvesterInstallCordonedLabel               = prefix + "/install-cordoned"
	HarvesterInstallCordonedProcessedAnnotation = prefix + "/install-cordoned-processed"

	KubeOVNInternalSubnetJoin       = "join"
	KubeOVNInternalSubnetOVNDefault = "ovn-default"
)

var (
	MaintenanceModeStrategyValidValues = []string{
		MaintainModeStrategyMigrate,
		MaintainModeStrategyShutdownAndRestartAfterEnable,
		MaintainModeStrategyShutdownAndRestartAfterDisable,
		MaintainModeStrategyShutdown,
	}

	MaintainModeStrategyShutdownValues = []string{
		MaintainModeStrategyShutdownAndRestartAfterEnable,
		MaintainModeStrategyShutdownAndRestartAfterDisable,
		MaintainModeStrategyShutdown,
	}

	DefaultHarvesterNamespaceWhiteList = []string{"calico-apiserver", "calico-system", "cattle-alerting", "cattle-csp-adapter-system", "cattle-elemental-system", "cattle-epinio-system", "cattle-externalip-system", "cattle-fleet-local-system", "cattle-fleet-system", "cattle-gatekeeper-system", "cattle-global-data", "cattle-global-nt", "cattle-impersonation-system", "cattle-istio", "cattle-istio-system", "cattle-logging", "cattle-logging-system", "cattle-monitoring-system", "cattle-neuvector-system", "cattle-prometheus", "cattle-provisioning-capi-system", "cattle-resources-system", "cattle-sriov-system", "cattle-system", "cattle-ui-plugin-system", "cattle-windows-gmsa-system", "cert-manager", "cis-operator-system", "fleet-default", "ingress-nginx", "istio-system", "kube-node-lease", "kube-public", "kube-system", "longhorn-system", "rancher-alerting-drivers", "security-scan", "tigera-operator", "harvester-system", "cattle-dashboards", "fleet-local", "local", "forklift"}

	StaticIPAnnotationKeyPrefix = fmt.Sprintf("static-ip.%s", prefix)
	TraefikTLSStoreGVK          = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "TLSStore"}
)

const (
	// s3 backup target constants
	AWSAccessKey       = "AWS_ACCESS_KEY_ID"
	AWSSecretKey       = "AWS_SECRET_ACCESS_KEY"
	AWSEndpoints       = "AWS_ENDPOINTS"
	AWSCERT            = "AWS_CERT"
	VirtualHostedStyle = "VIRTUAL_HOSTED_STYLE"

	DefaultResourceQuotaName = "default-resource-quota"

	AnnotationCPUManagerUpdateStatus = prefix + "/cpu-manager-update-status"
	LabelCPUManagerUpdateNode        = prefix + "/cpu-manager-update-node"
	LabelCPUManagerUpdatePolicy      = prefix + "/cpu-manager-update-policy"
	LabelCPUManagerExitCode          = prefix + "/cpu-manager-exit-code"

	LabelAppNameKey = "app"

	StorageClassHarvesterLonghorn  = "harvester-longhorn"  // the initial & default storageclass
	StorageClassLonghornStatic     = "longhorn-static"     // internal storageclass used for management of existing Longhorn volumes
	StorageClassVmstatePersistence = "vmstate-persistence" // internal storageclass used for TPM and UEFI persistence

	HarvesterChartReleaseName = "harvester" // the release name

	// copied from helm pkg/action/validate.go
	HelmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	HelmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"

	// moved from nodedrain_controller for public usage
	NodeSchedulingRequirementsNotMetKey = "NodeSchedulingRequirementsNotMet"
	MaintainModeStrategyKey             = "MaintainModeStrategy"
	LastHealthyReplicaKey               = "LastHealthyReplica"

	// moved from storage_network for public usage
	StorageNetworkAnnotation         = "storage-network.settings.harvesterhci.io"
	ReplicaStorageNetworkAnnotation  = StorageNetworkAnnotation + "/replica"
	PausedStorageNetworkAnnotation   = StorageNetworkAnnotation + "/paused"
	HashStorageNetworkAnnotation     = StorageNetworkAnnotation + "/hash"
	NadStorageNetworkAnnotation      = StorageNetworkAnnotation + "/net-attach-def"
	OldNadStorageNetworkAnnotation   = StorageNetworkAnnotation + "/old-net-attach-def"
	ExclusiveVlanStorageNetworkLabel = StorageNetworkAnnotation + "/exclusivevlan"

	HashStorageNetworkLabel = HashStorageNetworkAnnotation

	StorageNetworkNetAttachDefPrefix    = "storagenetwork-"
	StorageNetworkNetAttachDefNamespace = HarvesterSystemNamespaceName
	StorageNetworkStaticNADName         = StorageNetworkNetAttachDefPrefix + "static"

	ShareManagerStaticIPAnno       = "rwx-harvester-csi.harvesterhci.io/static-ip"
	ShareManagerIfaceAnno          = "rwx-harvester-csi.harvesterhci.io/interface"
	ShareManagerIPAnno             = "rwx-harvester-csi.harvesterhci.io/ip"
	ShareManagerMACAnno            = "rwx-harvester-csi.harvesterhci.io/mac"
	ShareManagerNADAnno            = "rwx-harvester-csi.harvesterhci.io/nad"
	ShareManagerStaticNADAnno      = "rwx-harvester-csi.harvesterhci.io/static-nad"
	ShareManagerStaticIPStatusAnno = "rwx-harvester-csi.harvesterhci.io/static-ip-status"

	RWXNetworkAnnotation        = "rwx-network.settings.harvesterhci.io"
	RWXHashNetworkAnnotation    = RWXNetworkAnnotation + "/hash"
	RWXNadNetworkAnnotation     = RWXNetworkAnnotation + "/net-attach-def"
	RWXOldNadNetworkAnnotation  = RWXNetworkAnnotation + "/old-net-attach-def"
	RWXNetworkInitializedAnno   = RWXNetworkAnnotation + "/initialized"
	RWXNetworkManagedLabel      = RWXNetworkAnnotation + "/managed"
	RWXManagedExcludeAnnotation = RWXNetworkAnnotation + "/managed-exclude"

	RWXHashNetworkLabel = RWXHashNetworkAnnotation

	// RWXVolServiceLabel marks the Share Manager VIP Service of a Longhorn RWX volume;
	// its value is the volume name.
	RWXVolServiceLabel = prefix + "/rwx-vol-service"

	RWXNetworkNetAttachDefPrefix    = "rwx-network-"
	RWXNetworkNetAttachDefNamespace = HarvesterSystemNamespaceName

	HarvesterCRDManagedChart         = "harvester-crd"
	HarvesterManagedChart            = "harvester"
	RancherLoggingCRDManagedChart    = "rancher-logging-crd"
	RancherMonitoringCRDManagedChart = "rancher-monitoring-crd"

	RestoreVMConfigMap = "restore-vm"

	HarvesterNodeRoleLabelPrefix = "node-role.harvesterhci.io/"
	HarvesterWitnessNodeLabelKey = HarvesterNodeRoleLabelPrefix + "witness"
	HarvesterMgmtNodeLabelKey    = HarvesterNodeRoleLabelPrefix + "management"
	HarvesterWorkerNodeLabelKey  = HarvesterNodeRoleLabelPrefix + "worker"

	// CDI storage class annotations
	AnnotationCDIPrefix                           = "cdi.harvesterhci.io"
	AnnotationCDIFSOverhead                       = AnnotationCDIPrefix + "/filesystemOverhead"
	AnnotationStorageProfileCloneStrategy         = AnnotationCDIPrefix + "/storageProfileCloneStrategy"
	AnnotationStorageProfileSnapshotClass         = AnnotationCDIPrefix + "/storageProfileVolumeSnapshotClass"
	AnnotationStorageProfileVolumeModeAccessModes = AnnotationCDIPrefix + "/storageProfileVolumeModeAccessModes"
	FSOverheadRegex                               = `^(0(?:\.\d{1,3})?|1)$`
	PVCExpandErrorPrefix                          = "PVC_EXPAND"

	VirtualMachineCreatorNodeDriver = "docker-machine-driver-harvester"

	// Addons
	AddonPrefix            = "addon." + prefix
	AddonExperimentalLabel = AddonPrefix + "/experimental"

	HarvesterUpgradeComponentRepo = "repo"

	// PSS controller labels
	HarvesterManagedPSSKey   = "pss.harvesterhci.io/managed"
	HarvesterManagedPSSValue = "true"

	GoArchArm64 = "arm64"
)

// CSISecretKeyPair groups a CSI secret-name parameter key with its matching namespace key.
type CSISecretKeyPair struct {
	NameKey      string
	NamespaceKey string
}

// CSIEncryptionSecretKeyPairs lists the CSI parameter key pairs used to reference
// the encryption secret for a StorageClass, in the order CSI expects them.
var CSIEncryptionSecretKeyPairs = []CSISecretKeyPair{
	{CSIProvisionerSecretNameKey, CSIProvisionerSecretNamespaceKey},
	{CSINodeStageSecretNameKey, CSINodeStageSecretNamespaceKey},
	{CSINodePublishSecretNameKey, CSINodePublishSecretNamespaceKey},
	{CSINodeExpandSecretNameKey, CSINodeExpandSecretNamespaceKey},
}
