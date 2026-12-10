package common

import (
	"testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/stretchr/testify/assert"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGetStorageClassName(t *testing.T) {
	type input struct {
		storageclasses []*storagev1.StorageClass
		vmi            *harvesterv1.VirtualMachineImage
	}
	type output struct {
		name string
	}
	testcases := []struct {
		desc string
		in   input
		ex   output
	}{
		{
			desc: "CDI Backend with foobar StorageClass",
			in: input{
				storageclasses: []*storagev1.StorageClass{},
				vmi: &harvesterv1.VirtualMachineImage{
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:                harvesterv1.VMIBackendCDI,
						TargetStorageClassName: "foobar",
					},
				},
			},
			ex: output{name: "foobar"},
		},
		{
			desc: "StorageClass lh-$UID",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "lh-abcdefghi-jklmno-pqrstu-123456",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend: harvesterv1.VMIBackendBackingImage,
					},
				},
			},
			ex: output{name: "lh-abcdefghi-jklmno-pqrstu-123456"},
		},
		{
			desc: "StorageClass longhorn-$NAME",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "longhorn-image-foobar",
						},
						Parameters: map[string]string{
							"backingImage": "vmi-abcdefghi-jklmno-pqrstu-123456",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend: harvesterv1.VMIBackendBackingImage,
					},
				},
			},
			ex: output{name: "longhorn-image-foobar"},
		},
		{
			desc: "Legacy SC of a same-named image is not used",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "longhorn-image-foobar",
						},
						Parameters: map[string]string{
							"backingImage": "vmi-11111111-2222-3333-4444-555555555555",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "team-b",
						Name:      "image-foobar",
						UID:       "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend: harvesterv1.VMIBackendBackingImage,
					},
				},
			},
			ex: output{name: "lh-abcdefghi-jklmno-pqrstu-123456"},
		},
		{
			desc: "StorageClass not found",
			in: input{
				storageclasses: []*storagev1.StorageClass{},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend: harvesterv1.VMIBackendBackingImage,
					},
				},
			},
			ex: output{name: "lh-abcdefghi-jklmno-pqrstu-123456"},
		},
		{
			desc: "Restore without an explicit name uses the current image UID",
			in: input{
				storageclasses: []*storagev1.StorageClass{},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:    harvesterv1.VMIBackendBackingImage,
						SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
						URL:        "s3://mybucket@pcloud/?backingImage=vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
					},
				},
			},
			ex: output{name: "lh-abcdefghi-jklmno-pqrstu-123456"},
		},
		{
			desc: "Restore StorageClass uses existing legacy name",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "longhorn-image-foobar",
						},
						Parameters: map[string]string{
							"backingImage": "vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:    harvesterv1.VMIBackendBackingImage,
						SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
						URL:        "s3://mybucket@pcloud/?backingImage=vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
					},
				},
			},
			ex: output{name: "longhorn-image-foobar"},
		},
		{
			desc: "Restore without an explicit name uses an existing legacy SC",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "lh-06791a48-8d0d-4895-999b-28296f0e1c10",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "longhorn-image-foobar",
						},
						Parameters: map[string]string{
							"backingImage": "vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:    harvesterv1.VMIBackendBackingImage,
						SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
						URL:        "s3://mybucket@pcloud/?backingImage=vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
					},
				},
			},
			ex: output{name: "longhorn-image-foobar"},
		},
		{
			desc: "Restore without an explicit name keeps its URL-derived SC",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "lh-06791a48-8d0d-4895-999b-28296f0e1c10",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:    harvesterv1.VMIBackendBackingImage,
						SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
						URL:        "s3://mybucket@pcloud/?backingImage=vmi-06791a48-8d0d-4895-999b-28296f0e1c10",
					},
				},
			},
			ex: output{name: "lh-06791a48-8d0d-4895-999b-28296f0e1c10"},
		},
		{
			desc: "Custom storage class name override",
			in: input{
				storageclasses: []*storagev1.StorageClass{},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:          harvesterv1.VMIBackendBackingImage,
						BackingImageName: "my-custom-storage-class",
					},
				},
			},
			ex: output{name: "my-custom-storage-class"},
		},
		{
			desc: "Explicit name overrides an existing legacy SC",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "longhorn-image-foobar",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:          harvesterv1.VMIBackendBackingImage,
						BackingImageName: "my-custom-storage-class",
					},
				},
			},
			ex: output{name: "my-custom-storage-class"},
		},
		{
			desc: "Explicit name overrides an existing UID-derived SC",
			in: input{
				storageclasses: []*storagev1.StorageClass{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "lh-06791a48-8d0d-4895-999b-28296f0e1c10",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "longhorn-image-foobar",
						},
					},
				},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "06791a48-8d0d-4895-999b-28296f0e1c10",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:          harvesterv1.VMIBackendBackingImage,
						BackingImageName: "my-custom-storage-class",
					},
				},
			},
			ex: output{name: "my-custom-storage-class"},
		},
		{
			desc: "Restore without an explicit name ignores a custom name in the backup URL",
			in: input{
				storageclasses: []*storagev1.StorageClass{},
				vmi: &harvesterv1.VirtualMachineImage{
					ObjectMeta: metav1.ObjectMeta{
						Name: "image-foobar",
						UID:  "abcdefghi-jklmno-pqrstu-123456",
					},
					Spec: harvesterv1.VirtualMachineImageSpec{
						Backend:    harvesterv1.VMIBackendBackingImage,
						SourceType: harvesterv1.VirtualMachineImageSourceTypeRestore,
						URL:        "s3://mybucket@pcloud/?backingImage=my-custom-storage-class",
					},
				},
			},
			ex: output{name: "lh-abcdefghi-jklmno-pqrstu-123456"},
		},
	}

	for _, tc := range testcases {
		var res output
		var clientset = fake.NewSimpleClientset()

		for _, sc := range tc.in.storageclasses {
			err := clientset.Tracker().Add(sc)
			assert.Nil(t, err, "failed creating mock resources")
		}

		var vmio = &vmiOperator{
			scCache: fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
		}

		res.name = vmio.GetStorageClassName(tc.in.vmi)

		assert.Equal(t, res.name, tc.ex.name, tc.desc)
	}
}

func TestGetStorageClassNameExplicitRestore(t *testing.T) {
	image := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{Name: "image-restored", UID: "new-image-uid"},
		Spec: harvesterv1.VirtualMachineImageSpec{
			Backend:          harvesterv1.VMIBackendBackingImage,
			SourceType:       harvesterv1.VirtualMachineImageSourceTypeRestore,
			BackingImageName: "longhorn-image-original",
			URL:              "s3://bucket?backingImage=vmi-original-uid",
		},
	}

	t.Run("explicit name needs no cache lookup", func(t *testing.T) {
		operator := &vmiOperator{}
		assert.Equal(t, image.Spec.BackingImageName, operator.GetStorageClassName(image))
	})
	t.Run("explicit name overrides an existing URL-derived SC", func(t *testing.T) {
		client := fake.NewSimpleClientset(&storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "lh-original-uid"},
		})
		operator := &vmiOperator{
			scCache: fakeclients.StorageClassCache(client.StorageV1().StorageClasses),
		}
		assert.Equal(t, image.Spec.BackingImageName, operator.GetStorageClassName(image))
	})
}
