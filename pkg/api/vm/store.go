package vm

import (
	"fmt"
	"strings"

	"github.com/rancher/apiserver/pkg/apierror"
	"github.com/rancher/apiserver/pkg/types"
	v1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	"github.com/rancher/wrangler/v3/pkg/slice"
	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	kubevirtv1 "kubevirt.io/api/core/v1"

	ctlkubevirtv1 "github.com/harvester/harvester/pkg/generated/controllers/kubevirt.io/v1"
	"github.com/harvester/harvester/pkg/util"
	vmutil "github.com/harvester/harvester/pkg/util/virtualmachine"
)

type vmStore struct {
	types.Store

	vms      ctlkubevirtv1.VirtualMachineClient
	vmCache  ctlkubevirtv1.VirtualMachineCache
	pvcs     v1.PersistentVolumeClaimClient
	pvcCache v1.PersistentVolumeClaimCache
}

func (s *vmStore) Delete(request *types.APIRequest, _ *types.APISchema, id string) (types.APIObject, error) {
	removedDisks := request.Query["removedDisks"]
	vm, err := s.vmCache.Get(request.Namespace, request.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return types.APIObject{}, apierror.NewAPIError(validation.NotFound, fmt.Sprintf("VirtualMachine %s/%s not found", request.Namespace, request.Name))
		}
		return types.APIObject{}, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to get vm %s/%s, %v", request.Namespace, request.Name, err))
	}

	// Refuse before touching the VM: the removedPersistentVolumeClaims annotation set below
	// would otherwise stay on a VM whose delete the webhook then rejects.
	if vmutil.IsDeleteProtected(vm) {
		return types.APIObject{}, apierror.NewAPIError(validation.InvalidAction, vmutil.DeleteProtectionError(vm).Error())
	}

	var removedPVCs []string
	if vm.Spec.Template != nil {
		for _, vol := range vm.Spec.Template.Spec.Volumes {
			if vol.PersistentVolumeClaim == nil {
				continue
			}

			if slice.ContainsString(removedDisks, vol.Name) {
				removedPVCs = append(removedPVCs, vol.PersistentVolumeClaim.ClaimName)
			}
		}
	}

	var filteredPVCs []string
	for _, v := range removedPVCs {
		ok, err := s.isPVCGoldenImage(vm.Namespace, v)
		if err != nil {
			return types.APIObject{}, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to lookup pvc %s for vm %s/%s, %v", v, request.Namespace, request.Name, err))
		}
		if !ok {
			filteredPVCs = append(filteredPVCs, v)
		}
	}
	// Set removed PVCs in annotations. VMController is in charge of the cleanup.
	if err = s.setRemovedPVCs(vm, filteredPVCs); err != nil {
		return types.APIObject{}, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to set removedPersistentVolumeClaims to virtualMachine %s/%s, %v", request.Namespace, request.Name, err))
	}

	apiObj, err := s.Store.Delete(request, request.Schema, id)
	if err != nil {
		// The webhook can still reject the delete, for example when delete protection was
		// enabled after the check above. Restore the annotation, so that the cleanup controller
		// does not remove the selected PVCs if the VM is deleted later in another way.
		s.restoreRemovedPVCs(vm)
		return types.APIObject{}, apierror.NewAPIError(validation.ServerError, fmt.Sprintf("Failed to remove vm %s/%s, %v", request.Namespace, request.Name, err))
	}

	return apiObj, nil
}

func (s *vmStore) setRemovedPVCs(vm *kubevirtv1.VirtualMachine, removedPVCs []string) error {
	vmCopy := vm.DeepCopy()
	vmCopy.Annotations[util.RemovedPVCsAnnotationKey] = strings.Join(removedPVCs, ",")
	_, err := s.vms.Update(vmCopy)
	return err
}

// restoreRemovedPVCs sets the removedPersistentVolumeClaims annotation back to its value in vm.
// It is best effort: a failure is logged, and the error of the rejected delete is returned.
func (s *vmStore) restoreRemovedPVCs(vm *kubevirtv1.VirtualMachine) {
	original, hadAnnotation := vm.Annotations[util.RemovedPVCsAnnotationKey]
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := s.vms.Get(vm.Namespace, vm.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		current, hasAnnotation := latest.Annotations[util.RemovedPVCsAnnotationKey]
		if hasAnnotation == hadAnnotation && current == original {
			return nil
		}
		vmCopy := latest.DeepCopy()
		if hadAnnotation {
			vmCopy.Annotations[util.RemovedPVCsAnnotationKey] = original
		} else {
			delete(vmCopy.Annotations, util.RemovedPVCsAnnotationKey)
		}
		_, err = s.vms.Update(vmCopy)
		return err
	})
	if err != nil && !apierrors.IsNotFound(err) {
		logrus.WithError(err).WithField("vm", util.GetNamespacedName(vm)).
			Warnf("Failed to restore annotation %s after a rejected delete", util.RemovedPVCsAnnotationKey)
	}
}

// vm-import-controller allows golden images to be used natively as pvc with a vm
// during a delete operation we need to skip such pvc's as they are managed by the
// vmimage, and deletion of the vmimage will remove the pvc
func (s *vmStore) isPVCGoldenImage(namespace, name string) (bool, error) {
	pvcObj, err := s.pvcCache.Get(namespace, name)
	if err != nil {
		return false, fmt.Errorf("error looking up pvc %s/%s from cache: %w", name, namespace, err)
	}

	if pvcObj.Annotations == nil {
		return false, nil
	}
	if pvcObj.Annotations[util.AnnotationGoldenImage] == "true" {
		return true, nil
	}

	return false, nil
}
