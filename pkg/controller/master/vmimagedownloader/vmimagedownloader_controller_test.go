package vmimagedownloader

import (
	"errors"
	"testing"

	ctlappsv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/apps/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
)

type stubDeployments struct {
	ctlappsv1.DeploymentClient
	deployment *appsv1.Deployment
	getErr     error
}

func (s stubDeployments) Get(string, string, metav1.GetOptions) (*appsv1.Deployment, error) {
	return s.deployment, s.getErr
}

type stubImages struct {
	v1beta1.VirtualMachineImageClient
}

func (stubImages) Get(namespace, name string, _ metav1.GetOptions) (*harvesterv1.VirtualMachineImage, error) {
	return &harvesterv1.VirtualMachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}, nil
}

type stubPVCs struct {
	ctlcorev1.PersistentVolumeClaimCache
	getErr error
}

func (s stubPVCs) Get(string, string) (*corev1.PersistentVolumeClaim, error) {
	return nil, s.getErr
}

type stubDownloaders struct {
	v1beta1.VirtualMachineImageDownloaderClient
	updates []*harvesterv1.VirtualMachineImageDownloader
}

func (s *stubDownloaders) UpdateStatus(d *harvesterv1.VirtualMachineImageDownloader) (*harvesterv1.VirtualMachineImageDownloader, error) {
	s.updates = append(s.updates, d)
	return d, nil
}

func TestGetClusterRepoImage(t *testing.T) {
	tests := []struct {
		name         string
		image        string
		noDeployment bool
		noContainers bool
		wantErr      bool
	}{
		{name: "rancher repository", image: "rancher/harvester-cluster-repo:v1.9.1"},
		{name: "harvester repository", image: "harvester/harvester-cluster-repo:v1.9.1"},
		{name: "registry prefix", image: "registry.example.com:5000/harvester/harvester-cluster-repo:v1.9.1"},
		{name: "deployment missing", noDeployment: true, wantErr: true},
		{name: "no containers", noContainers: true, wantErr: true},
		{name: "empty image", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			if !tc.noDeployment {
				deploy := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: clusterRepoDeployment, Namespace: clusterRepoNamespace},
				}
				if !tc.noContainers {
					deploy.Spec.Template.Spec.Containers = []corev1.Container{{Name: "httpd", Image: tc.image}}
				}
				objs = append(objs, deploy)
			}
			h := &vmImageDownloaderHandler{clientSet: kubefake.NewSimpleClientset(objs...)}

			got, err := h.getClusterRepoImage()
			if tc.wantErr {
				assert.Error(t, err)
				assert.Empty(t, got)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.image, got)
		})
	}
}

func TestReconcileErrorStatus(t *testing.T) {
	downloader := &harvesterv1.VirtualMachineImageDownloader{
		ObjectMeta: metav1.ObjectMeta{Name: "image-a", Namespace: "default"},
	}
	errA := errors.New("failed to get deployment cattle-system/harvester-cluster-repo: not found")

	updated := reconcileErrorStatus(downloader, errA)
	require.NotNil(t, updated)
	assert.Empty(t, downloader.Status.Conditions, "the original must not be modified")
	assert.Equal(t, harvesterv1.ImageDownloaderStatusProgressing, updated.Status.Status)
	require.Len(t, updated.Status.Conditions, 1)
	cond := updated.Status.Conditions[0]
	assert.Equal(t, harvesterv1.DownloaderCondsReconciling, cond.Type)
	assert.Equal(t, corev1.ConditionFalse, cond.Status)
	assert.Equal(t, errA.Error(), cond.Message)

	assert.Nil(t, reconcileErrorStatus(updated, errA), "the same error must not update the status again")

	errB := errors.New("deployment cattle-system/harvester-cluster-repo has no container image")
	again := reconcileErrorStatus(updated, errB)
	require.NotNil(t, again)
	require.Len(t, again.Status.Conditions, 1)
	assert.Equal(t, errB.Error(), again.Status.Conditions[0].Message)
}

func TestGetOrCreateDownloaderDeploymentErrors(t *testing.T) {
	tests := []struct {
		name       string
		getErr     error
		wantRecord bool
	}{
		{name: "lookup fails", getErr: errors.New("connection reset by peer")},
		{
			name:       "creation fails",
			getErr:     apierrors.NewNotFound(appsv1.Resource("deployments"), "image-a-downloader"),
			wantRecord: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			downloader := &harvesterv1.VirtualMachineImageDownloader{
				ObjectMeta: metav1.ObjectMeta{Name: "image-a", Namespace: "default"},
			}
			downloader.Status.Status = harvesterv1.ImageDownloaderStatusReady
			vmImage := &harvesterv1.VirtualMachineImage{ObjectMeta: metav1.ObjectMeta{Name: "image-a", Namespace: "default"}}
			downloaders := &stubDownloaders{}
			h := &vmImageDownloaderHandler{
				deploymentClient:   stubDeployments{getErr: tc.getErr},
				pvcCache:           stubPVCs{getErr: errors.New("pvc is missing")},
				vmImageDownloaders: downloaders,
			}

			_, err := h.getOrCreateDownloaderDeployment("image-a-downloader", vmImage, downloader)
			require.Error(t, err)
			if !tc.wantRecord {
				assert.Empty(t, downloaders.updates, "a failed lookup must not change a Ready downloader")
				return
			}
			require.Len(t, downloaders.updates, 1)
			status := downloaders.updates[0].Status
			assert.Equal(t, harvesterv1.ImageDownloaderStatusProgressing, status.Status)
			require.Len(t, status.Conditions, 1)
			assert.Equal(t, err.Error(), status.Conditions[0].Message)
		})
	}
}

func TestOnChangedClearsCreateErrorWhenReady(t *testing.T) {
	downloader := &harvesterv1.VirtualMachineImageDownloader{
		ObjectMeta: metav1.ObjectMeta{Name: "image-a", Namespace: "default"},
		Spec:       harvesterv1.VirtualMachineImageDownloaderSpec{ImageName: "image-a"},
	}
	createErr := errors.New("request timed out")
	failed := reconcileErrorStatus(downloader, createErr)
	require.NotNil(t, failed)

	// The create request timed out, but the deployment exists and is ready.
	replicas := int32(1)
	h := &vmImageDownloaderHandler{
		clientSet:     kubefake.NewSimpleClientset(),
		vmImageClient: stubImages{},
		deploymentClient: stubDeployments{deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "image-a-downloader", Namespace: "default"},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: replicas},
		}},
		vmImageDownloaders: &stubDownloaders{},
	}

	ready, err := h.OnChanged("", failed)
	require.NoError(t, err)
	assert.Equal(t, harvesterv1.ImageDownloaderStatusReady, ready.Status.Status)
	require.Len(t, ready.Status.Conditions, 1)
	assert.Equal(t, harvesterv1.DownloaderCondsReady, ready.Status.Conditions[0].Type)

	again := reconcileErrorStatus(ready, createErr)
	require.NotNil(t, again, "the same error must be recorded again after a recovery")
	assert.Equal(t, harvesterv1.ImageDownloaderStatusProgressing, again.Status.Status)
}
