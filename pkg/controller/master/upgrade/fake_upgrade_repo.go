package upgrade

import (
	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	"github.com/harvester/harvester/pkg/util"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type FakeRepo struct{}

func (f *FakeRepo) Bootstrap(upgrade *harvesterv1.Upgrade) error {
	return nil
}

func (f *FakeRepo) Cleanup(upgrade *harvesterv1.Upgrade) error {
	return nil
}

func (f *FakeRepo) CreateImageFromISO(isoURL, checksum string, upgrade *harvesterv1.Upgrade) (*harvesterv1.VirtualMachineImage, error) {
	return &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: harvesterSystemNamespace,
			Name:      upgrade.Name,
			Labels: map[string]string{
				harvesterUpgradeLabel: upgrade.Name,
			},
			Annotations: map[string]string{
				util.AnnotationUpgradeImage: "True",
			},
			OwnerReferences: []metav1.OwnerReference{
				upgradeReference(upgrade),
			},
		},
		Spec: harvesterv1.VirtualMachineImageSpec{
			DisplayName:            getISODisplayNameImageName(upgrade.Name, upgrade.Spec.Version),
			SourceType:             harvesterv1.VirtualMachineImageSourceTypeDownload,
			URL:                    isoURL,
			Checksum:               checksum,
			Retry:                  3,
			Backend:                harvesterv1.VMIBackendCDI,
			TargetStorageClassName: "",
		},
	}, nil
}

func (f *FakeRepo) GetImage(imageName string) (*harvesterv1.VirtualMachineImage, error) {
	return &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-upgrade-image",
			Namespace: util.HarvesterSystemNamespaceName,
		},
	}, nil
}

func (f *FakeRepo) GetVMNamespace() string {
	return util.HarvesterSystemNamespaceName
}

func (f *FakeRepo) GetVMName(upgrade *harvesterv1.Upgrade) string {
	return "vm"
}

func (f *FakeRepo) getImagesDiffList(upgrade *harvesterv1.Upgrade) ([]string, error) {
	return []string{}, nil
}

func (f *FakeRepo) getInfo(upgrade *harvesterv1.Upgrade) (*repoinfo.RepoInfo, error) {
	return &repoinfo.RepoInfo{
		Release: repoinfo.HarvesterRelease{
			Harvester: "v1.9.1",
		},
	}, nil
}

func (f *FakeRepo) CreateDeployment(vmImage *harvesterv1.VirtualMachineImage, upgrade *harvesterv1.Upgrade) (*appsv1.Deployment, error) {
	return &appsv1.Deployment{}, nil
}
