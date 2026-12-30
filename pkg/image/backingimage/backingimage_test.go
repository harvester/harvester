package backingimage

import (
	"net/http"
	"testing"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/stretchr/testify/require"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	fakegenerated "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/image/common"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

func TestCheckCacheMiss(t *testing.T) {
	image := &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{Name: testImageName, Namespace: testNamespace, UID: "test-uid"},
		Spec:       harvesterv1.VirtualMachineImageSpec{Backend: harvesterv1.VMIBackendBackingImage},
	}
	bi := &lhv1beta2.BackingImage{
		ObjectMeta: metav1.ObjectMeta{Namespace: util.LonghornSystemNamespaceName, Name: "vmi-test-uid"},
	}
	now := metav1.Now()
	deleting := bi.DeepCopy()
	deleting.DeletionTimestamp = &now
	legacyBI := bi.DeepCopy()
	legacyBI.Name = testNamespace + "-" + testImageName
	legacySC := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "longhorn-" + testImageName}}
	unavailable := apierrors.NewServiceUnavailable("API unavailable")

	tests := []struct {
		name     string
		cachedBI bool
		live     runtime.Object
		apiErr   error
		want     error
	}{
		{name: "missing backing image", want: common.ErrRetryAble},
		{name: "deleting backing image", live: deleting, want: common.ErrRetryLater},
		{name: "legacy backing image", live: legacyBI, want: common.ErrRetryLater},
		{name: "backing image lookup failed", apiErr: unavailable, want: unavailable},
		{name: "missing storage class", cachedBI: true, want: common.ErrRetryAble},
		{name: "legacy storage class", cachedBI: true, live: legacySC, want: common.ErrRetryLater},
		{name: "storage class lookup failed", cachedBI: true, apiErr: unavailable, want: unavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := fakegenerated.NewSimpleClientset()
			live := fakegenerated.NewSimpleClientset()
			if tt.cachedBI {
				require.NoError(t, cache.Tracker().Add(bi))
			}
			if tt.live != nil {
				require.NoError(t, live.Tracker().Add(tt.live))
			}
			if tt.apiErr != nil {
				live.PrependReactor("get", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.apiErr
				})
			}
			scCache := fakeclients.StorageClassCache(cache.StorageV1().StorageClasses)
			vmio, err := common.GetVMIOperator(
				fakeclients.VirtualMachineImageClient(live.HarvesterhciV1beta1().VirtualMachineImages),
				fakeclients.VirtualMachineImageCache(cache.HarvesterhciV1beta1().VirtualMachineImages),
				scCache, http.Client{},
			)
			require.NoError(t, err)
			b := Backend{
				vmio:     vmio,
				biCache:  fakeclients.BackingImageCache(cache.LonghornV1beta2().BackingImages),
				biClient: fakeclients.BackingImageClient(live.LonghornV1beta2().BackingImages),
				scCache:  scCache,
				scClient: fakeclients.StorageClassClient(live.StorageV1().StorageClasses),
			}
			require.ErrorIs(t, b.Check(image), tt.want)
		})
	}
}
