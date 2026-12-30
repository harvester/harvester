package common

import (
	"strings"
	"testing"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestCheckDisplayName(t *testing.T) {
	maxLenDisplayName := strings.Repeat("a", 63)
	tooLongDisplayName := strings.Repeat("a", 64)

	testCases := []struct {
		name           string
		displayName    string
		existingImages []*harvesterv1.VirtualMachineImage
		expectErr      bool
		errContains    string
	}{
		{
			name:        "rejects empty displayName",
			displayName: "",
			expectErr:   true,
			errContains: "displayName is required",
		},
		{
			name:        "accepts displayName with 63 chars",
			displayName: maxLenDisplayName,
			expectErr:   false,
		},
		{
			name:        "rejects displayName with more than 63 chars",
			displayName: tooLongDisplayName,
			expectErr:   true,
			errContains: "must be no more than 63 characters",
		},
		{
			name:        "rejects displayName with invalid Kubernetes label value",
			displayName: "Invalid/Name",
			expectErr:   true,
			errContains: "displayName is not a valid Kubernetes label value",
		},
		{
			name:        "rejects duplicate displayName",
			displayName: "duplicate-name",
			existingImages: []*harvesterv1.VirtualMachineImage{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "existing-image",
						Namespace: "default",
						UID:       "existing-uid",
						Labels: map[string]string{
							util.LabelImageDisplayName: "duplicate-name",
						},
					},
				},
			},
			expectErr:   true,
			errContains: "A resource with the same name exists",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientSet := fake.NewSimpleClientset()
			for _, image := range tc.existingImages {
				err := clientSet.Tracker().Add(image)
				assert.NoError(t, err)
			}

			validator := &vmiValidator{
				vmiCache: fakeclients.VirtualMachineImageCache(clientSet.HarvesterhciV1beta1().VirtualMachineImages),
			}

			vmi := &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "new-image",
					Namespace: "default",
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					DisplayName: tc.displayName,
				},
			}

			err := validator.CheckDisplayName(vmi)
			if tc.expectErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.errContains)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCheckUpdateDisplayName(t *testing.T) {
	testCases := []struct {
		name           string
		oldDisplayName string
		newDisplayName string
		expectErr      bool
		errContains    string
	}{
		{
			name:           "accepts unchanged valid displayName",
			oldDisplayName: "valid-name",
			newDisplayName: "valid-name",
			expectErr:      false,
		},
		{
			name:           "rejects changed displayName",
			oldDisplayName: "old-name",
			newDisplayName: "new-name",
			expectErr:      true,
			errContains:    "displayName cannot be modified",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientSet := fake.NewSimpleClientset()
			validator := &vmiValidator{
				vmiCache: fakeclients.VirtualMachineImageCache(clientSet.HarvesterhciV1beta1().VirtualMachineImages),
			}

			oldVMI := &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "update-image",
					Namespace: "default",
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					DisplayName: tc.oldDisplayName,
				},
			}

			newVMI := &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "update-image",
					Namespace: "default",
				},
				Spec: harvesterv1.VirtualMachineImageSpec{
					DisplayName: tc.newDisplayName,
				},
			}

			err := validator.CheckUpdateDisplayName(oldVMI, newVMI)
			if tc.expectErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.errContains)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCheckBackingImageName(t *testing.T) {
	const biName = "vmi-06791a48-8d0d-4895-999b-28296f0e1c10"

	testCases := []struct {
		name             string
		backingImageName string
		imageID          string
		errContains      string
	}{
		{name: "backing image of another image", backingImageName: biName, imageID: "default/other", errContains: "already exists and does not belong to this image"},
		{name: "backing image without owner", backingImageName: biName, errContains: "already exists and does not belong to this image"},
		{name: "own backing image", backingImageName: biName, imageID: "default/image"},
		{name: "unused name", backingImageName: "my-image", imageID: "default/other"},
		{name: "field not set", imageID: "default/other"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientSet := fake.NewSimpleClientset(&lhv1beta2.BackingImage{ObjectMeta: metav1.ObjectMeta{
				Name:        biName,
				Namespace:   util.LonghornSystemNamespaceName,
				Annotations: map[string]string{util.AnnotationImageID: tc.imageID},
			}})
			validator := &vmiValidator{
				vmiCache: fakeclients.VirtualMachineImageCache(clientSet.HarvesterhciV1beta1().VirtualMachineImages),
				scCache:  fakeclients.StorageClassCache(clientSet.StorageV1().StorageClasses),
				biCache:  fakeclients.BackingImageCache(clientSet.LonghornV1beta2().BackingImages),
			}

			err := validator.CheckBackingImageName(&harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: "default"},
				Spec:       harvesterv1.VirtualMachineImageSpec{BackingImageName: tc.backingImageName},
			})
			if tc.errContains == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.errContains)
			}
		})
	}
}
