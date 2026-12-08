package node

import (
	"context"
	"fmt"
	"time"

	"github.com/rancher/wrangler/v3/pkg/condition"
	ctlbatchv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/batch/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/name"
	"github.com/sirupsen/logrus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/util"
	utilHelm "github.com/harvester/harvester/pkg/util/helm"
)

const (
	promoteControllerName = "promote-node-controller"

	// promote rules:
	// w/o role definition: promote the ready worker node randomly
	// w/ role definition:
	//   1. promote the witness node to etcd node. (maxmimum: 1)
	//   2. promote the mgmt node to mgmt node.
	//   3. do not promote the worker node.
	HarvesterWitnessNodeLabelKey = util.HarvesterWitnessNodeLabelKey
	HarvesterMgmtNodeLabelKey    = util.HarvesterMgmtNodeLabelKey
	HarvesterWorkerNodeLabelKey  = util.HarvesterWorkerNodeLabelKey

	HarvesterManagedNodeLabelKey        = util.HarvesterManagedNodeLabelKey
	HarvesterPromoteNodeLabelKey        = util.HarvesterPromoteNodeLabelKey
	HarvesterPromoteStatusAnnotationKey = util.HarvesterPromoteStatusAnnotationKey

	defaultSpecManagementNumber = 3

	promoteRootMountPath = "/host"

	promoteScriptsMountPath = "/harvester-helpers"
	promoteScript           = "/harvester-helpers/promote.sh"
	helperConfigMapName     = "harvester-helpers"
	releaseAppHarvesterName = "harvester"
)

var (
	promoteBackoffLimit = int32(2)

	ConditionJobComplete = condition.Cond(batchv1.JobComplete)
	ConditionJobFailed   = condition.Cond(batchv1.JobFailed)

	// promoteEventReasons maps a promote status to its event reason.
	// Controller workers read it concurrently, so it must never be
	// written after init. Users filter events by these reasons, so
	// keep them stable.
	promoteEventReasons = map[string]string{
		util.PromoteStatusRunning:  "NodePromoteRunning",
		util.PromoteStatusComplete: "NodePromoteComplete",
		util.PromoteStatusFailed:   "NodePromoteFailed",
		util.PromoteStatusUnknown:  "NodePromoteUnknown",
	}
)

// PromoteHandler
type PromoteHandler struct {
	nodes     ctlcorev1.NodeController
	nodeCache ctlcorev1.NodeCache
	jobs      ctlbatchv1.JobClient
	jobCache  ctlbatchv1.JobCache
	recorder  record.EventRecorder
	namespace string
	clientset kubernetes.Interface
}

// PromoteRegister registers the node controller
func PromoteRegister(ctx context.Context, management *config.Management, options config.Options) error {
	nodes := management.CoreFactory.Core().V1().Node()
	jobs := management.BatchFactory.Batch().V1().Job()

	promoteController := &PromoteHandler{
		nodes:     nodes,
		nodeCache: nodes.Cache(),
		jobs:      jobs,
		jobCache:  jobs.Cache(),
		recorder:  management.NewRecorder("harvester-"+promoteControllerName, "", ""),
		clientset: management.ClientSet,
		namespace: options.Namespace,
	}

	nodes.OnChange(ctx, promoteControllerName, promoteController.OnNodeChanged)
	jobs.OnChange(ctx, promoteControllerName, promoteController.OnJobChanged)
	jobs.OnRemove(ctx, promoteControllerName, promoteController.OnJobRemove)

	return nil
}

// OnNodeChanged automate the upgrade of node roles
// If the number of managements in the cluster is less than spec number,
// the harvester oldest node will be automatically promoted to be management.
func (h *PromoteHandler) OnNodeChanged(_ string, node *corev1.Node) (*corev1.Node, error) {
	if node == nil || node.DeletionTimestamp != nil {
		return node, nil
	}

	nodeList, err := h.nodeCache.List(labels.Everything())
	if err != nil {
		return nil, err
	}

	// The code in the installer adds `harvesterhci.io/install-cordoned=true`
	// to the labels in `/etc/rancher/rancherd/config.yaml`, and then when
	// rancherd deploys rke2, rancherd in turn adds that label to the config
	// in /etc/rancher/rke2/config.yaml.d/40-rancherd.yaml.  This means that
	// every time rke2-server or rke2-agent starts on a given node, it will
	// add that label to the node, so we know that the user wants it to be
	// initially cordoned right after install.  In order to ensure we only
	// do the cordoning once, we later add `harvesterhci.io/install-cordoned-processed=true`
	// to the node's annotations.  If that annotation is present, we know the
	// cordon has been processed and we shouldn't try to cordon that node again.
	if installCordoned, cordonProcessed := node.Labels[util.HarvesterInstallCordonedLabel], node.Annotations[util.HarvesterInstallCordonedProcessedAnnotation]; installCordoned == "true" && cordonProcessed != "true" {
		toUpdate := reconcileInstallCordonedNode(node, nodeList)
		return h.nodes.Update(toUpdate)
	}

	// early return if the node number not enough
	if len(nodeList) < defaultSpecManagementNumber {
		return node, nil
	}

	promoteNode := selectPromoteNode(nodeList)
	if promoteNode == nil {
		return node, nil
	}

	// wait until node metadata show up. Sometimes the metadata are empty
	// during the starting of nodes. If the metadata are empty, promotion
	// jobs creation call will fail.
	if promoteNode.Kind == "" || promoteNode.APIVersion == "" {
		h.nodes.EnqueueAfter(node.Name, time.Second*10)
		return node, nil
	}

	if _, err = h.promote(promoteNode); err != nil {
		return nil, err
	}

	return node, nil
}

func reconcileInstallCordonedNode(node *corev1.Node, nodeList []*corev1.Node) *corev1.Node {
	toUpdate := node.DeepCopy()
	if !toUpdate.Spec.Unschedulable {
		// Set the node to unschedulable if it's not the last available.
		if util.IsOtherNodeAvailable(toUpdate.Name, nodeList) {
			logrus.WithFields(logrus.Fields{
				"node": toUpdate.Name,
			}).Info("Node labelled to be cordoned at install, setting it unschedulable")
			toUpdate.Spec.Unschedulable = true
		} else {
			logrus.WithFields(logrus.Fields{
				"node": toUpdate.Name,
			}).Info("Node labelled to be cordoned at install, but no other nodes are available - node will remain schedulable")
		}
	}
	// Set an annotation to indicate we've processed the cordon once, and don't want to try this again
	if toUpdate.Annotations == nil {
		toUpdate.Annotations = make(map[string]string)
	}
	toUpdate.Annotations[util.HarvesterInstallCordonedProcessedAnnotation] = "true"
	return toUpdate
}

// OnJobChanged
// If the node corresponding to the promote job has been removed, delete the job.
// If the promote job executes successfully, the node's promote status will be marked as complete and schedulable
// If the promote job fails, the node's promote status will be marked as failed.
func (h *PromoteHandler) OnJobChanged(_ string, job *batchv1.Job) (*batchv1.Job, error) {
	if job == nil || job.DeletionTimestamp != nil {
		return job, nil
	}

	nodeName, ok := job.Labels[HarvesterPromoteNodeLabelKey]
	if !ok {
		return job, nil
	}

	node, err := h.nodeCache.Get(nodeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return job, h.deleteJob(job, metav1.DeletePropagationBackground)
		}
		return job, err
	}

	if ConditionJobComplete.IsTrue(job) {
		return h.setPromoteResult(job, node, util.PromoteStatusComplete)
	}

	if ConditionJobFailed.IsTrue(job) {
		return h.setPromoteResult(job, node, util.PromoteStatusFailed)
	}

	return job, nil
}

// OnJobRemove
// If the running promote job is deleted, the node's promote status will be marked as unknown
func (h *PromoteHandler) OnJobRemove(_ string, job *batchv1.Job) (*batchv1.Job, error) {
	if job == nil {
		return job, nil
	}

	nodeName, ok := job.Labels[HarvesterPromoteNodeLabelKey]
	if !ok {
		return job, nil
	}
	if ConditionJobFailed.IsTrue(job) || ConditionJobComplete.IsTrue(job) {
		return job, nil
	}

	node, err := h.nodeCache.Get(nodeName)
	switch {
	case apierrors.IsNotFound(err):
		return job, nil
	case err != nil:
		return job, err
	}

	if util.IsPromoteStatusIn(node, util.PromoteStatusRunning) {
		return h.setPromoteResult(job, node, util.PromoteStatusUnknown)
	}

	return job, nil
}

func (h *PromoteHandler) promote(node *corev1.Node) (*corev1.Node, error) {
	// first, mark node into promote status
	startedNode, err := h.setPromoteStart(node)
	if err != nil {
		return nil, err
	}

	// then, create a promote job on the node
	if _, err := h.createPromoteJob(node); err != nil {
		return nil, err
	}

	return startedNode, nil
}

func (h *PromoteHandler) logPromoteEvent(node *corev1.Node, status string) {
	preStatus := node.Annotations[HarvesterPromoteStatusAnnotationKey]
	eventType := corev1.EventTypeNormal
	switch status {
	case util.PromoteStatusUnknown, util.PromoteStatusFailed:
		eventType = corev1.EventTypeWarning
	}
	nodeReference := &corev1.ObjectReference{
		Name: node.Name,
		UID:  types.UID(node.Name),
		Kind: "Node",
	}
	h.recorder.Event(nodeReference, eventType,
		promoteEventReasons[status],
		fmt.Sprintf("Node %s promote status change: %s => %s", node.Name, preStatus, status))
}

// setPromoteStart set node unschedulable and set promote status running.
func (h *PromoteHandler) setPromoteStart(node *corev1.Node) (*corev1.Node, error) {
	if node.Annotations[HarvesterPromoteStatusAnnotationKey] == util.PromoteStatusRunning {
		return node, nil
	}
	h.logPromoteEvent(node, util.PromoteStatusRunning)
	toUpdate := node.DeepCopy()
	toUpdate.Annotations[HarvesterPromoteStatusAnnotationKey] = util.PromoteStatusRunning
	toUpdate.Spec.Unschedulable = true
	return h.nodes.Update(toUpdate)
}

// setPromoteResult set node schedulable and update promote status if the promote is successful
func (h *PromoteHandler) setPromoteResult(job *batchv1.Job, node *corev1.Node, status string) (*batchv1.Job, error) {
	if node.Annotations[HarvesterPromoteStatusAnnotationKey] == status {
		return job, nil
	}
	h.logPromoteEvent(node, status)
	toUpdate := node.DeepCopy()
	toUpdate.Annotations[HarvesterPromoteStatusAnnotationKey] = status
	if status == util.PromoteStatusComplete {
		toUpdate.Spec.Unschedulable = false
	}
	_, err := h.nodes.Update(toUpdate)
	return job, err
}

// selectPromoteNode select the oldest ready worker node to promote
// If the cluster doesn't need to be promoted, return nil
// NOTE: currently, we only support one witness node. If we have more than one witness node,
// other witness nodes will not be calculated into the management node number.
func selectPromoteNode(nodeList []*corev1.Node) *corev1.Node {
	var (
		promoteNode                             *corev1.Node
		healthyHarvesterWorkers                 []*corev1.Node
		managementPreferred                     []*corev1.Node
		witnessPreferred                        []*corev1.Node
		managementOrHealthyHarvesterWorkerZones = make(map[string]bool)
		managementZones                         = make(map[string]bool)
		managementNumber                        int
		witnessPromoted                         bool
	)

	nodeNumber := len(nodeList)
	canBeManagementNodeCount := nodeNumber
	for _, node := range nodeList {
		isManagement := util.IsManagementRole(node)

		if isManagement {
			managementNumber++
		}

		witnessPromoted = witnessPromoted || util.IsWitnessNode(node, isManagement)

		// return if there are already enough management nodes or total amount of nodes
		if managementNumber == func() int {
			if nodeNumber < defaultSpecManagementNumber {
				return nodeNumber
			}
			return defaultSpecManagementNumber
		}() {
			return nil
		}

		// worker promotion is complete but node is not yet labeled as a management node
		if !isManagement && util.IsPromoteStatusIn(node, util.PromoteStatusComplete) {
			return nil
		}

		// wait until the node promotion is completed or the failed or unknown status is cleared
		if util.IsPromoteStatusIn(node, util.PromoteStatusRunning, util.PromoteStatusFailed, util.PromoteStatusUnknown) {
			return nil
		}

		zone := node.Labels[corev1.LabelTopologyZone]
		if isManagement {
			if zone != "" {
				managementZones[zone] = true
				managementOrHealthyHarvesterWorkerZones[zone] = true
			}
		} else if util.IsHealthyNode(node) && isHarvesterNode(node) &&
			!node.Spec.Unschedulable &&
			!isWorkerPreferredNode(node) && !isExtraWitnessNode(node, len(witnessPreferred), witnessPromoted) {
			if zone != "" {
				managementOrHealthyHarvesterWorkerZones[zone] = true
			}
			if _, found := node.Labels[HarvesterMgmtNodeLabelKey]; found {
				managementPreferred = append(managementPreferred, node)
			} else if _, found := node.Labels[HarvesterWitnessNodeLabelKey]; found {
				witnessPreferred = append(witnessPreferred, node)
			} else {
				healthyHarvesterWorkers = append(healthyHarvesterWorkers, node)
			}
		} else {
			canBeManagementNodeCount--
		}

		// return if there are no enough nodes can be management node
		if canBeManagementNodeCount < defaultSpecManagementNumber {
			return nil
		}
	}
	// make sure the witness preferred is empty if witness node has been promoted
	if witnessPromoted {
		witnessPreferred = nil
	}

	// return if there are no enough zones
	hasZones := len(managementZones) > 0
	hasEnoughZones := len(managementOrHealthyHarvesterWorkerZones) >= defaultSpecManagementNumber
	if hasZones && !hasEnoughZones {
		return nil
	}

	promoteNode = nil

	// promote the management preferred node first
	getCandidate := func() []*corev1.Node {
		if len(managementPreferred) > 0 {
			return managementPreferred
		} else if len(witnessPreferred) > 0 {
			return witnessPreferred
		}
		return healthyHarvesterWorkers

	}()

	for _, node := range getCandidate {
		zone := node.Labels[corev1.LabelTopologyZone]
		hasNewZone := zone != "" && !managementZones[zone]
		if !hasZones || hasNewZone {
			if promoteNode == nil || node.CreationTimestamp.Before(&promoteNode.CreationTimestamp) {
				promoteNode = node
			}
		}
	}

	// promote the oldest node
	return promoteNode
}

func isExtraWitnessNode(node *corev1.Node, numOfWitnessNode int, promotedWitnessNode bool) bool {
	if numOfWitnessNode == 0 && !promotedWitnessNode {
		return false
	}

	_, found := node.Labels[HarvesterWitnessNodeLabelKey]
	if found {
		logrus.Warnf("Found extra witness node %s, only one witness node is supported!", node.Name)
	}
	return found
}

func isWorkerPreferredNode(node *corev1.Node) bool {
	_, found := node.Labels[HarvesterWorkerNodeLabelKey]
	return found
}

// isHarvesterNode determine whether it's an Harvester node based on the node's label
func isHarvesterNode(node *corev1.Node) bool {
	_, ok := node.Labels[HarvesterManagedNodeLabelKey]
	return ok
}

func (h *PromoteHandler) createPromoteJob(node *corev1.Node) (*batchv1.Job, error) {
	image, err := utilHelm.FetchImageFromHelmValues(h.clientset, h.namespace, releaseAppHarvesterName, []string{"generalJob", "image"})
	if err != nil {
		return nil, fmt.Errorf("failed to get harvester image (%s): %v", image.ImageName(), err)
	}

	job := buildPromoteJob(h.namespace, node, image.ImageName())
	return h.jobs.Create(job)
}

func (h *PromoteHandler) deleteJob(job *batchv1.Job, deletionPropagation metav1.DeletionPropagation) error {
	return h.jobs.Delete(job.Namespace, job.Name, &metav1.DeleteOptions{PropagationPolicy: &deletionPropagation})
}

func buildPromoteJob(namespace string, node *corev1.Node, promoteImage string) *batchv1.Job {
	nodeName := node.Name
	nodeRoleEtcd := node.Labels[HarvesterWitnessNodeLabelKey]
	promoteParameter := ""
	if nodeRoleEtcd == "true" {
		promoteParameter = "rke.cattle.io/etcd-role=true"
	}
	hostPathDirectory := corev1.HostPathDirectory
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      buildPromoteJobName(nodeName),
			Namespace: namespace,
			Labels: labels.Set{
				HarvesterPromoteNodeLabelKey: nodeName,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: node.APIVersion,
					Kind:       node.Kind,
					Name:       nodeName,
					UID:        node.UID,
				},
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &promoteBackoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels.Set{
						HarvesterPromoteNodeLabelKey: nodeName,
					},
				},
				Spec: corev1.PodSpec{
					HostIPC:     true,
					HostPID:     true,
					HostNetwork: true,
					DNSPolicy:   corev1.DNSClusterFirstWithHostNet,
					Affinity: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{{
									MatchExpressions: []corev1.NodeSelectorRequirement{{
										Key:      corev1.LabelHostname,
										Operator: corev1.NodeSelectorOpIn,
										Values: []string{
											nodeName,
										},
									}},
								}},
							},
						},
						PodAntiAffinity: &corev1.PodAntiAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
								{
									LabelSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      HarvesterPromoteNodeLabelKey,
												Operator: metav1.LabelSelectorOpIn,
												Values: []string{
													nodeName,
												},
											},
										},
									},
									TopologyKey: corev1.LabelHostname,
								},
							},
						},
					},
					Tolerations: []corev1.Toleration{
						{
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
						{
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoExecute,
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
					Volumes: []corev1.Volume{{
						Name: `host-root`,
						VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{
								Path: "/", Type: &hostPathDirectory,
							},
						},
					}, {
						Name: "helpers",
						VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: helperConfigMapName,
								},
							},
						},
					}},
					ServiceAccountName: "harvester",
				},
			},
		},
	}
	podTemplate := &job.Spec.Template

	podTemplate.Spec.Containers = []corev1.Container{
		{
			Name:      "promote",
			Image:     promoteImage,
			Command:   []string{"sh"},
			Args:      []string{"-e", promoteScript, promoteParameter},
			Resources: corev1.ResourceRequirements{},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "host-root", MountPath: promoteRootMountPath},
				{Name: "helpers", MountPath: promoteScriptsMountPath},
			},
			ImagePullPolicy: corev1.PullIfNotPresent,
			SecurityContext: &corev1.SecurityContext{
				Privileged: ptr.To(true),
			},
			Env: []corev1.EnvVar{
				{
					Name:  "HARVESTER_PROMOTE_NODE_NAME",
					Value: node.Name,
				},
			},
		},
	}

	return job
}

func buildPromoteJobName(nodeName string) string {
	return name.SafeConcatName("harvester", "promote", nodeName)
}
