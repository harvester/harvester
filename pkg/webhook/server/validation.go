package server

import (
	"net/http"
	"time"

	"github.com/rancher/wrangler/v3/pkg/webhook"
	"k8s.io/client-go/transport"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ctlkubeovnv1 "github.com/harvester/harvester/pkg/generated/controllers/kubeovn.io/v1"
	imagecommon "github.com/harvester/harvester/pkg/image/common"
	backuputil "github.com/harvester/harvester/pkg/util/backup"
	"github.com/harvester/harvester/pkg/volumeremotebackup/common"
	"github.com/harvester/harvester/pkg/webhook/clients"
	"github.com/harvester/harvester/pkg/webhook/config"
	"github.com/harvester/harvester/pkg/webhook/resources/addon"
	"github.com/harvester/harvester/pkg/webhook/resources/bundle"
	"github.com/harvester/harvester/pkg/webhook/resources/bundledeployment"
	"github.com/harvester/harvester/pkg/webhook/resources/datavolume"
	"github.com/harvester/harvester/pkg/webhook/resources/deployment"
	"github.com/harvester/harvester/pkg/webhook/resources/keypair"
	"github.com/harvester/harvester/pkg/webhook/resources/managedchart"
	"github.com/harvester/harvester/pkg/webhook/resources/namespace"
	"github.com/harvester/harvester/pkg/webhook/resources/networkattachmentdefinition"
	"github.com/harvester/harvester/pkg/webhook/resources/node"
	"github.com/harvester/harvester/pkg/webhook/resources/persistentvolumeclaim"
	"github.com/harvester/harvester/pkg/webhook/resources/resourcequota"
	"github.com/harvester/harvester/pkg/webhook/resources/schedulevmbackup"
	"github.com/harvester/harvester/pkg/webhook/resources/secret"
	"github.com/harvester/harvester/pkg/webhook/resources/setting"
	"github.com/harvester/harvester/pkg/webhook/resources/storageclass"
	"github.com/harvester/harvester/pkg/webhook/resources/supportbundle"
	"github.com/harvester/harvester/pkg/webhook/resources/templateversion"
	"github.com/harvester/harvester/pkg/webhook/resources/upgrade"
	"github.com/harvester/harvester/pkg/webhook/resources/upgradelog"
	"github.com/harvester/harvester/pkg/webhook/resources/version"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachine"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachinebackup"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachineimage"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachineinstance"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachinerestore"
	"github.com/harvester/harvester/pkg/webhook/resources/volumeremotebackup"
	"github.com/harvester/harvester/pkg/webhook/resources/volumesnapshot"
	"github.com/harvester/harvester/pkg/webhook/types"
	"github.com/harvester/harvester/pkg/webhook/util"
)

func Validation(clients *clients.Clients, options *config.Options, crdExists bool) (http.Handler, []types.Resource, error) {
	baseTransport, err := util.GetHTTPTransportWithCertificates(clients.RESTConfig)
	if err != nil {
		return nil, nil, err
	}

	// Wrap the transport so the service account token is periodically re-read
	// from disk and injected as the bearer token. Under RKE2's CIS profile the
	// projected SA token is bound with a short lifetime and rotated on disk, so
	// a token read once at startup would expire (~1h) and cause kubelet calls
	// to fail with HTTP 401.
	kubeletTransport, err := transport.NewBearerAuthWithRefreshRoundTripper(
		clients.RESTConfig.BearerToken,
		clients.RESTConfig.BearerTokenFile,
		baseTransport,
	)
	if err != nil {
		return nil, nil, err
	}

	client, err := client.New(clients.RESTConfig, client.Options{})
	if err != nil {
		return nil, nil, err
	}

	var kubeovnSubnetCache ctlkubeovnv1.SubnetCache
	if crdExists {
		kubeovnSubnetCache = clients.KubeovnFactory.Kubeovn().V1().Subnet().Cache()
	}

	imageController := clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage()
	vmio, err := imagecommon.GetVMIOperator(
		imageController,
		imageController.Cache(),
		clients.StorageFactory.Storage().V1().StorageClass().Cache(),
		http.Client{},
	)
	if err != nil {
		return nil, nil, err
	}

	resources := []types.Resource{}
	validators := []types.Validator{
		node.NewValidator(
			clients.Core.Node().Cache(),
			clients.Batch.Job().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstance().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Upgrade().Cache()),
		persistentvolumeclaim.NewValidator(
			clients.Core.PersistentVolumeClaim().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().BackingImage().Cache(),
			clients.K8s.AuthorizationV1().SubjectAccessReviews()),
		volumeremotebackup.NewBackupValidator(
			clients.Core.PersistentVolumeClaim().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VolumeRemoteBackup(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache()),
		volumeremotebackup.NewRestoreValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().VolumeRemoteRestore(),
			clients.Core.PersistentVolumeClaim().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VolumeRemoteBackup().Cache(),
			common.NewBackupOperator(
				clients.HarvesterFactory.Harvesterhci().V1beta1().VolumeRemoteBackup(),
				clients.Core.PersistentVolumeClaim().Cache(),
				clients.StorageFactory.Storage().V1().StorageClass().Cache(),
				clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache()),
		),
		keypair.NewValidator(clients.HarvesterFactory.Harvesterhci().V1beta1().KeyPair().Cache()),
		virtualmachineinstance.NewValidator(
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.Core.PersistentVolumeClaim().Cache()),
		virtualmachine.NewValidator(
			clients.Core.Namespace().Cache(),
			clients.Core.Pod().Cache(),
			clients.Core.PersistentVolumeClaim().Cache(),
			clients.HarvesterCoreFactory.Core().V1().ResourceQuota().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstanceMigration().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstance().Cache(),
			clients.CNIFactory.K8s().V1().NetworkAttachmentDefinition().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().BackingImage().Cache(),
			clients.K8s.AuthorizationV1().SubjectAccessReviews()),
		virtualmachineimage.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage().Cache(),
			clients.Core.Pod().Cache(),
			clients.Core.PersistentVolumeClaim().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineTemplateVersion().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.CdiFactory.Cdi().V1beta1().DataVolume().Cache(),
			clients.K8s.AuthorizationV1().SubjectAccessReviews(),
			vmio),
		upgrade.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Upgrade().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Addon().Cache(),
			clients.Core.Node().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().Volume().Cache(),
			clients.ClusterFactory.Cluster().V1beta1().Cluster().Cache(),
			clients.ClusterFactory.Cluster().V1beta1().Machine().Cache(),
			clients.RancherManagementFactory.Management().V3().ManagedChart().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Version().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().ScheduleVMBackup().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstance().Cache(),
			clients.DiscoveryFactory.Discovery().V1().EndpointSlice().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			&http.Client{
				Transport: kubeletTransport,
				Timeout:   time.Second * 20,
			},
		),
		upgradelog.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Upgrade().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().UpgradeLog().Cache(),
		),
		virtualmachinebackup.NewValidator(
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineRestore().Cache(),
			clients.CoreFactory.Core().V1().PersistentVolumeClaim().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().Engine().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().Volume().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().ResourceQuota().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstanceMigration().Cache(),
			clients.CdiFactory.Cdi().V1beta1().DataVolume().Cache(),
			backuputil.TargetClient{
				Settings: clients.HarvesterFactory.Harvesterhci().V1beta1().Setting(),
				Secrets:  clients.CoreFactory.Core().V1().Secret(),
			},
		),
		virtualmachinerestore.NewValidator(
			clients.Core.Namespace().Cache(),
			clients.Core.Pod().Cache(),
			clients.HarvesterCoreFactory.Core().V1().ResourceQuota().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineRestore().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().ScheduleVMBackup().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstanceMigration().Cache(),
			clients.SnapshotFactory.Snapshot().V1().VolumeSnapshotClass().Cache(),
			clients.CNIFactory.K8s().V1().NetworkAttachmentDefinition().Cache(),
			clients.K8s.AuthorizationV1().SubjectAccessReviews(),
			backuputil.TargetClient{
				Settings: clients.HarvesterFactory.Harvesterhci().V1beta1().Setting(),
				Secrets:  clients.CoreFactory.Core().V1().Secret(),
			},
		),
		setting.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.Core.Node().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup().Cache(),
			clients.SnapshotFactory.Snapshot().V1().VolumeSnapshotClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineRestore().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstance().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachineInstanceMigration().Cache(),
			clients.RancherManagementFactory.Management().V3().Feature().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().Volume().Cache(),
			clients.CoreFactory.Core().V1().PersistentVolumeClaim().Cache(),
			clients.HarvesterNetworkFactory.Network().V1beta1().ClusterNetwork().Cache(),
			clients.HarvesterNetworkFactory.Network().V1beta1().VlanConfig().Cache(),
			clients.HarvesterNetworkFactory.Network().V1beta1().VlanStatus().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().Node().Cache(),
			clients.Core.Secret().Cache(),
			clients.CNIFactory.K8s().V1().NetworkAttachmentDefinition().Cache(),
			clients.HarvesterNetworkFactory.Network().V1beta1().HostNetworkConfig().Cache(),
			clients.WhereaboutsFactory.Whereabouts().V1alpha1().IPPool().Cache(),
		),
		templateversion.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineTemplate().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineTemplateVersion().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().KeyPair().Cache()),
		managedchart.NewValidator(),
		bundle.NewValidator(),
		bundledeployment.NewValidator(
			clients.FleetFactory.Fleet().V1alpha1().Cluster().Cache(),
		),
		storageclass.NewValidator(
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.Core.Secret().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage().Cache(),
			clients.SnapshotFactory.Snapshot().V1().VolumeSnapshotClass().Cache(),
			client,
		),
		namespace.NewValidator(
			clients.HarvesterCoreFactory.Core().V1().ResourceQuota().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
		),
		addon.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Addon().Cache(),
			clients.LoggingFactory.Logging().V1beta1().Flow().Cache(),
			clients.LoggingFactory.Logging().V1beta1().Output().Cache(),
			clients.LoggingFactory.Logging().V1beta1().ClusterFlow().Cache(),
			clients.LoggingFactory.Logging().V1beta1().ClusterOutput().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().UpgradeLog().Cache(),
			clients.Core.Node().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			kubeovnSubnetCache,
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.CoreFactory.Core().V1().PersistentVolumeClaim().Cache(),
			clients.SnapshotFactory.Snapshot().V1().VolumeSnapshot().Cache(),
			clients.SnapshotFactory.Snapshot().V1().VolumeSnapshotContent().Cache(),
			clients.SnapshotFactory.Snapshot().V1().VolumeSnapshotClass().Cache(),
			client,
		),
		version.NewValidator(),
		volumesnapshot.NewValidator(
			clients.CoreFactory.Core().V1().PersistentVolumeClaim().Cache(),
			clients.LonghornFactory.Longhorn().V1beta2().Engine().Cache(),
			clients.StorageFactory.Storage().V1().StorageClass().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().ResourceQuota().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
		),
		resourcequota.NewValidator(),
		schedulevmbackup.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
			clients.Core.Secret().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().ScheduleVMBackup().Cache(),
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
		),
		secret.NewValidator(clients.StorageFactory.Storage().V1().StorageClass().Cache()),
		supportbundle.NewValidator(clients.Core.Namespace().Cache()),
		datavolume.NewValidator(
			clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache(),
			clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage().Cache(),
		),
		deployment.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Upgrade().Cache(),
			clients.AppsFactory.Apps().V1().Deployment().Cache(),
		),
		networkattachmentdefinition.NewValidator(
			clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache(),
		),
	}

	router := webhook.NewRouter()
	for _, v := range validators {
		addHandler(router, types.AdmissionTypeValidation, types.NewValidatorAdapter(v), options)
		resources = append(resources, v.Resource())
	}

	return router, resources, nil
}
