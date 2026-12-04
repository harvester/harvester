package virtualmachine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	ctlcdiv1 "github.com/harvester/harvester/pkg/generated/controllers/cdi.kubevirt.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

type fakeCDIConfigCache struct {
	ctlcdiv1.CDIConfigCache
	config *cdiv1.CDIConfig
}

func (f fakeCDIConfigCache) Get(name string) (*cdiv1.CDIConfig, error) {
	if f.config == nil || f.config.Name != name {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "cdi.kubevirt.io", Resource: "cdiconfigs"}, name)
	}
	return f.config, nil
}

func TestMinFilesystemTargetSize(t *testing.T) {
	gi := int64(1024 * 1024 * 1024)
	mi := int64(1024 * 1024)
	assert.Equal(t, 1150*mi, MinFilesystemTargetSize(gi, 0.06))
	assert.Equal(t, int64(104267)*mi, MinFilesystemTargetSize(96*gi, 0.06))
	assert.Equal(t, 1024*mi+64*mi, MinFilesystemTargetSize(gi, 0))
}

func TestValidateFilesystemTargetCapacity(t *testing.T) {
	block := corev1.PersistentVolumeBlock
	fs := corev1.PersistentVolumeFilesystem

	source := func(mode *corev1.PersistentVolumeMode, size string) util.VolumeClaimTemplateEntry {
		return util.VolumeClaimTemplateEntry{
			PersistentVolumeClaim: corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "source-pvc"},
				Spec: corev1.PersistentVolumeClaimSpec{
					VolumeMode: mode,
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
					},
				},
			},
			TargetVolume: "target-pvc",
		}
	}
	target := func(mode *corev1.PersistentVolumeMode, sc, size string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "target-pvc", Namespace: "default"},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeMode:       mode,
				StorageClassName: &sc,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
				},
			},
		}
	}
	cdiConfig := &cdiv1.CDIConfig{
		ObjectMeta: metav1.ObjectMeta{Name: cdiConfigName},
		Status: cdiv1.CDIConfigStatus{
			FilesystemOverhead: &cdiv1.FilesystemOverhead{
				Global:       "0.06",
				StorageClass: map[string]cdiv1.Percent{"thin-nfs": "0.01", "bad": "abc"},
			},
		},
	}

	testCases := []struct {
		name        string
		cache       ctlcdiv1.CDIConfigCache
		entry       util.VolumeClaimTemplateEntry
		target      *corev1.PersistentVolumeClaim
		errContains string
	}{
		{
			name:   "Block source to Block target of the same size passes",
			cache:  fakeCDIConfigCache{config: cdiConfig},
			entry:  source(&block, "1Gi"),
			target: target(&block, "netapp-iscsi", "1Gi"),
		},
		{
			name:        "Block source to Filesystem target of the same size is rejected",
			cache:       fakeCDIConfigCache{config: cdiConfig},
			entry:       source(&block, "1Gi"),
			target:      target(&fs, "netapp-nfs", "1Gi"),
			errContains: "a Filesystem volume of at least 1150Mi",
		},
		{
			name:        "Filesystem target with unset volumeMode is treated as Filesystem",
			cache:       fakeCDIConfigCache{config: cdiConfig},
			entry:       source(&block, "96Gi"),
			target:      target(nil, "netapp-nfs", "96Gi"),
			errContains: "(6.0% for storage class netapp-nfs)",
		},
		{
			name:   "Filesystem target large enough for the overhead passes",
			cache:  fakeCDIConfigCache{config: cdiConfig},
			entry:  source(&block, "1Gi"),
			target: target(&fs, "netapp-nfs", "1150Mi"),
		},
		{
			name:        "Filesystem target sized like CDI without the margin is rejected",
			cache:       fakeCDIConfigCache{config: cdiConfig},
			entry:       source(&block, "1Gi"),
			target:      target(&fs, "netapp-nfs", "1138166334"),
			errContains: "a Filesystem volume of at least 1150Mi",
		},
		{
			name:   "per storage class overhead overrides the global value",
			cache:  fakeCDIConfigCache{config: cdiConfig},
			entry:  source(&block, "1Gi"),
			target: target(&fs, "thin-nfs", "1099Mi"),
		},
		{
			name:        "invalid per storage class overhead falls back to the global value",
			cache:       fakeCDIConfigCache{config: cdiConfig},
			entry:       source(&block, "1Gi"),
			target:      target(&fs, "bad", "1099Mi"),
			errContains: "(6.0% for storage class bad)",
		},
		{
			name:        "missing CDIConfig falls back to the CDI default",
			cache:       fakeCDIConfigCache{},
			entry:       source(&block, "1Gi"),
			target:      target(&fs, "netapp-nfs", "1Gi"),
			errContains: "(5.5% for storage class netapp-nfs)",
		},
		{
			name:   "Filesystem source is not checked",
			cache:  fakeCDIConfigCache{config: cdiConfig},
			entry:  source(&fs, "1Gi"),
			target: target(&fs, "netapp-nfs", "1Gi"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			v := &vmValidator{cdiConfigCache: tc.cache}
			err := v.validateFilesystemTargetCapacity(tc.entry, tc.target, "metadata.annotations")
			if tc.errContains == "" {
				assert.NoError(t, err)
				return
			}
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tc.errContains)
		})
	}
}
