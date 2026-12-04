package server

import (
	"net/http"
	"reflect"

	"github.com/rancher/wrangler/v3/pkg/webhook"
	"github.com/sirupsen/logrus"

	ctlkubeovnv1 "github.com/harvester/harvester/pkg/generated/controllers/kubeovn.io/v1"
	imagecommon "github.com/harvester/harvester/pkg/image/common"
	"github.com/harvester/harvester/pkg/webhook/clients"
	"github.com/harvester/harvester/pkg/webhook/config"
	"github.com/harvester/harvester/pkg/webhook/resources/persistentvolumeclaim"
	"github.com/harvester/harvester/pkg/webhook/resources/pod"
	"github.com/harvester/harvester/pkg/webhook/resources/storageclass"
	"github.com/harvester/harvester/pkg/webhook/resources/templateversion"
	"github.com/harvester/harvester/pkg/webhook/resources/upgrade"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachine"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachinebackup"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachineimage"
	"github.com/harvester/harvester/pkg/webhook/resources/virtualmachineinstance"
	"github.com/harvester/harvester/pkg/webhook/types"
)

func Mutation(clients *clients.Clients, options *config.Options, crdExists bool) (http.Handler, []types.Resource, error) {
	settingCache := clients.HarvesterFactory.Harvesterhci().V1beta1().Setting().Cache()
	storageClassCache := clients.StorageFactory.Storage().V1().StorageClass().Cache()
	nadCache := clients.CNIFactory.K8s().V1().NetworkAttachmentDefinition().Cache()
	nodeCache := clients.CoreFactory.Core().V1().Node().Cache()
	vmBackupCache := clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineBackup().Cache()
	pvcCache := clients.Core.PersistentVolumeClaim().Cache()
	imageController := clients.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage()
	vmImgCache := imageController.Cache()
	vmCache := clients.KubevirtFactory.Kubevirt().V1().VirtualMachine().Cache()
	kubevirtCache := clients.KubevirtFactory.Kubevirt().V1().KubeVirt().Cache()
	shareManagerCache := clients.LonghornFactory.Longhorn().V1beta2().ShareManager().Cache()
	var kubeovnSubnetCache ctlkubeovnv1.SubnetCache
	if crdExists {
		kubeovnSubnetCache = clients.KubeovnFactory.Kubeovn().V1().Subnet().Cache()
	}
	vmio, err := imagecommon.GetVMIOperator(imageController, vmImgCache, storageClassCache, http.Client{})
	if err != nil {
		return nil, nil, err
	}
	mutators := []types.Mutator{
		persistentvolumeclaim.NewMutator(pvcCache, vmImgCache),
		pod.NewMutator(settingCache, shareManagerCache),
		templateversion.NewMutator(),
		upgrade.NewMutator(nodeCache, settingCache),
		virtualmachine.NewMutator(settingCache, nadCache, kubevirtCache, kubeovnSubnetCache),
		virtualmachineinstance.NewMutator(vmCache, nadCache),
		virtualmachineimage.NewMutator(storageClassCache, vmio),
		virtualmachinebackup.NewMutator(vmBackupCache),
		storageclass.NewMutator(),
	}

	resources := make([]types.Resource, 0, len(mutators))

	router := webhook.NewRouter()
	for _, m := range mutators {
		addHandler(router, types.AdmissionTypeMutation, m, options)
		resources = append(resources, m.Resource())
	}

	return router, resources, nil
}

func addHandler(router *webhook.Router, admissionType string, admitter types.Admitter, options *config.Options) {
	rsc := admitter.Resource()
	kind := reflect.Indirect(reflect.ValueOf(rsc.ObjectType)).Type().Name()
	router.Kind(kind).Group(rsc.APIGroup).Type(rsc.ObjectType).Handle(types.NewAdmissionHandler(admitter, admissionType, options))
	logrus.Infof("add %s handler for %+v.%s (%s)", admissionType, rsc.Names, rsc.APIGroup, kind)
}
