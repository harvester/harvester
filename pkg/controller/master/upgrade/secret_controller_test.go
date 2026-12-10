package upgrade

import (
	"fmt"
	"testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
)

// mock scenario where images are preloaded, system services are upgraded and we are going to verify if the prehook job is created
func Test_SecretOnChanged(t *testing.T) {
	assert := require.New(t)
	upgradeObj := newTestUpgradeBuilder().
		LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
		InitStatus().
		ImageReadyCondition(v1.ConditionTrue, "", "").
		RepoProvisionedCondition(v1.ConditionTrue, "", "").
		NodesPreparedCondition(v1.ConditionTrue, "", "").
		ChartUpgradeStatus(v1.ConditionTrue, "", "").
		WithAnnotation(skipVersionCheckAnnotation, "true").
		WithLabel(upgradeStateLabel, StateUpgradingNodes).
		WithNodeStatuses(map[string]harvesterv1.NodeUpgradeStatus{
			"node-1": {State: nodeStateImagesPreloaded},
			"node-2": {State: nodeStateImagesPreloaded},
			"node-3": {State: nodeStateImagesPreloaded},
		}).
		Build()
	version := newVersionBuilder(testVersion).Build()
	vmi := newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion)
	cluster := newCluster(util.FleetLocalNamespaceName, util.LocalClusterName)
	nodes := []*v1.Node{
		newNodeBuilder("node-1").Managed().ControlPlane().Build(),
		newNodeBuilder("node-2").Managed().ControlPlane().Build(),
		newNodeBuilder("node-3").Managed().ControlPlane().Build(),
	}

	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: harvesterSystemNamespace,
		},
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-machine-1",
			Namespace: rancherMachineNamespace,
		},
		Spec: clusterv1.MachineSpec{},
		Status: clusterv1.MachineStatus{
			NodeRef: &corev1.ObjectReference{
				Name: "node-1",
			},
		},
	}
	runtimeObjs := []runtime.Object{
		upgradeObj,
		version,
		vmi,
		cluster,
		machine,
		namespace,
	}
	for _, node := range nodes {
		runtimeObjs = append(runtimeObjs, node)
	}

	clientset := fake.NewSimpleClientset(runtimeObjs...)

	handler := &secretHandler{
		namespace:     harvesterSystemNamespace,
		upgradeClient: fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeCache:  fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
		jobClient:     fakeclients.JobClient(clientset.BatchV1().Jobs),
		jobCache:      fakeclients.JobCache(clientset.BatchV1().Jobs),
		machineCache:  fakeclients.MachineCache(clientset.ClusterV1beta1().Machines),
		secretClient:  fakeclients.SecretClient(clientset.CoreV1().Secrets),
	}

	// normal upgrade path, where
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-d43896599b0c-machine-plan",
			Namespace: rancherPlanSecretNamespace,
			Annotations: map[string]string{
				rke2PreDrainAnnotation: "true",
			},
			Labels: map[string]string{
				rancherPlanSecretMachineLabel: "custom-machine-1",
			},
		},
		Type: rancherPlanSecretType,
	}

	_, err := handler.OnChanged("", secret)
	assert.NoError(err)

	// verify if pre-drain job is created
	jobs, err := handler.jobCache.List(harvesterSystemNamespace, labels.Everything())
	assert.NoError(err)
	assert.Equal(jobs[0].Name, fmt.Sprintf("%s-pre-drain-%s", upgradeObj.Name, "node-1"))

}

func Test_SecretOnChangedWithSkipOSInstruction(t *testing.T) {
	assert := require.New(t)
	upgradeObj := newTestUpgradeBuilder().
		LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
		InitStatus().
		ImageReadyCondition(v1.ConditionTrue, "", "").
		RepoProvisionedCondition(v1.ConditionTrue, "", "").
		NodesPreparedCondition(v1.ConditionTrue, "", "").
		ChartUpgradeStatus(v1.ConditionTrue, "", "").
		WithAnnotation(skipVersionCheckAnnotation, "true").
		WithLabel(upgradeStateLabel, StateUpgradingNodes).
		WithInstructions(harvesterv1.Instructions{SkipHarvesterOS: true}).
		WithNodeStatuses(map[string]harvesterv1.NodeUpgradeStatus{
			"node-1": {State: nodeStateImagesPreloaded},
			"node-2": {State: nodeStateImagesPreloaded},
			"node-3": {State: nodeStateImagesPreloaded},
		}).
		Build()
	version := newVersionBuilder(testVersion).Build()
	vmi := newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion)
	cluster := newCluster(util.FleetLocalNamespaceName, util.LocalClusterName)
	nodes := []*v1.Node{
		newNodeBuilder("node-1").Managed().ControlPlane().Build(),
		newNodeBuilder("node-2").Managed().ControlPlane().Build(),
		newNodeBuilder("node-3").Managed().ControlPlane().Build(),
	}

	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: harvesterSystemNamespace,
		},
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-machine-1",
			Namespace: rancherMachineNamespace,
		},
		Spec: clusterv1.MachineSpec{},
		Status: clusterv1.MachineStatus{
			NodeRef: &corev1.ObjectReference{
				Name: "node-1",
			},
		},
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-d43896599b0c-machine-plan",
			Namespace: rancherPlanSecretNamespace,
			Annotations: map[string]string{
				rke2PreDrainAnnotation:  "some pre drain instructions",
				preDrainAnnotation:      "some pre drain instructions",
				rke2PostDrainAnnotation: "some post drain instructions",
			},
			Labels: map[string]string{
				rancherPlanSecretMachineLabel: "custom-machine-1",
			},
		},
		Type: rancherPlanSecretType,
	}

	runtimeObjs := []runtime.Object{
		upgradeObj,
		version,
		vmi,
		cluster,
		machine,
		namespace,
		secret,
	}
	for _, node := range nodes {
		runtimeObjs = append(runtimeObjs, node)
	}

	clientset := fake.NewSimpleClientset(runtimeObjs...)

	handler := &secretHandler{
		namespace:     harvesterSystemNamespace,
		upgradeClient: fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeCache:  fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
		jobClient:     fakeclients.JobClient(clientset.BatchV1().Jobs),
		jobCache:      fakeclients.JobCache(clientset.BatchV1().Jobs),
		machineCache:  fakeclients.MachineCache(clientset.ClusterV1beta1().Machines),
		secretClient:  fakeclients.SecretClient(clientset.CoreV1().Secrets),
	}

	updatedSecret, err := handler.OnChanged("", secret)
	assert.NoError(err)

	// no post-drain jobs should be created
	jobs, err := handler.jobCache.List(harvesterSystemNamespace, labels.Everything())
	assert.NoError(err)
	assert.Len(jobs, 0) // no jobs should be created as we have skipped both RKE2 and OS upgrade due to upgrade instructions
	assert.Equal(updatedSecret.Annotations[rke2PostDrainAnnotation], updatedSecret.Annotations[postDrainAnnotation])

	// verify upgrade object is updated
	updatedUpgradeObj, err := handler.upgradeCache.Get(harvesterSystemNamespace, upgradeObj.Name)
	assert.NoError(err)
	assert.Equal(updatedUpgradeObj.Status.NodeStatuses["node-1"].State, StateSucceeded)
}
