package backingimage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/require"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	fakegenerated "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/image/backend"
	"github.com/harvester/harvester/pkg/image/common"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const (
	otherUID = "06791a48-8d0d-4895-999b-28296f0e1c10"
	otherBI  = "vmi-" + otherUID
	otherSC  = "lh-" + otherUID
	otherID  = "default/other"
	imageUID = "faec4fac-4330-46c7-b6fb-314288a012cd"
)

type testEnv struct {
	t       *testing.T
	cs      *fakegenerated.Clientset
	backend backend.Backend
	vmio    common.VMIOperator
}

func newTestEnv(t *testing.T, objs ...runtime.Object) *testEnv {
	cs := fakegenerated.NewSimpleClientset(objs...)
	vmiClient := fakeclients.VirtualMachineImageClient(cs.HarvesterhciV1beta1().VirtualMachineImages)
	vmiCache := fakeclients.VirtualMachineImageCache(cs.HarvesterhciV1beta1().VirtualMachineImages)
	scCache := fakeclients.StorageClassCache(cs.StorageV1().StorageClasses)
	vmio, err := common.GetVMIOperator(vmiClient, vmiCache, scCache, http.Client{})
	require.NoError(t, err)

	return &testEnv{t: t, cs: cs, vmio: vmio, backend: GetBackend(context.Background(),
		fakeclients.StorageClassClient(cs.StorageV1().StorageClasses), scCache, nil,
		fakeclients.BackingImageClient(cs.LonghornV1beta2().BackingImages),
		fakeclients.BackingImageCache(cs.LonghornV1beta2().BackingImages),
		nil, nil, vmiClient, vmiCache, vmio)}
}

func newBackingImage(name, imageID string) *lhv1beta2.BackingImage {
	return &lhv1beta2.BackingImage{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Namespace:   util.LonghornSystemNamespaceName,
		Annotations: map[string]string{util.AnnotationImageID: imageID},
	}}
}

func newStorageClass(name, biName string) *storagev1.StorageClass {
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: name},
		Provisioner: util.CSIProvisionerLonghorn,
	}
	if biName != "" {
		sc.Parameters = map[string]string{util.LonghornOptionBackingImageName: biName}
	}
	return sc
}

func newImage(namespace, name string, sourceType harvesterv1.VirtualMachineImageSourceType, url, biName string) *harvesterv1.VirtualMachineImage {
	return &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: imageUID},
		Spec: harvesterv1.VirtualMachineImageSpec{
			Backend:                harvesterv1.VMIBackendBackingImage,
			SourceType:             sourceType,
			URL:                    url,
			BackingImageName:       biName,
			StorageClassParameters: util.GetImageDefaultStorageClassParameters(),
		},
	}
}

func (e *testEnv) backingImageOwner(name string) string {
	bi, err := e.cs.LonghornV1beta2().BackingImages(util.LonghornSystemNamespaceName).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "<deleted>"
	}
	require.NoError(e.t, err)
	return bi.Annotations[util.AnnotationImageID]
}

func (e *testEnv) hasStorageClass(name string) bool {
	_, err := e.cs.StorageV1().StorageClasses().Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(e.t, err)
	return true
}

// A name alone doesn't tell which VM image a backing image or storage class
// belongs to.
func TestBackendKeepsResourcesOfOtherImages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	download := harvesterv1.VirtualMachineImageSourceTypeDownload
	restore := harvesterv1.VirtualMachineImageSourceTypeRestore
	tests := map[string]struct {
		vmi           *harvesterv1.VirtualMachineImage
		initializeErr error
	}{
		"spec.backingImageName": {newImage("default", "image", download, server.URL, otherBI), util.ErrNotOwned},
		"restore url":           {newImage("default", "image", restore, "s3://b@r/?backingImage="+otherBI, ""), util.ErrNotOwned},
		// Only the legacy name is taken, so the default name is used instead.
		"legacy name": {newImage("vmi", otherUID, download, server.URL, ""), nil},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			newEnv := func(t *testing.T) *testEnv {
				return newTestEnv(t, tt.vmi, newBackingImage(otherBI, otherID), newStorageClass(otherSC, otherBI))
			}
			requireKept := func(t *testing.T, e *testEnv) {
				require.Equal(t, otherID, e.backingImageOwner(otherBI))
				require.True(t, e.hasStorageClass(otherSC))
			}

			t.Run("initialize", func(t *testing.T) {
				e := newEnv(t)
				_, err := e.backend.Initialize(tt.vmi)
				require.ErrorIs(t, err, tt.initializeErr)
				requireKept(t, e)
			})
			t.Run("delete", func(t *testing.T) {
				e := newEnv(t)
				require.NoError(t, e.backend.Delete(tt.vmi))
				requireKept(t, e)
			})
		})
	}
}

func TestInitializeReportsNameConflict(t *testing.T) {
	vmi := newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeRestore, "s3://b@r/?backingImage="+otherBI, "")
	e := newTestEnv(t, vmi, newBackingImage(otherBI, otherID), newStorageClass(otherSC, otherBI))

	// The image has to end up in the retry path, where Initialize sets the reason.
	require.True(t, common.IsRetryAble(e.backend.Check(vmi)))
	_, err := e.backend.Initialize(vmi)
	require.ErrorIs(t, err, util.ErrNotOwned)
}

// The restore url also decides the name of the storage class.
func TestBackendKeepsUnrelatedStorageClass(t *testing.T) {
	const scName = "harvester-longhorn"
	vmi := newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeRestore, "s3://b@r/?backingImage="+scName, "")
	e := newTestEnv(t, vmi, newStorageClass(scName, ""))

	_, err := e.backend.Initialize(vmi)
	require.ErrorIs(t, err, util.ErrNotOwned)
	require.True(t, e.hasStorageClass(scName))
	// Keep retrying until the limit, so that the failure is recorded in the status.
	require.True(t, common.IsRetryAble(e.backend.Check(vmi)))

	// The backing image created before the conflict was found is cleaned up.
	require.NoError(t, e.backend.Delete(vmi))
	require.True(t, e.hasStorageClass(scName))
	require.Equal(t, "<deleted>", e.backingImageOwner(scName))
}

// A storage class of another provisioner is not ours, even if its parameters match.
func TestStorageClassOfOtherProvisionerIsRetried(t *testing.T) {
	const name = "restored-image"
	vmi := newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeRestore, "s3://b@r/?backingImage="+name, "")
	sc := newStorageClass(name, name)
	sc.Provisioner = "example.com/other"
	e := newTestEnv(t, vmi, sc)

	_, err := e.backend.Initialize(vmi)
	require.ErrorIs(t, err, util.ErrNotOwned)
	require.True(t, e.hasStorageClass(name))
	// Keep retrying until the limit, so that the failure is recorded in the status.
	require.True(t, common.IsRetryAble(e.backend.Check(vmi)))
}

func TestDownloadNeedsOwnBackingImage(t *testing.T) {
	vmi := newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeRestore, "s3://b@r/?backingImage="+otherBI, "")
	harvesterv1.ImageImported.True(vmi)
	e := newTestEnv(t, vmi, newBackingImage(otherBI, otherID))

	requested := false
	client := http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requested = true
		return nil, http.ErrHandlerTimeout
	})}
	downloader := GetDownloader(fakeclients.BackingImageCache(e.cs.LonghornV1beta2().BackingImages), client, e.vmio)

	err := downloader.DoDownload(vmi, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	require.Error(t, err)
	require.False(t, requested, "should not request the backing image of another image")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Legacy storage classes are named after the VM image without its namespace, so
// images of the same name in different namespaces don't share one.
func TestBackendSkipsLegacyStorageClassOfSameNamedImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	for name, tt := range map[string]struct{ biName, scName string }{
		"default names": {"", "lh-" + imageUID},
		"custom name":   {"my-image", "my-image"},
	} {
		t.Run(name, func(t *testing.T) {
			vmi := newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeDownload, server.URL, tt.biName)
			e := newTestEnv(t, vmi, newBackingImage("other-image", "other/image"), newStorageClass("longhorn-image", "other-image"))

			_, err := e.backend.Initialize(vmi)
			require.NoError(t, err)
			require.True(t, e.hasStorageClass(tt.scName))
			require.NoError(t, e.backend.Check(vmi))

			require.NoError(t, e.backend.Delete(vmi))
			require.False(t, e.hasStorageClass(tt.scName))
			require.True(t, e.hasStorageClass("longhorn-image"))
			require.Equal(t, "other/image", e.backingImageOwner("other-image"))
		})
	}
}

func TestBackendLifecycleOfOwnImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	tests := []struct {
		name           string
		vmi            *harvesterv1.VirtualMachineImage
		biName, scName string
	}{
		{"default names", newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeDownload, server.URL, ""), "vmi-" + imageUID, "lh-" + imageUID},
		{"custom name", newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeDownload, server.URL, "my-image"), "my-image", "my-image"},
		{"restored", newImage("default", "image", harvesterv1.VirtualMachineImageSourceTypeRestore, "s3://b@r/?backingImage="+otherBI, ""), otherBI, otherSC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, tt.vmi)
			// The second run replaces the objects, as a retry does.
			for range 2 {
				_, err := e.backend.Initialize(tt.vmi)
				require.NoError(t, err)
				require.Equal(t, "default/image", e.backingImageOwner(tt.biName))
				require.True(t, e.hasStorageClass(tt.scName))
				require.NoError(t, e.backend.Check(tt.vmi))
			}

			require.NoError(t, e.backend.Delete(tt.vmi))
			require.Equal(t, "<deleted>", e.backingImageOwner(tt.biName))
			require.False(t, e.hasStorageClass(tt.scName))
		})
	}
}
