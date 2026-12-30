package util

import (
	"encoding/json"
	"fmt"
	"strings"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubevirtv1 "kubevirt.io/api/core/v1"

	lh "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctllhv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	"github.com/harvester/harvester/pkg/settings"
)

const (
	AnnStorageProvisioner      = "volume.kubernetes.io/storage-provisioner"
	AnnBetaStorageProvisioner  = "volume.beta.kubernetes.io/storage-provisioner"
	LonghornDataLocality       = "dataLocality"
	IndexPodByPVC              = "indexPodByPVC"
	IndexVMIByBackingImageName = "indexVirtualMachineImageByBackingImageName"
	rwxVolumeDisplayMax        = 3
)

var (
	PersistentVolumeClaimsKind = schema.GroupVersionKind{Group: "", Version: "v1", Kind: "PersistentVolumeClaim"}
)

// VolumeClaimTemplateEntry represents a single entry in the volumeClaimTemplates annotation.
// PVC fields are inlined so access patterns remain the same as the legacy []PVC format.
// The optional TargetVolume field is used for storage migration.
type VolumeClaimTemplateEntry struct {
	corev1.PersistentVolumeClaim `json:",inline"`
	TargetVolume                 string `json:"targetVolume,omitempty"`
}

// UnmarshalVolumeClaimTemplates parses the volumeClaimTemplates annotation value.
// The inline embedding makes the format backward compatible with the legacy []PVC format.
func UnmarshalVolumeClaimTemplates(data string) ([]VolumeClaimTemplateEntry, error) {
	if data == "" {
		return nil, nil
	}

	var entries []VolumeClaimTemplateEntry
	if err := json.Unmarshal([]byte(data), &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// MarshalVolumeClaimTemplates serializes entries to JSON for the annotation.
func MarshalVolumeClaimTemplates(entries []VolumeClaimTemplateEntry) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// GetPVCsFromVolumeClaimTemplates extracts the PVC list from entries.
func GetPVCsFromVolumeClaimTemplates(entries []VolumeClaimTemplateEntry) []*corev1.PersistentVolumeClaim {
	pvcs := make([]*corev1.PersistentVolumeClaim, 0, len(entries))
	for i := range entries {
		pvc := entries[i].PersistentVolumeClaim
		pvcs = append(pvcs, &pvc)
	}
	return pvcs
}

func GetCSIProvisionerSnapshotCapability(provisioner string) bool {
	csiDriverConfig := make(map[string]settings.CSIDriverInfo)
	if err := json.Unmarshal([]byte(settings.CSIDriverConfig.Get()), &csiDriverConfig); err != nil {
		logrus.Warnf("Failed to unmarshal CSIDriverConfig setting, err: %v", err)
		return false
	}
	CSIConfigs, find := csiDriverConfig[provisioner]
	logrus.Debugf("Provisioner: %v, CSIConfigs: %+v", provisioner, CSIConfigs)
	if find && CSIConfigs.VolumeSnapshotClassName != "" {
		return true
	}

	return false
}

// GetProvisionedPVCProvisioner do not use this function when the PVC is just created
func GetProvisionedPVCProvisioner(pvc *corev1.PersistentVolumeClaim, scCache ctlstoragev1.StorageClassCache) string {
	provisioner, ok := pvc.Annotations[AnnBetaStorageProvisioner]
	if !ok {
		provisioner = pvc.Annotations[AnnStorageProvisioner]
	}
	if provisioner == "" {
		// fallback, fetch provisioner from storage class
		if pvc.Spec.StorageClassName == nil {
			logrus.Warnf("PVC %s/%s does not have storage class name, maybe just created", pvc.Namespace, pvc.Name)
			return provisioner
		}
		targetSCName := *pvc.Spec.StorageClassName
		sc, err := scCache.Get(targetSCName)
		if err != nil {
			logrus.Errorf("failed to get storage class %s, %v", targetSCName, err)
			return provisioner
		}
		provisioner = sc.Provisioner
	}
	return provisioner
}

// IsLonghornV2Volume reports whether the PVC is backed by a Longhorn v2 volume.
// PVCs that are not provisioned by Longhorn are never Longhorn v2 volumes.
// An error is returned if the Longhorn volume of a Longhorn PVC cannot be
// fetched, e.g. because the PVC is not bound yet.
func IsLonghornV2Volume(
	pvc *corev1.PersistentVolumeClaim,
	scCache ctlstoragev1.StorageClassCache,
	volumeCache ctllhv1.VolumeCache,
) (bool, error) {
	if GetProvisionedPVCProvisioner(pvc, scCache) != CSIProvisionerLonghorn {
		return false, nil
	}

	if pvc.Spec.VolumeName == "" {
		return false, fmt.Errorf("PVC %s is not bound", GetNamespacedName(pvc))
	}

	lhVolume, err := volumeCache.Get(LonghornSystemNamespaceName, pvc.Spec.VolumeName)
	if err != nil {
		return false, fmt.Errorf("failed to get Longhorn volume %s for PVC %s: %w", pvc.Spec.VolumeName, GetNamespacedName(pvc), err)
	}

	return lhVolume.Spec.DataEngine == lh.DataEngineTypeV2, nil
}

// LoadCSIDriverConfig loads the CSI driver configuration from settings.
func LoadCSIDriverConfig(settingCache ctlharvesterv1.SettingCache) (map[string]settings.CSIDriverInfo, error) {
	csiDriverConfigSetting, err := settingCache.Get(settings.CSIDriverConfigSettingName)
	if err != nil {
		return nil, fmt.Errorf("can't get %s setting, err: %w", settings.CSIDriverConfigSettingName, err)
	}
	csiDriverConfigSettingDefault := csiDriverConfigSetting.Default
	csiDriverConfig := make(map[string]settings.CSIDriverInfo)
	if err := json.Unmarshal([]byte(csiDriverConfigSettingDefault), &csiDriverConfig); err != nil {
		return nil, fmt.Errorf("can't parse %s setting, err: %w", settings.CSIDriverConfigSettingName, err)
	}
	if csiDriverConfigSetting.Value != "" {
		csiDriverConfigSettingValue := csiDriverConfigSetting.Value
		tmpDriverConfig := make(map[string]settings.CSIDriverInfo)
		if err := json.Unmarshal([]byte(csiDriverConfigSettingValue), &tmpDriverConfig); err != nil {
			return nil, fmt.Errorf("can't parse %s setting, err: %w", settings.CSIDriverConfigSettingName, err)
		}
		for key, val := range tmpDriverConfig {
			if _, ok := csiDriverConfig[key]; !ok {
				csiDriverConfig[key] = val
			} else {
				logrus.Infof("CSI driver %s is already configured in the Default setting, skip it", key)
			}
		}
	}
	return csiDriverConfig, nil
}

func IndexPodByPVCFunc(pod *corev1.Pod) ([]string, error) {
	if pod.Status.Phase != corev1.PodRunning {
		return nil, nil
	}
	indexes := []string{}
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			index := fmt.Sprintf("%s-%s", pod.Namespace, volume.PersistentVolumeClaim.ClaimName)
			indexes = append(indexes, index)
		}
	}
	return indexes, nil
}

// parseJSONSetting parses a JSON string into the provided target interface.
func parseJSONSetting(setting string, target interface{}) error {
	if setting == "" {
		return fmt.Errorf("setting is empty")
	}
	return json.Unmarshal([]byte(setting), target)
}

func GetCSIOnlineExpandValidation(
	provisioner string,
	settingCache ctlharvesterv1.SettingCache,
) (bool, error) {
	if provisioner == "" {
		return false, fmt.Errorf("provisioner is empty")
	}

	coevSetting, err := settingCache.Get(settings.CSIOnlineExpandValidationSettingName)
	if err != nil {
		return false, fmt.Errorf("failed to get %s setting: %w", settings.CSIOnlineExpandValidationSettingName, err)
	}

	coev := make(map[string]bool)
	for _, data := range []string{coevSetting.Default, coevSetting.Value} {
		if data != "" {
			if err := parseJSONSetting(data, &coev); err != nil {
				return false, err
			}
		}
	}

	return coev[provisioner], nil
}

// IsVolumeSnapshotReady checks if a VolumeSnapshot is ready to use.
// Returns true if the VolumeSnapshot status is set and ReadyToUse is true.
func IsVolumeSnapshotReady(vs *snapshotv1.VolumeSnapshot) bool {
	if vs == nil {
		return false
	}
	return vs.Status != nil && vs.Status.ReadyToUse != nil && *vs.Status.ReadyToUse
}

// CheckRWXNonMigratableVolumesDetached returns an error listing attached non-migratable RWX volumes if any exist.
func CheckRWXNonMigratableVolumesDetached(volumeCache ctllhv1.VolumeCache) error {
	volumes, err := volumeCache.List(LonghornSystemNamespaceName, labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list longhorn volumes: %v", err)
	}

	attached := make([]string, 0)
	for _, volume := range volumes {
		if volume.Spec.AccessMode != lh.AccessModeReadWriteMany {
			continue
		}
		// Migratable volumes are VM live-migration block devices, not RWX
		// filesystem volumes; they don't use the RWX network path.
		if volume.Spec.Migratable {
			continue
		}
		if volume.Status.State != lh.VolumeStateDetached {
			attached = append(attached, volume.Name)
		}
	}

	if len(attached) == 0 {
		return nil
	}

	display := attached
	suffix := ""
	if len(attached) > rwxVolumeDisplayMax {
		display = attached[:rwxVolumeDisplayMax]
		suffix = "..."
	}
	return fmt.Errorf("there are RWX volumes not in detached state: %s", strings.Join(display, ", ")+suffix)
}

func IndexVMIByBackingImageNameFunc(vmImage *v1beta1.VirtualMachineImage) ([]string, error) {
	indexes := []string{}
	if vmImage.Spec.BackingImageName != "" {
		indexes = append(indexes, vmImage.Spec.BackingImageName)
	}
	return indexes, nil
}

// GetVolumeClaimName returns the name of the PVC that backs the volume, or an
// empty string if the volume is not backed by a PVC.
func GetVolumeClaimName(volume *kubevirtv1.Volume) string {
	switch {
	case volume.PersistentVolumeClaim != nil:
		return volume.PersistentVolumeClaim.ClaimName
	case volume.DataVolume != nil:
		// CDI creates the PVC with the same name as the DataVolume.
		return volume.DataVolume.Name
	default:
		return ""
	}
}
