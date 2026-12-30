package migration

import (
	"context"

	"k8s.io/client-go/rest"

	"github.com/harvester/harvester/pkg/config"
	virtv1 "github.com/harvester/harvester/pkg/generated/clientset/versioned/typed/kubevirt.io/v1"
)

const (
	vmiControllerName  = "migrationTargetController"
	vmimControllerName = "migrationAnnotationController"
	podControllerName  = "migrationSourcePodCleanupController"
)

func Register(ctx context.Context, management *config.Management, options config.Options) error {
	copyConfig := rest.CopyConfig(management.RestConfig)
	virtv1Client, err := virtv1.NewForConfig(copyConfig)
	if err != nil {
		return err
	}
	rqs := management.HarvesterCoreFactory.Core().V1().ResourceQuota()
	vms := management.VirtFactory.Kubevirt().V1().VirtualMachine()
	pods := management.CoreFactory.Core().V1().Pod()
	nss := management.CoreFactory.Core().V1().Namespace()
	vmis := management.VirtFactory.Kubevirt().V1().VirtualMachineInstance()
	vmims := management.VirtFactory.Kubevirt().V1().VirtualMachineInstanceMigration()
	settingCache := management.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache()

	handler := &Handler{
		namespace:      options.Namespace,
		nsCache:        nss.Cache(),
		rqs:            rqs,
		rqCache:        rqs.Cache(),
		vmiCache:       vmis.Cache(),
		vms:            vms,
		vmCache:        vms.Cache(),
		vmimController: vmims,
		vmimCache:      vmims.Cache(),
		pods:           pods,
		podController:  pods,
		podCache:       pods.Cache(),
		settingCache:   settingCache,
		restClient:     virtv1Client.RESTClient(),
	}

	vmis.OnChange(ctx, vmiControllerName, handler.OnVmiChanged)
	vmims.OnChange(ctx, vmimControllerName, handler.OnVmimChanged)
	pods.OnChange(ctx, podControllerName, handler.OnPodChanged)
	return nil
}
