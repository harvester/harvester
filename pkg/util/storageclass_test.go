package util_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestResolveBackupPVCStorageClass(t *testing.T) {
	const (
		legacySC = "longhorn-image-n5hwm"
		imageSC  = "lh-66bc35a5-717e-483b-8184-449f910a6874"
	)
	imageAnnotation := map[string]string{util.AnnotationImageID: "default/image-n5hwm"}
	imageWithSC := func(scName string) *harvesterv1.VirtualMachineImage {
		return &harvesterv1.VirtualMachineImage{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "image-n5hwm"},
			Status:     harvesterv1.VirtualMachineImageStatus{StorageClassName: scName},
		}
	}

	testCases := []struct {
		desc           string
		storageClasses []string
		vmImage        *harvesterv1.VirtualMachineImage
		annotations    map[string]string
		recorded       string
		expected       string // "" means: expect the original NotFound error
	}{
		{
			desc:           "recorded StorageClass exists",
			storageClasses: []string{legacySC},
			recorded:       legacySC,
			expected:       legacySC,
		},
		{
			desc:           "recorded missing, image StorageClass exists",
			storageClasses: []string{imageSC},
			vmImage: &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "image-n5hwm"},
				Status:     harvesterv1.VirtualMachineImageStatus{StorageClassName: imageSC},
			},
			annotations: imageAnnotation,
			recorded:    legacySC,
			expected:    imageSC,
		},
		{
			desc:     "recorded missing, no image annotation",
			recorded: legacySC,
		},
		{
			desc:        "recorded missing, image not on this cluster",
			annotations: imageAnnotation,
			recorded:    legacySC,
		},
		{
			desc:        "recorded missing, image has no StorageClass yet",
			vmImage:     imageWithSC(""),
			annotations: imageAnnotation,
			recorded:    legacySC,
		},
		{
			desc:        "recorded missing, image StorageClass has the same name",
			vmImage:     imageWithSC(legacySC),
			annotations: imageAnnotation,
			recorded:    legacySC,
		},
		{
			desc:        "recorded missing, image StorageClass not created yet",
			vmImage:     imageWithSC(imageSC),
			annotations: imageAnnotation,
			recorded:    legacySC,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			for _, name := range tc.storageClasses {
				err := clientset.Tracker().Add(&storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{Name: name},
				})
				assert.NoError(t, err)
			}
			if tc.vmImage != nil {
				assert.NoError(t, clientset.Tracker().Add(tc.vmImage))
			}

			scCache := fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses)
			vmImageCache := fakeclients.VirtualMachineImageCache(clientset.HarvesterhciV1beta1().VirtualMachineImages)

			got, err := util.ResolveBackupPVCStorageClass(scCache, vmImageCache, tc.annotations, tc.recorded)

			if tc.expected == "" {
				if assert.Error(t, err) {
					assert.True(t, apierrors.IsNotFound(err))
					assert.Contains(t, err.Error(), tc.recorded)
				}
				assert.Nil(t, got)
				return
			}

			assert.NoError(t, err)
			if assert.NotNil(t, got) {
				assert.Equal(t, tc.expected, got.Name)
			}
		})
	}
}
