package util_test

import (
	"testing"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	fakegenerated "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestGetBackingImageNameRestoreFromURL(t *testing.T) {
	const (
		imageUID                           = "faec4fac-4330-46c7-b6fb-314288a012cd"
		restoredBackingImage               = "vmi-06791a48-8d0d-4895-999b-28296f0e1c10"
		backingImageName                   = "my-custom-storage-class"
		restoreBackingImageURL             = "s3://mybucket@pcloud/?backingImage=" + restoredBackingImage
		restoreBackingImageURLWithOverride = "s3://mybucket@pcloud/?backingImage=" + backingImageName
	)

	tests := []struct {
		name     string
		vmi      *harvesterv1.VirtualMachineImage
		expected string
	}{
		{
			name: "restore image uses backingImage from url",
			vmi: &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-zxhcn",
					Namespace: "default",
					UID:       imageUID,
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
					URL:        restoreBackingImageURL,
				},
			},
			expected: restoredBackingImage,
		},
		{
			name: "restore image without backingImage in url uses image uid",
			vmi: &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-zxhcn",
					Namespace: "default",
					UID:       imageUID,
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
					URL:        "s3://mybucket@pcloud/",
				},
			},
			expected: "vmi-" + imageUID,
		},
		{
			name: "download image ignores backingImage url parameter",
			vmi: &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-zxhcn",
					Namespace: "default",
					UID:       imageUID,
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					SourceType: harvesterv1.VirtualMachineImageSourceTypeDownload,
					URL:        restoreBackingImageURL,
				},
			},
			expected: "vmi-" + imageUID,
		},
		{
			name: "download image with backingImage name",
			vmi: &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-zxhcn",
					Namespace: "default",
					UID:       imageUID,
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					SourceType:       harvesterv1.VirtualMachineImageSourceTypeDownload,
					URL:              restoreBackingImageURL,
					BackingImageName: backingImageName,
				},
			},
			expected: backingImageName,
		},
		{
			name: "restore image uses backingImage from url with custom backing image name",
			vmi: &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-zxhcn",
					Namespace: "default",
					UID:       imageUID,
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
					URL:        restoreBackingImageURLWithOverride,
				},
			},
			expected: backingImageName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fakegenerated.NewSimpleClientset()
			cache := fakeclients.BackingImageCache(cs.LonghornV1beta2().BackingImages)

			name, err := util.GetBackingImageName(cache, tt.vmi)
			require.NoError(t, err)
			require.Equal(t, tt.expected, name)
		})
	}
}

func TestGetBackingImageRestoreUsesURLName(t *testing.T) {
	const (
		legacyBackingImage   = "default-image-zxhcn"
		restoredBackingImage = "vmi-06791a48-8d0d-4895-999b-28296f0e1c10"
	)

	vmi := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "image-zxhcn",
			Namespace: "default",
			UID:       "faec4fac-4330-46c7-b6fb-314288a012cd",
		},
		Spec: harvesterv1.VirtualMachineImageSpec{
			SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
			URL:        "s3://mybucket@pcloud/?backingImage=" + restoredBackingImage,
		},
	}
	cs := fakegenerated.NewSimpleClientset(
		&lhv1beta2.BackingImage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      legacyBackingImage,
				Namespace: util.LonghornSystemNamespaceName,
				Annotations: map[string]string{
					util.AnnotationImageID: "default/image-zxhcn",
				},
			},
		},
		&lhv1beta2.BackingImage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      restoredBackingImage,
				Namespace: util.LonghornSystemNamespaceName,
				Annotations: map[string]string{
					util.AnnotationImageID: "default/image-zxhcn",
				},
			},
		},
	)
	cache := fakeclients.BackingImageCache(cs.LonghornV1beta2().BackingImages)

	bi, err := util.GetBackingImage(cache, vmi)
	require.NoError(t, err)
	require.Equal(t, restoredBackingImage, bi.Name)
}

func TestGetBackingImageNameRestoreUsesExistingLegacyName(t *testing.T) {
	const legacyBackingImage = "default-image-zxhcn"

	vmi := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "image-zxhcn",
			Namespace: "default",
			UID:       "faec4fac-4330-46c7-b6fb-314288a012cd",
		},
		Spec: harvesterv1.VirtualMachineImageSpec{
			SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
			URL:        "s3://mybucket@pcloud/?backingImage=vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
		},
	}
	cs := fakegenerated.NewSimpleClientset(
		&lhv1beta2.BackingImage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      legacyBackingImage,
				Namespace: util.LonghornSystemNamespaceName,
				Annotations: map[string]string{
					util.AnnotationImageID: "default/image-zxhcn",
				},
			},
		},
	)
	cache := fakeclients.BackingImageCache(cs.LonghornV1beta2().BackingImages)

	name, err := util.GetBackingImageName(cache, vmi)
	require.NoError(t, err)
	require.Equal(t, legacyBackingImage, name)

	bi, err := util.GetBackingImage(cache, vmi)
	require.NoError(t, err)
	require.Equal(t, legacyBackingImage, bi.Name)
}

func TestGetBackingImageOwnership(t *testing.T) {
	const otherBI = "vmi-06791a48-8d0d-4895-999b-28296f0e1c10"

	newBI := func(name, imageID string) *lhv1beta2.BackingImage {
		return &lhv1beta2.BackingImage{ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   util.LonghornSystemNamespaceName,
			Annotations: map[string]string{util.AnnotationImageID: imageID},
		}}
	}
	newVMI := func(namespace, name string, spec harvesterv1.VirtualMachineImageSpec) *harvesterv1.VirtualMachineImage {
		return &harvesterv1.VirtualMachineImage{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: "faec4fac-4330-46c7-b6fb-314288a012cd"},
			Spec:       spec,
		}
	}
	download := harvesterv1.VirtualMachineImageSpec{SourceType: harvesterv1.VirtualMachineImageSourceTypeDownload}

	tests := []struct {
		name         string
		vmi          *harvesterv1.VirtualMachineImage
		bi           *lhv1beta2.BackingImage
		expectedName string
		notOwned     bool
	}{
		{
			name: "spec.backingImageName of another image",
			vmi: newVMI("default", "image", harvesterv1.VirtualMachineImageSpec{
				SourceType:       harvesterv1.VirtualMachineImageSourceTypeDownload,
				BackingImageName: otherBI,
			}),
			bi:       newBI(otherBI, "default/other"),
			notOwned: true,
		},
		{
			name: "restore url naming the backing image of another image",
			vmi: newVMI("default", "image", harvesterv1.VirtualMachineImageSpec{
				SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
				URL:        "s3://bucket@region/?backingImage=" + otherBI,
			}),
			bi:       newBI(otherBI, "default/other"),
			notOwned: true,
		},
		{
			name:         "legacy name colliding with another image is skipped",
			vmi:          newVMI("vmi", "06791a48-8d0d-4895-999b-28296f0e1c10", download),
			bi:           newBI(otherBI, "default/other"),
			expectedName: "vmi-faec4fac-4330-46c7-b6fb-314288a012cd",
		},
		{
			name: "backing image without owner",
			vmi: newVMI("default", "image", harvesterv1.VirtualMachineImageSpec{
				SourceType:       harvesterv1.VirtualMachineImageSourceTypeDownload,
				BackingImageName: "unowned",
			}),
			bi:       newBI("unowned", ""),
			notOwned: true,
		},
		{
			name:         "own legacy backing image",
			vmi:          newVMI("default", "image-abc", download),
			bi:           newBI("default-image-abc", "default/image-abc"),
			expectedName: "default-image-abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fakegenerated.NewSimpleClientset(tt.bi)
			name, err := util.GetBackingImageName(fakeclients.BackingImageCache(cs.LonghornV1beta2().BackingImages), tt.vmi)
			if tt.notOwned {
				require.ErrorIs(t, err, util.ErrNotOwned)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectedName, name)
		})
	}
}

func TestGetImageMinimumSizeQuantity(t *testing.T) {
	tests := []struct {
		name        string
		virtualSize int64
		size        int64
		expected    int64
	}{
		{
			name:        "small image is not rounded to a whole GiB",
			virtualSize: 100000000,
			size:        100000000,
			expected:    100000000,
		},
		{
			name:        "non-GiB-aligned virtual size is kept",
			virtualSize: 2361393152,
			size:        735465984,
			expected:    2361393152,
		},
		{
			name:        "artifact size is used when larger",
			virtualSize: 100000000,
			size:        100000001,
			expected:    100000001,
		},
		{
			name: "unknown sizes result in a zero quantity",
		},
		{
			name:        "negative sizes result in a zero quantity",
			virtualSize: -1,
			size:        -1,
		},
		{
			name:        "artifact size is used when virtual size is negative",
			virtualSize: -1,
			size:        100000000,
			expected:    100000000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			image := &harvesterv1.VirtualMachineImage{
				Status: harvesterv1.VirtualMachineImageStatus{
					VirtualSize: tt.virtualSize,
					Size:        tt.size,
				},
			}
			require.Equal(t, tt.expected, util.GetImageMinimumSizeQuantity(image).Value())
		})
	}
}

func TestGetImageDiskSizeQuantity(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)

	tests := []struct {
		name        string
		virtualSize int64
		size        int64
		expected    int64
	}{
		{
			name:        "virtual size is used when larger",
			virtualSize: 5 * gib,
			size:        1 * gib,
			expected:    5 * gib,
		},
		{
			name:        "artifact size is used when larger",
			virtualSize: 1 * gib,
			size:        3 * gib,
			expected:    3 * gib,
		},
		{
			name:        "non-GiB-aligned size is rounded up to the next GiB",
			virtualSize: gib + 1,
			size:        0,
			expected:    2 * gib,
		},
		{
			name:        "zero sizes result in a zero quantity",
			virtualSize: 0,
			size:        0,
			expected:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			image := &harvesterv1.VirtualMachineImage{
				Status: harvesterv1.VirtualMachineImageStatus{
					VirtualSize: tt.virtualSize,
					Size:        tt.size,
				},
			}

			quantity, err := util.GetImageDiskSizeQuantity(image)
			require.NoError(t, err)
			require.Equal(t, tt.expected, quantity.Value())
		})
	}
}

func TestGetPVCSourceImage(t *testing.T) {
	image := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-image",
			Namespace: "default",
		},
	}

	goldenImage := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pvc",
			Namespace: "default",
		},
	}

	tests := []struct {
		name     string
		pvc      *corev1.PersistentVolumeClaim
		expected *harvesterv1.VirtualMachineImage
	}{
		{
			name: "pvc with imageId annotation resolves the referenced image",
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pvc",
					Namespace: "default",
					Annotations: map[string]string{
						util.AnnotationImageID: "default/test-image",
					},
				},
			},
			expected: image,
		},
		{
			name: "golden image pvc resolves the same-named image",
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pvc",
					Namespace: "default",
					Annotations: map[string]string{
						util.AnnotationGoldenImage: "true",
					},
				},
			},
			expected: goldenImage,
		},
		{
			name: "pvc without any image annotation has no source image",
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pvc",
					Namespace: "default",
				},
			},
			expected: nil,
		},
		{
			name: "malformed imageId annotation has no source image",
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pvc",
					Namespace: "default",
					Annotations: map[string]string{
						util.AnnotationImageID: "test-image",
					},
				},
			},
			expected: nil,
		},
		{
			name: "imageId annotation referencing a non-existent image has no source image",
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pvc",
					Namespace: "default",
					Annotations: map[string]string{
						util.AnnotationImageID: "default/does-not-exist",
					},
				},
			},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fakegenerated.NewSimpleClientset(image, goldenImage)
			cache := fakeclients.VirtualMachineImageCache(cs.HarvesterhciV1beta1().VirtualMachineImages)

			result, err := util.GetPVCSourceImage(tt.pvc, cache)
			require.NoError(t, err)
			if tt.expected == nil {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			require.Equal(t, tt.expected.Name, result.Name)
			require.Equal(t, tt.expected.Namespace, result.Namespace)
		})
	}
}

func TestGetImageStorageClassParametersRestoreFromURL(t *testing.T) {
	const restoredBackingImage = "vmi-06791a48-8d0d-4895-999b-28296f0e1c10"

	vmi := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "image-zxhcn",
			Namespace: "default",
			UID:       "faec4fac-4330-46c7-b6fb-314288a012cd",
		},
		Spec: harvesterv1.VirtualMachineImageSpec{
			SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
			URL:        "s3://mybucket@pcloud/?backingImage=" + restoredBackingImage,
			StorageClassParameters: map[string]string{
				"numberOfReplicas": "2",
			},
		},
	}
	cs := fakegenerated.NewSimpleClientset()
	cache := fakeclients.BackingImageCache(cs.LonghornV1beta2().BackingImages)

	params, err := util.GetImageStorageClassParameters(cache, vmi)
	require.NoError(t, err)
	require.Equal(t, restoredBackingImage, params[util.LonghornOptionBackingImageName])
	require.Equal(t, "2", params["numberOfReplicas"])
}
