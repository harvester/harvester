package util

import (
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	longhorntypes "github.com/longhorn/longhorn-manager/types"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	ParamDataEngine = "dataEngine"
)

// IsLonghornV1StorageClass returns true if sc is a Longhorn v1 StorageClass.
// Longhorn treats a missing dataEngine parameter as v1.
func IsLonghornV1StorageClass(sc *storagev1.StorageClass) bool {
	engine := sc.Parameters[ParamDataEngine]
	return sc.Provisioner == longhorntypes.LonghornDriverName &&
		(engine == "" || engine == string(longhorn.DataEngineTypeV1))
}

func GetLonghornDataEngineType(sc *storagev1.StorageClass) longhorn.DataEngineType {
	v, ok := sc.Parameters[ParamDataEngine]
	if ok {
		return longhorn.DataEngineType(v)
	}
	return longhorn.DataEngineTypeAll
}

func ResolveBackupPVCStorageClass(
	scCache ctlstoragev1.StorageClassCache,
	vmImageCache ctlharvesterv1.VirtualMachineImageCache,
	pvcAnnotations map[string]string,
	recordedSCName string,
) (*storagev1.StorageClass, error) {
	// 1. the recorded StorageClass exists, or the lookup failed for another reason
	sc, err := scCache.Get(recordedSCName)
	if err == nil || !apierrors.IsNotFound(err) {
		return sc, err
	}

	// 2. which VM image was this PVC created from?
	imageNamespace, imageName, ok := SplitNamespacedName(pvcAnnotations[AnnotationImageID])
	if !ok || imageNamespace == "" || imageName == "" {
		return nil, err
	}

	// 3. does that VM image exist on this cluster?
	vmImage, imageErr := vmImageCache.Get(imageNamespace, imageName)
	if imageErr != nil {
		return nil, err
	}

	// 4. which StorageClass does the VM image use on this cluster?
	imageSCName := vmImage.Status.StorageClassName
	if imageSCName == "" || imageSCName == recordedSCName {
		return nil, err
	}

	// 5. does that StorageClass exist?
	imageSC, imageSCErr := scCache.Get(imageSCName)
	if imageSCErr != nil {
		return nil, err
	}
	return imageSC, nil
}
