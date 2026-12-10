package vmimagedownloader

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"

	ctlappsv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/apps/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	ctlstoragev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/storage/v1"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/sirupsen/logrus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
	utilHelm "github.com/harvester/harvester/pkg/util/helm"
)

const (
	clusterRepoNamespace  = "cattle-system"
	clusterRepoDeployment = "harvester-cluster-repo"
)

var (
	kindDeployment                    = "Deployment"
	kindVirtualMachineImageDownloader = "VirtualMachineImageDownloader"
	boolTrue                          = true
)

// storageProfileHandler dynamically manages storage profiles
type vmImageDownloaderHandler struct {
	clientSet                   kubernetes.Interface
	pvcCache                    ctlcorev1.PersistentVolumeClaimCache
	scCache                     ctlstoragev1.StorageClassCache
	vmImageClient               v1beta1.VirtualMachineImageClient
	deploymentClient            ctlappsv1.DeploymentClient
	vmImageDownloaders          v1beta1.VirtualMachineImageDownloaderClient
	vmImageDownloaderController v1beta1.VirtualMachineImageDownloaderController
}

func (h *vmImageDownloaderHandler) OnChanged(_ string, downloader *harvesterv1.VirtualMachineImageDownloader) (*harvesterv1.VirtualMachineImageDownloader, error) {
	if downloader == nil || downloader.DeletionTimestamp != nil {
		return downloader, nil
	}

	// check vm image really here
	vmImage, err := h.vmImageClient.Get(downloader.GetNamespace(), downloader.Spec.ImageName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			logrus.Infof("Corresponding VM Image %s not found, skip this", downloader.Spec.ImageName)
			return downloader, nil
		}
		logrus.Errorf("failed to get vm image %s: %v", downloader.Spec.ImageName, err)
		return downloader, err
	}

	deploymentName := fmt.Sprintf("%s-downloader", downloader.Name)
	// get or create deployment
	deployment, err := h.getOrCreateDownloaderDeployment(deploymentName, vmImage, downloader)
	if err != nil {
		return downloader, err
	}
	logrus.Debugf("Deployment (%s/%s), Spec.Replica: %v, Status.ReadyReplica: %v", deployment.Namespace, deployment.Name, *deployment.Spec.Replicas, deployment.Status.ReadyReplicas)
	if deployment.Status.ReadyReplicas != *deployment.Spec.Replicas {
		time.Sleep(1 * time.Second) // small jitter
		downloaderCpy := downloader.DeepCopy()
		conds := harvesterv1.VirtualMachineImageDownloaderCondition{
			Type:               harvesterv1.DownloaderCondsReconciling,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             "VM Image Downloader Reconciling",
			Message:            "Waiting for the corresponding deployment to be ready",
		}
		updatedConditions := updateConds(downloaderCpy.Status.Conditions, conds)
		downloaderCpy.Status.Conditions = updatedConditions
		downloaderCpy.Status.Status = harvesterv1.ImageDownloaderStatusProgressing
		if !reflect.DeepEqual(downloader, downloaderCpy) {
			return h.vmImageDownloaders.UpdateStatus(downloaderCpy)
		}
		return downloader, fmt.Errorf("deployment %s is not ready, wanted replicas: %d, ready replicas: %d", deployment.Name, deployment.Spec.Replicas, deployment.Status.ReadyReplicas)
	}

	serviceTemplate := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: deploymentName,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         corev1.SchemeGroupVersion.String(),
					Kind:               kindDeployment,
					Name:               deployment.Name,
					UID:                deployment.GetUID(),
					BlockOwnerDeletion: &boolTrue,
				},
			},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"app": deploymentName,
			},
			Ports: []corev1.ServicePort{
				{
					Protocol:   corev1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(80),
				},
			},
			Type: corev1.ServiceTypeClusterIP,
		},
	}
	if _, err := h.clientSet.CoreV1().Services(downloader.Namespace).Create(context.TODO(), serviceTemplate, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return downloader, fmt.Errorf("failed to create the download server service with VM Image(%s): %v", downloader.Name, err)
	}
	downloadURL := fmt.Sprintf("http://%s.%s/images/%s.%s", deploymentName, downloader.Namespace, vmImage.Name, downloader.Spec.CompressType)
	downloaderCpy := downloader.DeepCopy()
	conds := harvesterv1.VirtualMachineImageDownloaderCondition{
		Type:               harvesterv1.DownloaderCondsReady,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             "VM Image Downloader Ready",
		Message:            "The corresponding deployment and service are ready",
	}
	updatedConditions := updateConds(clearCreateError(downloaderCpy.Status.Conditions), conds)
	downloaderCpy.Status.Conditions = updatedConditions
	downloaderCpy.Status.Status = harvesterv1.ImageDownloaderStatusReady
	downloaderCpy.Status.DownloadURL = downloadURL
	if !reflect.DeepEqual(downloader, downloaderCpy) {
		return h.vmImageDownloaders.UpdateStatus(downloaderCpy)
	}
	return downloader, nil
}

func (h *vmImageDownloaderHandler) OnRemoved(_ string, downloader *harvesterv1.VirtualMachineImageDownloader) (*harvesterv1.VirtualMachineImageDownloader, error) {
	if downloader == nil {
		return nil, nil
	}

	deploymentName := fmt.Sprintf("%s-downloader", downloader.Name)
	if err := h.deploymentClient.Delete(downloader.Namespace, deploymentName, &metav1.DeleteOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			logrus.Infof("The corresponding deployment %s not found, skip this", deploymentName)
		} else {
			return downloader, fmt.Errorf("failed to delete deployment %s: %v", deploymentName, err)
		}
	}

	if err := h.clientSet.CoreV1().Services(downloader.Namespace).Delete(context.TODO(), deploymentName, metav1.DeleteOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			logrus.Infof("The corresponding service %s not found, skip this", deploymentName)
		} else {
			return downloader, fmt.Errorf("failed to delete service %s: %v", deploymentName, err)
		}
	}
	return downloader, nil
}

func (h *vmImageDownloaderHandler) getOrCreateDownloaderDeployment(deploymentName string, vmImage *harvesterv1.VirtualMachineImage, downloader *harvesterv1.VirtualMachineImageDownloader) (*appsv1.Deployment, error) {
	deployment, err := h.deploymentClient.Get(downloader.Namespace, deploymentName, metav1.GetOptions{})
	if err == nil {
		return deployment, nil
	}

	logrus.Infof("Failed to get deployment %s: %v", deploymentName, err)
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get deployment %s: %v", deploymentName, err)
	}

	deployment, err = h.createDownloaderDeployment(deploymentName, vmImage, downloader)
	if err != nil {
		h.recordCreateError(downloader, err)
		return nil, err
	}
	return deployment, nil
}

func (h *vmImageDownloaderHandler) createDownloaderDeployment(deploymentName string, vmImage *harvesterv1.VirtualMachineImage, downloader *harvesterv1.VirtualMachineImageDownloader) (*appsv1.Deployment, error) {
	pvc, err := h.pvcCache.Get(downloader.Namespace, vmImage.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get pvc %s: %v", vmImage.Name, err)
	}
	if pvc.Spec.VolumeMode == nil {
		return nil, fmt.Errorf("failed to get volume mode of pvc %s", vmImage.Name)
	}
	volMode := pvc.Spec.VolumeMode
	clusterRepoImageStr, err := h.getClusterRepoImage()
	if err != nil {
		return nil, err
	}
	virtHandlerImageStr, err := h.getVirtHandlerImage()
	if err != nil {
		return nil, err
	}
	initContainer := h.genInitContainer(volMode, vmImage.Name, virtHandlerImageStr)
	affinity := h.getAffinity(pvc)

	replicaNum := int32(1)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: downloader.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         harvesterv1.SchemeGroupVersion.String(),
					Kind:               kindVirtualMachineImageDownloader,
					Name:               downloader.Name,
					UID:                downloader.GetUID(),
					BlockOwnerDeletion: &boolTrue,
				},
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicaNum, // Start with 1 replica
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": deploymentName,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": deploymentName,
					},
				},
				Spec: corev1.PodSpec{
					Affinity: affinity,
					Volumes: []corev1.Volume{
						{
							Name: "image-vol",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: vmImage.Name,
								},
							},
						},
						{
							Name: "image-dir",
							VolumeSource: corev1.VolumeSource{
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						},
					},
					InitContainers: []corev1.Container{
						initContainer,
					},
					Containers: []corev1.Container{
						{
							Name:            "image-exporter",
							Image:           clusterRepoImageStr,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports: []corev1.ContainerPort{
								{
									ContainerPort: 80,
									Protocol:      corev1.ProtocolTCP,
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "image-dir",
									MountPath: "/srv/www/htdocs/images/",
								},
							},
							Command: []string{"/bin/sh", "-c"},
							Args:    []string{"nginx -g 'daemon off;' && while true; do sleep 3600; done"},
						},
					},
				},
			},
		},
	}
	return h.deploymentClient.Create(deployment)
}

func (h *vmImageDownloaderHandler) getAffinity(pvc *corev1.PersistentVolumeClaim) *corev1.Affinity {
	pvcSC := pvc.Spec.StorageClassName
	if pvcSC == nil {
		return nil
	}
	sc, err := h.scCache.Get(*pvcSC)
	if err != nil {
		logrus.Errorf("Failed to get storage class %s: %v", *pvcSC, err)
		return nil
	}
	// only LVM needs node affinity
	if sc.Provisioner != util.CSIProvisionerLVM {
		return nil
	}
	Topologys := sc.AllowedTopologies
	if len(Topologys) == 0 {
		return nil
	}

	nodeName := ""
	for _, topology := range Topologys {
		if topology.MatchLabelExpressions == nil {
			continue
		}
		for _, matchLabel := range topology.MatchLabelExpressions {
			if matchLabel.Key != util.LVMTopologyNodeKey {
				continue
			}
			// lvm currently only support one node
			if len(matchLabel.Values) > 1 {
				logrus.Warnf("LVM only support one node, but got %v", matchLabel.Values)
			}
			nodeName = matchLabel.Values[0]
		}
	}
	nodeAffinity := &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{
							Key:      "kubernetes.io/hostname",
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{nodeName},
						},
					},
				},
			},
		},
	}

	affinity := &corev1.Affinity{
		NodeAffinity: nodeAffinity,
	}
	return affinity
}

// getVirtHandlerImage returns the virt-handler image, which provides
// qemu-img for the init container that converts the image volume.
func (h *vmImageDownloaderHandler) getVirtHandlerImage() (string, error) {
	image, err := utilHelm.FetchImageFromHelmValues(h.clientSet,
		util.HarvesterSystemNamespaceName,
		util.HarvesterChartReleaseName,
		[]string{"kubevirt-operator", "containers", "handler", "image"})
	if err != nil {
		return "", fmt.Errorf("failed to get the virt-handler image: %w", err)
	}
	name := image.ImageName()
	if name == "" {
		return "", fmt.Errorf("virt-handler image is incomplete: repository %q, tag %q", image.Repository, image.GetTag())
	}
	return name, nil
}

// getClusterRepoImage returns the image of the harvester-cluster-repo
// Deployment, whose nginx serves the exported image. The image is used as it
// is: its registry and repository path depend on how the cluster was
// installed, so they are not checked.
func (h *vmImageDownloaderHandler) getClusterRepoImage() (string, error) {
	deploy, err := h.clientSet.AppsV1().Deployments(clusterRepoNamespace).Get(context.TODO(), clusterRepoDeployment, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get deployment %s/%s: %w", clusterRepoNamespace, clusterRepoDeployment, err)
	}

	// the harvester-cluster-repo deployment has only one container
	containers := deploy.Spec.Template.Spec.Containers
	if len(containers) == 0 || containers[0].Image == "" {
		return "", fmt.Errorf("deployment %s/%s has no container image", clusterRepoNamespace, clusterRepoDeployment)
	}
	return containers[0].Image, nil
}

// recordCreateError records err in the Reconciling condition, so that a
// downloader whose deployment cannot be created shows why. Failing to look up
// the deployment is not recorded: it may already be serving the image, and
// the downloader must stay Ready.
func (h *vmImageDownloaderHandler) recordCreateError(downloader *harvesterv1.VirtualMachineImageDownloader, err error) {
	downloaderCpy := reconcileErrorStatus(downloader, err)
	if downloaderCpy == nil {
		return
	}
	if _, updateErr := h.vmImageDownloaders.UpdateStatus(downloaderCpy); updateErr != nil {
		logrus.WithError(updateErr).Errorf("Failed to update the status of VM image downloader %s/%s", downloader.Namespace, downloader.Name)
	}
}

// reconcileErrorStatus returns a copy of downloader whose Reconciling
// condition reports err, or nil if the condition already reports it. The
// condition is left alone when it already holds the message, so that
// retrying the same error does not update the status every time.
func reconcileErrorStatus(downloader *harvesterv1.VirtualMachineImageDownloader, err error) *harvesterv1.VirtualMachineImageDownloader {
	msg := err.Error()
	for _, cond := range downloader.Status.Conditions {
		if cond.Type == harvesterv1.DownloaderCondsReconciling && cond.Status == corev1.ConditionFalse && cond.Message == msg {
			return nil
		}
	}

	downloaderCpy := downloader.DeepCopy()
	downloaderCpy.Status.Conditions = updateConds(downloaderCpy.Status.Conditions, harvesterv1.VirtualMachineImageDownloaderCondition{
		Type:               harvesterv1.DownloaderCondsReconciling,
		Status:             corev1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             "VM Image Downloader Failed",
		Message:            msg,
	})
	downloaderCpy.Status.Status = harvesterv1.ImageDownloaderStatusProgressing
	return downloaderCpy
}

// clearCreateError removes the Reconciling condition left by a failed
// creation. A create request can fail here but still succeed on the API
// server, so the deployment may be ready without having been waited for.
func clearCreateError(conds []harvesterv1.VirtualMachineImageDownloaderCondition) []harvesterv1.VirtualMachineImageDownloaderCondition {
	return slices.DeleteFunc(conds, func(cond harvesterv1.VirtualMachineImageDownloaderCondition) bool {
		return cond.Type == harvesterv1.DownloaderCondsReconciling && cond.Status == corev1.ConditionFalse
	})
}

func (h *vmImageDownloaderHandler) ReconcileDeploymentOwners(_ string, _ string, obj runtime.Object) ([]relatedresource.Key, error) {
	if deployment, ok := obj.(*appsv1.Deployment); ok {
		for _, ownerReference := range deployment.GetOwnerReferences() {
			if ownerReference.Kind == kindVirtualMachineImageDownloader {
				return []relatedresource.Key{
					{
						Namespace: deployment.Namespace,
						Name:      ownerReference.Name,
					},
				}, nil
			}
		}
	}
	return nil, nil
}

func (h *vmImageDownloaderHandler) genInitContainer(mode *corev1.PersistentVolumeMode, vmImageName, virtImageStr string) corev1.Container {
	initContainer := corev1.Container{
		Name:            "image-coverter",
		Image:           virtImageStr,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/bin/sh", "-c"},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "image-dir",
				MountPath: "/image-dir",
			},
		},
	}

	targetImgVolPath := "/tmp/image-vol"
	convertSrcPath := targetImgVolPath
	if *mode == corev1.PersistentVolumeFilesystem {
		convertSrcPath = fmt.Sprintf("%s/disk.img", targetImgVolPath)
	}
	if *mode == corev1.PersistentVolumeBlock {
		initContainer.VolumeDevices = []corev1.VolumeDevice{
			{
				Name:       "image-vol",
				DevicePath: targetImgVolPath,
			},
		}
	} else if *mode == corev1.PersistentVolumeFilesystem {
		initContainer.VolumeMounts = append(initContainer.VolumeMounts, corev1.VolumeMount{
			Name:      "image-vol",
			MountPath: targetImgVolPath,
		})
	}
	convertCmd := fmt.Sprintf("qemu-img convert -t none -T none -W -m 8 -f raw %s -O qcow2 -c -S 4K /image-dir/%s.qcow2", convertSrcPath, vmImageName)

	initContainer.Args = []string{convertCmd}
	return initContainer
}

func updateConds(curConds []harvesterv1.VirtualMachineImageDownloaderCondition, c harvesterv1.VirtualMachineImageDownloaderCondition) []harvesterv1.VirtualMachineImageDownloaderCondition {
	found := false
	var pod = 0
	for id, cond := range curConds {
		if cond.Type == c.Type {
			found = true
			pod = id
			break
		}
	}

	if found {
		curConds[pod] = c
	} else {
		curConds = append(curConds, c)
	}
	return curConds

}
