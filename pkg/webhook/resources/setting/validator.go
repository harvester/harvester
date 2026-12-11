package setting

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	// Although we don't use following drivers directly, we need to import them to register drivers.
	// NFS Ref: https://github.com/longhorn/backupstore/blob/3912081eb7c5708f0027ebbb0da4934537eb9d72/nfs/nfs.go#L47-L51
	// S3 Ref: https://github.com/longhorn/backupstore/blob/3912081eb7c5708f0027ebbb0da4934537eb9d72/s3/s3.go#L33-L37
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/harvester/go-common/ds"
	networkv1 "github.com/harvester/harvester-network-controller/pkg/apis/network.harvesterhci.io/v1beta1"
	"github.com/harvester/harvester-network-controller/pkg/utils"
	"github.com/longhorn/backupstore"
	_ "github.com/longhorn/backupstore/nfs" //nolint
	_ "github.com/longhorn/backupstore/s3"  //nolint
	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	lhtypes "github.com/longhorn/longhorn-manager/types"
	"github.com/rancher/lasso/pkg/log"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/slice"
	"github.com/sirupsen/logrus"
	"golang.org/x/net/http/httpproxy"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	kubevirtv1 "kubevirt.io/api/core/v1"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/backup/common"
	"github.com/harvester/harvester/pkg/containerd"
	"github.com/harvester/harvester/pkg/controller/master/rwxnetwork"
	settingctl "github.com/harvester/harvester/pkg/controller/master/setting"
	"github.com/harvester/harvester/pkg/controller/master/storagenetwork"
	ctlv1beta1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctlcniv1 "github.com/harvester/harvester/pkg/generated/controllers/k8s.cni.cncf.io/v1"
	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	ctllhv1b2 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	ctlnetworkv1 "github.com/harvester/harvester/pkg/generated/controllers/network.harvesterhci.io/v1beta1"
	ctlsnapshotv1 "github.com/harvester/harvester/pkg/generated/controllers/snapshot.storage.k8s.io/v1"
	ctlwhereaboutsv1 "github.com/harvester/harvester/pkg/generated/controllers/whereabouts.cni.cncf.io/v1alpha1"
	restorecommon "github.com/harvester/harvester/pkg/restore/common"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	backuputil "github.com/harvester/harvester/pkg/util/backup"
	networkutil "github.com/harvester/harvester/pkg/util/network"
	tlsutil "github.com/harvester/harvester/pkg/util/tls"
	vmUtil "github.com/harvester/harvester/pkg/util/virtualmachine"
	werror "github.com/harvester/harvester/pkg/webhook/error"
	"github.com/harvester/harvester/pkg/webhook/types"
	webhookUtil "github.com/harvester/harvester/pkg/webhook/util"
)

const (
	minSNPrefixLength                 = 16
	labelAppNameKey                   = "app.kubernetes.io/name"
	labelAppNameValuePrometheus       = "prometheus"
	labelAppNameValueAlertManager     = "alertmanager"
	labelAppNameValueGrafana          = "grafana"
	labelAppNameValueImportController = "harvester-vm-import-controller"
	maxTTLDurationMinutes             = 52560000 //specifies max duration allowed for kubeconfig TTL setting, and corresponds to 100 years
	mgmtClusterNetwork                = "mgmt"
	rwxExtraIPs                       = 32 // arbitrary number to allow some RWX workloads to be created
)

var certs = getSystemCerts()

// See supported TLS protocols of ingress-nginx and Nginx.
// - https://kubernetes.github.io/ingress-nginx/user-guide/nginx-configuration/configmap/#ssl-protocols
// - http://nginx.org/en/docs/http/ngx_http_ssl_module.html#ssl_protocols
var supportedSSLProtocols = []string{"SSLv2", "SSLv3", "TLSv1", "TLSv1.1", "TLSv1.2", "TLSv1.3"}

// Borrow from github.com/cilium/cilium
var FQDNMatchNameRegexString = `^([-a-zA-Z0-9_]+[.]?)+$`

var FQDNMatchPatternRegexString = `^([-a-zA-Z0-9_*]+[.]?)+$`

type validateSettingFunc func(setting *v1beta1.Setting) error

var validateSettingFuncs = map[string]validateSettingFunc{
	settings.VMForceResetPolicySettingName:                     validateVMForceResetPolicy,
	settings.SupportBundleImageName:                            validateSupportBundleImage,
	settings.SupportBundleTimeoutSettingName:                   validateSupportBundleTimeout,
	settings.SupportBundleExpirationSettingName:                validateSupportBundleExpiration,
	settings.SupportBundleNodeCollectionTimeoutName:            validateSupportBundleNodeCollectionTimeout,
	settings.SupportBundleFileNameSettingName:                  validateSupportBundleFileName,
	settings.OvercommitConfigSettingName:                       validateOvercommitConfig,
	settings.VipPoolsConfigSettingName:                         validateVipPoolsConfig,
	settings.SSLCertificatesSettingName:                        validateSSLCertificates,
	settings.SSLParametersName:                                 validateSSLParameters,
	settings.ContainerdRegistrySettingName:                     validateContainerdRegistry,
	settings.DefaultVMTerminationGracePeriodSecondsSettingName: validateDefaultVMTerminationGracePeriodSeconds,
	settings.NTPServersSettingName:                             validateNTPServers,
	settings.AutoRotateRKE2CertsSettingName:                    validateAutoRotateRKE2Certs,
	settings.KubeconfigDefaultTokenTTLMinutesSettingName:       validateKubeConfigTTLSetting,
	settings.AdditionalGuestMemoryOverheadRatioName:            validateAdditionalGuestMemoryOverheadRatio,
	settings.MaxHotplugRatioSettingName:                        validateMaxHotplugRatio,
	settings.LHIMResourcesSettingName:                          validateLHIMResources,
	settings.LonghornV2DataEngineMemorySizeSettingName:         validateLonghornV2DataEngineMemorySize,
	settings.MaintenanceModeDrainTimeoutSettingName:            validateMaintenanceModeDrainTimeout,
	settings.PersistentReservationEnabledSettingName:           validatePersistentReservationEnabled,
}

type validateSettingUpdateFunc func(request *types.Request, oldSetting *v1beta1.Setting, newSetting *v1beta1.Setting) error

var validateSettingUpdateFuncs = map[string]validateSettingUpdateFunc{
	settings.VMForceResetPolicySettingName:                     validateUpdateVMForceResetPolicy,
	settings.SupportBundleImageName:                            validateUpdateSupportBundleImage,
	settings.SupportBundleTimeoutSettingName:                   validateUpdateSupportBundleTimeout,
	settings.SupportBundleExpirationSettingName:                validateUpdateSupportBundle,
	settings.SupportBundleNodeCollectionTimeoutName:            validateUpdateSupportBundleNodeCollectionTimeout,
	settings.SupportBundleFileNameSettingName:                  validateUpdateSupportBundleFileName,
	settings.OvercommitConfigSettingName:                       validateUpdateOvercommitConfig,
	settings.VipPoolsConfigSettingName:                         validateUpdateVipPoolsConfig,
	settings.SSLCertificatesSettingName:                        validateUpdateSSLCertificates,
	settings.SSLParametersName:                                 validateUpdateSSLParameters,
	settings.ContainerdRegistrySettingName:                     validateUpdateContainerdRegistry,
	settings.DefaultVMTerminationGracePeriodSecondsSettingName: validateUpdateDefaultVMTerminationGracePeriodSeconds,
	settings.NTPServersSettingName:                             validateUpdateNTPServers,
	settings.AutoRotateRKE2CertsSettingName:                    validateUpdateAutoRotateRKE2Certs,
	settings.KubeconfigDefaultTokenTTLMinutesSettingName:       validateUpdateKubeConfigTTLSetting,
	settings.AdditionalGuestMemoryOverheadRatioName:            validateUpdateAdditionalGuestMemoryOverheadRatio,
	settings.MaxHotplugRatioSettingName:                        validateUpdateMaxHotplugRatio,
	settings.LonghornV2DataEngineMemorySizeSettingName:         validateUpdateLonghornV2DataEngineMemorySize,
	settings.MaintenanceModeDrainTimeoutSettingName:            validateUpdateMaintenanceModeDrainTimeout,
}

type validateSettingDeleteFunc func(setting *v1beta1.Setting) error

var validateSettingDeleteFuncs = make(map[string]validateSettingDeleteFunc)

func NewValidator(
	settingCache ctlv1beta1.SettingCache,
	nodeCache ctlcorev1.NodeCache,
	vmBackupCache ctlv1beta1.VirtualMachineBackupCache,
	snapshotClassCache ctlsnapshotv1.VolumeSnapshotClassCache,
	vmRestoreCache ctlv1beta1.VirtualMachineRestoreCache,
	vmCache ctlkubevirtv1.VirtualMachineCache,
	vmiCache ctlkubevirtv1.VirtualMachineInstanceCache,
	vmimCache ctlkubevirtv1.VirtualMachineInstanceMigrationCache,
	featureCache mgmtv3.FeatureCache,
	lhVolumeCache ctllhv1b2.VolumeCache,
	pvcCache ctlcorev1.PersistentVolumeClaimCache,
	cnCache ctlnetworkv1.ClusterNetworkCache,
	vcCache ctlnetworkv1.VlanConfigCache,
	vsCache ctlnetworkv1.VlanStatusCache,
	lhNodeCache ctllhv1b2.NodeCache,
	secretCache ctlcorev1.SecretCache,
	nadCache ctlcniv1.NetworkAttachmentDefinitionCache,
	hncCache ctlnetworkv1.HostNetworkConfigCache,
	ipPoolCache ctlwhereaboutsv1.IPPoolCache,
) types.Validator {
	validator := &settingValidator{
		settingCache:       settingCache,
		nodeCache:          nodeCache,
		vmBackupCache:      vmBackupCache,
		snapshotClassCache: snapshotClassCache,
		vmRestoreCache:     vmRestoreCache,
		vmCache:            vmCache,
		vmiCache:           vmiCache,
		vmimCache:          vmimCache,
		featureCache:       featureCache,
		lhVolumeCache:      lhVolumeCache,
		pvcCache:           pvcCache,
		cnCache:            cnCache,
		vcCache:            vcCache,
		vsCache:            vsCache,
		lhNodeCache:        lhNodeCache,
		secretCache:        secretCache,
		nadCache:           nadCache,
		hncCache:           hncCache,
		ipPoolCache:        ipPoolCache,
		vmbr:               common.NewVMBackupReader(),
		vmrr:               restorecommon.NewVMRestoreReader(),
	}

	validateSettingFuncs[settings.ThirdPartyBackupConfigSettingName] = validator.checkConfigCreate
	validateSettingUpdateFuncs[settings.ThirdPartyBackupConfigSettingName] = validator.checkConfigUpdate
	validateSettingDeleteFuncs[settings.ThirdPartyBackupConfigSettingName] = validator.checkConfigDelete
	validateSettingFuncs[settings.BackupTargetSettingName] = validator.validateBackupSetting
	validateSettingFuncs[settings.VolumeSnapshotClassSettingName] = validator.validateVolumeSnapshotClass
	validateSettingUpdateFuncs[settings.BackupTargetSettingName] = validator.validateUpdateBackupTarget
	validateSettingUpdateFuncs[settings.VolumeSnapshotClassSettingName] = validator.validateUpdateVolumeSnapshotClass

	validateSettingFuncs[settings.StorageNetworkName] = validator.validateStorageNetwork
	validateSettingUpdateFuncs[settings.StorageNetworkName] = validator.validateUpdateStorageNetwork
	validateSettingDeleteFuncs[settings.StorageNetworkName] = validator.validateDeleteStorageNetwork

	validateSettingFuncs[settings.RWXNetworkSettingName] = validator.validateRWXNetwork
	validateSettingUpdateFuncs[settings.RWXNetworkSettingName] = validator.validateUpdateRWXNetwork
	validateSettingDeleteFuncs[settings.RWXNetworkSettingName] = validator.validateDeleteRWXNetwork

	validateSettingFuncs[settings.VMMigrationNetworkSettingName] = validator.validateVMMigrationNetwork
	validateSettingUpdateFuncs[settings.VMMigrationNetworkSettingName] = validator.validateUpdateVMMigrationNetwork
	validateSettingDeleteFuncs[settings.VMMigrationNetworkSettingName] = validator.validateDeleteVMMigrationNetwork

	validateSettingFuncs[settings.HTTPProxySettingName] = validator.validateHTTPProxy
	validateSettingUpdateFuncs[settings.HTTPProxySettingName] = validator.validateUpdateHTTPProxy

	validateSettingFuncs[settings.UpgradeConfigSettingName] = validator.validateUpgradeConfig
	validateSettingUpdateFuncs[settings.UpgradeConfigSettingName] = validator.validateUpdateUpgradeConfig

	validateSettingUpdateFuncs[settings.LonghornV2DataEngineSettingName] = validator.validateUpdateLonghornV2DataEngine

	validateSettingFuncs[settings.RancherClusterSettingName] = validator.validateRancherCluster
	validateSettingUpdateFuncs[settings.RancherClusterSettingName] = validator.validateUpdateRancherCluster

	validateSettingFuncs[settings.KubeVirtMigrationSettingName] = validator.validateKubeVirtMigration
	validateSettingUpdateFuncs[settings.KubeVirtMigrationSettingName] = validator.validateUpdateKubeVirtMigration
	validateSettingUpdateFuncs[settings.PersistentReservationEnabledSettingName] = validator.validateUpdatePersistentReservationEnabled

	validateSettingDeleteFuncs[settings.ClusterPodSecurityStandardSettingName] = validator.validateDeleteClusterPodSecurityStandard

	validateSettingUpdateFuncs[settings.LHIMResourcesSettingName] = validator.validateUpdateLHIMResources
	validateSettingDeleteFuncs[settings.LHIMResourcesSettingName] = validator.validateDeleteLHIMResources

	validateSettingUpdateFuncs[settings.TraefikDefaultTLSOptionsSettingName] = validateTraefikDefaultTLSOptionsUpdate
	validateSettingFuncs[settings.TraefikDefaultTLSOptionsSettingName] = validateTraefikDefaultTLSOptions
	return validator
}

type settingValidator struct {
	types.DefaultValidator

	settingCache       ctlv1beta1.SettingCache
	nodeCache          ctlcorev1.NodeCache
	vmBackupCache      ctlv1beta1.VirtualMachineBackupCache
	snapshotClassCache ctlsnapshotv1.VolumeSnapshotClassCache
	vmRestoreCache     ctlv1beta1.VirtualMachineRestoreCache
	vmCache            ctlkubevirtv1.VirtualMachineCache
	vmiCache           ctlkubevirtv1.VirtualMachineInstanceCache
	vmimCache          ctlkubevirtv1.VirtualMachineInstanceMigrationCache
	featureCache       mgmtv3.FeatureCache
	lhVolumeCache      ctllhv1b2.VolumeCache
	pvcCache           ctlcorev1.PersistentVolumeClaimCache
	cnCache            ctlnetworkv1.ClusterNetworkCache
	vcCache            ctlnetworkv1.VlanConfigCache
	vsCache            ctlnetworkv1.VlanStatusCache
	lhNodeCache        ctllhv1b2.NodeCache
	secretCache        ctlcorev1.SecretCache
	nadCache           ctlcniv1.NetworkAttachmentDefinitionCache
	hncCache           ctlnetworkv1.HostNetworkConfigCache
	ipPoolCache        ctlwhereaboutsv1.IPPoolCache
	vmbr               common.VMBackupReader
	vmrr               restorecommon.VMRestoreReader
}

func (v *settingValidator) Resource() types.Resource {
	return types.Resource{
		Names:      []string{v1beta1.SettingResourceName},
		Scope:      admissionregv1.ClusterScope,
		APIGroup:   v1beta1.SchemeGroupVersion.Group,
		APIVersion: v1beta1.SchemeGroupVersion.Version,
		ObjectType: &v1beta1.Setting{},
		OperationTypes: []admissionregv1.OperationType{
			admissionregv1.Create,
			admissionregv1.Update,
			admissionregv1.Delete,
		},
	}
}

func (v *settingValidator) Create(request *types.Request, newObj runtime.Object) error {
	return validateSetting(request, newObj)
}

func (v *settingValidator) Update(request *types.Request, oldObj runtime.Object, newObj runtime.Object) error {
	return validateUpdateSetting(request, oldObj, newObj)
}

func (v *settingValidator) Delete(_ *types.Request, oldObj runtime.Object) error {
	return validateDeleteSetting(oldObj)
}

func validateSetting(request *types.Request, newObj runtime.Object) error {
	setting := newObj.(*v1beta1.Setting)
	if setting.Name == settings.BackupTargetSettingName {
		if err := checkReadyAnnotation(request, &v1beta1.Setting{}, setting); err != nil {
			return err
		}
	}

	if validateFunc, ok := validateSettingFuncs[setting.Name]; ok {
		return validateFunc(setting)
	}

	return nil
}

func validateUpdateSetting(request *types.Request, oldObj runtime.Object, newObj runtime.Object) error {
	oldSetting := oldObj.(*v1beta1.Setting)
	newSetting := newObj.(*v1beta1.Setting)

	if validateUpdateFunc, ok := validateSettingUpdateFuncs[newSetting.Name]; ok {
		return validateUpdateFunc(request, oldSetting, newSetting)
	}

	return nil
}

func validateDeleteSetting(oldObj runtime.Object) error {
	setting := oldObj.(*v1beta1.Setting)

	if validateDeleteFunc, ok := validateSettingDeleteFuncs[setting.Name]; ok {
		return validateDeleteFunc(setting)
	}

	return nil
}

func validateHTTPProxyHelper(value string, nodes []*corev1.Node) error {
	if value == "" {
		return nil
	}

	httpProxyConfig := &util.HTTPProxyConfig{}
	if err := json.Unmarshal([]byte(value), httpProxyConfig); err != nil {
		return err
	}

	// Make sure the node's IP addresses are set in `NoProxy` if `HTTPProxy`
	// or `HTTPSProxy` are configured. These IP addresses can be specified
	// individually or via CIDR address.
	if httpProxyConfig.HTTPProxy != "" || httpProxyConfig.HTTPSProxy != "" {
		err := validateNoProxy(httpProxyConfig.NoProxy, nodes)
		if err != nil {
			return err
		}
	}
	return nil
}

func (v *settingValidator) validateHTTPProxy(setting *v1beta1.Setting) error {
	nodes, err := v.nodeCache.List(labels.Everything())
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if setting.Default != "{}" {
		if err := validateHTTPProxyHelper(setting.Default, nodes); err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
		}
	}

	// Validate the value only if it is not the default value.
	if setting.Value != setting.Default {
		if err := validateHTTPProxyHelper(setting.Value, nodes); err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordValue)
		}
	}
	return nil
}

func (v *settingValidator) validateUpdateHTTPProxy(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return v.validateHTTPProxy(newSetting)
}

// validateNoProxy Make sure the node's IP addresses is set in 'noProxy'.
// These IP addresses can be specified individually or via CIDR address.
// The function returns a `AdmitError` error if the node's IP addresses
// are not set in 'noProxy', otherwise `nil`.
func validateNoProxy(noProxy string, nodes []*corev1.Node) error {
	foundMap := make(map[string]bool)
	// 1. Get the list of node IP addresses.
	var nodeIPs []net.IP
	for _, node := range nodes {
		for _, nodeAddress := range node.Status.Addresses {
			if nodeAddress.Type == corev1.NodeInternalIP {
				nodeIP := net.ParseIP(nodeAddress.Address)
				if nodeIP != nil {
					nodeIPs = append(nodeIPs, nodeIP)
					foundMap[nodeIP.String()] = false
				}
			}
		}
	}
	// 2. Check if the node's IP addresses are set in 'noProxy'.
	noProxyParts := ds.SliceMapFunc(strings.Split(noProxy, ","),
		func(v string, _ int) string { return strings.TrimSpace(v) })
	for _, part := range noProxyParts {
		_, ipNet, err := net.ParseCIDR(part)
		if ipNet != nil && err == nil {
			for _, nodeIP := range nodeIPs {
				if ipNet.Contains(nodeIP) {
					foundMap[nodeIP.String()] = true
				}
			}
		} else {
			ip := net.ParseIP(part)
			if ip != nil {
				if slices.ContainsFunc(nodeIPs, func(v net.IP) bool { return v.Equal(ip) }) {
					foundMap[ip.String()] = true
				}
			}
		}
	}
	if slices.Index(ds.MapValues(foundMap), false) != -1 {
		missedNodes := ds.MapFilterFunc(foundMap, func(v bool, _ string) bool { return !v })
		missedIPs := ds.MapKeys(missedNodes)
		slices.Sort(missedIPs)
		msg := fmt.Sprintf("noProxy should contain the node's IP addresses or CIDR. The node(s) %s are not covered.", strings.Join(missedIPs, ", "))
		return werror.NewInvalidError(msg, settings.KeywordValue)
	}

	return nil
}

func validateOvercommitConfigHelper(field, value string) error {
	if value == "" {
		return nil
	}
	overcommit := &settings.Overcommit{}
	if err := json.Unmarshal([]byte(value), overcommit); err != nil {
		return werror.NewInvalidError(fmt.Sprintf("Invalid JSON: %s", value), field)
	}
	emit := func(percentage int, field string) error {
		msg := fmt.Sprintf("Cannot undercommit. Should be greater than or equal to 100 but got %d", percentage)
		return werror.NewInvalidError(msg, field)
	}
	if overcommit.CPU < 100 {
		return emit(overcommit.CPU, "cpu")
	}
	if overcommit.Memory < 100 {
		return emit(overcommit.Memory, "memory")
	}
	if overcommit.Storage < 100 {
		return emit(overcommit.Storage, "storage")
	}
	return nil
}

func validateOvercommitConfig(setting *v1beta1.Setting) error {
	if err := validateOvercommitConfigHelper(settings.KeywordDefault, setting.Default); err != nil {
		return err
	}

	return validateOvercommitConfigHelper(settings.KeywordValue, setting.Value)
}

func validateUpdateOvercommitConfig(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateOvercommitConfig(newSetting)
}

func validateVMForceResetPolicyHelper(value string) error {
	if value == "" {
		return nil
	}

	if _, err := settings.DecodeVMForceResetPolicy(value); err != nil {
		return err
	}

	return nil
}

func validateVMForceResetPolicy(setting *v1beta1.Setting) error {
	if err := validateVMForceResetPolicyHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateVMForceResetPolicyHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}

	return nil
}

func validateUpdateVMForceResetPolicy(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateVMForceResetPolicy(newSetting)
}

func (v *settingValidator) validateBackupTargetFields(target *settings.BackupTarget) error {
	switch target.Type {
	case settings.S3BackupType:
		return checkS3Fields(target)
	case settings.NFSBackupType:
		return checkNFSFields(target)
	default:
		return werror.NewInvalidError("Invalid backup target type", settings.KeywordValue)
	}
}

func checkS3Fields(target *settings.BackupTarget) error {
	if target.SecretAccessKey == "" || target.AccessKeyID == "" {
		return werror.NewInvalidError("S3 backup target should have access key and access key id", settings.KeywordValue)
	}
	if target.BucketName == "" || target.BucketRegion == "" {
		return werror.NewInvalidError("S3 backup target should have bucket name and region ", settings.KeywordValue)
	}
	return nil
}

func checkNFSFields(target *settings.BackupTarget) error {
	if target.KopiaGCEnabled {
		return werror.NewInvalidError("Kopia GC is supported only for S3 backup targets", settings.KeywordValue)
	}
	if target.Endpoint == "" {
		return werror.NewInvalidError("NFS backup target should have endpoint", settings.KeywordValue)
	}
	if target.SecretAccessKey != "" || target.AccessKeyID != "" {
		return werror.NewInvalidError("NFS backup target should not have access key or access key id", settings.KeywordValue)
	}
	if target.BucketName != "" || target.BucketRegion != "" {
		return werror.NewInvalidError("NFS backup target should not have bucket name or region", settings.KeywordValue)
	}
	return nil
}

// Every user S3 update requires both AWS keys, bucket and region, including rotation.
// Missing S3 fields are rejected.
//
// These tables cover Restic/Kopia repository passwords. Password input means
// thirdPartyRepositoryPassword; both stored passwords are RESTIC_PASSWORD and
// KOPIA_PASSWORD in the shared Secret. ID means repository ID compared with the
// Secret's REPOSITORY_ID.
//
// Third-party backups enabled (S3 with thirdPartyBackupEnabled=true):
//
//	| User action                                      | Result                                            |
//	| ------------------------------------------------ | ------------------------------------------------- |
//	| Enable or update without a password              | Reject, even if the Secret already has passwords  |
//	| Supply a password; no stored repository ID       | Save the ID and both passwords                    |
//	| Same ID; input matches both stored passwords     | Accept and keep that password                     |
//	| Same ID; both stored passwords are empty         | Accept and initialize both passwords              |
//	| Same ID; input differs from a stored password    | Reject                                            |
//	| Same ID; one password missing or pair mismatched | Reject                                            |
//	| Different repository; supply a password          | Save the new ID and both passwords                |
//
// Disabling, resetting, switching to NFS, and controller masking:
//
//	| User/controller action                           | Result                                            |
//	| ------------------------------------------------ | ------------------------------------------------- |
//	| Disable third-party backups; omit password       | Clear both passwords; keep S3 target, keys and ID |
//	| Disable third-party backups; supply any password | Reject, even if it matches the stored passwords   |
//	| Reset the backup target to default               | Clear target credentials, ID and both passwords   |
//	| Switch to NFS; third-party off, password empty   | Clear S3 credentials, ID and both passwords       |
//	| Controller clears AWS keys and password input    | Allow; keep stored passwords when enabled         |
//
// Accepted user changes still require idle backups/restores and a reachable target.
// Repository changes are rejected while Restic/Kopia backups refer to another target.
// Default reset skips the connection and repository-reference checks.
//
// Metadata/status-only updates need no credentials. After saving credentials to the
// Secret, the controller clears their inputs from the Setting. This cleanup requires
// the authenticated controller and unchanged target options; it does not clear the
// Secret's passwords for an enabled target.
func (v *settingValidator) validateUpdateBackupTarget(
	request *types.Request,
	oldSetting *v1beta1.Setting,
	newSetting *v1beta1.Setting,
) error {
	if err := checkReadyAnnotation(request, oldSetting, newSetting); err != nil {
		return err
	}
	target, err := decodeBackupTarget(newSetting)
	if err != nil {
		return err
	}
	if oldSetting.Value == newSetting.Value && oldSetting.Default == newSetting.Default {
		return nil
	}
	if isCredentialMasking(request, oldSetting, target) {
		return nil
	}
	if err := v.validateBackupTarget(target); err != nil {
		return err
	}
	if target == nil || target.IsDefaultBackupTarget() {
		return nil
	}
	return v.validateRepositoryTransition(target)
}

func (v *settingValidator) validateRepositoryTransition(target *settings.BackupTarget) error {
	vmBackups, err := v.vmBackupCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("Can't list VM backups, err: %+v", err.Error()))
	}

	for _, vmBackup := range vmBackups {
		backupType := v.vmbr.GetType(vmBackup)
		if !backupType.IsDataMover() {
			continue
		}
		if backuputil.IsBackupTargetSame(v.vmbr.GetBackupTarget(vmBackup), target) {
			continue
		}
		return werror.NewBadRequest(fmt.Sprintf(
			"Can't change the backup target repository while VMBackup %s/%s refers to the current repository",
			v.vmbr.GetNamespace(vmBackup), v.vmbr.GetName(vmBackup)))
	}
	return nil
}

func decodeBackupTarget(setting *v1beta1.Setting) (*settings.BackupTarget, error) {
	target, err := parseTarget(setting.Default, settings.KeywordDefault)
	if err != nil {
		return nil, err
	}
	if target.RepoPassword != "" {
		return nil, werror.NewInvalidError("repository password must only be submitted in value", settings.KeywordDefault)
	}
	if setting.Value == "" {
		return target, nil
	}
	return parseTarget(setting.Value, settings.KeywordValue)
}

func parseTarget(value, field string) (*settings.BackupTarget, error) {
	target, err := settings.DecodeBackupTarget(value)
	if err != nil {
		return nil, werror.NewInvalidError(err.Error(), field)
	}
	return target, nil
}

func (v *settingValidator) validateBackupSetting(setting *v1beta1.Setting) error {
	target, err := decodeBackupTarget(setting)
	if err != nil {
		return err
	}
	return v.validateBackupTarget(target)
}

func (v *settingValidator) validateBackupTarget(target *settings.BackupTarget) error {
	if target == nil {
		return nil
	}
	if target.RefreshIntervalInSeconds < 0 {
		return werror.NewInvalidError("Refresh interval should be greater than or equal to 0", settings.KeywordValue)
	}
	if err := v.checkThirdPartyInput(target); err != nil {
		return err
	}
	logrus.Debugf("validate backup target:%s:%s", target.Type, target.Endpoint)
	if err := v.checkBackupIdle(); err != nil {
		return err
	}
	if target.IsDefaultBackupTarget() {
		return nil
	}
	if err := v.validateBackupTargetFields(target); err != nil {
		return err
	}
	return v.checkTargetConnection(target)
}

func (v *settingValidator) checkBackupIdle() error {
	if err := v.checkBackupsIdle(); err != nil {
		return err
	}
	return v.checkRestoresIdle()
}

func (v *settingValidator) checkBackupsIdle() error {
	vmBackups, err := v.vmBackupCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("Can't list VM backups, err: %+v", err.Error()))
	}
	if hasVMBackupInCreatingOrDeletingProgress(vmBackups, v.vmbr) {
		return werror.NewBadRequest("There is VMBackup in creating or deleting progress")
	}
	return nil
}

func (v *settingValidator) checkRestoresIdle() error {
	vmRestores, err := v.vmRestoreCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("Failed to get the VM restore objects, err: %+v", err.Error()))
	}
	if hasVMRestoreInCreatingOrDeletingProgress(vmRestores) {
		return werror.NewBadRequest("Can't update the backup target. There is a VM either in the process of creating or deleting")
	}
	return nil
}

func (v *settingValidator) checkTargetConnection(target *settings.BackupTarget) error {
	if err := v.configureS3Connection(target); err != nil {
		return err
	}

	// GetBackupStoreDriver tests whether the driver can List objects, so we don't need to do it again here.
	// S3: https://github.com/longhorn/backupstore/blob/56ddc538b85950b02c37432e4854e74f2647ca61/s3/s3.go#L38-L87
	// NFS: https://github.com/longhorn/backupstore/blob/56ddc538b85950b02c37432e4854e74f2647ca61/nfs/nfs.go#L46-L81
	endpoint := backuputil.ConstructEndpoint(target)

	// There might be a goroutine leak if the driver doesn't end properly,
	// Although we can pass ctx, but the underlying driver implementation doesn't support it.
	// So we should be careful when using GetBackupStoreDriver function.
	_, err := util.RunWithTimeoutAndResult(backuputil.ConnectBackupStoreTimeout, func(_ context.Context) (backupstore.BackupStoreDriver, error) {
		return backupstore.GetBackupStoreDriver(endpoint)
	})
	if err != nil {
		return werror.NewInvalidError("failed to connect to backup target, reason: "+err.Error(), settings.KeywordValue)
	}

	return nil
}

func (v *settingValidator) configureS3Connection(target *settings.BackupTarget) error {
	if target.Type != settings.S3BackupType {
		return nil
	}
	os.Setenv(util.AWSAccessKey, target.AccessKeyID)
	os.Setenv(util.AWSSecretKey, target.SecretAccessKey)
	os.Setenv(util.AWSEndpoints, target.Endpoint)
	return v.customizeTransport()
}

// customizeTransport sets HTTP proxy and trusted CAs in the default HTTP transport.
// The transport used in the library is a one-time cache. Overwrite to update dynamically.
func (v *settingValidator) customizeTransport() error {
	httpProxySetting, err := v.settingCache.Get(settings.HTTPProxySettingName)
	if err != nil {
		return fmt.Errorf("failed to get HTTP proxy setting: %v", err)
	}
	var httpProxyConfig util.HTTPProxyConfig
	if httpProxySetting.Value != "" {
		if err := json.Unmarshal([]byte(httpProxySetting.Value), &httpProxyConfig); err != nil {
			return fmt.Errorf("failed to parse HTTP proxy config: %v", err)
		}
	}
	os.Setenv(util.HTTPProxyEnv, httpProxyConfig.HTTPProxy)
	os.Setenv(util.HTTPSProxyEnv, httpProxyConfig.HTTPSProxy)
	os.Setenv(util.NoProxyEnv, util.AddBuiltInNoProxy(httpProxyConfig.NoProxy))

	caSetting, err := v.settingCache.Get(settings.AdditionalCASettingName)
	if err != nil {
		return fmt.Errorf("failed to get additional CA setting: %v", err)
	}
	if caSetting.Value != "" {
		os.Setenv(util.AWSCERT, caSetting.Value)
		if ok := certs.AppendCertsFromPEM([]byte(caSetting.Value)); !ok {
			return fmt.Errorf("failed to append custom certificates: %v", caSetting.Value)
		}
	}

	customTransport, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		customTransport.Proxy = func(request *http.Request) (*url.URL, error) {
			return httpproxy.FromEnvironment().ProxyFunc()(request.URL)
		}
		customTransport.TLSClientConfig = &tls.Config{
			RootCAs: certs,
		}
	}

	return nil
}

func validateNTPServersHelper(value string) error {
	if value == "" {
		return nil
	}

	logrus.Infof("Prepare to validate NTP servers: %s", value)
	ntpSettings := &util.NTPSettings{}
	if err := json.Unmarshal([]byte(value), ntpSettings); err != nil {
		return fmt.Errorf("failed to parse NTP settings: %v", err)
	}
	if ntpSettings.NTPServers == nil {
		return fmt.Errorf("NTP servers can't be nil")
	}
	logrus.Infof("ntpSettings: %+v", ntpSettings)

	fqdnNameValidator, err := regexp.Compile(FQDNMatchNameRegexString)
	if err != nil {
		return fmt.Errorf("failed to compile fqdnName regexp: %v", err)
	}
	fqdnPatternValidator, err := regexp.Compile(FQDNMatchPatternRegexString)
	if err != nil {
		return fmt.Errorf("failed to compile fqdnPattern regexp: %v", err)
	}
	startWithHTTP, err := regexp.Compile("^https?://.*")
	if err != nil {
		return fmt.Errorf("failed to compile startWithHttp regexp: %v", err)
	}

	for _, server := range ntpSettings.NTPServers {
		if startWithHTTP.MatchString(server) {
			return fmt.Errorf("ntp server %s should not start with http:// or https://", server)
		}
		if !validateNTPServer(server, fqdnNameValidator, fqdnPatternValidator) {
			return fmt.Errorf("invalid NTP server: %s", server)
		}
	}

	duplicates := ds.SliceFindDuplicates(ntpSettings.NTPServers)
	if len(duplicates) > 0 {
		errMsg := fmt.Sprintf("duplicate NTP server: %v", duplicates)
		logrus.Errorf("%s", errMsg)
		return fmt.Errorf("%s", errMsg)
	}

	logrus.Infof("NTP servers validation passed")
	return nil
}

func validateNTPServers(setting *v1beta1.Setting) error {
	if err := validateNTPServersHelper(setting.Default); err != nil {
		log.Errorf(err.Error())
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateNTPServersHelper(setting.Value); err != nil {
		log.Errorf(err.Error())
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateNTPServer(server string, nameValidator, patternValidator *regexp.Regexp) bool {
	if server == "" {
		logrus.Warnf("NTP server should not be empty, just skip")
		return true
	}

	// check IPv4/IPv6 format, or FQDN format
	if validatedIP := net.ParseIP(server); validatedIP == nil {
		if !nameValidator.MatchString(server) || !patternValidator.MatchString(server) {
			return false
		}
	}

	return true
}

func validateUpdateNTPServers(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateNTPServers(newSetting)
}

func validateVipPoolsConfigHelper(value string) error {
	if value == "" {
		return nil
	}

	pools := map[string]string{}
	err := json.Unmarshal([]byte(value), &pools)
	if err != nil {
		return err
	}

	return settingctl.ValidateCIDRs(pools)
}

func validateVipPoolsConfig(setting *v1beta1.Setting) error {
	if err := validateVipPoolsConfigHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateVipPoolsConfigHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateVipPoolsConfig(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateVipPoolsConfig(newSetting)
}

func validateOptionalNonNegativeInteger(value string) error {
	if value == "" {
		return nil
	}

	i, err := webhookUtil.StrictAtoi(value)
	if err != nil {
		return err
	}
	if i < 0 {
		return fmt.Errorf("value can't be negative")
	}
	return nil
}

func validateSupportBundleTimeout(setting *v1beta1.Setting) error {
	if err := validateOptionalNonNegativeInteger(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateOptionalNonNegativeInteger(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateSupportBundleTimeout(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSupportBundleTimeout(newSetting)
}

func validateMaintenanceModeDrainTimeout(setting *v1beta1.Setting) error {
	if err := validateOptionalNonNegativeInteger(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}
	if err := validateOptionalNonNegativeInteger(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateMaintenanceModeDrainTimeout(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateMaintenanceModeDrainTimeout(newSetting)
}

func validateSupportBundleExpirationHelper(value string) error {
	if value == "" {
		return nil
	}

	i, err := webhookUtil.StrictAtoi(value)
	if err != nil {
		return err
	}
	if i < 0 {
		return fmt.Errorf("expiration can't be negative")
	}
	return nil
}

func validateSupportBundleExpiration(setting *v1beta1.Setting) error {
	if err := validateSupportBundleExpirationHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateSupportBundleExpirationHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateSupportBundleNodeCollectionTimeout(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSupportBundleNodeCollectionTimeout(newSetting)
}

func validateSupportBundleNodeCollectionTimeoutHelper(value string) error {
	if value == "" {
		return nil
	}

	i, err := webhookUtil.StrictAtoi(value)
	if err != nil {
		return err
	}
	if i < 0 {
		return fmt.Errorf("node collection timeout can't be negative")
	}
	return nil
}

func validateSupportBundleNodeCollectionTimeout(setting *v1beta1.Setting) error {
	if err := validateSupportBundleNodeCollectionTimeoutHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateSupportBundleNodeCollectionTimeoutHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateSupportBundle(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSupportBundleExpiration(newSetting)
}

// validateSupportBundleFileNameHelper validates that the file name follows RFC 1123 Label Names
// using Kubernetes built-in validation.
func validateSupportBundleFileNameHelper(value string) error {
	if value == "" {
		return nil
	}

	errs := validation.IsDNS1123Label(value)
	if len(errs) > 0 {
		return fmt.Errorf("invalid file name: %s", strings.Join(errs, "; "))
	}

	return nil
}

func validateSupportBundleFileName(setting *v1beta1.Setting) error {
	if err := validateSupportBundleFileNameHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateSupportBundleFileNameHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateSupportBundleFileName(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSupportBundleFileName(newSetting)
}

func validateSSLCertificatesHelper(field, value string) error {
	if value == "" {
		return nil
	}

	sslCertificate := &settings.SSLCertificate{}
	if err := json.Unmarshal([]byte(value), sslCertificate); err != nil {
		return werror.NewInvalidError(err.Error(), field)
	}

	if sslCertificate.CA == "" && sslCertificate.PublicCertificate == "" && sslCertificate.PrivateKey == "" {
		return nil
	}

	if sslCertificate.CA != "" {
		if err := tlsutil.ValidateCABundle([]byte(sslCertificate.CA)); err != nil {
			return werror.NewInvalidError(err.Error(), "ca")
		}
	}

	if err := tlsutil.ValidateServingBundle([]byte(sslCertificate.PublicCertificate)); err != nil {
		return werror.NewInvalidError(err.Error(), "publicCertificate")
	}

	if err := tlsutil.ValidatePrivateKey([]byte(sslCertificate.PrivateKey)); err != nil {
		return werror.NewInvalidError(err.Error(), "privateKey")
	}

	return nil
}

func validateSSLCertificates(setting *v1beta1.Setting) error {
	if err := validateSSLCertificatesHelper(settings.KeywordDefault, setting.Default); err != nil {
		return err
	}
	return validateSSLCertificatesHelper(settings.KeywordValue, setting.Value)
}

func validateUpdateSSLCertificates(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSSLCertificates(newSetting)
}

func validateSSLParametersHelper(field, value string) error {
	if value == "" {
		return nil
	}

	sslParameter := &settings.SSLParameter{}
	if err := json.Unmarshal([]byte(value), sslParameter); err != nil {
		return werror.NewInvalidError(err.Error(), field)
	}

	if sslParameter.Protocols == "" && sslParameter.Ciphers == "" {
		return nil
	}

	if err := validateSSLProtocols(sslParameter); err != nil {
		return werror.NewInvalidError(err.Error(), "protocols")
	}
	return nil
}

func validateSSLParameters(setting *v1beta1.Setting) error {
	if err := validateSSLParametersHelper(settings.KeywordDefault, setting.Default); err != nil {
		return err
	}

	if err := validateSSLParametersHelper(settings.KeywordValue, setting.Value); err != nil {
		return err
	}

	// TODO: Validate ciphers
	// Currently, there's no easy way to actually tell what Ciphers are supported by rke2-ingress-nginx,
	// we need to tell users where to look for ciphers in docs.
	return nil
}

func validateUpdateSSLParameters(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSSLParameters(newSetting)
}

func validateSSLProtocols(param *settings.SSLParameter) error {
	if param.Protocols == "" {
		return nil
	}

	for _, given := range strings.Split(param.Protocols, " ") {
		// Deal with multiple spaces between words e.g. "TLSv1.1    TLSv1.2"
		// ingress-nginx supports this so we also support it
		if len(given) == 0 {
			continue
		}

		if !slice.ContainsString(supportedSSLProtocols, given) {
			return fmt.Errorf("unsupported SSL protocol: %s", given)
		}
	}

	return nil
}

func getSystemCerts() *x509.CertPool {
	certs, _ := x509.SystemCertPool()
	if certs == nil {
		certs = x509.NewCertPool()
	}
	return certs
}

func hasVMBackupInCreatingOrDeletingProgress(vmBackups []*v1beta1.VirtualMachineBackup, vmbr common.VMBackupReader) bool {
	for _, vmBackup := range vmBackups {
		if vmbr.GetDeletionTimestamp(vmBackup) != nil || !vmbr.IsReady(vmBackup) {
			return true
		}
	}
	return false
}

func hasVMRestoreInCreatingOrDeletingProgress(vmRestores []*v1beta1.VirtualMachineRestore) bool {
	for _, vmRestore := range vmRestores {
		if vmRestore.DeletionTimestamp != nil || vmRestore.Status.Complete == nil || !*vmRestore.Status.Complete {
			return true
		}
	}
	return false
}

func validateSupportBundleImageHelper(value string) error {
	if value == "" {
		return nil
	}

	var image settings.Image
	err := json.Unmarshal([]byte(value), &image)
	if err != nil {
		return err
	}
	if image.Repository == "" || image.Tag == "" || image.ImagePullPolicy == "" {
		return fmt.Errorf("image field can't be blank")
	}
	return nil
}

func validateSupportBundleImage(setting *v1beta1.Setting) error {
	if setting.Default != "{}" {
		if err := validateSupportBundleImageHelper(setting.Default); err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
		}
	}
	if err := validateSupportBundleImageHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}

	return nil
}

func validateUpdateSupportBundleImage(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateSupportBundleImage(newSetting)
}

func (v *settingValidator) validateVolumeSnapshotClass(setting *v1beta1.Setting) error {
	if setting.Default != "" {
		_, err := v.snapshotClassCache.Get(setting.Default)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
		}
	}
	if setting.Value != "" {
		_, err := v.snapshotClassCache.Get(setting.Value)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordValue)
		}
	}
	return nil
}

func (v *settingValidator) validateUpdateVolumeSnapshotClass(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return v.validateVolumeSnapshotClass(newSetting)
}

func (v *settingValidator) validateUpdateLonghornV2DataEngine(_ *types.Request, oldSetting, newSetting *v1beta1.Setting) error {
	if oldSetting.Value == newSetting.Value {
		return nil
	}

	// check if any disk is still using for v2 data engine
	if oldSetting.Value == "true" && newSetting.Value == "false" {
		lhnodes, err := v.lhNodeCache.List(util.LonghornSystemNamespaceName, labels.Everything())
		if err != nil {
			return werror.NewInternalError(err.Error())
		}
		for _, node := range lhnodes {
			for _, diskStatus := range node.Status.DiskStatus {
				if diskStatus.Type == lhv1beta2.DiskTypeBlock {
					return werror.NewInvalidError(fmt.Sprintf("Can't disable Longhorn V2 Data Engine, disk %s is still here.", diskStatus.DiskUUID), settings.LonghornV2DataEngineSettingName)
				}
			}
		}
	}

	return nil
}

func validateContainerdRegistryHelper(value string) error {
	if value == "" {
		return nil
	}

	registry := &containerd.Registry{}

	return json.Unmarshal([]byte(value), registry)
}

func validateContainerdRegistry(setting *v1beta1.Setting) error {
	if err := validateContainerdRegistryHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateContainerdRegistryHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateContainerdRegistry(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateContainerdRegistry(newSetting)
}

func (v *settingValidator) validateNetworkHelper(name, value string) (*networkutil.Config, error) {
	if value == "" {
		// harvester will create a default setting with empty value
		return nil, nil
	}

	var config networkutil.Config
	if err := json.Unmarshal([]byte(value), &config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal the setting value %v, %w", value, err)
	}

	commonValidators := []func(*networkutil.Config) error{
		v.checkNetworkVlanValid,
		v.checkNetworkRangeValid,
		v.checkVlanStatusReady,
		v.checkVCSpansAllNodes,
	}

	// IPv4 Family First: reject configurations that supply an IPv6 range without an IPv4 range.
	if config.RangeV6 != "" && config.Range == "" {
		return nil, fmt.Errorf("IPv6-only is not supported; a primary IPv4 range is required (IPv4 Family First)")
	}

	// rangeV6 is only accepted on a cluster that was actually installed with
	// dual-stack (IPv4+IPv6) networking. A single-stack IPv4-only install must
	// only ever accept IPv4 addresses on these network settings.
	if config.RangeV6 != "" {
		dualStack, err := v.isClusterDualStack()
		if err != nil {
			return nil, err
		}
		if !dualStack {
			return nil, fmt.Errorf("rangeV6 is not supported: this cluster was not installed with dual-stack (IPv4+IPv6) networking")
		}
	}

	for _, validate := range commonValidators {
		if err := validate(&config); err != nil {
			return nil, err
		}
	}

	// Validate the IPv6 range and its excludes when dual-stack is configured.
	if config.RangeV6 != "" {
		if err := v.checkNetworkRangeValidV6(&config); err != nil {
			return nil, err
		}
	}

	// validators specific to a setting
	settingValidators := map[string][]func(*networkutil.Config) error{
		settings.StorageNetworkName: {
			v.checkExclusiveVlan,
			v.checkStorageNetworkRangeValid,
		},
		settings.VMMigrationNetworkSettingName: {
			v.checkVMMigrationNetworkRangeValid,
		},
		settings.RWXNetworkSettingName: {
			v.checkRWXNetworkRangeValid,
		},
	}

	if validators, ok := settingValidators[name]; ok {
		for _, validate := range validators {
			if err := validate(&config); err != nil {
				return nil, err
			}
		}
	}

	return &config, nil
}

func (v *settingValidator) getNetworkConfig(settingName string) (*networkutil.Config, error) {
	if settingName != settings.StorageNetworkName &&
		settingName != settings.VMMigrationNetworkSettingName &&
		settingName != settings.RWXNetworkSettingName {
		return nil, nil
	}

	networkConfigSetting, err := v.settingCache.Get(settingName)
	if err != nil {
		// during harvester bootstrap, the setting might not be created yet, return nil in this case
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get %s setting, err: %v", settingName, err)
	}

	effectiveValue := networkConfigSetting.EffectiveValue()
	if effectiveValue == "" {
		return nil, nil
	}

	// rwx-network uses a composite JSON format; extract the inner network config.
	if settingName == settings.RWXNetworkSettingName {
		var rwxConfig settings.RWXNetworkConfig
		if err := json.Unmarshal([]byte(effectiveValue), &rwxConfig); err != nil {
			return nil, fmt.Errorf("failed to unmarshal the %s setting value %v, %w", settingName, effectiveValue, err)
		}
		// When sharing the storage-network, the networks are identical - no overlap possible.
		if rwxConfig.ShareStorageNetwork {
			return nil, nil
		}
		return rwxConfig.Network, nil
	}

	var config networkutil.Config
	if err := json.Unmarshal([]byte(effectiveValue), &config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal the %s setting value %v, %w", settingName, effectiveValue, err)
	}
	return &config, nil
}

func (v *settingValidator) validateStorageNetwork(setting *v1beta1.Setting) error {
	if setting.Name != settings.StorageNetworkName {
		return nil
	}

	var (
		config *networkutil.Config
		err    error
	)
	if config, err = v.validateNetworkHelper(settings.StorageNetworkName, setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if valueConfig, err := v.validateNetworkHelper(settings.StorageNetworkName, setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	} else if valueConfig != nil {
		config = valueConfig
	}

	vmMigrationNetworkConfig, err := v.getNetworkConfig(settings.VMMigrationNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	rwxNetworkConfig, err := v.getNetworkConfig(settings.RWXNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if err = checkNetworkOverlap(settings.StorageNetworkName, config, map[string]*networkutil.Config{
		settings.VMMigrationNetworkSettingName: vmMigrationNetworkConfig,
		settings.RWXNetworkSettingName:         rwxNetworkConfig,
	}); err != nil {
		return werror.NewInvalidError(err.Error(), settings.StorageNetworkName)
	}

	// When a new setting is created, it's value and default are both empty, do not check storage-network usage
	if setting.Value != "" || setting.Default != "" {
		return v.checkStorageNetworkUsage()
	}

	return nil
}

func (v *settingValidator) validateUpdateStorageNetwork(_ *types.Request, oldSetting *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	if newSetting.Name != settings.StorageNetworkName {
		return nil
	}

	// Skip if the `Default` and `Value` fields are not changed. This is the
	// case when the status is updated.
	if oldSetting.Default == newSetting.Default && oldSetting.Value == newSetting.Value {
		return nil
	}

	// Block updates if a previous `storage-network` change is still in
	// progress; except for status updates and resetting the setting to its
	// default value.
	sc := v1beta1.SettingConfigured
	isInProgress := sc.IsFalse(oldSetting) && sc.GetReason(oldSetting) == storagenetwork.ReasonInProgress
	isResetToDefault := newSetting.Value == settings.StorageNetwork.Default &&
		newSetting.Default == settings.StorageNetwork.Default
	if isInProgress && !isResetToDefault {
		return werror.NewConflict(fmt.Sprintf(
			"cannot update the setting %q because it is still being configured (reason: %q, message: %q)",
			settings.StorageNetworkName,
			sc.GetReason(oldSetting),
			sc.GetMessage(oldSetting),
		))
	}

	if err := v.checkStorageNetworkNotLockedByRWX(oldSetting, newSetting); err != nil {
		return err
	}

	var (
		config *networkutil.Config
		err    error
	)
	if config, err = v.validateNetworkHelper(settings.StorageNetworkName, newSetting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if valueConfig, err := v.validateNetworkHelper(settings.StorageNetworkName, newSetting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	} else if valueConfig != nil {
		config = valueConfig
	}

	vmMigrationNetworkConfig, err := v.getNetworkConfig(settings.VMMigrationNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	rwxNetworkConfig, err := v.getNetworkConfig(settings.RWXNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if err = checkNetworkOverlap(settings.StorageNetworkName, config, map[string]*networkutil.Config{
		settings.VMMigrationNetworkSettingName: vmMigrationNetworkConfig,
		settings.RWXNetworkSettingName:         rwxNetworkConfig,
	}); err != nil {
		return werror.NewInvalidError(err.Error(), settings.StorageNetworkName)
	}

	if err := v.checkStorageNetworkNotBlockedByRWX(newSetting); err != nil {
		return err
	}

	return v.checkStorageNetworkUsage()
}

// checkStorageNetworkNotBlockedByRWX returns an error if the new setting would clear the storage
// network while rwx-network is in share mode (share-storage-network=true).
func (v *settingValidator) checkStorageNetworkNotBlockedByRWX(newSetting *v1beta1.Setting) error {
	if newSetting.EffectiveValue() != "" {
		return nil
	}
	isShareStorageNetwork, err := util.IsShareStorageNetwork(v.settingCache)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("failed to determine if %s is in share mode: %v", settings.RWXNetworkSettingName, err))
	}
	if isShareStorageNetwork {
		return werror.NewInvalidError(
			fmt.Sprintf("%s cannot be disabled while %s has share-storage-network=true",
				settings.StorageNetworkName, settings.RWXNetworkSettingName),
			settings.StorageNetworkName,
		)
	}
	return nil
}

func (v *settingValidator) validateDeleteStorageNetwork(_ *v1beta1.Setting) error {
	return werror.NewMethodNotAllowed(fmt.Sprintf("Disallow delete setting name %s", settings.StorageNetworkName))
}

func (v *settingValidator) validateRWXNetwork(setting *v1beta1.Setting) error {
	return v.validateRWXNetworkHelper(setting)
}

func (v *settingValidator) validateUpdateRWXNetwork(request *types.Request, oldSetting *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	if oldSetting.EffectiveValue() == newSetting.EffectiveValue() {
		return nil
	}

	// Internal controller writes (e.g. bootstrap/upgrade init) bypass user-facing
	// validation: volumes may still be attached and the network config may be
	// intentionally omitted (share-storage-network=true with no Network field).
	if request.IsFromController() {
		return nil
	}

	if err := v.checkRWXNotInProgress(oldSetting, newSetting); err != nil {
		return err
	}

	if err := checkRWXNetworkNotLocked(oldSetting, newSetting); err != nil {
		return err
	}

	if err := v.validateRWXNetworkHelper(newSetting); err != nil {
		return err
	}

	if err := v.validateShareFlagTransition(oldSetting, newSetting); err != nil {
		return err
	}

	if err := util.CheckRWXNonMigratableVolumesDetached(v.lhVolumeCache); err != nil {
		return werror.NewInvalidError(err.Error(), settings.RWXNetworkSettingName)
	}

	return nil
}

// checkRWXNotInProgress blocks updates while a previous change is still in
// progress, unless the update is a reset to the default value.
func (v *settingValidator) checkRWXNotInProgress(oldSetting, newSetting *v1beta1.Setting) error {
	sc := v1beta1.SettingConfigured
	if !sc.IsFalse(oldSetting) || sc.GetReason(oldSetting) != storagenetwork.ReasonInProgress {
		return nil
	}
	isResetToDefault := newSetting.Value == settings.RWXNetwork.Default &&
		newSetting.Default == settings.RWXNetwork.Default
	if isResetToDefault {
		return nil
	}
	return werror.NewConflict(fmt.Sprintf(
		"cannot update the setting %q because it is still being configured (reason: %q, message: %q)",
		settings.RWXNetworkSettingName,
		sc.GetReason(oldSetting),
		sc.GetMessage(oldSetting),
	))
}

// validateShareFlagTransition ensures that switching from dedicated to shared
// mode (false -> true) is only allowed when storage-network is already configured.
func (v *settingValidator) validateShareFlagTransition(oldSetting, newSetting *v1beta1.Setting) error {
	var oldConfig, newConfig settings.RWXNetworkConfig
	if oldSetting.EffectiveValue() != "" {
		if err := json.Unmarshal([]byte(oldSetting.EffectiveValue()), &oldConfig); err != nil {
			return werror.NewInvalidError(fmt.Sprintf("failed to parse old %s value: %v", settings.RWXNetworkSettingName, err), settings.KeywordValue)
		}
	}
	if newSetting.EffectiveValue() != "" {
		if err := json.Unmarshal([]byte(newSetting.EffectiveValue()), &newConfig); err != nil {
			return werror.NewInvalidError(fmt.Sprintf("failed to parse new %s value: %v", settings.RWXNetworkSettingName, err), settings.KeywordValue)
		}
	}

	if oldConfig.ShareStorageNetwork || !newConfig.ShareStorageNetwork {
		return nil
	}

	sn, err := v.settingCache.Get(settings.StorageNetworkName)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("failed to get %s setting, err: %v", settings.StorageNetworkName, err))
	}
	if sn.EffectiveValue() == "" {
		return werror.NewInvalidError(fmt.Sprintf("%s is not set", settings.StorageNetworkName), settings.RWXNetworkSettingName)
	}
	return nil
}

// validateRWXNetworkHelper validates the rwx-network composite config.
func (v *settingValidator) validateRWXNetworkHelper(setting *v1beta1.Setting) error {
	if setting == nil || setting.Name != settings.RWXNetworkSettingName {
		return nil
	}

	effectiveValue := setting.EffectiveValue()

	var rwxConfig settings.RWXNetworkConfig
	dec := json.NewDecoder(strings.NewReader(effectiveValue))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rwxConfig); err != nil {
		return werror.NewInvalidError(fmt.Sprintf("invalid JSON for %s: %v", settings.RWXNetworkSettingName, err), settings.KeywordValue)
	}

	if err := v.checkRWXNetwork(&rwxConfig); err != nil {
		return err
	}
	return v.checkRWXReservedRanges(&rwxConfig)
}

func (v *settingValidator) checkRWXNetwork(rwxConfig *settings.RWXNetworkConfig) error {
	if rwxConfig.Network == nil {
		return nil
	}

	networkJSON, err := json.Marshal(rwxConfig.Network)
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("failed to marshal network config: %v", err))
	}

	config, err := v.validateNetworkHelper(settings.RWXNetworkSettingName, string(networkJSON))
	if err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}

	storageNetworkConfig, err := v.getNetworkConfig(settings.StorageNetworkName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	vmMigrationNetworkConfig, err := v.getNetworkConfig(settings.VMMigrationNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if err = checkNetworkOverlap(settings.RWXNetworkSettingName, config, map[string]*networkutil.Config{
		settings.StorageNetworkName:            storageNetworkConfig,
		settings.VMMigrationNetworkSettingName: vmMigrationNetworkConfig,
	}); err != nil {
		return werror.NewInvalidError(err.Error(), settings.RWXNetworkSettingName)
	}

	return nil
}

func (v *settingValidator) validateDeleteRWXNetwork(_ *v1beta1.Setting) error {
	return werror.NewMethodNotAllowed(fmt.Sprintf("Disallow delete setting name %s", settings.RWXNetworkSettingName))
}

func (v *settingValidator) validateVMMigrationNetwork(setting *v1beta1.Setting) error {
	if setting.Name != settings.VMMigrationNetworkSettingName {
		return nil
	}

	vmims, err := v.vmimCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("Failed to list VM Migrations, err: %v", err.Error()))
	}
	for _, vmim := range vmims {
		if vmim.DeletionTimestamp != nil || vmim.Status.MigrationState.Completed {
			continue
		}
		return werror.NewBadRequest("There is a VM Migration in progress, please wait until it is completed before updating the VMMigrationNetwork setting")
	}

	var config *networkutil.Config
	if config, err = v.validateNetworkHelper(settings.VMMigrationNetworkSettingName, setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if valueConfig, err := v.validateNetworkHelper(settings.VMMigrationNetworkSettingName, setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	} else if valueConfig != nil {
		config = valueConfig
	}

	storageNetworkConfig, err := v.getNetworkConfig(settings.StorageNetworkName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	rwxNetworkConfig, err := v.getNetworkConfig(settings.RWXNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if err = checkNetworkOverlap(settings.VMMigrationNetworkSettingName, config, map[string]*networkutil.Config{
		settings.StorageNetworkName:    storageNetworkConfig,
		settings.RWXNetworkSettingName: rwxNetworkConfig,
	}); err != nil {
		return werror.NewInvalidError(err.Error(), settings.VMMigrationNetworkSettingName)
	}

	return nil
}

func (v *settingValidator) validateUpdateVMMigrationNetwork(_ *types.Request, oldSetting *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	if newSetting.Name != settings.VMMigrationNetworkSettingName {
		return nil
	}

	if oldSetting.Default == newSetting.Default && oldSetting.Value == newSetting.Value {
		return nil
	}

	var (
		config *networkutil.Config
		err    error
	)
	if config, err = v.validateNetworkHelper(settings.VMMigrationNetworkSettingName, newSetting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if valueConfig, err := v.validateNetworkHelper(settings.VMMigrationNetworkSettingName, newSetting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	} else if valueConfig != nil {
		config = valueConfig
	}

	storageNetworkConfig, err := v.getNetworkConfig(settings.StorageNetworkName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	rwxNetworkConfig, err := v.getNetworkConfig(settings.RWXNetworkSettingName)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	if err = checkNetworkOverlap(settings.VMMigrationNetworkSettingName, config, map[string]*networkutil.Config{
		settings.StorageNetworkName:    storageNetworkConfig,
		settings.RWXNetworkSettingName: rwxNetworkConfig,
	}); err != nil {
		return werror.NewInvalidError(err.Error(), settings.VMMigrationNetworkSettingName)
	}

	return nil
}

func (v *settingValidator) validateDeleteVMMigrationNetwork(_ *v1beta1.Setting) error {
	return werror.NewMethodNotAllowed(fmt.Sprintf("Disallow delete setting name %s", settings.VMMigrationNetworkSettingName))
}

func (v *settingValidator) findVolumesByLabelAppName(namespace string, labelAppNameValue string) ([]string, error) {
	volumes := make([]string, 0)
	sets := labels.Set{
		labelAppNameKey: labelAppNameValue,
	}

	pvcs, err := v.pvcCache.List(namespace, sets.AsSelector())
	if err != nil {
		return nil, err
	}

	for _, pvc := range pvcs {
		if pvc.Spec.VolumeName == "" {
			continue
		}
		logrus.Debugf("Get system volume %v", pvc.Spec.VolumeName)
		volumes = append(volumes, pvc.Spec.VolumeName)
	}

	return volumes, nil
}

type getVolumesFunc func() ([]string, error)

func (v *settingValidator) getPrometheusVolumes() ([]string, error) {
	return v.findVolumesByLabelAppName(util.CattleMonitoringSystemNamespace, labelAppNameValuePrometheus)
}

func (v *settingValidator) getAlertManagerVolumes() ([]string, error) {
	return v.findVolumesByLabelAppName(util.CattleMonitoringSystemNamespace, labelAppNameValueAlertManager)
}

func (v *settingValidator) getGrafanaVolumes() ([]string, error) {
	return v.findVolumesByLabelAppName(util.CattleMonitoringSystemNamespace, labelAppNameValueGrafana)
}

func (v *settingValidator) getVMImportControllerVolumes() ([]string, error) {
	return v.findVolumesByLabelAppName(util.HarvesterSystemNamespaceName, labelAppNameValueImportController)
}

func (v *settingValidator) getSystemVolumes() (map[string]struct{}, error) {
	getVolumeFuncs := []getVolumesFunc{
		v.getPrometheusVolumes,
		v.getAlertManagerVolumes,
		v.getGrafanaVolumes,
		v.getVMImportControllerVolumes,
	}

	systemVolumes := make(map[string]struct{})
	for _, f := range getVolumeFuncs {
		volumes, err := f()
		if err != nil {
			return nil, err
		}

		for _, volume := range volumes {
			systemVolumes[volume] = struct{}{}
		}
	}

	return systemVolumes, nil
}

func (v *settingValidator) checkOnlineVolume() error {
	systemVolumes, err := v.getSystemVolumes()
	if err != nil {
		logrus.Errorf("getSystemVolumes err %v", err)
		return err
	}

	volumes, err := v.lhVolumeCache.List(util.LonghornSystemNamespaceName, labels.Everything())
	if err != nil {
		logrus.Errorf("list longhorn volumes err %v", err)
		return err
	}

	for _, volume := range volumes {
		if _, found := systemVolumes[volume.Name]; found {
			continue
		}
		if volume.Status.State == lhv1beta2.VolumeStateDetached {
			continue
		}

		logrus.Errorf("volume %v in state %v", volume.Name, volume.Status.State)
		return fmt.Errorf("please stop all workloads before configuring the storage-network setting")
	}

	return nil
}

func (v *settingValidator) checkStorageNetworkUsage() error {
	// check all VM are stopped, there is no VMI
	vms, err := v.vmCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return err
	}

	for _, vm := range vms {
		isStopped, err := vmUtil.IsVMStopped(vm, v.vmiCache)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordValue)
		}

		if !isStopped {
			return werror.NewInvalidError("Please stop all VMs before configuring the storage-network setting", settings.KeywordValue)
		}
	}

	if err := v.checkOnlineVolume(); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}

	return nil
}

func (v *settingValidator) checkVlanStatusReady(config *networkutil.Config) error {
	//mgmt cluster
	if config.ClusterNetwork == mgmtClusterNetwork {
		return nil
	}

	_, err := v.cnCache.Get(config.ClusterNetwork)
	if err != nil {
		return fmt.Errorf("cluster network %s not found because %v", config.ClusterNetwork, err)
	}

	vsList, err := v.vsCache.List(labels.Set{
		utils.KeyClusterNetworkLabel: config.ClusterNetwork,
	}.AsSelector())
	if err != nil {
		return err
	}

	if len(vsList) == 0 {
		return fmt.Errorf("vlan status not present for cluster network %s", config.ClusterNetwork)
	}

	for _, vs := range vsList {
		if networkv1.Ready.IsFalse(vs.Status) {
			return fmt.Errorf("vs %s status is not Ready", vs.Name)
		}
	}

	return nil
}

func getMatchNodes(vc *networkv1.VlanConfig) ([]string, error) {
	var matchedNodes []string
	//skip not ready vlan configs because they will not be applied to any nodes, and if there is at least one ready vlan config spanning all nodes, the network will work fine
	if vc.Annotations == nil || vc.Annotations[utils.KeyMatchedNodes] == "" || vc.Annotations[utils.KeyMatchedNodes] == "[]" {
		return matchedNodes, nil
	}

	if err := json.Unmarshal([]byte(vc.Annotations[utils.KeyMatchedNodes]), &matchedNodes); err != nil {
		return nil, err
	}

	return matchedNodes, nil
}

func (v *settingValidator) checkVCSpansAllNodes(config *networkutil.Config) error {
	//mgmt cluster
	if config.ClusterNetwork == mgmtClusterNetwork {
		return nil
	}

	matchedNodes := mapset.NewSet[string]()

	vcs, err := v.vcCache.List(labels.Set{
		utils.KeyClusterNetworkLabel: config.ClusterNetwork,
	}.AsSelector())
	if err != nil {
		return err
	}

	if len(vcs) == 0 {
		return fmt.Errorf("vlan config not present for cluster network %s", config.ClusterNetwork)
	}

	//There will be atleast 1 vlanconfig with non-empty matched nodes, else it will be caught by checkVlanStatusReady (len(vsList) will be 0 if there is no vlanconfig)
	for _, vc := range vcs {
		vnodes, err := getMatchNodes(vc)
		if err != nil {
			return err
		}
		matchedNodes.Append(vnodes...)
	}

	nodes, err := v.nodeCache.List(labels.Everything())
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	//check if vlanconfig contains all the nodes in the cluster
	for _, node := range nodes {
		//skip witness nodes which do not run LH Pods
		if util.IsWitnessNodeWithoutPromotionStatus(node) {
			continue
		}

		if !matchedNodes.Contains(node.Name) {
			return fmt.Errorf("vlanconfig does not span %s", node.Name)
		}
	}

	return nil
}

func (v *settingValidator) checkExclusiveVlan(storageConfig *networkutil.Config) error {
	if !storageConfig.ExclusiveVlan {
		return nil
	}

	//exclusive vlan cannot be untagged or default vlan.
	if storageConfig.ExclusiveVlan && (storageConfig.Vlan == util.UntaggedVlan || storageConfig.Vlan == util.DefaultVlan) {
		return fmt.Errorf("exclusive vlan cannot be enabled for vlan %d", storageConfig.Vlan)
	}

	nads, err := v.nadCache.List(corev1.NamespaceAll, labels.Everything())
	if err != nil {
		return err
	}

	for _, nad := range nads {
		//skip storage network or overlay NADs
		if util.IsStorageNetworkNad(nad) || util.IsNetworkTypeOverlay(nad) {
			continue
		}

		nadConf, err := util.DecodeNadConfigToNetConf(nad)
		if err != nil {
			return err
		}

		if nadConf.HasTrunkVlanID(storageConfig.Vlan) || nadConf.IsVMNetworkVlan(storageConfig.Vlan) {
			return fmt.Errorf("storage network cannot use the same vlan %d as VM Network vlan as exclusive vlan is enabled", storageConfig.Vlan)
		}
	}

	return nil
}

func (v *settingValidator) checkNetworkVlanValid(config *networkutil.Config) error {
	if config.Vlan > 4094 {
		return fmt.Errorf("the valid value range for VLAN IDs is 0 to 4094")
	}

	if config.Vlan <= 1 && config.ClusterNetwork == mgmtClusterNetwork {
		return fmt.Errorf("network with vlan id %d not allowed on %s cluster", config.Vlan, config.ClusterNetwork)
	}

	return nil
}

func isOverlap(IP1 string, IP2 string) (bool, error) {
	if IP1 == "" || IP2 == "" {
		return false, nil
	}

	Prefix1, err := netip.ParsePrefix(IP1)
	if err != nil {
		return false, err
	}

	Prefix2, err := netip.ParsePrefix(IP2)
	if err != nil {
		return false, err
	}

	if Prefix1.Overlaps(Prefix2) {
		return true, nil
	}

	return false, nil
}

func validateIncludeExcludeRanges(config *networkutil.Config, includePrefixLen int) error {
	IP1 := ""

	for _, excludeIP := range config.Exclude {
		_, network, err := net.ParseCIDR(excludeIP)
		if err != nil {
			return err
		}

		excludePrefixLen, _ := network.Mask.Size()
		if excludePrefixLen < minSNPrefixLength {
			return fmt.Errorf("min supported prefix length for network is %d, exclude Range PrefixLen received %d", minSNPrefixLength, excludePrefixLen)
		}

		//validate if include and exclude overlap
		overlap, err := isOverlap(config.Range, excludeIP)
		if err != nil {
			return err
		}

		if !overlap {
			return fmt.Errorf("exclude range %s do not overlap include range %s", excludeIP, config.Range)
		}

		if excludePrefixLen <= includePrefixLen {
			return fmt.Errorf("exclude Range %s includes include Range %s, no allocatable ip addresses", excludeIP, config.Range)
		}

		IP2 := IP1
		IP1 = excludeIP

		//validate if exclude ranges have overlapping subnets within them
		overlap, err = isOverlap(IP1, IP2)
		if err != nil {
			return err
		}

		if overlap {
			return fmt.Errorf("exclude ranges have overlapping subnets %s %s", IP1, IP2)
		}
	}

	return nil
}

func (v *settingValidator) checkNetworkRangeValid(config *networkutil.Config) error {
	ip, network, err := net.ParseCIDR(config.Range)
	if err != nil {
		return err
	}
	if !network.IP.Equal(ip) {
		return fmt.Errorf("range should be subnet CIDR %v", network)
	}

	if network.IP.To4() == nil {
		return fmt.Errorf("range must be an IPv4 CIDR; use rangeV6 for dual-stack IPv6 (IPv4 Family First)")
	}

	prefixLen, _ := network.Mask.Size()
	if prefixLen < minSNPrefixLength {
		return fmt.Errorf("min supported prefix length for network is %d, include Range PrefixLen received %d", minSNPrefixLength, prefixLen)
	}

	if err = validateIncludeExcludeRanges(config, prefixLen); err != nil {
		return err
	}

	return nil
}

// isClusterDualStack reports whether this cluster was installed with dual-stack
// (IPv4+IPv6) networking. The install-time choice (Install.IPFamilies) is never
// persisted into any cluster-readable object, so a live Node IPv6 address is
// used as the proxy signal instead: a dual-stack install assigns every node an
// IPv6 InternalIP alongside its IPv4 one, while a single-stack IPv4-only
// install never does.
func (v *settingValidator) isClusterDualStack() (bool, error) {
	nodes, err := v.nodeCache.List(labels.Everything())
	if err != nil {
		return false, werror.NewInternalError(err.Error())
	}

	for _, node := range nodes {
		// A node being deleted, or not yet Ready, may report stale or
		// incomplete address information, so it isn't trustworthy evidence
		// of the cluster's install-time IP family choice.
		if node.DeletionTimestamp != nil || !isNodeReady(node) {
			continue
		}
		for _, nodeAddress := range node.Status.Addresses {
			if nodeAddress.Type != corev1.NodeInternalIP {
				continue
			}
			nodeIP := net.ParseIP(nodeAddress.Address)
			if nodeIP != nil && nodeIP.To4() == nil {
				return true, nil
			}
		}
	}
	return false, nil
}

// isNodeReady reports whether the node's NodeReady condition is True.
func isNodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// checkNetworkRangeValidV6 validates the IPv6 range and its allocatable
// rangeV6Start/rangeV6End window. It is called only when config.RangeV6 is
// non-empty. Unlike IPv4, which carves reserved/used addresses out of a
// scarce Range via Exclude, IPv6 address space is abundant enough that the
// administrator instead names one independent, contiguous, allocatable
// window within RangeV6 directly via rangeV6Start/rangeV6End (Whereabouts'
// native range_start/range_end fields) - both are required together.
func (v *settingValidator) checkNetworkRangeValidV6(config *networkutil.Config) error {
	// IPv4 Family First: an IPv4 range must be present whenever an IPv6 range is configured.
	// IPv6-only configurations are not supported.
	if config.Range == "" {
		return fmt.Errorf("IPv6-only is not supported; a primary IPv4 range is required (IPv4 Family First)")
	}
	ip, network, err := net.ParseCIDR(config.RangeV6)
	if err != nil {
		return fmt.Errorf("invalid rangeV6: %w", err)
	}
	if !network.IP.Equal(ip) {
		return fmt.Errorf("rangeV6 must be a subnet CIDR, got host address %v", ip)
	}
	if network.IP.To4() != nil {
		return fmt.Errorf("rangeV6 must be an IPv6 CIDR")
	}

	if config.RangeV6Start == "" || config.RangeV6End == "" {
		return fmt.Errorf("rangeV6Start and rangeV6End are required alongside rangeV6: name one contiguous allocatable window")
	}

	prefix, err := netip.ParsePrefix(config.RangeV6)
	if err != nil {
		return fmt.Errorf("invalid rangeV6: %w", err)
	}
	prefix = prefix.Masked()

	start, err := netip.ParseAddr(config.RangeV6Start)
	if err != nil {
		return fmt.Errorf("invalid rangeV6Start: %w", err)
	}
	end, err := netip.ParseAddr(config.RangeV6End)
	if err != nil {
		return fmt.Errorf("invalid rangeV6End: %w", err)
	}
	if !prefix.Contains(start) {
		return fmt.Errorf("rangeV6Start %s is not within rangeV6 %s", config.RangeV6Start, config.RangeV6)
	}
	if !prefix.Contains(end) {
		return fmt.Errorf("rangeV6End %s is not within rangeV6 %s", config.RangeV6End, config.RangeV6)
	}
	if start.Compare(end) > 0 {
		return fmt.Errorf("rangeV6Start %s must not be after rangeV6End %s", config.RangeV6Start, config.RangeV6End)
	}
	return nil
}

func (v *settingValidator) checkStorageNetworkRangeValid(config *networkutil.Config) error {
	isShared, err := util.IsShareStorageNetwork(v.settingCache)
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	return v.checkStorageNetworkCapacity(config, isShared)
}

func (v *settingValidator) checkStorageNetworkCapacity(config *networkutil.Config, carriesRWX bool) error {
	lhnodes, err := v.lhNodeCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	minAllocatableIPAddrs := 0

	// Formula - https://docs.harvesterhci.io/v1.4/advanced/storagenetwork/
	// Number of Images to download/upload is dynamic, so skipped in the formula calculated.
	for _, lhNode := range lhnodes {
		minAllocatableIPAddrs += 2 + (len(lhNode.Spec.Disks) * 2)
	}

	// In shared mode the storage network also carries RWX traffic, so add
	// 1 IP per non-witness node for the longhorn-csi-plugin DaemonSet.
	if carriesRWX {
		nonWitnessCount, err := v.countNonWitnessNodes()
		if err != nil {
			return err
		}
		minAllocatableIPAddrs += nonWitnessCount
		minAllocatableIPAddrs += rwxExtraIPs // add extra IPs for RWX workloads, as in checkRWXNetworkRangeValid
	}

	var count int
	if config.RangeV6 != "" {
		count, err = webhookUtil.GetUsableIPAddressesCountDualStack(config.Range, config.RangeV6Start, config.RangeV6End, config.Exclude)
	} else {
		count, err = webhookUtil.GetUsableIPAddressesCount(config.Range, config.Exclude)
	}
	if err != nil {
		return err
	}

	if count < minAllocatableIPAddrs {
		return fmt.Errorf("allocatable IP address range is < %d, allocate sufficient range", minAllocatableIPAddrs)
	}

	return nil
}

// checkVMMigrationNetworkRangeValid validates that the usable IP range has at least
// 1 address per non-witness node. Used for VM migration network (1 IP per virt-handler)
func (v *settingValidator) checkVMMigrationNetworkRangeValid(config *networkutil.Config) error {
	nonWitnessCount, err := v.countNonWitnessNodes()
	if err != nil {
		return err
	}

	var count int
	if config.RangeV6 != "" {
		count, err = webhookUtil.GetUsableIPAddressesCountDualStack(config.Range, config.RangeV6Start, config.RangeV6End, config.Exclude)
	} else {
		count, err = webhookUtil.GetUsableIPAddressesCount(config.Range, config.Exclude)
	}
	if err != nil {
		return err
	}

	if count < nonWitnessCount {
		return fmt.Errorf("allocatable IP address range is < %d, allocate sufficient range", nonWitnessCount)
	}

	return nil
}

// checkRWXNetworkRangeValid validates that the usable IP range has at least
// 1 address per longhorn-csi-plugin pod plus rwxExtraIPs extra IPs for RWX workloads.
func (v *settingValidator) checkRWXNetworkRangeValid(config *networkutil.Config) error {
	nonWitnessCount, err := v.countNonWitnessNodes()
	if err != nil {
		return err
	}

	var count int
	if config.RangeV6 != "" {
		count, err = webhookUtil.GetUsableIPAddressesCountDualStack(config.Range, config.RangeV6Start, config.RangeV6End, config.Exclude)
	} else {
		count, err = webhookUtil.GetUsableIPAddressesCount(config.Range, config.Exclude)
	}
	if err != nil {
		return err
	}

	required := nonWitnessCount + rwxExtraIPs
	if count < required {
		return fmt.Errorf("allocatable IP address range is < %d (nodes: %d + %d extra), allocate sufficient range", required, nonWitnessCount, rwxExtraIPs)
	}

	return nil
}

// countNonWitnessNodes returns the number of nodes that are not witness nodes.
func (v *settingValidator) countNonWitnessNodes() (int, error) {
	nodes, err := v.nodeCache.List(labels.Everything())
	if err != nil {
		return 0, werror.NewInternalError(err.Error())
	}
	witnessNodes := 0
	for _, node := range nodes {
		if node.Labels == nil {
			continue
		}
		if _, ok := node.Labels["node-role.harvesterhci.io/witness"]; ok {
			witnessNodes++
		}
	}
	return len(nodes) - witnessNodes, nil
}

// checkNetworkOverlap checks that the c1 config does not have overlapping usable IP addresses
// with any config in the c2 map. Nil configs are skipped, so if a peer setting does not
// exist yet (e.g. during fresh install), its overlap check is safely bypassed.
// When c1 carries a dual-stack config (RangeV6 != ""), IPv4 uses arithmetic prefix
// overlap detection (to avoid enumeration) and IPv6 uses a plain interval overlap
// check on rangeV6Start/rangeV6End; otherwise the existing map-enumeration path
// (IPv4 only) is preserved unchanged.
func checkNetworkOverlap(c1Name string, c1 *networkutil.Config, c2 map[string]*networkutil.Config) error {
	if c1 == nil {
		return nil
	}

	// Dual-stack: IPv4 uses arithmetic prefix overlap detection, IPv6 uses interval overlap.
	if c1.RangeV6 != "" {
		return checkNetworkOverlapWithArithmetic(c1Name, c1, c2)
	}

	// IPv4-only: existing map-enumeration path (unchanged).
	c1UsableIPs, err := webhookUtil.GetUsableIPAddresses(c1.Range, c1.Exclude)
	if err != nil {
		return err
	}

	for name, config := range c2 {
		if config == nil {
			continue
		}
		ips, err := webhookUtil.GetUsableIPAddresses(config.Range, config.Exclude)
		if err != nil {
			return err
		}
		for ip := range c1UsableIPs {
			if _, ok := ips[ip]; ok {
				return fmt.Errorf("%s: the network configuration is overlapped with %s", c1Name, name)
			}
		}
	}
	return nil
}

// checkNetworkOverlapWithArithmetic uses netip prefix arithmetic to detect
// overlapping usable IPv4 addresses (accounting for exclude lists), and
// simple interval overlap for the IPv6 rangeV6Start/rangeV6End window.
func checkNetworkOverlapWithArithmetic(c1Name string, c1 *networkutil.Config, c2 map[string]*networkutil.Config) error {
	for name, config := range c2 {
		if config == nil {
			continue
		}
		if c1.Range != "" && config.Range != "" {
			overlaps, err := checkPrefixOverlap(c1.Range, c1.Exclude, config.Range, config.Exclude)
			if err != nil {
				return err
			}
			if overlaps {
				return fmt.Errorf("%s: the network configuration is overlapped with %s", c1Name, name)
			}
		}
		if c1.RangeV6Start != "" && c1.RangeV6End != "" && config.RangeV6Start != "" && config.RangeV6End != "" {
			overlaps, err := checkV6RangeOverlap(c1.RangeV6Start, c1.RangeV6End, config.RangeV6Start, config.RangeV6End)
			if err != nil {
				return err
			}
			if overlaps {
				return fmt.Errorf("%s: the network configuration is overlapped with %s", c1Name, name)
			}
		}
	}
	return nil
}

// checkPrefixOverlap reports whether the two CIDR ranges have usable IP
// addresses in common after accounting for both sides' exclude lists. The
// bool return is the overlap result; the error return is reserved for
// genuine failures (e.g. an unparsable CIDR), so callers never need to infer
// which case they got from a single error value.
// An overlap is permitted when the intersection of the two ranges is fully
// covered by the union of their exclude ranges.
func checkPrefixOverlap(c1Range string, c1Excludes []string, c2Range string, c2Excludes []string) (bool, error) {
	c1Prefix, err := netip.ParsePrefix(c1Range)
	if err != nil {
		return false, err
	}
	c1Prefix = c1Prefix.Masked()

	c2Prefix, err := netip.ParsePrefix(c2Range)
	if err != nil {
		return false, err
	}
	c2Prefix = c2Prefix.Masked()

	if !c1Prefix.Overlaps(c2Prefix) {
		return false, nil
	}

	// The intersection is the more specific (higher bits) of the two prefixes.
	intersection := c1Prefix
	if c2Prefix.Bits() > c1Prefix.Bits() {
		intersection = c2Prefix
	}

	// Overlap is permitted if the intersection is fully covered by the union
	// of both sides' exclude ranges.
	allExcludes := append(c1Excludes, c2Excludes...)
	if webhookUtil.IsCoveredByPrefixes(intersection, allExcludes) {
		return false, nil
	}

	return true, nil
}

// checkV6RangeOverlap reports whether the two IPv6 windows [c1Start, c1End]
// and [c2Start, c2End] intersect. The bool return is the overlap result; the
// error return is reserved for genuine failures (e.g. an unparsable address).
// Unlike the IPv4 CIDR path, there is no exclude list to reconcile against:
// rangeV6Start/rangeV6End name an independent, contiguous, allocatable window
// directly, so a plain interval-overlap comparison is sufficient.
func checkV6RangeOverlap(c1Start, c1End, c2Start, c2End string) (bool, error) {
	s1, err := netip.ParseAddr(c1Start)
	if err != nil {
		return false, fmt.Errorf("invalid rangeV6Start %q: %w", c1Start, err)
	}
	e1, err := netip.ParseAddr(c1End)
	if err != nil {
		return false, fmt.Errorf("invalid rangeV6End %q: %w", c1End, err)
	}
	s2, err := netip.ParseAddr(c2Start)
	if err != nil {
		return false, fmt.Errorf("invalid rangeV6Start %q: %w", c2Start, err)
	}
	e2, err := netip.ParseAddr(c2End)
	if err != nil {
		return false, fmt.Errorf("invalid rangeV6End %q: %w", c2End, err)
	}

	return s1.Compare(e2) <= 0 && s2.Compare(e1) <= 0, nil
}

func validateDefaultVMTerminationGracePeriodSecondsHelper(value string) error {
	if value == "" {
		return nil
	}

	num, err := webhookUtil.StrictAtoi(value)
	if err != nil {
		return err
	}

	if num < 0 {
		return fmt.Errorf("can't be negative")
	}

	return nil
}

func validateDefaultVMTerminationGracePeriodSeconds(setting *v1beta1.Setting) error {
	if err := validateDefaultVMTerminationGracePeriodSecondsHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateDefaultVMTerminationGracePeriodSecondsHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateDefaultVMTerminationGracePeriodSeconds(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateDefaultVMTerminationGracePeriodSeconds(newSetting)
}

func validateAutoRotateRKE2CertsHelper(value string) error {
	if value == "" {
		return nil
	}

	autoRotateRKE2Certs := &settings.AutoRotateRKE2Certs{}
	if err := json.Unmarshal([]byte(value), autoRotateRKE2Certs); err != nil {
		return err
	}

	if autoRotateRKE2Certs.ExpiringInHours <= 0 {
		return fmt.Errorf("expiringInHours can't be negative or zero")
	}

	largestExpiringInHours := 24*365 - 1
	if autoRotateRKE2Certs.ExpiringInHours > largestExpiringInHours {
		return fmt.Errorf("expiringInHours can't be large than %d", largestExpiringInHours)
	}

	return nil
}

func validateAutoRotateRKE2Certs(setting *v1beta1.Setting) error {
	if err := validateAutoRotateRKE2CertsHelper(setting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateAutoRotateRKE2CertsHelper(setting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateAutoRotateRKE2Certs(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateAutoRotateRKE2Certs(newSetting)
}

func validateKubeConfigTTLSettingHelper(value string) error {
	if value == "" {
		return nil
	}

	num, err := webhookUtil.StrictAtoi(value)
	if err != nil {
		return err
	}

	if num < 0 {
		return fmt.Errorf("kubeconfig-default-token-ttl-minutes can't be negative")
	}

	if num > maxTTLDurationMinutes {
		return fmt.Errorf("kubeconfig-default-token-ttl-minutes exceeds 100 years")
	}
	return nil
}

func validateKubeConfigTTLSetting(newSetting *v1beta1.Setting) error {
	if err := validateKubeConfigTTLSettingHelper(newSetting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := validateKubeConfigTTLSettingHelper(newSetting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateKubeConfigTTLSetting(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateKubeConfigTTLSetting(newSetting)
}

func validateUpgradeConfigHelper(setting *v1beta1.Setting) (*settings.UpgradeConfig, error) {
	var config *settings.UpgradeConfig

	if setting.Default != "" {
		defaultConfig, err := settings.DecodeConfig[settings.UpgradeConfig](setting.Default)
		if err != nil {
			return nil, werror.NewInvalidError(err.Error(), "default")
		}
		config = defaultConfig
	}

	if setting.Value != "" {
		valueConfig, err := settings.DecodeConfig[settings.UpgradeConfig](setting.Value)
		if err != nil {
			return nil, werror.NewInvalidError(err.Error(), "value")
		}
		config = valueConfig
	}
	return config, nil
}

func checkNodesDuplicates(nodeNames []string) error {
	duplicates := ds.SliceFindDuplicates(nodeNames)
	if len(duplicates) > 0 {
		errMsg := fmt.Sprintf("duplicate pause node names: %v", duplicates)
		logrus.Errorf("%s", errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	return nil
}

func (v *settingValidator) checkNodesExist(nodeNames []string) error {
	nodes, err := v.nodeCache.List(labels.Everything())
	if err != nil {
		return werror.NewInternalError(err.Error())
	}

	existingNodes := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		existingNodes[node.Name] = struct{}{}
	}

	var missing []string
	for _, name := range nodeNames {
		if _, exists := existingNodes[name]; !exists {
			missing = append(missing, name)
		}
	}

	if len(missing) > 0 {
		return werror.NewBadRequest(fmt.Sprintf("nodes not found: %v", missing))
	}

	return nil
}

func (v *settingValidator) checkNodeUpgradeOption(nodeUpgradeOption *settings.NodeUpgradeOption) error {
	if nodeUpgradeOption == nil || nodeUpgradeOption.Strategy == nil || nodeUpgradeOption.Strategy.Mode == nil {
		return nil
	}

	modeType := *nodeUpgradeOption.Strategy.Mode
	switch modeType {
	case settings.AutoType, settings.ManualType:
	default:
		return fmt.Errorf("invalid node upgrade strategy mode: %s", modeType)
	}

	if err := checkNodesDuplicates(nodeUpgradeOption.Strategy.PauseNodes); err != nil {
		return err
	}

	return v.checkNodesExist(nodeUpgradeOption.Strategy.PauseNodes)
}

func (v *settingValidator) validateUpgradeConfigFields(setting *v1beta1.Setting) error {
	upgradeConfig, err := validateUpgradeConfigHelper(setting)
	if err != nil {
		return err
	}

	if upgradeConfig == nil {
		return nil
	}

	strategyType := upgradeConfig.PreloadOption.Strategy.Type

	// Validate the image preload strategy type field
	switch strategyType {
	case settings.SkipType, settings.SequentialType, settings.ParallelType:
	default:
		return fmt.Errorf("invalid image preload strategy type: %s", strategyType)
	}

	// Validate the image preload strategy concurrency field
	concurrency := upgradeConfig.PreloadOption.Strategy.Concurrency
	if concurrency < 0 {
		return fmt.Errorf("invalid image preload concurrency: %d", concurrency)
	}

	if err := v.checkNodeUpgradeOption(upgradeConfig.NodeUpgradeOption); err != nil {
		return err
	}

	// If LogReadyTimeout is not set by the user, JSON unmarshalling will set it to 0 by default.
	// We return nil in that case from the perspective of unit tests
	timeoutStr := upgradeConfig.LogReadyTimeout
	if timeoutStr == "" {
		return nil
	}
	timeout, err := strconv.Atoi(timeoutStr)
	if err != nil {
		return fmt.Errorf("invalid value for image preload timeout: %s", timeoutStr)
	}
	timeoutDuration := time.Duration(timeout) * time.Minute
	// If the user set LogReadyTimeout to a value not in the permissible range, we return an error
	if timeoutDuration < util.MinUpgradeLogReadyTimeout || timeoutDuration > util.MaxUpgradeLogReadyTimeout {
		return fmt.Errorf("invalid logReadyTimeout must be between %s to %s minutes, given: %d", util.MinUpgradeLogReadyTimeout, util.MaxUpgradeLogReadyTimeout, timeoutDuration)
	}

	return nil
}

func (v *settingValidator) validateUpgradeConfig(setting *v1beta1.Setting) error {
	return v.validateUpgradeConfigFields(setting)
}

func (v *settingValidator) validateUpdateUpgradeConfig(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return v.validateUpgradeConfig(newSetting)
}

func validateAdditionalGuestMemoryOverheadRatio(newSetting *v1beta1.Setting) error {
	if err := settings.ValidateAdditionalGuestMemoryOverheadRatioHelper(newSetting.Default); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
	}

	if err := settings.ValidateAdditionalGuestMemoryOverheadRatioHelper(newSetting.Value); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func validateUpdateAdditionalGuestMemoryOverheadRatio(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateAdditionalGuestMemoryOverheadRatio(newSetting)
}

func validateMaxHotplugRatio(setting *v1beta1.Setting) error {
	if err := validateMaxHotplugRatioHelper(settings.KeywordDefault, setting.Default); err != nil {
		return err
	}

	return validateMaxHotplugRatioHelper(settings.KeywordValue, setting.Value)
}

func validateUpdateMaxHotplugRatio(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateMaxHotplugRatio(newSetting)
}

func validateLHIMResources(setting *v1beta1.Setting) error {
	// If value is empty, this setting is using default and should be ignored.
	if setting.Value == "" {
		return nil
	}

	return validateLHIMResourcesHelper(settings.KeywordValue, setting.Value)
}

func validateLHIMResourcesHelper(field, value string) error {
	if value == "" {
		return nil
	}

	resources, err := settings.DecodeLHIMResources(value)
	if err != nil {
		return fmt.Errorf("failed to parse %v: %w", field, err)
	}
	if resources.IsEmpty() {
		return nil
	}

	v1CPU := resources.CPU.V1
	v2CPU := resources.CPU.V2
	if err := lhtypes.ValidateSetting(string(lhtypes.SettingNameGuaranteedInstanceManagerCPU), v1CPU); err != nil {
		return fmt.Errorf("failed to validate %v cpu.v1: %w", field, err)
	}
	if err := lhtypes.ValidateSetting(string(lhtypes.SettingNameGuaranteedInstanceManagerCPU), v2CPU); err != nil {
		return fmt.Errorf("failed to validate %v cpu.v2: %w", field, err)
	}

	return nil
}

func validateMaxHotplugRatioHelper(field, value string) error {
	if value == "" {
		return nil
	}
	num, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return fmt.Errorf("failed to parse %v: %v %w", field, value, err)
	}
	if num < util.MinHotplugRatioValue || num > util.MaxHotplugRatioValue {
		return fmt.Errorf("%v: %v must be in range [%v .. %v]", field, value, util.MinHotplugRatioValue, util.MaxHotplugRatioValue)
	}
	return nil
}

func (v *settingValidator) validateUpdateLHIMResources(request *types.Request, oldSetting, newSetting *v1beta1.Setting) error {
	if newSetting.Name != settings.LHIMResourcesSettingName {
		return nil
	}

	if oldSetting.Default == newSetting.Default && oldSetting.Value == newSetting.Value {
		return nil
	}

	oldResources, err := settings.DecodeLHIMResources(oldSetting.Value)
	if err != nil {
		return werror.NewInvalidError(fmt.Sprintf("failed to parse previous %s: %v", settings.KeywordValue, err), settings.KeywordValue)
	}
	newResources, err := settings.DecodeLHIMResources(newSetting.Value)
	if err != nil {
		return werror.NewInvalidError(fmt.Sprintf("failed to parse %s: %v", settings.KeywordValue, err), settings.KeywordValue)
	}

	oldMeaningful := oldResources != nil && !oldResources.IsEmpty()
	newDefault := newResources.IsEmpty()

	// When changing from a meaningful value back to default (empty value or
	// {"cpu":{}}), require all Longhorn volumes to be detached before allowing
	// the reset.
	if oldMeaningful && newDefault {
		return v.validateLHIMResourcesDetached()
	}
	if newDefault {
		return nil
	}
	if err := validateLHIMResources(newSetting); err != nil {
		return err
	}

	return v.validateLHIMResourcesDetached()
}

func (v *settingValidator) validateLHIMResourcesDetached() error {
	volumes, err := v.lhVolumeCache.List(util.LonghornSystemNamespaceName, labels.Everything())
	if err != nil {
		return err
	}

	for _, volume := range volumes {
		if volume.Status.State != lhv1beta2.VolumeStateDetached {
			return werror.NewInvalidError("please detach all Longhorn volumes before configuring instance-manager-resources", settings.KeywordValue)
		}
	}

	return nil
}

func (v *settingValidator) validateDeleteLHIMResources(_ *v1beta1.Setting) error {
	return werror.NewMethodNotAllowed(fmt.Sprintf("Disallow delete setting name %s", settings.LHIMResourcesSettingName))
}

func (v *settingValidator) validateRancherCluster(newSetting *v1beta1.Setting) error {
	var (
		rancherClusterConfig *settings.RancherClusterConfig
		err                  error
	)
	if newSetting.Default != "" && newSetting.Default != "{}" {
		rancherClusterConfig, err = settings.DecodeConfig[settings.RancherClusterConfig](newSetting.Default)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
		}
	}

	if newSetting.Value != "" && newSetting.Value != "{}" {
		rancherClusterConfig, err = settings.DecodeConfig[settings.RancherClusterConfig](newSetting.Value)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordValue)
		}
	}
	if rancherClusterConfig == nil {
		return nil
	}
	if rancherClusterConfig.RemoveUpstreamClusterWhenNamespaceIsDeleted {
		secret, err := v.secretCache.Get(util.HarvesterSystemNamespaceName, util.RancherClusterConfigSecretName)
		if err != nil {
			return werror.NewInvalidError(
				fmt.Sprintf("%s/%s secret not found", util.HarvesterSystemNamespaceName, util.RancherClusterConfigSecretName), "removeUpstreamClusterWhenNamespaceIsDeleted")
		}
		if secret.Data == nil || len(secret.Data["kubeConfig"]) == 0 {
			return werror.NewInvalidError(
				fmt.Sprintf("%s/%s secret is empty", util.HarvesterSystemNamespaceName, util.RancherClusterConfigSecretName), "removeUpstreamClusterWhenNamespaceIsDeleted")
		}

		kc, err := clientcmd.RESTConfigFromKubeConfig(secret.Data["kubeConfig"])
		if err != nil {
			return werror.NewInvalidError("kubeConfig can't be loaded", "kubeConfig")
		}
		_, err = dynamic.NewForConfig(kc)
		if err != nil {
			return werror.NewInvalidError("kubeConfig can't be used to initialize client", "kubeConfig")
		}
	}
	return nil
}

func (v *settingValidator) validateUpdateRancherCluster(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return v.validateRancherCluster(newSetting)
}

func (v *settingValidator) validateKubeVirtMigration(newSetting *v1beta1.Setting) error {
	if newSetting.Name != settings.KubeVirtMigrationSettingName {
		return nil
	}

	vmims, err := v.vmimCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("Failed to list VM Migrations, err: %v", err.Error()))
	}
	for _, vmim := range vmims {
		if vmim.DeletionTimestamp != nil || vmim.Status.MigrationState.Completed {
			continue
		}
		return werror.NewBadRequest("There is a VM Migration in progress, please wait until it is completed before updating the kubevirt-migration setting")
	}

	var kubevirtMigration *kubevirtv1.MigrationConfiguration
	if newSetting.Default != "" && newSetting.Default != "{}" {
		kubevirtMigration, err = settings.DecodeConfig[kubevirtv1.MigrationConfiguration](newSetting.Default)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordDefault)
		}
	}

	if newSetting.Value != "" && newSetting.Value != "{}" {
		kubevirtMigration, err = settings.DecodeConfig[kubevirtv1.MigrationConfiguration](newSetting.Value)
		if err != nil {
			return werror.NewInvalidError(err.Error(), settings.KeywordValue)
		}
	}
	if kubevirtMigration == nil {
		return nil
	}
	if kubevirtMigration.NodeDrainTaintKey != nil && *kubevirtMigration.NodeDrainTaintKey != "" {
		return werror.NewInvalidError("nodeDrainTaintKey field cannot be configured", "nodeDrainTaintKey")
	}
	if kubevirtMigration.Network != nil && *kubevirtMigration.Network != "" {
		return werror.NewInvalidError("network field is configured by vm-migration-network setting", "network")
	}
	return nil
}

func (v *settingValidator) validateUpdateKubeVirtMigration(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return v.validateKubeVirtMigration(newSetting)
}

func (v *settingValidator) validateDeleteClusterPodSecurityStandard(_ *v1beta1.Setting) error {
	return werror.NewMethodNotAllowed(fmt.Sprintf("Disallow delete setting name %s", settings.ClusterPodSecurityStandardSettingName))
}

func validateLonghornV2DataEngineMemorySize(newSetting *v1beta1.Setting) error {
	if newSetting.Value == "" {
		return nil
	}

	num, err := webhookUtil.StrictAtoi(newSetting.Value)
	if err != nil {
		return err
	}

	if num <= 0 {
		return werror.NewInvalidError(fmt.Sprintf("%s must be greater than zero", newSetting.Name), settings.KeywordValue)
	}

	if num%2 != 0 {
		// Hugepages are allocated in 2MiB chunks
		return werror.NewInvalidError(fmt.Sprintf("%s must be evenly divisible by two", newSetting.Name), settings.KeywordValue)
	}

	return nil
}

func validateUpdateLonghornV2DataEngineMemorySize(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateLonghornV2DataEngineMemorySize(newSetting)
}

// persistentReservationEnabled returns the effective value of the persistent-reservation-enabled setting.
func persistentReservationEnabled(setting *v1beta1.Setting) (bool, error) {
	value := setting.Value
	if value == "" {
		value = setting.Default
	}
	if value == "" {
		return false, nil
	}
	return strconv.ParseBool(value)
}

func validatePersistentReservationEnabled(setting *v1beta1.Setting) error {
	if setting.Default != "" {
		if _, err := strconv.ParseBool(setting.Default); err != nil {
			return werror.NewInvalidError(fmt.Sprintf("invalid value %q, must be true or false", setting.Default), settings.KeywordDefault)
		}
	}
	if setting.Value != "" {
		if _, err := strconv.ParseBool(setting.Value); err != nil {
			return werror.NewInvalidError(fmt.Sprintf("invalid value %q, must be true or false", setting.Value), settings.KeywordValue)
		}
	}
	return nil
}

// validateUpdatePersistentReservationEnabled rejects disabling persistent reservation while VMs use it, because
// disabling removes the pr-helper container from virt-handler.
func (v *settingValidator) validateUpdatePersistentReservationEnabled(_ *types.Request, oldSetting *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	if err := validatePersistentReservationEnabled(newSetting); err != nil {
		return err
	}

	// an invalid value parses as false
	oldEnabled, _ := persistentReservationEnabled(oldSetting)
	newEnabled, _ := persistentReservationEnabled(newSetting)
	if !oldEnabled || newEnabled {
		return nil
	}

	vmis, err := v.vmiCache.List(metav1.NamespaceAll, labels.Everything())
	if err != nil {
		return werror.NewInternalError(fmt.Sprintf("failed to list VMIs: %v", err))
	}
	for _, vmi := range vmis {
		if vmi.DeletionTimestamp != nil {
			continue
		}
		for _, disk := range vmi.Spec.Domain.Devices.Disks {
			if disk.LUN != nil && disk.LUN.Reservation {
				return werror.NewBadRequest(fmt.Sprintf("VM %s/%s uses a LUN disk with persistent reservation, stop it before disabling the %s setting",
					vmi.Namespace, vmi.Name, settings.PersistentReservationEnabledSettingName))
			}
		}
	}
	return nil
}

// verify if the default TLS options for Traefik are valid.
func validateTraefikDefaultTLSOptions(setting *v1beta1.Setting) error {
	tlsOptionSpec := &settings.TLSOptionSpec{}
	value := setting.Value
	if value == "" {
		value = setting.Default
	}

	if err := json.Unmarshal([]byte(value), tlsOptionSpec); err != nil {
		return err
	}

	return nil
}

func validateTraefikDefaultTLSOptionsUpdate(_ *types.Request, _ *v1beta1.Setting, newSetting *v1beta1.Setting) error {
	return validateTraefikDefaultTLSOptions(newSetting)
}

// checkRWXReservedRanges validates hostIPRange and vipRange against the network that
// carries RWX traffic, which is the storage network in share mode.
func (v *settingValidator) checkRWXReservedRanges(rwxConfig *settings.RWXNetworkConfig) error {
	hostRange, vipRange := rwxConfig.HostIPRange, rwxConfig.VIPRange
	if hostRange == "" && vipRange == "" {
		return nil
	}
	if hostRange == "" || vipRange == "" {
		return werror.NewInvalidError("hostIPRange and vipRange must be set together", settings.KeywordValue)
	}

	source, err := v.rwxSourceNetwork(rwxConfig)
	if err != nil {
		return err
	}
	if err := v.validateRWXReservedRanges(source, hostRange, vipRange); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}

	reserved := withExcludes(source, hostRange, vipRange)
	if err := v.checkRWXCapacity(reserved, rwxConfig.ShareStorageNetwork); err != nil {
		return werror.NewInvalidError(err.Error(), settings.KeywordValue)
	}
	return nil
}

func (v *settingValidator) rwxSourceNetwork(rwxConfig *settings.RWXNetworkConfig) (*networkutil.Config, error) {
	source := rwxConfig.Network
	if rwxConfig.ShareStorageNetwork {
		var err error
		source, err = v.getNetworkConfig(settings.StorageNetworkName)
		if err != nil {
			return nil, werror.NewInternalError(err.Error())
		}
	}
	if source == nil || source.Range == "" {
		return nil, werror.NewInvalidError("hostIPRange and vipRange require a dedicated network or share-storage-network", settings.KeywordValue)
	}
	return source, nil
}

func (v *settingValidator) checkRWXCapacity(config *networkutil.Config, shareStorage bool) error {
	if shareStorage {
		return v.checkStorageNetworkCapacity(config, true)
	}
	return v.checkRWXNetworkRangeValid(config)
}

// checkStorageNetworkNotLockedByRWX rejects storage network changes while rwx-network
// shares it with hostIPRange and vipRange set, as the RWX host network is built on it.
func (v *settingValidator) checkStorageNetworkNotLockedByRWX(oldSetting, newSetting *v1beta1.Setting) error {
	rwxSetting, err := v.settingCache.Get(settings.RWXNetworkSettingName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return werror.NewInternalError(err.Error())
	}
	rwxConfig, err := settings.DecodeConfig[settings.RWXNetworkConfig](rwxSetting.EffectiveValue())
	if err != nil {
		return werror.NewInternalError(err.Error())
	}
	if !rwxConfig.ShareStorageNetwork || !rwxReservedRangesSet(rwxConfig) {
		return nil
	}

	oldConfig, oldErr := settings.DecodeConfig[networkutil.Config](oldSetting.EffectiveValue())
	newConfig, newErr := settings.DecodeConfig[networkutil.Config](newSetting.EffectiveValue())
	if oldErr == nil && newErr == nil && reflect.DeepEqual(oldConfig, newConfig) {
		return nil
	}
	return werror.NewInvalidError(fmt.Sprintf("%s cannot be changed while %s shares it with hostIPRange and vipRange set, remove them from %s first",
		settings.StorageNetworkName, settings.RWXNetworkSettingName, settings.RWXNetworkSettingName), settings.KeywordValue)
}

// checkRWXNetworkNotLocked rejects rwx-network changes while hostIPRange and vipRange are
// set, other than removing them, so the RWX host network is never rebuilt in place.
func checkRWXNetworkNotLocked(oldSetting, newSetting *v1beta1.Setting) error {
	oldConfig, err := settings.DecodeConfig[settings.RWXNetworkConfig](oldSetting.EffectiveValue())
	if err != nil || !rwxReservedRangesSet(oldConfig) {
		return nil
	}
	newConfig, err := settings.DecodeConfig[settings.RWXNetworkConfig](newSetting.EffectiveValue())
	if err != nil || !rwxReservedRangesSet(newConfig) || reflect.DeepEqual(oldConfig, newConfig) {
		return nil
	}
	return werror.NewInvalidError(fmt.Sprintf("%s cannot be changed while hostIPRange and vipRange are set, remove them first",
		settings.RWXNetworkSettingName), settings.KeywordValue)
}

func rwxReservedRangesSet(rwxConfig *settings.RWXNetworkConfig) bool {
	return rwxConfig.HostIPRange != "" || rwxConfig.VIPRange != ""
}

func (v *settingValidator) validateRWXReservedRanges(config *networkutil.Config, hostIPRange, vipRange string) error {
	subnet, err := netip.ParsePrefix(config.Range)
	if err != nil {
		return fmt.Errorf("invalid range %q: %w", config.Range, err)
	}
	subnet = subnet.Masked()

	hostPrefix, err := parseRWXRange("hostIPRange", hostIPRange, config, subnet)
	if err != nil {
		return err
	}
	vipPrefix, err := parseRWXRange("vipRange", vipRange, config, subnet)
	if err != nil {
		return err
	}
	if hostPrefix.Overlaps(vipPrefix) {
		return fmt.Errorf("hostIPRange %s overlaps vipRange %s", hostIPRange, vipRange)
	}
	if err := v.checkRWXHosts(config, hostIPRange, hostPrefix); err != nil {
		return err
	}
	return v.checkRangesNotAllocated(config.Range, hostPrefix, vipPrefix)
}

func parseRWXRange(name, value string, config *networkutil.Config, subnet netip.Prefix) (netip.Prefix, error) {
	broadcast := lastAddr(subnet)
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid %s %q: %w", name, value, err)
	}
	if !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%s %s must be an IPv4 CIDR", name, value)
	}
	if prefix != prefix.Masked() {
		return netip.Prefix{}, fmt.Errorf("%s should be subnet CIDR %v", name, prefix.Masked())
	}
	if prefix.Bits() < subnet.Bits() || !subnet.Contains(prefix.Addr()) {
		return netip.Prefix{}, fmt.Errorf("%s %s is not within range %s", name, value, config.Range)
	}
	if prefix.Contains(subnet.Addr()) || prefix.Contains(broadcast) {
		return netip.Prefix{}, fmt.Errorf("%s %s must not include the network or broadcast address of %s", name, value, config.Range)
	}
	for _, exclude := range config.Exclude {
		excludePrefix, err := netip.ParsePrefix(exclude)
		if err == nil && prefix.Overlaps(excludePrefix) {
			return netip.Prefix{}, fmt.Errorf("%s %s overlaps exclude entry %s", name, value, exclude)
		}
	}
	return prefix, nil
}

func (v *settingValidator) checkRWXHosts(config *networkutil.Config, hostRange string, host netip.Prefix) error {
	// The hosts join the network through a VLAN sub-interface, which HostNetworkConfig
	// only creates for VLAN IDs from 1.
	if config.Vlan == 0 {
		return fmt.Errorf("hostIPRange and vipRange require a VLAN ID (1-4094), got %d", config.Vlan)
	}
	if err := utils.IsHostNetworkIntfNameValid(config.ClusterNetwork, config.Vlan); err != nil {
		return err
	}
	nonWitnessCount, err := v.countNonWitnessNodes()
	if err != nil {
		return err
	}
	if hostCount := 1 << (32 - host.Bits()); hostCount < nonWitnessCount {
		return fmt.Errorf("hostIPRange %s has %d addresses, fewer than the %d non-witness nodes", hostRange, hostCount, nonWitnessCount)
	}
	return v.checkForeignHostNetworkConfig(config.ClusterNetwork, config.Vlan)
}

func (v *settingValidator) checkForeignHostNetworkConfig(clusterNetwork string, vlan uint16) error {
	hncs, err := v.hncCache.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, hnc := range hncs {
		if hnc.DeletionTimestamp != nil || hnc.Labels[util.RWXNetworkManagedLabel] == "true" {
			continue
		}
		if hnc.Name == rwxnetwork.HostNetworkConfigName {
			return fmt.Errorf("HostNetworkConfig %s is reserved for %s but is not managed by Harvester", hnc.Name, settings.RWXNetworkSettingName)
		}
		if hnc.Spec.ClusterNetwork == clusterNetwork && hnc.Spec.VlanID == vlan {
			return fmt.Errorf("HostNetworkConfig %s already configures cluster network %s with VLAN %d", hnc.Name, clusterNetwork, vlan)
		}
	}
	return nil
}

func (v *settingValidator) checkRangesNotAllocated(subnet string, prefixes ...netip.Prefix) error {
	poolName, err := networkutil.WhereaboutsIPPoolName(subnet)
	if err != nil {
		return err
	}
	pool, err := v.ipPoolCache.Get(util.KubeSystemNamespace, poolName)
	if apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}

	allocations, err := networkutil.IPPoolAllocations(pool)
	if err != nil {
		return err
	}
	for addr := range allocations {
		for _, prefix := range prefixes {
			if prefix.Contains(addr) {
				return fmt.Errorf("address %s in %s is already allocated by Whereabouts", addr, prefix)
			}
		}
	}
	return nil
}

func withExcludes(config *networkutil.Config, excludes ...string) *networkutil.Config {
	c := *config
	c.Exclude = append(slices.Clone(config.Exclude), excludes...)
	return &c
}

func lastAddr(prefix netip.Prefix) netip.Addr {
	b := prefix.Addr().As4()
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])|(uint32(1)<<(32-prefix.Bits())-1))
	return netip.AddrFrom4(b)
}
