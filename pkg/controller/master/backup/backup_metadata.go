package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"time"

	"github.com/longhorn/backupstore"
	"github.com/longhorn/backupstore/backupbackingimage"
	// Although we don't use following drivers directly, we need to import them to register drivers.
	// NFS Ref: https://github.com/longhorn/backupstore/blob/3912081eb7c5708f0027ebbb0da4934537eb9d72/nfs/nfs.go#L47-L51
	// S3 Ref: https://github.com/longhorn/backupstore/blob/3912081eb7c5708f0027ebbb0da4934537eb9d72/s3/s3.go#L33-L37
	_ "github.com/longhorn/backupstore/nfs" //nolint
	_ "github.com/longhorn/backupstore/s3"  //nolint
	lhv1 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	longhorntypes "github.com/longhorn/longhorn-manager/types"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/backup/common"
	"github.com/harvester/harvester/pkg/config"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	ctllonghornv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	backuputil "github.com/harvester/harvester/pkg/util/backup"
)

const (
	vmBackupMetadataFolderPath   = "harvester/vmbackups/"
	backupMetadataControllerName = "harvester-backup-metadata-controller"
)

type VirtualMachineImageMetadata struct {
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	URL         string `json:"url"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
	// Checksum is from the backup backing image status
	Checksum               string            `json:"checksum,omitempty"`
	StorageClassParameters map[string]string `json:"storageClassParameters,omitempty"`
}

type VirtualMachineBackupMetadata struct {
	Name          string                                `json:"name"`
	Namespace     string                                `json:"namespace"`
	BackupSpec    harvesterv1.VirtualMachineBackupSpec  `json:"backupSpec,omitempty"`
	BackupTarget  *harvesterv1.BackupTarget             `json:"backupTarget,omitempty"`
	VMSourceSpec  *harvesterv1.VirtualMachineSourceSpec `json:"vmSourceSpec,omitempty"`
	VolumeBackups []harvesterv1.VolumeBackup            `json:"volumeBackups,omitempty"`
	SecretBackups []harvesterv1.SecretBackup            `json:"secretBackups,omitempty"`
}

type MetadataHandler struct {
	namespaces                      ctlcorev1.NamespaceClient
	namespaceCache                  ctlcorev1.NamespaceCache
	secretCache                     ctlcorev1.SecretCache
	longhornBackupCache             ctllonghornv1.BackupCache
	longhornBackupBackingImageCache ctllonghornv1.BackupBackingImageCache
	backingImageCache               ctllonghornv1.BackingImageCache
	settings                        ctlharvesterv1.SettingController
	vmBackups                       ctlharvesterv1.VirtualMachineBackupClient
	vmBackupCache                   ctlharvesterv1.VirtualMachineBackupCache
	vmImages                        ctlharvesterv1.VirtualMachineImageClient
	vmImageCache                    ctlharvesterv1.VirtualMachineImageCache
	storageClassCache               ctlstoragev1.StorageClassCache
	vmbo                            common.VMBackupOperator
}

// RegisterBackupMetadata register the setting controller and resync vm backup metadata when backup target change
func RegisterBackupMetadata(ctx context.Context, management *config.Management, _ config.Options) error {
	vmBackups := management.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup()
	vmImages := management.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage()
	settings := management.HarvesterFactory.Harvesterhci().V1beta1().Setting()
	namespaces := management.CoreFactory.Core().V1().Namespace()
	secrets := management.CoreFactory.Core().V1().Secret()
	longhornBackups := management.LonghornFactory.Longhorn().V1beta2().Backup()
	longhornBackupBackingImages := management.LonghornFactory.Longhorn().V1beta2().BackupBackingImage()
	backingImages := management.LonghornFactory.Longhorn().V1beta2().BackingImage()
	vms := management.VirtFactory.Kubevirt().V1().VirtualMachine()
	storageClass := management.StorageFactory.Storage().V1().StorageClass()

	vmbo := common.NewVMBackupOperatorBuilder().
		WithClient(vmBackups).
		WithCache(vmBackups.Cache()).
		WithVMCache(vms.Cache()).
		WithSecretCache(secrets.Cache()).
		Build()

	backupMetadataController := &MetadataHandler{
		namespaces:                      namespaces,
		namespaceCache:                  namespaces.Cache(),
		secretCache:                     secrets.Cache(),
		longhornBackupCache:             longhornBackups.Cache(),
		longhornBackupBackingImageCache: longhornBackupBackingImages.Cache(),
		backingImageCache:               backingImages.Cache(),
		settings:                        settings,
		vmBackups:                       vmBackups,
		vmBackupCache:                   vmBackups.Cache(),
		vmImages:                        vmImages,
		vmImageCache:                    vmImages.Cache(),
		storageClassCache:               storageClass.Cache(),
		vmbo:                            vmbo,
	}

	settings.OnChange(ctx, backupMetadataControllerName, backupMetadataController.OnBackupTargetChange)
	return nil
}

// OnBackupTargetChange resync vm metadata files when backup target change
func (h *MetadataHandler) OnBackupTargetChange(_ string, setting *harvesterv1.Setting) (*harvesterv1.Setting, error) {
	if setting == nil || setting.DeletionTimestamp != nil ||
		setting.Name != settings.BackupTargetSettingName {
		return nil, nil
	}
	if setting.Value == "" {
		return h.resetBackupTarget(setting)
	}

	target, err := settings.DecodeBackupTarget(setting.Value)
	if err != nil {
		return setting, err
	}

	// when backup target is reset to default, do not trig sync
	if target.IsDefaultBackupTarget() {
		return h.resetBackupTarget(setting)
	}

	if !h.shouldRefresh(setting, target.RefreshIntervalInSeconds) {
		return nil, nil
	}

	contextLogger := logrus.WithFields(logrus.Fields{
		"target.type":     target.Type,
		"target.endpoint": target.Endpoint,
	})

	contextLogger.Info("start syncing vm image metadata...")
	imageErr := h.syncVMImage(target)
	if imageErr != nil {
		// Backups that don't depend on the failed images must still sync.
		contextLogger.WithError(imageErr).Errorf("can't sync vm image metadata")
	}

	contextLogger.Info("start syncing vm backup metadata...")
	if err = h.syncVMBackup(target); err != nil {
		contextLogger.WithError(err).Errorf("can't sync vm backup metadata")
		h.settings.EnqueueAfter(setting.Name, 5*time.Second)
		return nil, nil
	}

	contextLogger.Info("check existing vm backup...")
	if err = h.checkExistingVMBackup(target); err != nil {
		contextLogger.WithError(err).Errorf("can't check existing vm backup")
		h.settings.EnqueueAfter(setting.Name, 5*time.Second)
		return nil, nil
	}

	if imageErr != nil {
		h.settings.EnqueueAfter(setting.Name, 5*time.Second)
		return nil, nil
	}
	return h.renewBackupTarget(setting)
}

func (h *MetadataHandler) shouldRefresh(setting *harvesterv1.Setting, refreshIntervalInSeconds int64) bool {
	if setting.Annotations == nil {
		return true
	}

	var err error
	lastTime := time.Unix(0, 0)
	currentTime := time.Now()
	if setting.Annotations[util.AnnotationLastRefreshTime] != "" {
		lastTime, err = time.Parse(time.RFC3339, setting.Annotations[util.AnnotationLastRefreshTime])
		if err != nil {
			logrus.WithError(err).Errorf("failed to parse last refresh time")
			return true
		}
	}
	targetHash, err := getBackupTargetHash(setting.Value)
	if err != nil {
		// giving another try, because the only error here comes from io.Copy
		logrus.WithError(err).Errorf("failed to get backup target hash")
		return true
	}
	if targetHash == setting.Annotations[util.AnnotationHash] {
		if refreshIntervalInSeconds == 0 {
			return false
		}

		if currentTime.Sub(lastTime).Seconds() < float64(refreshIntervalInSeconds) {
			h.settings.EnqueueAfter(setting.Name, lastTime.Add(time.Duration(refreshIntervalInSeconds)*time.Second).Sub(currentTime))
			return false
		}
	}
	return true
}

func (h *MetadataHandler) resetBackupTarget(setting *harvesterv1.Setting) (*harvesterv1.Setting, error) {
	settingCopy := setting.DeepCopy()
	if settingCopy.Annotations == nil {
		return setting, nil
	}

	delete(settingCopy.Annotations, util.AnnotationHash)
	delete(settingCopy.Annotations, util.AnnotationLastRefreshTime)
	if !reflect.DeepEqual(setting, settingCopy) {
		return h.settings.Update(settingCopy)
	}
	return setting, nil
}

func (h *MetadataHandler) renewBackupTarget(setting *harvesterv1.Setting) (*harvesterv1.Setting, error) {
	settingCopy := setting.DeepCopy()
	if settingCopy.Annotations == nil {
		settingCopy.Annotations = map[string]string{}
	}

	targetHash, err := getBackupTargetHash(setting.Value)
	if err != nil {
		logrus.WithError(err).Errorf("failed to get backup target hash")
		return setting, err
	}
	settingCopy.Annotations[util.AnnotationHash] = targetHash
	settingCopy.Annotations[util.AnnotationLastRefreshTime] = time.Now().Format(time.RFC3339)
	if !reflect.DeepEqual(setting, settingCopy) {
		return h.settings.Update(settingCopy)
	}
	h.settings.Enqueue(setting.Name)
	return setting, nil
}

func (h *MetadataHandler) syncVMImage(target *settings.BackupTarget) error {
	bsDriver, err := backuputil.GetBackupStoreDriver(h.secretCache, target)
	if err != nil {
		return err
	}

	backups, err := loadAllVMBackupMetadata(bsDriver)
	if err != nil {
		return err
	}

	namespaceFolders, err := bsDriver.List(filepath.Join(backuputil.VMImageMetadataFolderPath))
	if err != nil {
		return err
	}

	var syncErrors []error
	for _, namespaceFolder := range namespaceFolders {
		folderPath := filepath.Join(backuputil.VMImageMetadataFolderPath, namespaceFolder)
		if err := h.syncVMImagesFromFolder(folderPath, bsDriver, backups); err != nil {
			syncErrors = append(syncErrors, err)
		}
	}
	return errors.Join(syncErrors...)
}

func (h *MetadataHandler) syncVMImagesFromFolder(
	folderPath string,
	bsDriver backupstore.BackupStoreDriver,
	backups []*VirtualMachineBackupMetadata,
) error {
	fileNames, err := bsDriver.List(folderPath)
	if err != nil {
		return err
	}

	var syncErrors []error
	for _, fileName := range fileNames {
		filePath := filepath.Join(folderPath, fileName)
		imageMetadata, err := loadVMImageMetadataInBackupTarget(filePath, bsDriver)
		if err != nil {
			syncErrors = append(syncErrors, fmt.Errorf("load VM image metadata %s: %w", filePath, err))
			continue
		}
		if imageMetadata.Namespace == "" {
			imageMetadata.Namespace = metav1.NamespaceDefault
		}
		if err := h.restoreMissingVMImage(imageMetadata, backups); err != nil {
			syncErrors = append(syncErrors, fmt.Errorf("sync VM image metadata %s: %w", filePath, err))
		}
	}
	return errors.Join(syncErrors...)
}

func (h *MetadataHandler) restoreMissingVMImage(
	imageMetadata *VirtualMachineImageMetadata,
	backups []*VirtualMachineBackupMetadata,
) error {
	_, err := h.vmImageCache.Get(imageMetadata.Namespace, imageMetadata.Name)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	scName, err := resolveImageSC(imageMetadata, backups)
	if err != nil {
		return err
	}

	if scName == "" {
		// The image metadata is uploaded when its backing image backup
		// completes, before the VM backup metadata. Wait until a VM backup
		// references the image so it is created with the StorageClass name
		// that backup recorded.
		logrus.WithFields(logrus.Fields{
			"namespace": imageMetadata.Namespace,
			"name":      imageMetadata.Name,
		}).Debug("skip restoring vm image until a vm backup references it")
		return nil
	}

	return h.createVMImageIfNotExist(*imageMetadata, scName)
}

func (h *MetadataHandler) canRestoreImage(image *harvesterv1.VirtualMachineImage) (bool, error) {
	log := logrus.WithFields(logrus.Fields{"namespace": image.Namespace, "name": image.Name})
	name, _, err := backupbackingimage.DecodeBackupBackingImageURL(image.Spec.URL)
	if err != nil {
		log.Warn("Skipping VM image restore because the backing image backup URL is invalid")
		return false, nil
	}

	expected := image.Spec.Checksum
	if expected == "" {
		log.Warn("Skipping VM image restore because the metadata has no checksum")
		return false, nil
	}

	backup, err := h.findCompletedImageBackup(name)
	if err != nil || backup == nil {
		return false, err
	}
	if backup.Status.Checksum != expected {
		log.WithField("backingImage", name).Warn("Backing image backup checksum differs from VM image metadata")
		return false, nil
	}

	// A fresh restore has no local backing image yet.
	bi, err := util.GetBackingImage(h.backingImageCache, image)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up local backing image for %s/%s: %w", image.Namespace, image.Name, err)
	}
	if bi.DeletionTimestamp != nil {
		return false, nil
	}
	if bi.Status.Checksum != expected {
		log.WithField("backingImage", bi.Name).Warn("Local backing image checksum differs from VM image metadata")
		return false, nil
	}
	return true, nil
}

func (h *MetadataHandler) findCompletedImageBackup(name string) (*lhv1.BackupBackingImage, error) {
	backups, err := h.longhornBackupBackingImageCache.List(
		util.LonghornSystemNamespaceName, labels.Everything(),
	)
	if err != nil {
		return nil, fmt.Errorf("list backups for backing image %s: %w", name, err)
	}

	var match *lhv1.BackupBackingImage
	for _, backup := range backups {
		if backup.Status.BackingImage != name || backup.DeletionTimestamp != nil {
			continue
		}
		if backup.Status.State != lhv1.BackupStateCompleted {
			continue
		}
		target := backup.Spec.BackupTargetName
		if target != "" && target != longhorntypes.DefaultBackupTargetName {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple completed backups for backing image %s on the default target", name)
		}
		match = backup
	}
	return match, nil
}

func (h *MetadataHandler) createVMImageIfNotExist(imageMetadata VirtualMachineImageMetadata, backingImageName string) error {
	if _, err := h.vmImageCache.Get(imageMetadata.Namespace, imageMetadata.Name); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil {
		return nil
	}

	if sameDisplayNameImages, err := h.vmImageCache.List(imageMetadata.Namespace, labels.SelectorFromSet(map[string]string{
		util.LabelImageDisplayName: imageMetadata.DisplayName,
	})); err != nil {
		return err
	} else if len(sameDisplayNameImages) > 0 {
		logrus.WithFields(logrus.Fields{
			"namespace":   imageMetadata.Namespace,
			"name":        imageMetadata.Name,
			"displayName": imageMetadata.DisplayName,
		}).Warn("skip create vm image, because there is already an image with the same display name")
		return nil
	}

	image := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      imageMetadata.Name,
			Namespace: imageMetadata.Namespace,
		},
		Spec: harvesterv1.VirtualMachineImageSpec{
			SourceType:             harvesterv1.VirtualMachineImageSourceTypeRestore,
			URL:                    imageMetadata.URL,
			Description:            imageMetadata.Description,
			DisplayName:            imageMetadata.DisplayName,
			Checksum:               imageMetadata.Checksum,
			StorageClassParameters: imageMetadata.StorageClassParameters,
			BackingImageName:       backingImageName,
		},
	}
	ready, err := h.canRestoreImage(image)
	if err != nil || !ready {
		return err
	}
	if err := h.createNamespaceIfNotExist(image.Namespace); err != nil {
		return err
	}
	if _, err := h.vmImages.Create(image); err != nil {
		return err
	}
	logrus.WithFields(logrus.Fields{
		"namespace":   imageMetadata.Namespace,
		"name":        imageMetadata.Name,
		"displayName": imageMetadata.DisplayName,
	}).Info("create vm image from backup target")
	return nil
}

func (h *MetadataHandler) syncVMBackup(target *settings.BackupTarget) error {
	bsDriver, err := backuputil.GetBackupStoreDriver(h.secretCache, target)
	if err != nil {
		return err
	}

	fileNames, err := bsDriver.List(filepath.Join(vmBackupMetadataFolderPath))
	if err != nil {
		return err
	}

	namespaceFolderSet := map[string]bool{} // ignore value of map, we only use it as a set
	requiredMovingFilePaths := []string{}
	for _, fileName := range fileNames {
		filePath := filepath.Join(vmBackupMetadataFolderPath, fileName)
		if bsDriver.FileExists(filePath) {
			requiredMovingFilePaths = append(requiredMovingFilePaths, filePath)
			continue
		}
		namespaceFolderSet[filePath] = true
	}

	if err = h.moveFilePaths(requiredMovingFilePaths, bsDriver, namespaceFolderSet); err != nil {
		return err
	}

	vmbackupMetadataFilePaths := []string{}
	for namespaceFolder := range namespaceFolderSet {
		fileNames, err := bsDriver.List(namespaceFolder)
		if err != nil {
			return err
		}

		for _, fileName := range fileNames {
			filePath := filepath.Join(namespaceFolder, fileName)
			if bsDriver.FileExists(filePath) {
				vmbackupMetadataFilePaths = append(vmbackupMetadataFilePaths, filePath)
			}
		}
	}

	return h.loadBackupMetadataAndCreateVMBackup(target, vmbackupMetadataFilePaths, bsDriver)
}

func (h *MetadataHandler) createVMBackupIfNotExist(backupMetadata VirtualMachineBackupMetadata, target *settings.BackupTarget) error {
	if _, err := h.vmBackupCache.Get(backupMetadata.Namespace, backupMetadata.Name); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil {
		return nil
	}

	for _, volumeBackup := range backupMetadata.VolumeBackups {
		if volumeBackup.PersistentVolumeClaim.Spec.StorageClassName == nil {
			continue
		}
		if _, err := h.storageClassCache.Get(*volumeBackup.PersistentVolumeClaim.Spec.StorageClassName); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"namespace":     backupMetadata.Namespace,
				"name":          backupMetadata.Name,
				"storageClasss": *volumeBackup.PersistentVolumeClaim.Spec.StorageClassName,
			}).Warn("skip creating vm backup, because the storage class is not found")
			return nil
		}
	}

	if err := h.createNamespaceIfNotExist(backupMetadata.Namespace); err != nil {
		return err
	}
	backupTarget := backupMetadata.BackupTarget
	if backupTarget == nil {
		backupTarget = backuputil.BackupTargetStatus(target)
	}
	if _, err := h.vmBackups.Create(&harvesterv1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backupMetadata.Name,
			Namespace: backupMetadata.Namespace,
		},
		Spec: backupMetadata.BackupSpec,
		Status: harvesterv1.VirtualMachineBackupStatus{
			ReadyToUse:    ptr.To(false),
			BackupTarget:  backupTarget,
			SourceSpec:    backupMetadata.VMSourceSpec,
			VolumeBackups: backupMetadata.VolumeBackups,
			SecretBackups: backupMetadata.SecretBackups,
		},
	}); err != nil {
		return err
	}
	logrus.WithFields(logrus.Fields{
		"namespace": backupMetadata.Namespace,
		"name":      backupMetadata.Name,
	}).Info("create vm backup from backup target")
	return nil
}

func (h *MetadataHandler) createNamespaceIfNotExist(namespace string) error {
	if _, err := h.namespaceCache.Get(namespace); err != nil && !apierrors.IsNotFound(err) {
		return err
	} else if err == nil {
		return nil
	}

	_, err := h.namespaces.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: namespace,
		},
	})
	return err
}

func (h *MetadataHandler) loadBackupMetadataAndCreateVMBackup(target *settings.BackupTarget, filePaths []string, bsDriver backupstore.BackupStoreDriver) error {
	for _, filePath := range filePaths {
		backupMetadata, err := loadBackupMetadataInBackupTarget(filePath, bsDriver)
		if err != nil {
			return err
		}
		if backupMetadata.Namespace == "" {
			backupMetadata.Namespace = metav1.NamespaceDefault
		}
		if !h.checkDependentStorageClassExist(backupMetadata) {
			continue
		}
		if !h.checkDependentLonghornBackupExist(target, backupMetadata) {
			continue
		}
		if err := h.createVMBackupIfNotExist(*backupMetadata, target); err != nil {
			return err
		}
	}
	return nil
}

func (h *MetadataHandler) checkDependentStorageClassExist(backupMetadata *VirtualMachineBackupMetadata) bool {
	for _, vb := range backupMetadata.VolumeBackups {
		if vb.PersistentVolumeClaim.Spec.StorageClassName == nil {
			continue
		}
		scName := *vb.PersistentVolumeClaim.Spec.StorageClassName
		logFields := logrus.Fields{
			"namespace":     backupMetadata.Namespace,
			"name":          backupMetadata.Name,
			"storageClasss": scName,
		}

		sc, err := h.storageClassCache.Get(scName)
		if err != nil {
			logrus.WithError(err).WithFields(logFields).Warn("skip creating vm backup, because the storage class is not found")
			return false
		}
		if sc.DeletionTimestamp != nil {
			logrus.WithFields(logFields).Warn("skip creating vm backup, because the storage class is being deleted")
			return false
		}

		reason, err := h.checkImageSCOwner(&vb, sc)
		if err != nil {
			logrus.WithError(err).WithFields(logFields).Warn("skip creating vm backup, because the storage class owner can't be checked")
			return false
		}
		if reason != "" {
			logFields["reason"] = reason
			logrus.WithFields(logFields).Warn("skip creating vm backup, because the storage class does not match its VM image")
			return false
		}
	}
	return true
}

// checkImageSCOwner returns why a volume backup's StorageClass can't be used for
// the VM image the backup recorded, or "" if it can. It follows the same
// StorageClass -> BackingImage -> imageId chain as the VM validator, so a backup
// is listed only when the VM restored from it would be accepted.
func (h *MetadataHandler) checkImageSCOwner(vb *harvesterv1.VolumeBackup, sc *storagev1.StorageClass) (string, error) {
	imageID := vb.PersistentVolumeClaim.ObjectMeta.Annotations[util.AnnotationImageID]
	if imageID == "" || sc.Provisioner != util.CSIProvisionerLonghorn {
		return "", nil
	}
	biName := sc.Parameters[util.LonghornOptionBackingImageName]
	if biName == "" {
		return "", nil
	}

	bi, err := h.backingImageCache.Get(util.LonghornSystemNamespaceName, biName)
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("backing image %s of storage class %s is not found", biName, sc.Name), nil
	}
	if err != nil {
		return "", err
	}

	owner := bi.Annotations[util.AnnotationImageID]
	if owner != "" && owner != imageID {
		return fmt.Sprintf("storage class %s belongs to VM image %s, not %s", sc.Name, owner, imageID), nil
	}

	return "", nil
}

func (h *MetadataHandler) checkDependentLonghornBackupExist(target *settings.BackupTarget, backupMetadata *VirtualMachineBackupMetadata) bool {
	if backupMetadata.BackupSpec.Type != harvesterv1.Backup {
		return true
	}

	for _, vb := range backupMetadata.VolumeBackups {
		if vb.LonghornBackupName == nil {
			logrus.WithFields(logrus.Fields{
				"namespace":    backupMetadata.Namespace,
				"name":         backupMetadata.Name,
				"volumeBackup": vb.Name,
			}).Warn("skip creating vm backup, because the volume is not from LH")
			return false
		}

		volumeName := vb.PersistentVolumeClaim.Spec.VolumeName
		// check whether data is in the backup target
		volumes, err := backupstore.List(volumeName, backuputil.ConstructEndpoint(target), false)
		if err != nil || volumes[volumeName] == nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"namespace": backupMetadata.Namespace,
				"name":      backupMetadata.Name,
				"volume":    volumeName,
			}).Warn("skip creating vm backup, because the volume is not found in the backup target")
			return false
		}
		if volumes[volumeName].Backups[*vb.LonghornBackupName] == nil {
			logrus.WithFields(logrus.Fields{
				"namespace":      backupMetadata.Namespace,
				"name":           backupMetadata.Name,
				"volume":         volumeName,
				"longhornBackup": *vb.LonghornBackupName,
			}).Warn("skip creating vm backup, because the longhorn backup is not found in the backup target")
			return false
		}

		// check whether data is in the cluster
		if backup, err := h.longhornBackupCache.Get(util.LonghornSystemNamespaceName, *vb.LonghornBackupName); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"namespace":      backupMetadata.Namespace,
				"name":           backupMetadata.Name,
				"longhornBackup": *vb.LonghornBackupName,
			}).Warn("skip creating vm backup, because the longhorn backup is not found in the cluster")
			return false
		} else if backup.DeletionTimestamp != nil {
			logrus.WithFields(logrus.Fields{
				"namespace":      backupMetadata.Namespace,
				"name":           backupMetadata.Name,
				"longhornBackup": *vb.LonghornBackupName,
			}).Warn("skip creating vm backup, because the longhorn backup is being deleted")
			return false
		}
	}
	return true
}

func (h *MetadataHandler) moveFilePaths(filePaths []string, bsDriver backupstore.BackupStoreDriver, namespaceFolderSet map[string]bool) error {
	for _, filePath := range filePaths {
		backupMetadata, err := loadBackupMetadataInBackupTarget(filePath, bsDriver)
		if err != nil {
			return err
		}
		if backupMetadata.Namespace == "" {
			backupMetadata.Namespace = metav1.NamespaceDefault
		}

		namespaceFolderSet[backupMetadata.Namespace] = true

		j, err := json.Marshal(backupMetadata)
		if err != nil {
			return err
		}

		newFilePath := getVMBackupMetadataFilePath(backupMetadata.Namespace, backupMetadata.Name)
		logrus.Infof("move vm backup metadata %s/%s from %s to %s", backupMetadata.Namespace, backupMetadata.Name, filePath, newFilePath)
		if err = bsDriver.Write(newFilePath, bytes.NewReader(j)); err != nil {
			return err
		}
		if err = bsDriver.Remove(filePath); err != nil {
			return err
		}
	}
	return nil
}

func loadVMImageMetadataInBackupTarget(filePath string, bsDriver backupstore.BackupStoreDriver) (*VirtualMachineImageMetadata, error) {
	if !bsDriver.FileExists(filePath) {
		return nil, fmt.Errorf("cannot find %v in backupstore", filePath)
	}

	rc, err := bsDriver.Read(filePath)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	imageMetadata := &VirtualMachineImageMetadata{}
	if err := json.NewDecoder(rc).Decode(imageMetadata); err != nil {
		return nil, err
	}
	return imageMetadata, nil
}

func loadBackupMetadataInBackupTarget(filePath string, bsDriver backupstore.BackupStoreDriver) (*VirtualMachineBackupMetadata, error) {
	if !bsDriver.FileExists(filePath) {
		return nil, fmt.Errorf("cannot find %v in backupstore", filePath)
	}

	rc, err := bsDriver.Read(filePath)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	backupMetadata := &VirtualMachineBackupMetadata{}
	if err := json.NewDecoder(rc).Decode(backupMetadata); err != nil {
		return nil, err
	}
	return backupMetadata, nil
}

// resolveImageSC returns the StorageClass name the VM backups recorded for an
// image, or "" when no VM backup references the image yet.
func resolveImageSC(
	imageMetadata *VirtualMachineImageMetadata,
	backups []*VirtualMachineBackupMetadata,
) (string, error) {
	imageID := imageMetadata.Namespace + "/" + imageMetadata.Name
	scName, err := findImageSC(imageID, backups)
	if err != nil || scName == "" {
		return "", err
	}
	if err := rejectSharedImageSC(imageID, scName, backups); err != nil {
		return "", err
	}
	return scName, nil
}

// findImageSC returns the unique StorageClass name recorded for an image, or "" if none is recorded.
func findImageSC(imageID string, backups []*VirtualMachineBackupMetadata) (string, error) {
	var scName string
	for _, backup := range backups {
		var err error
		scName, err = backup.findUniqueSCForImage(imageID, scName)
		if err != nil {
			return "", err
		}
	}
	return scName, nil
}

func (backup *VirtualMachineBackupMetadata) findUniqueSCForImage(imageID, current string) (string, error) {
	for i := range backup.VolumeBackups {
		pvc := &backup.VolumeBackups[i].PersistentVolumeClaim
		name := ptr.Deref(pvc.Spec.StorageClassName, "")
		if name == "" || pvc.ObjectMeta.Annotations[util.AnnotationImageID] != imageID {
			continue
		}
		if current != "" && current != name {
			return "", fmt.Errorf(
				"VM image %s references multiple StorageClass names: %s, %s",
				imageID, current, name,
			)
		}
		current = name
	}
	return current, nil
}

func rejectSharedImageSC(imageID, scName string, backups []*VirtualMachineBackupMetadata) error {
	for _, backup := range backups {
		otherID := backup.findOtherImageUsingSC(imageID, scName)
		if otherID == "" {
			continue
		}
		return fmt.Errorf(
			"VM images %s and %s reference the same StorageClass %s",
			imageID, otherID, scName,
		)
	}
	return nil
}

func (backup *VirtualMachineBackupMetadata) findOtherImageUsingSC(imageID, scName string) string {
	for i := range backup.VolumeBackups {
		pvc := &backup.VolumeBackups[i].PersistentVolumeClaim
		name := pvc.Spec.StorageClassName
		if name == nil || *name != scName {
			continue
		}
		otherID := pvc.ObjectMeta.Annotations[util.AnnotationImageID]
		if otherID != "" && otherID != imageID {
			return otherID
		}
	}
	return ""
}

// loadAllVMBackupMetadata reads VM backup metadata from namespace folders.
func loadAllVMBackupMetadata(bsDriver backupstore.BackupStoreDriver) ([]*VirtualMachineBackupMetadata, error) {
	namespaceFolders, err := bsDriver.List(vmBackupMetadataFolderPath)
	if err != nil {
		return nil, err
	}

	backups := []*VirtualMachineBackupMetadata{}
	for _, namespaceFolder := range namespaceFolders {
		folderPath := filepath.Join(vmBackupMetadataFolderPath, namespaceFolder)
		if bsDriver.FileExists(folderPath) {
			continue
		}
		folderBackups, err := loadBackupFolder(folderPath, bsDriver)
		if err != nil {
			return nil, err
		}
		backups = append(backups, folderBackups...)
	}
	return backups, nil
}

func loadBackupFolder(
	folderPath string,
	bsDriver backupstore.BackupStoreDriver,
) ([]*VirtualMachineBackupMetadata, error) {
	fileNames, err := bsDriver.List(folderPath)
	if err != nil {
		return nil, err
	}

	backups := []*VirtualMachineBackupMetadata{}
	for _, fileName := range fileNames {
		filePath := filepath.Join(folderPath, fileName)
		if !bsDriver.FileExists(filePath) {
			continue
		}
		metadata, err := loadBackupMetadataInBackupTarget(filePath, bsDriver)
		if err != nil {
			return nil, err
		}
		backups = append(backups, metadata)
	}
	return backups, nil
}

func (h *MetadataHandler) checkExistingVMBackup(target *settings.BackupTarget) error {
	vmBackups, err := h.vmBackupCache.List("", labels.NewSelector())
	if err != nil {
		return err
	}

	return h.checkReadyVMBackup(vmBackups, target)
}

func (h *MetadataHandler) checkReadyVMBackup(vmbs []*harvesterv1.VirtualMachineBackup, target *settings.BackupTarget) error {
	for _, vmb := range vmbs {
		if h.vmbo.GetType(vmb) == harvesterv1.Snapshot || !h.vmbo.IsReady(vmb) {
			continue
		}

		if err := h.validateAndUpdateVMBackup(vmb, target); err != nil {
			return err
		}
	}
	return nil
}

// validateAndUpdateVMBackup validates a single VMBackup and updates its status if unhealthy
func (h *MetadataHandler) validateAndUpdateVMBackup(vmb *harvesterv1.VirtualMachineBackup, target *settings.BackupTarget) error {
	vmbCpy := vmb.DeepCopy()
	volumeBackups := h.vmbo.GetVolBackups(vmbCpy)

	// Check all volume backups for health
	for volumeIndex := range volumeBackups {
		vb := h.vmbo.GetVolBackup(vmbCpy, volumeIndex)
		reason, err := h.checkReadyVMBackupVolume(vmbCpy, vb, target)
		if err != nil {
			return err
		}
		if reason != "" {
			return h.markVMBackupNotReady(vmb, vmbCpy, reason)
		}
	}

	return nil
}

// markVMBackupNotReady marks a VMBackup as not ready and updates its status
func (h *MetadataHandler) markVMBackupNotReady(vmb, vmbCpy *harvesterv1.VirtualMachineBackup, reason string) error {
	logFields := h.getBaseLogFields(vmb)
	logrus.WithFields(logFields).Warn("VMBackup is not healthy, changing to not ready")

	if err := h.vmbo.SetReadyToUse(vmbCpy, false); err != nil {
		return err
	}

	vmbCpy = h.vmbo.SetChangeToNonReadyCondition(vmbCpy, reason)
	if _, err := h.vmbo.Update(vmb, vmbCpy); err != nil {
		logrus.WithError(err).WithFields(logFields).Error("failed to update VMBackup status")
		return nil // Don't return error to continue processing other backups
	}

	return nil
}

// volumeCheckFunc defines a validation function for volume backup checks
type volumeCheckFunc func(*harvesterv1.VirtualMachineBackup, *harvesterv1.VolumeBackup, *settings.BackupTarget) (string, error)

// checkReadyVMBackupVolume checks a single volumeBackup and updates its ReadyToUse field if needed.
// Returns (reason, error) - reason is non-empty if the volume is unhealthy.
func (h *MetadataHandler) checkReadyVMBackupVolume(
	vmb *harvesterv1.VirtualMachineBackup,
	vb *harvesterv1.VolumeBackup,
	target *settings.BackupTarget,
) (string, error) {
	// Skip backup target checks if no Longhorn backup exists
	if h.vmbo.GetVolBackupLHBackupName(vb) == nil {
		return "", nil
	}

	// Define validation checks in order
	checks := []volumeCheckFunc{
		h.checkVolumeSC,
		h.checkVolumeInBackupTarget,
		h.checkLonghornBackupReady,
	}

	// Run all checks sequentially
	for _, check := range checks {
		if reason, err := check(vmb, vb, target); reason != "" || err != nil {
			return reason, err
		}
	}

	return "", nil
}

// markVolumeNotReady is a helper that marks volume backup as not ready with proper logging and reason formatting
func (h *MetadataHandler) markVolumeNotReady(
	vmb *harvesterv1.VirtualMachineBackup,
	vb *harvesterv1.VolumeBackup,
	logMsg string,
	reasonFormat string,
	additionalFields logrus.Fields,
) (string, error) {
	logFields := h.getBaseLogFields(vmb)
	for k, v := range additionalFields {
		logFields[k] = v
	}

	logrus.WithFields(logFields).Warn(logMsg)
	if err := h.vmbo.SetVolBackupReadyToUse(vb, ptr.To(false)); err != nil {
		return "", err
	}

	return reasonFormat, nil
}

// getBaseLogFields returns common log fields for VMBackup operations
func (h *MetadataHandler) getBaseLogFields(vmb *harvesterv1.VirtualMachineBackup) logrus.Fields {
	return logrus.Fields{
		"namespace": h.vmbo.GetNamespace(vmb),
		"name":      h.vmbo.GetName(vmb),
	}
}

func (h *MetadataHandler) checkVolumeSC(
	vmb *harvesterv1.VirtualMachineBackup,
	vb *harvesterv1.VolumeBackup,
	_ *settings.BackupTarget,
) (string, error) {
	scName := h.vmbo.GetVolBackupSCName(vb)
	if scName == nil {
		return "", nil
	}

	if err := checkStorageClass(h.storageClassCache, *scName); err == nil {
		return "", nil
	}

	return h.markVolumeNotReady(
		vmb, vb,
		"cannot find storage class for a ready VMBackup, change the VMBackup to not ready",
		fmt.Sprintf("cannot find storage class %s", *scName),
		logrus.Fields{"storageClass": *scName},
	)
}

func (h *MetadataHandler) checkLonghornBackupReady(
	vmb *harvesterv1.VirtualMachineBackup,
	vb *harvesterv1.VolumeBackup,
	_ *settings.BackupTarget,
) (string, error) {
	lhBackupName := h.vmbo.GetVolBackupLHBackupName(vb)
	reason, err := checkLHBackup(h.longhornBackupCache, *lhBackupName)

	if err == nil && reason == "" {
		return "", nil
	}

	if err != nil {
		return h.markVolumeNotReady(
			vmb, vb,
			"longhorn backup is not ready, change the VMBackup to not ready",
			fmt.Sprintf("longhorn backup %s is not ready", *lhBackupName),
			logrus.Fields{
				"volumeBackup":   *h.vmbo.GetVolBackupName(vb),
				"longhornBackup": *lhBackupName,
			},
		)
	}

	if err := h.vmbo.SetVolBackupReadyToUse(vb, ptr.To(false)); err != nil {
		return "", err
	}
	return reason, nil
}

func (h *MetadataHandler) checkVolumeInBackupTarget(
	vmb *harvesterv1.VirtualMachineBackup,
	vb *harvesterv1.VolumeBackup,
	target *settings.BackupTarget,
) (string, error) {
	// backupstore looks up by Longhorn volume name, which is the PV name.
	pvName := h.vmbo.GetVolBackupPVName(vb)
	lhBackupName := h.vmbo.GetVolBackupLHBackupName(vb)

	volumes, err := backupstore.List(pvName, backuputil.ConstructEndpoint(target), false)
	if err != nil {
		// The backup target may be offline. In this case, we don't want to trigger reconciliation.
		return err.Error(), nil
	}

	if volumes[pvName] == nil {
		return h.markVolumeNotReady(
			vmb, vb,
			"cannot find volume in the backup target for a ready VMBackup, change the VMBackup to not ready",
			fmt.Sprintf("cannot find volume %s in the backup target", pvName),
			logrus.Fields{"volume": pvName},
		)
	}

	if volumes[pvName].Backups[*lhBackupName] == nil {
		return h.markVolumeNotReady(
			vmb, vb,
			"cannot find Longhorn backup in the backup target for a ready VMBackup, change the VMBackup to not ready",
			fmt.Sprintf("cannot find longhorn backup %s in the backup target", *lhBackupName),
			logrus.Fields{
				"pvName":         pvName,
				"longhornBackup": *lhBackupName,
			},
		)
	}

	return "", nil
}
