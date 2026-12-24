package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/longhorn/backupstore"
	lhv1 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	ctllonghornv1 "github.com/harvester/harvester/pkg/generated/controllers/longhorn.io/v1beta2"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func volumeBackupFromImage(imageID string, scName *string) harvesterv1.VolumeBackup {
	return harvesterv1.VolumeBackup{
		PersistentVolumeClaim: harvesterv1.PersistentVolumeClaimSourceSpec{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{util.AnnotationImageID: imageID},
			},
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: scName},
		},
	}
}

func TestResolveImageSC(t *testing.T) {
	tests := []struct {
		name       string
		imageID    string
		url        string
		disks      []harvesterv1.VolumeBackup
		expected   string
		errorParts []string
	}{
		{name: "no backup references the image", imageID: "default/image-a", expected: ""},
		{
			name: "legacy name", imageID: "default/image-a", expected: "longhorn-image-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("longhorn-image-a")),
			},
		},
		{
			name: "duplicate references", imageID: "default/image-a", expected: "longhorn-image-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("longhorn-image-a")),
				volumeBackupFromImage("default/image-a", ptr.To("longhorn-image-a")),
			},
		},
		{
			name: "missing annotation or SC name", imageID: "default/image-a", expected: "",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("", ptr.To("harvester-longhorn")),
				volumeBackupFromImage("default/image-a", nil),
				volumeBackupFromImage("default/image-a", ptr.To("")),
			},
		},
		{
			name: "unrelated image", imageID: "default/image-a", expected: "",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-b", ptr.To("other-sc")),
			},
		},
		{
			name: "distinct images and names", imageID: "default/image-a", expected: "legacy-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("legacy-a")),
				volumeBackupFromImage("other/image-a", ptr.To("legacy-b")),
			},
		},
		{
			name: "one image with multiple names", imageID: "default/image-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("legacy-a")),
				volumeBackupFromImage("default/image-a", ptr.To("lh-new-a")),
			},
			errorParts: []string{"default/image-a", "legacy-a", "lh-new-a"},
		},
		{
			name: "images in one namespace share an SC", imageID: "default/image-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("shared-sc")),
				volumeBackupFromImage("default/image-b", ptr.To("shared-sc")),
			},
			errorParts: []string{"default/image-a", "default/image-b", "shared-sc"},
		},
		{
			name: "images across namespaces share an SC", imageID: "default/image-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("shared-sc")),
				volumeBackupFromImage("other/image-a", ptr.To("shared-sc")),
			},
			errorParts: []string{"default/image-a", "other/image-a", "shared-sc"},
		},
		{
			name: "other claimant is also rejected", imageID: "other/image-a",
			disks: []harvesterv1.VolumeBackup{
				volumeBackupFromImage("default/image-a", ptr.To("shared-sc")),
				volumeBackupFromImage("other/image-a", ptr.To("shared-sc")),
			},
			errorParts: []string{"default/image-a", "other/image-a", "shared-sc"},
		},
		{
			name: "URL is not used for the name", imageID: "default/image-a",
			url: "s3://bucket?backingImage=custom-image", expected: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var backups []*VirtualMachineBackupMetadata
			for _, disk := range test.disks {
				backups = append(backups, &VirtualMachineBackupMetadata{
					VolumeBackups: []harvesterv1.VolumeBackup{disk},
				})
			}
			namespace, name, found := strings.Cut(test.imageID, "/")
			require.True(t, found)
			url := test.url
			if url == "" {
				url = "s3://bucket?backingImage=vmi-original-uid"
			}
			metadata := &VirtualMachineImageMetadata{Namespace: namespace, Name: name, URL: url}
			scName, err := resolveImageSC(metadata, backups)
			if len(test.errorParts) > 0 {
				require.Error(t, err)
				require.Empty(t, scName)
				for _, part := range test.errorParts {
					require.Contains(t, err.Error(), part)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.expected, scName)
		})
	}
}

type imageMetadataStore struct {
	backupstore.BackupStoreDriver
	names []string
	files map[string][]byte
}

func (s *imageMetadataStore) List(string) ([]string, error) {
	return s.names, nil
}

func (s *imageMetadataStore) FileExists(path string) bool {
	_, exists := s.files[path]
	return exists
}

func (s *imageMetadataStore) Read(path string) (io.ReadCloser, error) {
	data, exists := s.files[path]
	if !exists {
		return nil, fmt.Errorf("metadata not found: %s", path)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

type metadataBackupImageCache struct {
	ctllonghornv1.BackupBackingImageCache
	images []*lhv1.BackupBackingImage
}

func (c *metadataBackupImageCache) List(string, labels.Selector) ([]*lhv1.BackupBackingImage, error) {
	return c.images, nil
}

func TestSyncVMImagesFromFolderRejectsAmbiguity(t *testing.T) {
	client := fake.NewSimpleClientset()
	kubeClient := kubefake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceDefault},
	})
	backingImages := &metadataBackupImageCache{}
	handler := &MetadataHandler{
		vmImages:                        fakeclients.VirtualMachineImageClient(client.HarvesterhciV1beta1().VirtualMachineImages),
		vmImageCache:                    fakeclients.VirtualMachineImageCache(client.HarvesterhciV1beta1().VirtualMachineImages),
		namespaceCache:                  fakeclients.NamespaceCache(kubeClient.CoreV1().Namespaces),
		longhornBackupBackingImageCache: backingImages,
		backingImageCache:               fakeclients.BackingImageCache(client.LonghornV1beta2().BackingImages),
	}
	store := &imageMetadataStore{files: map[string][]byte{}}
	folder := "images/default"
	var backups []*VirtualMachineBackupMetadata
	for _, name := range []string{"blocked-a", "blocked-b", "good", "fallback"} {
		scName := "shared-sc"
		if name == "good" {
			scName = "good-sc"
		}
		if name != "fallback" {
			backups = append(backups, &VirtualMachineBackupMetadata{
				VolumeBackups: []harvesterv1.VolumeBackup{
					volumeBackupFromImage("default/"+name, ptr.To(scName)),
				},
			})
		}
		metadata := VirtualMachineImageMetadata{
			Name: name, DisplayName: name,
			URL:      "s3://bucket?backingImage=vmi-" + name,
			Checksum: "checksum-" + name,
		}
		data, err := json.Marshal(metadata)
		require.NoError(t, err)
		fileName := name + ".cfg"
		store.names = append(store.names, fileName)
		store.files[filepath.Join(folder, fileName)] = data
		backingImages.images = append(backingImages.images, &lhv1.BackupBackingImage{
			Status: lhv1.BackupBackingImageStatus{
				BackingImage: "vmi-" + name,
				State:        lhv1.BackupStateCompleted,
				Checksum:     metadata.Checksum,
			},
		})
	}

	err := handler.syncVMImagesFromFolder(folder, store, backups)
	require.Error(t, err)
	for _, part := range []string{"default/blocked-a", "default/blocked-b", "shared-sc"} {
		require.Contains(t, err.Error(), part)
	}
	images, err := client.HarvesterhciV1beta1().VirtualMachineImages("default").List(
		context.Background(), metav1.ListOptions{},
	)
	require.NoError(t, err)
	require.Len(t, images.Items, 1)
	createdNames := map[string]string{}
	for _, image := range images.Items {
		require.NotEmpty(t, image.Spec.BackingImageName)
		createdNames[image.Name] = image.Spec.BackingImageName
	}
	require.Equal(t, map[string]string{"good": "good-sc"}, createdNames)
}

func TestCheckImageSCOwner(t *testing.T) {
	backingImage := func(name, owner string) *lhv1.BackingImage {
		bi := &lhv1.BackingImage{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: util.LonghornSystemNamespaceName,
		}}
		if owner != "" {
			bi.Annotations = map[string]string{util.AnnotationImageID: owner}
		}
		return bi
	}
	longhornSC := func(name, biName string) *storagev1.StorageClass {
		sc := &storagev1.StorageClass{
			ObjectMeta:  metav1.ObjectMeta{Name: name},
			Provisioner: util.CSIProvisionerLonghorn,
		}
		if biName != "" {
			sc.Parameters = map[string]string{util.LonghornOptionBackingImageName: biName}
		}
		return sc
	}

	client := fake.NewSimpleClientset(
		backingImage("vmi-db274322-3f93-4952-90b0-85c6474fa3d1", "default/image-gatea"),
		backingImage("vmi-be194b28-805a-4985-815f-760dae24f5e7", "vm-test/image-v46wn"),
		backingImage("vmi-no-owner", ""),
	)
	handler := &MetadataHandler{
		backingImageCache: fakeclients.BackingImageCache(client.LonghornV1beta2().BackingImages),
	}

	tests := []struct {
		name        string
		vb          harvesterv1.VolumeBackup
		sc          *storagev1.StorageClass
		reasonParts []string
	}{
		{
			name: "storage class of its own image",
			vb:   volumeBackupFromImage("default/image-gatea", ptr.To("longhorn-image-gatea")),
			sc:   longhornSC("longhorn-image-gatea", "vmi-db274322-3f93-4952-90b0-85c6474fa3d1"),
		},
		{
			name:        "storage class of another image",
			vb:          volumeBackupFromImage("default/image-gatea", ptr.To("longhorn-image-gatea")),
			sc:          longhornSC("longhorn-image-gatea", "vmi-be194b28-805a-4985-815f-760dae24f5e7"),
			reasonParts: []string{"longhorn-image-gatea", "vm-test/image-v46wn", "default/image-gatea"},
		},
		{
			name:        "backing image missing",
			vb:          volumeBackupFromImage("default/image-gatea", ptr.To("longhorn-image-gatea")),
			sc:          longhornSC("longhorn-image-gatea", "vmi-11111111-2222-3333-4444-555555555555"),
			reasonParts: []string{"vmi-11111111-2222-3333-4444-555555555555", "not found"},
		},
		{
			name: "backing image without owner",
			vb:   volumeBackupFromImage("default/image-gatea", ptr.To("longhorn-image-gatea")),
			sc:   longhornSC("longhorn-image-gatea", "vmi-no-owner"),
		},
		{
			name: "disk not from an image",
			vb:   volumeBackupFromImage("", ptr.To("harvester-longhorn")),
			sc:   longhornSC("harvester-longhorn", ""),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reason, err := handler.checkImageSCOwner(&tc.vb, tc.sc)
			require.NoError(t, err)
			if len(tc.reasonParts) == 0 {
				require.Empty(t, reason)
				return
			}
			for _, part := range tc.reasonParts {
				require.Contains(t, reason, part)
			}
		})
	}
}

func TestCheckDependentStorageClassExistRejectsForeignSC(t *testing.T) {
	client := fake.NewSimpleClientset(
		&lhv1.BackingImage{ObjectMeta: metav1.ObjectMeta{
			Name:        "vmi-be194b28-805a-4985-815f-760dae24f5e7",
			Namespace:   util.LonghornSystemNamespaceName,
			Annotations: map[string]string{util.AnnotationImageID: "vm-test/image-v46wn"},
		}},
		&storagev1.StorageClass{
			ObjectMeta:  metav1.ObjectMeta{Name: "longhorn-image-gatea"},
			Provisioner: util.CSIProvisionerLonghorn,
			Parameters: map[string]string{
				util.LonghornOptionBackingImageName: "vmi-be194b28-805a-4985-815f-760dae24f5e7",
			},
		},
	)
	handler := &MetadataHandler{
		storageClassCache: fakeclients.StorageClassCache(client.StorageV1().StorageClasses),
		backingImageCache: fakeclients.BackingImageCache(client.LonghornV1beta2().BackingImages),
	}

	backup := &VirtualMachineBackupMetadata{
		Name: "backup-gatea", Namespace: "default",
		VolumeBackups: []harvesterv1.VolumeBackup{
			volumeBackupFromImage("default/image-gatea", ptr.To("longhorn-image-gatea")),
		},
	}
	require.False(t, handler.checkDependentStorageClassExist(backup))
}

func TestRestoreImageChecksums(t *testing.T) {
	const checksum = "expected-checksum"
	backup := func(name string, state lhv1.BackupState, sum string) *lhv1.BackupBackingImage {
		return &lhv1.BackupBackingImage{
			Status: lhv1.BackupBackingImageStatus{BackingImage: name, State: state, Checksum: sum},
		}
	}
	ready := backup("vmi-source", lhv1.BackupStateCompleted, checksum)
	pending := backup("vmi-source", lhv1.BackupStateInProgress, checksum)
	other := backup("vmi-other", lhv1.BackupStateCompleted, checksum)
	otherPending := backup("vmi-other", lhv1.BackupStateInProgress, checksum)
	mismatch := backup("vmi-source", lhv1.BackupStateCompleted, "different")
	missing := backup("vmi-source", lhv1.BackupStateCompleted, "")
	deleting := ready.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	otherTarget := ready.DeepCopy()
	otherTarget.Spec.BackupTargetName = "other-target"

	tests := []struct {
		name             string
		backups          []*lhv1.BackupBackingImage
		metadataChecksum string
		localChecksum    *string
		wantCreated      bool
	}{
		{"fresh restore", []*lhv1.BackupBackingImage{otherPending, ready}, checksum, nil, true},
		{"other target first", []*lhv1.BackupBackingImage{otherTarget, ready}, checksum, nil, true},
		{"matching backup pending", []*lhv1.BackupBackingImage{other, pending}, checksum, nil, false},
		{"no matching backup", []*lhv1.BackupBackingImage{other}, checksum, nil, false},
		{"deleting backup", []*lhv1.BackupBackingImage{deleting}, checksum, nil, false},
		{"different target", []*lhv1.BackupBackingImage{otherTarget}, checksum, nil, false},
		{"backup mismatch", []*lhv1.BackupBackingImage{other, mismatch}, checksum, nil, false},
		{"missing backup checksum", []*lhv1.BackupBackingImage{missing}, checksum, nil, false},
		{"missing metadata checksum", []*lhv1.BackupBackingImage{ready}, "", nil, false},
		{"both checksums empty", []*lhv1.BackupBackingImage{missing}, "", nil, false},
		{"matching local image", []*lhv1.BackupBackingImage{ready}, checksum, ptr.To(checksum), true},
		{"local mismatch", []*lhv1.BackupBackingImage{ready}, checksum, ptr.To("different"), false},
		{"missing local checksum", []*lhv1.BackupBackingImage{ready}, checksum, ptr.To(""), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			if tc.localChecksum != nil {
				bi := &lhv1.BackingImage{
					ObjectMeta: metav1.ObjectMeta{Name: "vmi-source", Namespace: util.LonghornSystemNamespaceName},
					Spec:       lhv1.BackingImageSpec{Checksum: checksum},
					Status:     lhv1.BackingImageStatus{Checksum: *tc.localChecksum},
				}
				backingImages := client.LonghornV1beta2().BackingImages(bi.Namespace)
				_, err := backingImages.Create(context.Background(), bi, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			kubeClient := kubefake.NewSimpleClientset(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
			})
			handler := &MetadataHandler{
				vmImages:                        fakeclients.VirtualMachineImageClient(client.HarvesterhciV1beta1().VirtualMachineImages),
				vmImageCache:                    fakeclients.VirtualMachineImageCache(client.HarvesterhciV1beta1().VirtualMachineImages),
				namespaceCache:                  fakeclients.NamespaceCache(kubeClient.CoreV1().Namespaces),
				backingImageCache:               fakeclients.BackingImageCache(client.LonghornV1beta2().BackingImages),
				longhornBackupBackingImageCache: &metadataBackupImageCache{images: tc.backups},
			}
			metadata := VirtualMachineImageMetadata{
				Namespace: "default", Name: "image-a", DisplayName: "image-a",
				URL: "s3://bucket?backingImage=vmi-source", Checksum: tc.metadataChecksum,
			}
			err := handler.createVMImageIfNotExist(metadata, "longhorn-image-a")
			require.NoError(t, err)
			images, err := handler.vmImageCache.List(metadata.Namespace, labels.Everything())
			require.NoError(t, err)
			if !tc.wantCreated {
				require.Empty(t, images)
				return
			}
			require.Len(t, images, 1)
			require.Equal(t, checksum, images[0].Spec.Checksum)
		})
	}
}

func TestAmbiguousImageBackup(t *testing.T) {
	backup := &lhv1.BackupBackingImage{
		Status: lhv1.BackupBackingImageStatus{
			BackingImage: "vmi-source",
			State:        lhv1.BackupStateCompleted,
			Checksum:     "expected",
		},
	}
	other := backup.DeepCopy()
	other.Status.Checksum = "different"
	handler := &MetadataHandler{
		longhornBackupBackingImageCache: &metadataBackupImageCache{
			images: []*lhv1.BackupBackingImage{backup, other},
		},
	}
	match, err := handler.findCompletedImageBackup("vmi-source")
	require.ErrorContains(t, err, "multiple completed backups")
	require.Nil(t, match)
}

func TestRestoreMissingVMImageWaitsForBackup(t *testing.T) {
	client := fake.NewSimpleClientset()
	kubeClient := kubefake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceDefault},
	})
	handler := &MetadataHandler{
		vmImages:          fakeclients.VirtualMachineImageClient(client.HarvesterhciV1beta1().VirtualMachineImages),
		vmImageCache:      fakeclients.VirtualMachineImageCache(client.HarvesterhciV1beta1().VirtualMachineImages),
		namespaceCache:    fakeclients.NamespaceCache(kubeClient.CoreV1().Namespaces),
		backingImageCache: fakeclients.BackingImageCache(client.LonghornV1beta2().BackingImages),
		longhornBackupBackingImageCache: &metadataBackupImageCache{images: []*lhv1.BackupBackingImage{{
			Status: lhv1.BackupBackingImageStatus{
				BackingImage: "vmi-image-a",
				State:        lhv1.BackupStateCompleted,
				Checksum:     "checksum-a",
			},
		}}},
	}

	metadata := &VirtualMachineImageMetadata{
		Namespace: "default", Name: "image-a", DisplayName: "image-a",
		URL: "s3://bucket?backingImage=vmi-image-a", Checksum: "checksum-a",
	}

	listImages := func() []harvesterv1.VirtualMachineImage {
		images, err := client.HarvesterhciV1beta1().VirtualMachineImages("default").List(
			context.Background(), metav1.ListOptions{},
		)
		require.NoError(t, err)
		return images.Items
	}

	// First refresh: the image metadata and its completed backing image backup
	// are on the backup target, but no VM backup references the image yet.
	require.NoError(t, handler.restoreMissingVMImage(metadata, nil))
	require.Empty(t, listImages())

	// Second refresh: a VM backup that recorded the legacy StorageClass appears.
	backups := []*VirtualMachineBackupMetadata{{
		VolumeBackups: []harvesterv1.VolumeBackup{
			volumeBackupFromImage("default/image-a", ptr.To("longhorn-image-a")),
		},
	}}
	require.NoError(t, handler.restoreMissingVMImage(metadata, backups))
	images := listImages()
	require.Len(t, images, 1)
	require.Equal(t, "longhorn-image-a", images[0].Spec.BackingImageName)
}
