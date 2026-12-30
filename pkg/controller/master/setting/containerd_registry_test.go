package setting

import (
	"testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/containerd"
	harvesterfake "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	harvSettings "github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	provisioningv1 "github.com/rancher/rancher/pkg/apis/provisioning.cattle.io/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	settingValue = `{
  "Mirrors": {
    "docker.io": {
      "Endpoints": ["https://myregistry.local:5000"],
      "Rewrites": null
    }
  },
  "Configs": {
    "myregistry.local:5000": {
      "Auth": {
        "Username": "testuser",
        "Password": "testpassword"
      },
      "TLS": {
        "InsecureSkipVerify": false
      }
    }
  }
}`
)

func Test_ContainerdRegistryWithCustomValue(t *testing.T) {
	setting := &harvesterv1.Setting{}
	setting.Value = settingValue
	assert := require.New(t)
	registry, err := generateRegistry(setting)
	assert.NoError(err)
	assert.Len(registry.Mirrors, 2, "expected to find 2 mirrors")
}

func Test_ContainerdRegistryWithEmptyValue(t *testing.T) {
	setting := &harvesterv1.Setting{}
	assert := require.New(t)
	registry, err := generateRegistry(setting)
	assert.NoError(err)
	assert.Len(registry.Mirrors, 1, "expected to find 1 mirrors")
}

func Test_syncContainerdRegistry(t *testing.T) {
	setting := &harvesterv1.Setting{
		ObjectMeta: metav1.ObjectMeta{
			Name: harvSettings.ContainerdRegistrySettingName,
		},
		Value: "",
	}
	namespace := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: util.CattleSystemNamespaceName,
		},
	}

	cluster := &provisioningv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      util.LocalClusterName,
			Namespace: util.FleetLocalNamespaceName,
		},
	}
	clientset := harvesterfake.NewSimpleClientset(namespace, cluster, setting)
	handler := &Handler{
		secrets:      fakeclients.SecretClient(clientset.CoreV1().Secrets),
		secretCache:  fakeclients.SecretCache(clientset.CoreV1().Secrets),
		clusterCache: fakeclients.ClusterCache(clientset.ProvisioningV1().Clusters),
		clusters:     fakeclients.ClusterClient(clientset.ProvisioningV1().Clusters),
		settings:     fakeclients.HarvesterSettingClient(clientset.HarvesterhciV1beta1().Settings),
	}

	assert := require.New(t)
	err := handler.syncContainerdRegistry(setting)
	assert.NoError(err)
	// verify secret has correct values
	secretObj, err := handler.secretCache.Get(util.CattleSystemNamespaceName, util.ContainerdRegistrySecretName)
	assert.NoError(err)
	registryData := secretObj.Data[util.ContainerdRegistryFileName]
	registryObj := &containerd.Registry{}
	assert.NoError(yaml.Unmarshal(registryData, registryObj))
	assert.Len(registryObj.Mirrors, 1) // expect to find the default spegel mirror
}
