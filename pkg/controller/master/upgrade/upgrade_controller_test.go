package upgrade

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	mgmtv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	provisioningv1 "github.com/rancher/rancher/pkg/apis/provisioning.cattle.io/v1"
	upgradeapiv1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const (
	testJobName         = "test-job"
	testPlanName        = "test-plan"
	testPreparePlanName = "test-upgrade-prepare"
	testNodeName        = "test-node"
	testNodeName1       = "test-node-1"
	testNodeName2       = "test-node-2"
	testNodeName3       = "test-node-3"
	testUpgradeName     = "test-upgrade"
	testUpgradeLogName  = "test-upgrade-upgradelog"
	testVersion         = "test-version"
	testUpgradeImage    = "test-upgrade-image"
	testPlanHash        = "test-hash"
)

// setup RepoInterface with FakeRepo
func TestMain(m *testing.M) {
	// initialize repoInterface with fake implementation
	repoInterface = &FakeRepo{}
	// enable debug logging for package tests
	logrus.SetLevel(logrus.DebugLevel)
	_ = m.Run()
}

func newTestNodeJobBuilder() *jobBuilder {
	return newJobBuilder(testJobName).
		WithLabel(upgradePlanLabel, testPlanName).
		WithLabel(upgradeNodeLabel, testNodeName)
}

func newTestPlanBuilder() *planBuilder {
	return newPlanBuilder(testPlanName).
		Version(testVersion).
		WithLabel(harvesterUpgradeLabel, testUpgradeName).
		Hash(testPlanHash)
}

func newTestChartJobBuilder() *jobBuilder {
	return newJobBuilder(testJobName).
		WithLabel(harvesterUpgradeLabel, testUpgradeName).
		WithLabel(harvesterUpgradeComponentLabel, manifestComponent)
}

func newTestUpgradeBuilder() *upgradeBuilder {
	return newUpgradeBuilder(testUpgradeName).
		WithLabel(harvesterLatestUpgradeLabel, "true").
		Version(testVersion)
}

func newTestExistingVirtualMachineImage(namespace, name, version string) *harvesterv1.VirtualMachineImage {
	return &harvesterv1.VirtualMachineImage{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: harvesterv1.VirtualMachineImageSpec{
			DisplayName: getISODisplayNameImageName(name, version),
		},
	}
}

func newTestVirtualMachineImage() *harvesterv1.VirtualMachineImage {
	return &harvesterv1.VirtualMachineImage{
		Spec: harvesterv1.VirtualMachineImageSpec{
			DisplayName: getISODisplayNameImageName(testUpgradeName, testVersion),
		},
	}
}

func newLonghornSetting(name, value string) *lhv1beta2.Setting {
	return &lhv1beta2.Setting{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: util.LonghornSystemNamespaceName,
			Name:      name,
		},
		Value: value,
	}
}

func newCluster(namespace, name string) *provisioningv1.Cluster {
	return &provisioningv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: provisioningv1.ClusterSpec{
			RKEConfig: &provisioningv1.RKEConfig{},
		},
	}
}

func newKubeVirt(namespace, name string) *kubevirtv1.KubeVirt {
	return &kubevirtv1.KubeVirt{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: kubevirtv1.KubeVirtSpec{
			WorkloadUpdateStrategy: kubevirtv1.KubeVirtWorkloadUpdateStrategy{
				WorkloadUpdateMethods: []kubevirtv1.WorkloadUpdateMethod{},
			},
		},
	}
}

func TestValidateUpgradeRepo(t *testing.T) {
	testCases := []struct {
		name                    string
		currentFlavor           string
		targetFlavor            string
		targetRegistry          string
		targetHarvesterRegistry string
		expectedError           string
	}{
		{
			name:          "community to community",
			currentFlavor: settings.ServerFlavorCommunity,
			targetFlavor:  settings.ServerFlavorCommunity,
		},
		{
			name:          "community to Prime",
			currentFlavor: settings.ServerFlavorCommunity,
			targetFlavor:  settings.ServerFlavorPrime,
		},
		{
			name:          "Prime to Prime",
			currentFlavor: settings.ServerFlavorPrime,
			targetFlavor:  settings.ServerFlavorPrime,
		},
		{
			name:          "Prime to community is rejected",
			currentFlavor: settings.ServerFlavorPrime,
			targetFlavor:  settings.ServerFlavorCommunity,
			expectedError: "upgrading from a Prime release to a community release is not supported",
		},
		{
			name: "missing flavors default to community",
		},
		{
			name:          "unsupported current flavor is rejected",
			currentFlavor: "unknown",
			targetFlavor:  settings.ServerFlavorCommunity,
			expectedError: "unsupported current server flavor",
		},
		{
			name:          "unsupported target flavor is rejected",
			currentFlavor: settings.ServerFlavorCommunity,
			targetFlavor:  "unknown",
			expectedError: "unsupported target server flavor",
		},
		{
			name:           "target registry with scheme is rejected",
			currentFlavor:  settings.ServerFlavorCommunity,
			targetFlavor:   settings.ServerFlavorPrime,
			targetRegistry: "https://prime.invalid/containers",
			expectedError:  "rancherSystemDefaultRegistry must not include a URL scheme",
		},
		{
			name:           "target registry with trailing slash is rejected",
			currentFlavor:  settings.ServerFlavorCommunity,
			targetFlavor:   settings.ServerFlavorPrime,
			targetRegistry: "prime.invalid/containers/",
			expectedError:  "rancherSystemDefaultRegistry must not end with '/'",
		},
		{
			name:                    "target Harvester registry with scheme is rejected",
			currentFlavor:           settings.ServerFlavorCommunity,
			targetFlavor:            settings.ServerFlavorPrime,
			targetHarvesterRegistry: "https://prime.invalid",
			expectedError:           "harvesterSystemDefaultRegistry must not include a URL scheme",
		},
		{
			name:                    "target Harvester registry with trailing slash is rejected",
			currentFlavor:           settings.ServerFlavorCommunity,
			targetFlavor:            settings.ServerFlavorPrime,
			targetHarvesterRegistry: "prime.invalid/",
			expectedError:           "harvesterSystemDefaultRegistry must not end with '/'",
		},
		{
			name:                    "valid target registries are accepted",
			currentFlavor:           settings.ServerFlavorPrime,
			targetFlavor:            settings.ServerFlavorPrime,
			targetRegistry:          "prime.invalid/containers",
			targetHarvesterRegistry: "prime.invalid",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			repoInfo := &repoinfo.RepoInfo{
				Release: repoinfo.HarvesterRelease{
					Harvester:                      "v1.9.1",
					RancherSystemDefaultRegistry:   testCase.targetRegistry,
					HarvesterSystemDefaultRegistry: testCase.targetHarvesterRegistry,
					ServerFlavor:                   testCase.targetFlavor,
				},
			}

			err := validateUpgradeRepo(testCase.currentFlavor, "v1.9.0", false, repoInfo)
			if testCase.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, testCase.expectedError)
		})
	}
}

func TestUpgradeEligibilityCheckDoesNotSkipFlavorValidation(t *testing.T) {
	currentFlavor := settings.ServerFlavor.Get()
	require.NoError(t, settings.ServerFlavor.Set(settings.ServerFlavorPrime))
	t.Cleanup(func() {
		require.NoError(t, settings.ServerFlavor.Set(currentFlavor))
	})

	upgrade := &harvesterv1.Upgrade{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				skipVersionCheckAnnotation: "true",
			},
		},
	}
	repoInfo := &repoinfo.RepoInfo{
		Release: repoinfo.HarvesterRelease{
			ServerFlavor: settings.ServerFlavorCommunity,
		},
	}
	repoInfoStr, err := repoInfo.Marshall()
	require.NoError(t, err)
	upgrade.Status.RepoInfo = repoInfoStr

	isEligible, reason := upgradeEligibilityCheck(upgrade, true)
	require.False(t, isEligible)
	require.Contains(t, reason, "upgrading from a Prime release to a community release is not supported")
}

func TestUpgradeEligibilityCheckDoesNotSkipFlavorSwitchVersion(t *testing.T) {
	currentFlavor := settings.ServerFlavor.Get()
	require.NoError(t, settings.ServerFlavor.Set(settings.ServerFlavorCommunity))
	t.Cleanup(func() {
		require.NoError(t, settings.ServerFlavor.Set(currentFlavor))
	})

	testCases := []struct {
		name           string
		currentVersion string
		targetVersion  string
		expectedReason string
	}{
		{
			name:           "same version",
			currentVersion: "v1.9.1",
			targetVersion:  "v1.9.1",
			expectedReason: "switching from community to Prime at the same version is not supported",
		},
		{
			name:           "downgrade",
			currentVersion: "v1.10.1",
			targetVersion:  "v1.9.1",
			expectedReason: "switching from community to Prime requires a newer version",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			upgrade := &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						skipVersionCheckAnnotation: "true",
					},
				},
				Status: harvesterv1.UpgradeStatus{
					PreviousVersion: testCase.currentVersion,
				},
			}
			repoInfo := &repoinfo.RepoInfo{
				Release: repoinfo.HarvesterRelease{
					Harvester:    testCase.targetVersion,
					ServerFlavor: settings.ServerFlavorPrime,
				},
			}
			repoInfoStr, err := repoInfo.Marshall()
			require.NoError(t, err)
			upgrade.Status.RepoInfo = repoInfoStr

			isEligible, reason := upgradeEligibilityCheck(upgrade, false)
			require.False(t, isEligible)
			require.Contains(t, reason, testCase.expectedReason)
		})
	}
}

func TestUpgradeEligibilityCheckReleaseCandidate(t *testing.T) {
	community := settings.ServerFlavorCommunity
	prime := settings.ServerFlavorPrime

	currentFlavor := settings.ServerFlavor.Get()
	t.Cleanup(func() {
		require.NoError(t, settings.ServerFlavor.Set(currentFlavor))
	})

	testCases := []struct {
		name                 string
		currentFlavor        string
		currentVersion       string
		targetFlavor         string
		targetVersion        string
		minUpgradableVersion string
		allowSameVersion     bool
		expectedReason       string
	}{
		{
			name:                 "community release to Prime release candidate of a newer version",
			currentFlavor:        community,
			currentVersion:       "v1.9.1",
			targetFlavor:         prime,
			targetVersion:        "v1.10.1-rc1",
			minUpgradableVersion: "v1.9.1",
		},
		{
			name:                 "community release candidate to Prime release",
			currentFlavor:        community,
			currentVersion:       "v1.10.1-rc1",
			targetFlavor:         prime,
			targetVersion:        "v1.10.1",
			minUpgradableVersion: "v1.9.1",
		},
		{
			name:                 "community release candidate to Prime release candidate at the same version with annotation",
			currentFlavor:        community,
			currentVersion:       "v1.10.1-rc1",
			targetFlavor:         prime,
			targetVersion:        "v1.10.1-rc1",
			minUpgradableVersion: "v1.9.1",
			allowSameVersion:     true,
		},
		{
			name:                 "Prime release to Prime release candidate of a newer version",
			currentFlavor:        prime,
			currentVersion:       "v1.10.1",
			targetFlavor:         prime,
			targetVersion:        "v1.10.2-rc1",
			minUpgradableVersion: "v1.9.1",
		},
		{
			name:                 "Prime release candidate to Prime release candidate",
			currentFlavor:        prime,
			currentVersion:       "v1.10.1-rc1",
			targetFlavor:         prime,
			targetVersion:        "v1.10.1-rc2",
			minUpgradableVersion: "v1.9.1",
		},
		{
			name:                 "Prime release candidate to Prime release",
			currentFlavor:        prime,
			currentVersion:       "v1.10.1-rc2",
			targetFlavor:         prime,
			targetVersion:        "v1.10.1",
			minUpgradableVersion: "v1.9.1",
		},
		{
			name:                 "community release to Prime release candidate below the minimum upgradable version is rejected",
			currentFlavor:        community,
			currentVersion:       "v1.9.0",
			targetFlavor:         prime,
			targetVersion:        "v1.10.1-rc1",
			minUpgradableVersion: "v1.9.1",
			expectedReason:       "current version does not meet minimum upgrade requirement",
		},
		{
			name:                 "community release to Prime release candidate of the same version with annotation is rejected",
			currentFlavor:        community,
			currentVersion:       "v1.9.1",
			targetFlavor:         prime,
			targetVersion:        "v1.9.1-rc1",
			minUpgradableVersion: "v1.9.1",
			allowSameVersion:     true,
			expectedReason:       "switching from community to Prime requires a newer version",
		},
		{
			name:                 "community release to community release candidate of the same version is rejected",
			currentFlavor:        community,
			currentVersion:       "v1.10.1",
			targetFlavor:         community,
			targetVersion:        "v1.10.1-rc1",
			minUpgradableVersion: "v1.9.0",
			expectedReason:       "downgrading is prohibited",
		},
		{
			name:                 "Prime release to community release candidate is rejected",
			currentFlavor:        prime,
			currentVersion:       "v1.10.1",
			targetFlavor:         community,
			targetVersion:        "v1.10.2-rc1",
			minUpgradableVersion: "v1.9.0",
			expectedReason:       "upgrading from a Prime release to a community release is not supported",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			require.NoError(t, settings.ServerFlavor.Set(testCase.currentFlavor))

			upgrade := &harvesterv1.Upgrade{
				Status: harvesterv1.UpgradeStatus{
					PreviousVersion: testCase.currentVersion,
				},
			}
			repoInfo := &repoinfo.RepoInfo{
				Release: repoinfo.HarvesterRelease{
					Harvester:            testCase.targetVersion,
					MinUpgradableVersion: testCase.minUpgradableVersion,
					ServerFlavor:         testCase.targetFlavor,
				},
			}
			repoInfoStr, err := repoInfo.Marshall()
			require.NoError(t, err)
			upgrade.Status.RepoInfo = repoInfoStr

			isEligible, reason := upgradeEligibilityCheck(upgrade, testCase.allowSameVersion)
			if testCase.expectedReason == "" {
				require.True(t, isEligible, reason)
				return
			}
			require.False(t, isEligible)
			require.Contains(t, reason, testCase.expectedReason)
		})
	}
}

func TestValidateUpgradeFlavorVersion(t *testing.T) {
	community := settings.ServerFlavorCommunity
	prime := settings.ServerFlavorPrime

	testCases := []struct {
		name             string
		currentFlavor    string
		currentVersion   string
		targetFlavor     string
		targetVersion    string
		allowSameVersion bool
		expectedError    string
	}{
		{
			name:           "community to Prime at a newer version",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "v1.10.1",
		},
		{
			name:           "community release candidate to Prime release",
			currentFlavor:  community,
			currentVersion: "v1.10.1-rc1",
			targetFlavor:   prime,
			targetVersion:  "v1.10.1",
		},
		{
			name:           "community release to Prime release candidate of a newer version",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "v1.10.1-rc1",
		},
		{
			name:           "community to Prime at the same version is rejected",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1",
			expectedError:  "switching from community to Prime at the same version is not supported",
		},
		{
			name:           "community to Prime at the same release candidate is rejected",
			currentFlavor:  community,
			currentVersion: "v1.9.1-rc1",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1-rc1",
			expectedError:  "switching from community to Prime at the same version is not supported",
		},
		{
			name:             "community to Prime at the same version with annotation",
			currentFlavor:    community,
			currentVersion:   "v1.9.1",
			targetFlavor:     prime,
			targetVersion:    "v1.9.1",
			allowSameVersion: true,
		},
		{
			name:           "community to Prime at an older version is rejected",
			currentFlavor:  community,
			currentVersion: "v1.10.1",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1",
			expectedError:  "switching from community to Prime requires a newer version",
		},
		{
			name:           "community release to Prime release candidate of the same version is rejected",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1-rc1",
			expectedError:  "switching from community to Prime requires a newer version",
		},
		{
			name:             "community to Prime at an older version with annotation is rejected",
			currentFlavor:    community,
			currentVersion:   "v1.10.1",
			targetFlavor:     prime,
			targetVersion:    "v1.9.1",
			allowSameVersion: true,
			expectedError:    "switching from community to Prime requires a newer version",
		},
		{
			name:           "community to Prime dev target",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "v1.9-head",
		},
		{
			name:           "community to Prime commit hash target",
			currentFlavor:  community,
			currentVersion: "v1.9-head",
			targetFlavor:   prime,
			targetVersion:  "f024f49a",
		},
		{
			name:           "community dev to Prime release",
			currentFlavor:  community,
			currentVersion: "v1.9-head",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1",
		},
		{
			name:           "community commit hash to Prime release",
			currentFlavor:  community,
			currentVersion: "f024f49a",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1",
		},
		{
			name:           "community commit hash to Prime commit hash",
			currentFlavor:  community,
			currentVersion: "f024f49a",
			targetFlavor:   prime,
			targetVersion:  "dc559d6d",
		},
		{
			name:           "community dirty commit hash to Prime release",
			currentFlavor:  community,
			currentVersion: "dc559d6d-dirty",
			targetFlavor:   prime,
			targetVersion:  "v1.9.1",
		},
		{
			name:           "community dirty commit hash to Prime dirty commit hash",
			currentFlavor:  community,
			currentVersion: "dc559d6d-dirty",
			targetFlavor:   prime,
			targetVersion:  "f024f49a-dirty",
		},
		{
			name:           "community release to Prime dirty commit hash",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "dc559d6d-dirty",
		},
		{
			name:           "Prime commit hash to community release is rejected",
			currentFlavor:  prime,
			currentVersion: "dc559d6d-dirty",
			targetFlavor:   community,
			targetVersion:  "v1.9.1",
			expectedError:  "upgrading from a Prime release to a community release is not supported",
		},
		{
			name:           "Prime dirty commit hash to Prime release",
			currentFlavor:  prime,
			currentVersion: "dc559d6d-dirty",
			targetFlavor:   prime,
			targetVersion:  "v1.10.1",
		},
		{
			name:           "community to Prime with an empty target version is rejected",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			expectedError:  "invalid target version",
		},
		{
			name:          "community to Prime with an empty current version is rejected",
			currentFlavor: community,
			targetFlavor:  prime,
			targetVersion: "v1.10.1",
			expectedError: "invalid current version",
		},
		{
			name:             "Prime to community with annotation is rejected",
			currentFlavor:    prime,
			currentVersion:   "v1.9.1",
			targetFlavor:     community,
			targetVersion:    "v1.9.1",
			allowSameVersion: true,
			expectedError:    "upgrading from a Prime release to a community release is not supported",
		},
		{
			name:           "Prime to community dev target is rejected",
			currentFlavor:  prime,
			currentVersion: "v1.9.1",
			targetFlavor:   community,
			targetVersion:  "v1.9-head",
			expectedError:  "upgrading from a Prime release to a community release is not supported",
		},
		{
			name:           "Prime to Prime at a different version",
			currentFlavor:  prime,
			currentVersion: "v1.9.1",
			targetFlavor:   prime,
			targetVersion:  "v1.10.1",
		},
		{
			name:           "community to community at a different version",
			currentFlavor:  community,
			currentVersion: "v1.9.1",
			targetFlavor:   community,
			targetVersion:  "v1.10.0",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateUpgradeFlavor(testCase.currentFlavor, testCase.currentVersion,
				testCase.targetFlavor, testCase.targetVersion, testCase.allowSameVersion)
			if testCase.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, testCase.expectedError)
		})
	}
}

func TestAllowsSameVersionFlavorSwitch(t *testing.T) {
	newVersion := func(name string, annotations map[string]string) *harvesterv1.Version {
		return &harvesterv1.Version{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   util.HarvesterSystemNamespaceName,
				Annotations: annotations,
			},
		}
	}

	testCases := []struct {
		name     string
		spec     harvesterv1.UpgradeSpec
		expected bool
	}{
		{
			name:     "annotated Version",
			spec:     harvesterv1.UpgradeSpec{Version: "allowed"},
			expected: true,
		},
		{
			name: "Version without annotation",
			spec: harvesterv1.UpgradeSpec{Version: "plain"},
		},
		{
			name: "Version annotated false",
			spec: harvesterv1.UpgradeSpec{Version: "disallowed"},
		},
		{
			name: "missing Version",
			spec: harvesterv1.UpgradeSpec{Version: "missing"},
		},
		{
			name: "upgrade by image ignores the Version",
			spec: harvesterv1.UpgradeSpec{Version: "allowed", Image: "harvester-system/image"},
		},
		{
			name: "upgrade by image only",
			spec: harvesterv1.UpgradeSpec{Image: "harvester-system/image"},
		},
	}

	clientset := fake.NewSimpleClientset(
		newVersion("allowed", map[string]string{allowSameVersionFlavorSwitchAnnotation: "true"}),
		newVersion("plain", nil),
		newVersion("disallowed", map[string]string{allowSameVersionFlavorSwitchAnnotation: "false"}),
	)
	h := &upgradeHandler{
		namespace:    util.HarvesterSystemNamespaceName,
		versionCache: fakeclients.VersionCache(clientset.HarvesterhciV1beta1().Versions),
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			upgrade := &harvesterv1.Upgrade{Spec: testCase.spec}
			assert.Equal(t, testCase.expected, h.allowsSameVersionFlavorSwitch(upgrade))
		})
	}
}

func newManagedChart(namespace, name string) *mgmtv3.ManagedChart {
	return &mgmtv3.ManagedChart{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: mgmtv3.ManagedChartSpec{
			Diff: &fleet.DiffOptions{
				ComparePatches: []fleet.ComparePatch{},
			},
		},
	}
}

func newManagedChartWithKubevirtValuesOverride(namespace, name string) *mgmtv3.ManagedChart {
	return &mgmtv3.ManagedChart{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: mgmtv3.ManagedChartSpec{
			Values: &fleet.GenericMap{
				Data: map[string]interface{}{
					"kubevirt": map[string]interface{}{
						"spec": map[string]interface{}{
							"workloadUpdateStrategy": map[string]interface{}{
								"workloadUpdateMethods": []interface{}{},
							},
						},
					},
				},
			},
		},
	}
}

func TestUpgradeHandler_OnChanged(t *testing.T) {
	type input struct {
		key          string
		upgrade      *harvesterv1.Upgrade
		version      *harvesterv1.Version
		vmi          *harvesterv1.VirtualMachineImage
		cluster      *provisioningv1.Cluster
		kubevirt     *kubevirtv1.KubeVirt
		managedChart *mgmtv3.ManagedChart
		lhsettings   []*lhv1beta2.Setting
		nodes        []*v1.Node
	}
	type output struct {
		plan         *upgradeapiv1.Plan
		upgrade      *harvesterv1.Upgrade
		upgradeLog   *harvesterv1.UpgradeLog
		vmi          *harvesterv1.VirtualMachineImage
		kubevirt     *kubevirtv1.KubeVirt
		managedChart *mgmtv3.ManagedChart
		err          error
	}
	var testCases = []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "new upgrade with log disabled",
			given: input{
				key:     testUpgradeName,
				upgrade: newTestUpgradeBuilder().WithLogEnabled(false).Build(),
				version: newVersionBuilder(testVersion).Build(),
				vmi:     newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion),
				cluster: newCluster(util.FleetLocalNamespaceName, util.LocalClusterName),
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().InitStatus().
					WithLabel(upgradeStateLabel, StateLoggingInfraPrepared).
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").Build(),
			},
		},
		{
			name: "new upgrade with log enabled",
			given: input{
				key:     testUpgradeName,
				upgrade: newTestUpgradeBuilder().WithLogEnabled(true).Build(),
				version: newVersionBuilder(testVersion).Build(),
				vmi:     newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion),
				cluster: newCluster(util.FleetLocalNamespaceName, util.LocalClusterName),
			},
			expected: output{
				upgradeLog: prepareUpgradeLog(newTestUpgradeBuilder().Build()),
				upgrade: newTestUpgradeBuilder().WithLogEnabled(true).InitStatus().
					WithLabel(upgradeStateLabel, StatePreparingLoggingInfra).
					UpgradeLogStatus(testUpgradeLogName).
					LogReadyCondition(v1.ConditionUnknown, "", "").Build(),
			},
		},
		{
			name: "upgrade triggers an image creation from ISOURL",
			given: input{
				key: testUpgradeName,
				upgrade: newTestUpgradeBuilder().
					InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").Build(),
				version: newVersionBuilder(testVersion).Build(),
				vmi:     newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeName, testVersion),
				cluster: newCluster(util.FleetLocalNamespaceName, util.LocalClusterName),
				nodes: []*v1.Node{
					newNodeBuilder("node-1").Managed().ControlPlane().Build(),
					newNodeBuilder("node-2").Managed().ControlPlane().Build(),
					newNodeBuilder("node-3").Managed().ControlPlane().Build(),
				},
			},
			expected: output{
				vmi: newTestVirtualMachineImage(),
				upgrade: newTestUpgradeBuilder().InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
					ImageReadyCondition(v1.ConditionUnknown, "", "").Build(),
			},
		},
		{
			name: "upgrade with an existing image",
			given: input{
				key: testUpgradeName,
				upgrade: newTestUpgradeBuilder().WithImage(testUpgradeImage).
					InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").Build(),
				version: newVersionBuilder(testVersion).Build(),
				vmi:     newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion),
				cluster: newCluster(util.FleetLocalNamespaceName, util.LocalClusterName),
				nodes: []*v1.Node{
					newNodeBuilder("node-1").Managed().ControlPlane().Build(),
					newNodeBuilder("node-2").Managed().ControlPlane().Build(),
					newNodeBuilder("node-3").Managed().ControlPlane().Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
					WithImage(testUpgradeImage).
					ImageIDStatus(fmt.Sprintf("%s/%s", upgradeNamespace, testUpgradeImage)).
					ImageReadyCondition(v1.ConditionUnknown, "", "").Build(),
			},
		},
		{
			name: "harvesterhci.io/longhorn-settings-restored annotation should be set after restoring",
			given: input{
				key: testUpgradeName,
				upgrade: newTestUpgradeBuilder().
					InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
					ImageReadyCondition(v1.ConditionTrue, "", "").
					RepoProvisionedCondition(v1.ConditionTrue, "", "").
					NodesPreparedCondition(v1.ConditionTrue, "", "").
					ChartUpgradeStatus(v1.ConditionTrue, "", "").
					NodesUpgradedCondition(v1.ConditionTrue, "", "").
					WithAnnotation(imageCleanupPlanCompletedAnnotation, strconv.FormatBool(true)).
					WithAnnotation(skipManifestsRemovePlanCompletedAnnotation, strconv.FormatBool(true)).
					WithAnnotation(autoCleanupSystemGeneratedSnapshotAnnotation, strconv.FormatBool(true)).
					WithAnnotation(replicaReplenishmentAnnotation, strconv.Itoa(600)).Build(),
				version:      newVersionBuilder(testVersion).Build(),
				vmi:          newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion),
				cluster:      newCluster(util.FleetLocalNamespaceName, util.LocalClusterName),
				kubevirt:     newKubeVirt(util.HarvesterSystemNamespaceName, util.KubeVirtObjectName),
				managedChart: newManagedChart(util.FleetLocalNamespaceName, util.HarvesterManagedChart),
				lhsettings: []*lhv1beta2.Setting{
					newLonghornSetting(replicaReplenishmentWaitIntervalSetting, strconv.Itoa(1200)),
					newLonghornSetting(autoCleanupSystemGeneratedSnapshotSetting, strconv.FormatBool(false)),
				},
				nodes: []*v1.Node{
					newNodeBuilder("node-1").Managed().ControlPlane().Build(),
					newNodeBuilder("node-2").Managed().ControlPlane().Build(),
					newNodeBuilder("node-3").Managed().ControlPlane().Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
					ImageReadyCondition(v1.ConditionTrue, "", "").
					RepoProvisionedCondition(v1.ConditionTrue, "", "").
					NodesPreparedCondition(v1.ConditionTrue, "", "").
					ChartUpgradeStatus(v1.ConditionTrue, "", "").
					NodesUpgradedCondition(v1.ConditionTrue, "", "").
					WithAnnotation(imageCleanupPlanCompletedAnnotation, strconv.FormatBool(true)).
					WithAnnotation(skipManifestsRemovePlanCompletedAnnotation, strconv.FormatBool(true)).
					WithAnnotation(longhornSettingsRestoredAnnotation, strconv.FormatBool(true)).
					WithAnnotation(autoCleanupSystemGeneratedSnapshotAnnotation, strconv.FormatBool(true)).
					WithAnnotation(replicaReplenishmentAnnotation, strconv.Itoa(600)).
					WithLabel(upgradeCleanupLabel, StateSucceeded).Build(),
			},
		},
		{
			name: "kubevirt workload update methods should be restored in managedchart values after upgrade",
			given: input{
				key: testUpgradeName,
				upgrade: newTestUpgradeBuilder().
					InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
					ImageReadyCondition(v1.ConditionTrue, "", "").
					RepoProvisionedCondition(v1.ConditionTrue, "", "").
					NodesPreparedCondition(v1.ConditionTrue, "", "").
					ChartUpgradeStatus(v1.ConditionTrue, "", "").
					NodesUpgradedCondition(v1.ConditionTrue, "", "").
					WithAnnotation(imageCleanupPlanCompletedAnnotation, strconv.FormatBool(true)).Build(),
				version:      newVersionBuilder(testVersion).Build(),
				vmi:          newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion),
				cluster:      newCluster(util.FleetLocalNamespaceName, util.LocalClusterName),
				managedChart: newManagedChartWithKubevirtValuesOverride(util.FleetLocalNamespaceName, util.HarvesterManagedChart),
				nodes: []*v1.Node{
					newNodeBuilder("node-1").Managed().ControlPlane().Build(),
					newNodeBuilder("node-2").Managed().ControlPlane().Build(),
					newNodeBuilder("node-3").Managed().ControlPlane().Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					InitStatus().
					LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
					ImageReadyCondition(v1.ConditionTrue, "", "").
					RepoProvisionedCondition(v1.ConditionTrue, "", "").
					NodesPreparedCondition(v1.ConditionTrue, "", "").
					ChartUpgradeStatus(v1.ConditionTrue, "", "").
					NodesUpgradedCondition(v1.ConditionTrue, "", "").
					WithAnnotation(imageCleanupPlanCompletedAnnotation, strconv.FormatBool(true)).
					WithAnnotation(longhornSettingsRestoredAnnotation, strconv.FormatBool(true)).
					WithLabel(upgradeCleanupLabel, StateSucceeded).Build(),
				managedChart: &mgmtv3.ManagedChart{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: util.FleetLocalNamespaceName,
						Name:      util.HarvesterManagedChart,
					},
					Spec: mgmtv3.ManagedChartSpec{
						Values: &fleet.GenericMap{
							Data: map[string]interface{}{
								"kubevirt": map[string]interface{}{
									"spec": map[string]interface{}{
										"workloadUpdateStrategy": map[string]interface{}{
											"workloadUpdateMethods": []interface{}{"LiveMigrate"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var defaultObjs = []runtime.Object{tc.given.upgrade, tc.given.version, tc.given.vmi, tc.given.cluster}
			objs := make([]runtime.Object, 0, len(defaultObjs)+len(tc.given.lhsettings)+len(tc.given.nodes))
			objs = append(objs, defaultObjs...)
			if tc.given.kubevirt != nil {
				objs = append(objs, tc.given.kubevirt)
			}
			if tc.given.managedChart != nil {
				objs = append(objs, tc.given.managedChart)
			}
			for _, setting := range tc.given.lhsettings {
				objs = append(objs, setting)
			}
			for _, node := range tc.given.nodes {
				objs = append(objs, node)
			}
			var clientset = fake.NewSimpleClientset(objs...)

			var handler = &upgradeHandler{
				namespace:          harvesterSystemNamespace,
				nodeCache:          fakeclients.NodeCache(clientset.CoreV1().Nodes),
				planClient:         fakeclients.PlanClient(clientset.UpgradeV1().Plans),
				planCache:          fakeclients.PlanCache(clientset.UpgradeV1().Plans),
				upgradeClient:      fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
				upgradeCache:       fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
				upgradeLogClient:   fakeclients.UpgradeLogClient(clientset.HarvesterhciV1beta1().UpgradeLogs),
				versionClient:      fakeclients.VersionClient(clientset.HarvesterhciV1beta1().Versions),
				versionCache:       fakeclients.VersionCache(clientset.HarvesterhciV1beta1().Versions),
				vmClient:           fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
				vmImageClient:      fakeclients.VirtualMachineImageClient(clientset.HarvesterhciV1beta1().VirtualMachineImages),
				vmImageCache:       fakeclients.VirtualMachineImageCache(clientset.HarvesterhciV1beta1().VirtualMachineImages),
				vmCache:            fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
				jobClient:          fakeclients.JobClient(clientset.BatchV1().Jobs),
				jobCache:           fakeclients.JobCache(clientset.BatchV1().Jobs),
				kubevirtClient:     fakeclients.KubeVirtClient(clientset.KubevirtV1().KubeVirts),
				kubevirtCache:      fakeclients.KubeVirtCache(clientset.KubevirtV1().KubeVirts),
				serviceClient:      fakeclients.ServiceClient(clientset.CoreV1().Services),
				lhSettingCache:     fakeclients.LonghornSettingCache(clientset.LonghornV1beta2().Settings),
				lhSettingClient:    fakeclients.LonghornSettingClient(clientset.LonghornV1beta2().Settings),
				managedChartCache:  fakeclients.ManagedChartCache(clientset.ManagementV3().ManagedCharts),
				managedChartClient: fakeclients.ManagedChartClient(clientset.ManagementV3().ManagedCharts),
				clusterClient:      fakeclients.ClusterClient(clientset.ProvisioningV1().Clusters),
				clusterCache:       fakeclients.ClusterCache(clientset.ProvisioningV1().Clusters),
				deploymentClient:   fakeclients.DeploymentClient(clientset.AppsV1().Deployments),
				deploymentCache:    fakeclients.DeploymentCache(clientset.AppsV1().Deployments),
				scClient:           fakeclients.StorageClassClient(clientset.StorageV1().StorageClasses),
				scCache:            fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
			}
			var actual output
			actual.upgrade, actual.err = handler.OnChanged(tc.given.key, tc.given.upgrade)
			assert.NoError(t, actual.err, "expected no error during reconcile")
			if tc.expected.vmi != nil {
				exist, err := fakeImageExist(handler.vmImageCache, tc.expected.vmi.Spec.DisplayName)
				assert.Nil(t, err)
				assert.True(t, exist, "case %q: fail to find image: %s", tc.name, tc.expected.vmi.Spec.DisplayName)
			}

			if tc.expected.plan != nil {
				var err error
				actual.plan, err = handler.planClient.Get(upgradeNamespace, tc.expected.plan.Name, metav1.GetOptions{})
				assert.Nil(t, err)
				//skip hash comparison
				actual.plan.Status.LatestHash = ""
				tc.expected.plan.Status.LatestHash = ""
			}

			if tc.expected.upgrade != nil {
				t.Log(actual.upgrade.Status.Conditions)
				emptyConditionsTime(tc.expected.upgrade.Status.Conditions)
				emptyConditionsTime(actual.upgrade.Status.Conditions)

				// A Generated image ID is unpredictable. Verify
				// the image is there and compare the display name.
				imageID := actual.upgrade.Status.ImageID
				if imageID != "" && tc.expected.vmi != nil {
					tokens := strings.Split(imageID, "/")
					assert.True(t, len(tokens) == 2)
					vmi, err := handler.vmImageCache.Get(tokens[0], tokens[1])
					assert.Nil(t, err)
					assert.Equal(t, vmi.Spec.DisplayName, tc.expected.vmi.Spec.DisplayName)

					actual.upgrade.Status.ImageID = ""
				}

				assert.Equal(t, tc.expected.upgrade, actual.upgrade, "case %q", tc.name)
			}

			if tc.expected.upgradeLog != nil {
				var err error
				actual.upgradeLog, err = handler.upgradeLogClient.Get(upgradeNamespace, tc.expected.upgradeLog.Name, metav1.GetOptions{})
				assert.Nil(t, err)

				assert.Equal(t, tc.expected.upgradeLog, actual.upgradeLog, "case %q", tc.name)
			}

			if tc.expected.kubevirt != nil {
				var err error
				actual.kubevirt, err = handler.kubevirtClient.Get(tc.expected.kubevirt.Namespace, tc.expected.kubevirt.Name, metav1.GetOptions{})
				assert.Nil(t, err)
				assert.Equal(t, tc.expected.kubevirt.Spec, actual.kubevirt.Spec, "case %q: kubevirt spec mismatch", tc.name)
			}

			if tc.expected.managedChart != nil {
				var err error
				actual.managedChart, err = handler.managedChartClient.Get(tc.expected.managedChart.Namespace, tc.expected.managedChart.Name, metav1.GetOptions{})
				if assert.Nil(t, err, "case %q: managedChart get error", tc.name) {
					assert.Equal(t, tc.expected.managedChart.Spec.Values, actual.managedChart.Spec.Values, "case %q: managedChart values mismatch", tc.name)
				}
			}
		})

	}
}

func TestUpgradeHandler_prepareNodesForUpgrade(t *testing.T) {
	type input struct {
		upgrade *harvesterv1.Upgrade
		setting *harvesterv1.Setting
		nodes   []*v1.Node
	}
	type output struct {
		upgrade *harvesterv1.Upgrade
		plan    *upgradeapiv1.Plan
		err     error
	}
	var testCases = []struct {
		name     string
		given    input
		expected output
	}{
		{
			name: "set image preload strategy type to skip will skip the creation of the prepare plan",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"skip"}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodeUpgradeStatus(testNodeName1, nodeStateImagesPreloaded, "", "").
					NodeUpgradeStatus(testNodeName2, nodeStateImagesPreloaded, "", "").
					NodeUpgradeStatus(testNodeName3, nodeStateImagesPreloaded, "", "").
					NodesPreparedCondition(v1.ConditionTrue, "", "").Build(),
			},
		},
		{
			name: "set image preload strategy type to skip will skip the creation of the prepare plan even concurrency is not 0",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"skip","concurrency":1}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodeUpgradeStatus(testNodeName1, nodeStateImagesPreloaded, "", "").
					NodeUpgradeStatus(testNodeName2, nodeStateImagesPreloaded, "", "").
					NodeUpgradeStatus(testNodeName3, nodeStateImagesPreloaded, "", "").
					NodesPreparedCondition(v1.ConditionTrue, "", "").Build(),
			},
		},
		{
			name: "set image preload strategy type to sequential will create the prepare plan with concurrency 1",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"sequential"}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodesPreparedCondition(v1.ConditionUnknown, "", "").Build(),
				plan: newPlanBuilder(testPreparePlanName).Concurrency(1).Build(),
			},
		},
		{
			name: "set image preload strategy type to sequential will create the prepare plan with concurrency 1 even the concurrency setting is 0",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"sequential","concurrency":0}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodesPreparedCondition(v1.ConditionUnknown, "", "").Build(),
				plan: newPlanBuilder(testPreparePlanName).Concurrency(1).Build(),
			},
		},
		{
			name: "set image preload strategy type to sequential will create the prepare plan with concurrency 1 even the concurrency setting is 2",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"sequential","concurrency":2}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodesPreparedCondition(v1.ConditionUnknown, "", "").Build(),
				plan: newPlanBuilder(testPreparePlanName).Concurrency(1).Build(),
			},
		},
		{
			name: "set image preload strategy type to parallel and concurrency to 2 will result in a prepare plan with concurrency 2 being created",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodesPreparedCondition(v1.ConditionUnknown, "", "").Build(),
				plan: newPlanBuilder(testPreparePlanName).Concurrency(2).Build(),
			},
		},
		{
			name: "set image preload strategy type to parallel and concurrency to 0 will result in a prepare plan with concurrency same as the node count being created",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":0}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodesPreparedCondition(v1.ConditionUnknown, "", "").Build(),
				plan: newPlanBuilder(testPreparePlanName).Concurrency(3).Build(),
			},
		},
		{
			name: "set image preload strategy type to parallel and concurrency to 100 will result in a prepare plan with concurrency same as the node count being created",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":100}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().
					WithLabel(upgradeStateLabel, StatePreparingNodes).
					NodesPreparedCondition(v1.ConditionUnknown, "", "").Build(),
				plan: newPlanBuilder(testPreparePlanName).Concurrency(3).Build(),
			},
		},
		{
			name: "set image preload strategy type with an invalid type",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"all"}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().Build(),
				err:     fmt.Errorf("invalid image preload strategy type: all"),
			},
		},
		{
			name: "set image preload strategy concurrency to a negative value",
			given: input{
				upgrade: newTestUpgradeBuilder().Build(),
				setting: &harvesterv1.Setting{
					ObjectMeta: metav1.ObjectMeta{
						Name: settings.UpgradeConfigSettingName,
					},
					Value: `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":-1}}}`,
				},
				nodes: []*v1.Node{
					newNodeBuilder(testNodeName1).Build(),
					newNodeBuilder(testNodeName2).Build(),
					newNodeBuilder(testNodeName3).Build(),
				},
			},
			expected: output{
				upgrade: newTestUpgradeBuilder().Build(),
				err:     fmt.Errorf("invalid image preload strategy concurrency: -1"),
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, 1+len(tc.given.nodes))
			objects = append(objects, tc.given.upgrade)
			for _, node := range tc.given.nodes {
				objects = append(objects, node)
			}
			var clientset = fake.NewSimpleClientset(objects...)
			var handler = &upgradeHandler{
				nodeCache:     fakeclients.NodeCache(clientset.CoreV1().Nodes),
				upgradeClient: fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
				upgradeCache:  fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
				planClient:    fakeclients.PlanClient(clientset.UpgradeV1().Plans),
			}

			var err error
			err = settings.UpgradeConfigSet.Set(tc.given.setting.Value)
			assert.Nil(t, err, "case %q", tc.name)

			var actual output
			actual.upgrade, actual.err = handler.prepareNodesForUpgrade(tc.given.upgrade, "", &harvesterv1.Instructions{})
			assert.Equal(t, tc.expected.err, actual.err, "case %q", tc.name)

			// Skip comparing the time in conditions since it's unpredictable.
			if actual.upgrade != nil {
				emptyConditionsTime(actual.upgrade.Status.Conditions)
			}
			if tc.expected.upgrade != nil {
				emptyConditionsTime(tc.expected.upgrade.Status.Conditions)
			}

			assert.Equal(t, tc.expected.upgrade, actual.upgrade, "case %q", tc.name)

			if tc.expected.plan != nil {
				actual.plan, err = handler.planClient.Get(sucNamespace, tc.expected.plan.Name, metav1.GetOptions{})
				assert.Nil(t, err, "case %q", tc.name)
				assert.Equal(t, tc.expected.plan.Spec.Concurrency, actual.plan.Spec.Concurrency, "case %q", tc.name)
			}
		})

	}
}

func fakeImageExist(imageCache ctlharvesterv1.VirtualMachineImageCache, displayName string) (bool, error) {
	vmis, err := imageCache.List(upgradeNamespace, labels.Everything())
	if err != nil {
		return false, err
	}

	for _, vmi := range vmis {
		if vmi.Spec.DisplayName == displayName {
			return true, nil
		}
	}
	return false, nil
}

func emptyConditionsTime(conditions []harvesterv1.Condition) {
	for k := range conditions {
		conditions[k].LastTransitionTime = ""
		conditions[k].LastUpdateTime = ""
	}
}

func TestRestoreKubevirtWorkloadUpdateMethodsInValues(t *testing.T) {
	wumKeys := []string{"kubevirt", "spec", "workloadUpdateStrategy", "workloadUpdateMethods"}

	// helper: build a GenericMap with workloadUpdateMethods set to the given value
	withMethods := func(v interface{}) *fleet.GenericMap {
		gm := &fleet.GenericMap{Data: map[string]interface{}{}}
		util.PutValue(gm.Data, v, "kubevirt", "spec", "workloadUpdateStrategy", "workloadUpdateMethods")
		return gm
	}

	// helper: build a GenericMap without the workloadUpdateMethods key
	withoutMethods := func() *fleet.GenericMap {
		gm := &fleet.GenericMap{Data: map[string]interface{}{}}
		util.PutValue(gm.Data, map[string]interface{}{}, "kubevirt", "spec", "workloadUpdateStrategy")
		return gm
	}

	tests := []struct {
		name           string
		values         *fleet.GenericMap
		backupJSON     string
		hasAnnotation  bool
		wantRestored   bool
		wantErr        bool
		wantKeyPresent bool
		wantValue      interface{}
	}{
		{
			name:          "nil values returns false",
			values:        nil,
			backupJSON:    "",
			hasAnnotation: false,
			wantRestored:  false,
		},
		{
			name:          "nil values.Data returns false",
			values:        &fleet.GenericMap{Data: nil},
			backupJSON:    "",
			hasAnnotation: false,
			wantRestored:  false,
		},
		{
			name:           "no annotation, key absent: no-op",
			values:         withoutMethods(),
			backupJSON:     "",
			hasAnnotation:  false,
			wantRestored:   false,
			wantKeyPresent: false,
		},
		{
			name:           "no annotation, key present: legacy restore to LiveMigrate",
			values:         withMethods([]interface{}{}),
			backupJSON:     "",
			hasAnnotation:  false,
			wantRestored:   true,
			wantKeyPresent: true,
			wantValue:      []interface{}{string(kubevirtv1.WorkloadUpdateMethodLiveMigrate)},
		},
		{
			name:           "annotation null, key absent: no-op",
			values:         withoutMethods(),
			backupJSON:     "null",
			hasAnnotation:  true,
			wantRestored:   false,
			wantKeyPresent: false,
		},
		{
			name:           "annotation null, key present: delete key",
			values:         withMethods([]interface{}{}),
			backupJSON:     "null",
			hasAnnotation:  true,
			wantRestored:   true,
			wantKeyPresent: false,
		},
		{
			name:           "annotation [], restore to empty array",
			values:         withMethods([]interface{}{string(kubevirtv1.WorkloadUpdateMethodLiveMigrate)}),
			backupJSON:     "[]",
			hasAnnotation:  true,
			wantRestored:   true,
			wantKeyPresent: true,
			wantValue:      []interface{}{},
		},
		{
			name:           "annotation [Evict], restore to Evict",
			values:         withMethods([]interface{}{}),
			backupJSON:     `["Evict"]`,
			hasAnnotation:  true,
			wantRestored:   true,
			wantKeyPresent: true,
			wantValue:      []interface{}{string(kubevirtv1.WorkloadUpdateMethodEvict)},
		},
		{
			name:          "invalid JSON annotation returns error",
			values:        withMethods([]interface{}{}),
			backupJSON:    `not-valid-json`,
			hasAnnotation: true,
			wantRestored:  false,
			wantErr:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			restored, err := restoreKubevirtWorkloadUpdateMethodsInValues(tc.values, tc.backupJSON, tc.hasAnnotation)

			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.wantRestored, restored)

			if tc.values == nil || tc.values.Data == nil {
				return
			}

			got, exists := util.GetValue(tc.values.Data, wumKeys...)
			assert.Equal(t, tc.wantKeyPresent, exists, "key presence mismatch")
			if tc.wantKeyPresent {
				assert.Equal(t, tc.wantValue, got)
			}
		})
	}
}

func TestDeleteUsedVersion(t *testing.T) {
	newVersion := func(labels map[string]string) *harvesterv1.Version {
		return &harvesterv1.Version{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "v1.9.1",
				Namespace: util.HarvesterSystemNamespaceName,
				Labels:    labels,
			},
		}
	}

	testCases := []struct {
		name     string
		existing *harvesterv1.Version
		spec     harvesterv1.UpgradeSpec
		deleted  bool
	}{
		{
			name:     "user-created Version is deleted",
			existing: newVersion(map[string]string{util.LabelServerFlavor: settings.ServerFlavorPrime}),
			spec:     harvesterv1.UpgradeSpec{Version: "v1.9.1"},
			deleted:  true,
		},
		{
			name:     "Version labeled by a user is deleted",
			existing: newVersion(map[string]string{versionSourceLabel: "manual"}),
			spec:     harvesterv1.UpgradeSpec{Version: "v1.9.1"},
			deleted:  true,
		},
		{
			name:     "synced Version is kept",
			existing: newVersion(map[string]string{versionSourceLabel: versionSourceUpgradeChecker}),
			spec:     harvesterv1.UpgradeSpec{Version: "v1.9.1"},
		},
		{
			name:     "Version is kept on an upgrade by image",
			existing: newVersion(nil),
			spec:     harvesterv1.UpgradeSpec{Version: "v1.9.1", Image: "harvester-system/image"},
		},
		{
			name:     "missing Version is not an error",
			existing: newVersion(nil),
			spec:     harvesterv1.UpgradeSpec{Version: "v1.10.0"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(testCase.existing)
			h := &upgradeHandler{
				namespace:     util.HarvesterSystemNamespaceName,
				versionClient: fakeclients.VersionClient(clientset.HarvesterhciV1beta1().Versions),
				versionCache:  fakeclients.VersionCache(clientset.HarvesterhciV1beta1().Versions),
			}
			upgrade := &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{Name: testUpgradeName, Namespace: util.HarvesterSystemNamespaceName},
				Spec:       testCase.spec,
			}

			require.NoError(t, h.deleteUsedVersion(upgrade))
			// Deleting again must be a no-op.
			require.NoError(t, h.deleteUsedVersion(upgrade))

			versions, err := clientset.HarvesterhciV1beta1().Versions(util.HarvesterSystemNamespaceName).List(context.TODO(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Equal(t, testCase.deleted, len(versions.Items) == 0)
		})
	}
}

func Test_UpgradeWithSkipImagesInstruction(t *testing.T) {
	assert := require.New(t)
	upgradeObj := newTestUpgradeBuilder().
		LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
		InitStatus().
		ImageReadyCondition(v1.ConditionTrue, "", "").
		RepoProvisionedCondition(v1.ConditionTrue, "", "").
		WithInstructions(harvesterv1.Instructions{SkipImages: true}).
		WithAnnotation(skipVersionCheckAnnotation, "true").
		Build()
	version := newVersionBuilder(testVersion).Build()
	vmi := newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion)
	cluster := newCluster(util.FleetLocalNamespaceName, util.LocalClusterName)
	nodes := []*v1.Node{
		newNodeBuilder("node-1").Managed().ControlPlane().Build(),
		newNodeBuilder("node-2").Managed().ControlPlane().Build(),
		newNodeBuilder("node-3").Managed().ControlPlane().Build(),
	}

	runtimeObjs := []runtime.Object{
		upgradeObj,
		version,
		vmi,
		cluster,
	}
	for _, node := range nodes {
		runtimeObjs = append(runtimeObjs, node)
	}

	clientset := fake.NewSimpleClientset(runtimeObjs...)

	handler := &upgradeHandler{
		namespace:          harvesterSystemNamespace,
		nodeCache:          fakeclients.NodeCache(clientset.CoreV1().Nodes),
		planClient:         fakeclients.PlanClient(clientset.UpgradeV1().Plans),
		planCache:          fakeclients.PlanCache(clientset.UpgradeV1().Plans),
		upgradeClient:      fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeCache:       fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeLogClient:   fakeclients.UpgradeLogClient(clientset.HarvesterhciV1beta1().UpgradeLogs),
		versionClient:      fakeclients.VersionClient(clientset.HarvesterhciV1beta1().Versions),
		versionCache:       fakeclients.VersionCache(clientset.HarvesterhciV1beta1().Versions),
		vmClient:           fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
		vmImageClient:      fakeclients.VirtualMachineImageClient(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		vmImageCache:       fakeclients.VirtualMachineImageCache(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		vmCache:            fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
		jobClient:          fakeclients.JobClient(clientset.BatchV1().Jobs),
		jobCache:           fakeclients.JobCache(clientset.BatchV1().Jobs),
		kubevirtClient:     fakeclients.KubeVirtClient(clientset.KubevirtV1().KubeVirts),
		kubevirtCache:      fakeclients.KubeVirtCache(clientset.KubevirtV1().KubeVirts),
		serviceClient:      fakeclients.ServiceClient(clientset.CoreV1().Services),
		lhSettingCache:     fakeclients.LonghornSettingCache(clientset.LonghornV1beta2().Settings),
		lhSettingClient:    fakeclients.LonghornSettingClient(clientset.LonghornV1beta2().Settings),
		managedChartCache:  fakeclients.ManagedChartCache(clientset.ManagementV3().ManagedCharts),
		managedChartClient: fakeclients.ManagedChartClient(clientset.ManagementV3().ManagedCharts),
		clusterClient:      fakeclients.ClusterClient(clientset.ProvisioningV1().Clusters),
		clusterCache:       fakeclients.ClusterCache(clientset.ProvisioningV1().Clusters),
		deploymentClient:   fakeclients.DeploymentClient(clientset.AppsV1().Deployments),
		deploymentCache:    fakeclients.DeploymentCache(clientset.AppsV1().Deployments),
		scClient:           fakeclients.StorageClassClient(clientset.StorageV1().StorageClasses),
		scCache:            fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
	}
	obj, err := handler.OnChanged("", upgradeObj)
	assert.NoError(err)
	// verify nodes prepared conditions are set
	assert.True(harvesterv1.NodesPrepared.IsTrue(obj))

	// ensure all NodeStatus reflect correct state
	for _, node := range nodes {
		nodeStatus, ok := obj.Status.NodeStatuses[node.Name]
		assert.True(ok)
		assert.Equal(nodeStatus.Message, skipImagesMessage)
	}
}

func Test_UpgradeWithSkipManifestInstruction(t *testing.T) {
	assert := require.New(t)
	upgradeObj := newTestUpgradeBuilder().
		LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
		InitStatus().
		ImageReadyCondition(v1.ConditionTrue, "", "").
		RepoProvisionedCondition(v1.ConditionTrue, "", "").
		NodesPreparedCondition(v1.ConditionTrue, "", "").
		WithInstructions(harvesterv1.Instructions{SkipManifests: true}).
		WithAnnotation(skipVersionCheckAnnotation, "true").
		Build()
	version := newVersionBuilder(testVersion).Build()
	vmi := newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion)
	cluster := newCluster(util.FleetLocalNamespaceName, util.LocalClusterName)
	nodes := []*v1.Node{
		newNodeBuilder("node-1").Managed().ControlPlane().Build(),
		newNodeBuilder("node-2").Managed().ControlPlane().Build(),
		newNodeBuilder("node-3").Managed().ControlPlane().Build(),
	}

	runtimeObjs := []runtime.Object{
		upgradeObj,
		version,
		vmi,
		cluster,
	}
	for _, node := range nodes {
		runtimeObjs = append(runtimeObjs, node)
	}

	clientset := fake.NewSimpleClientset(runtimeObjs...)

	handler := &upgradeHandler{
		namespace:          harvesterSystemNamespace,
		nodeCache:          fakeclients.NodeCache(clientset.CoreV1().Nodes),
		planClient:         fakeclients.PlanClient(clientset.UpgradeV1().Plans),
		planCache:          fakeclients.PlanCache(clientset.UpgradeV1().Plans),
		upgradeClient:      fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeCache:       fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeLogClient:   fakeclients.UpgradeLogClient(clientset.HarvesterhciV1beta1().UpgradeLogs),
		versionClient:      fakeclients.VersionClient(clientset.HarvesterhciV1beta1().Versions),
		versionCache:       fakeclients.VersionCache(clientset.HarvesterhciV1beta1().Versions),
		vmClient:           fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
		vmImageClient:      fakeclients.VirtualMachineImageClient(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		vmImageCache:       fakeclients.VirtualMachineImageCache(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		vmCache:            fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
		jobClient:          fakeclients.JobClient(clientset.BatchV1().Jobs),
		jobCache:           fakeclients.JobCache(clientset.BatchV1().Jobs),
		kubevirtClient:     fakeclients.KubeVirtClient(clientset.KubevirtV1().KubeVirts),
		kubevirtCache:      fakeclients.KubeVirtCache(clientset.KubevirtV1().KubeVirts),
		serviceClient:      fakeclients.ServiceClient(clientset.CoreV1().Services),
		lhSettingCache:     fakeclients.LonghornSettingCache(clientset.LonghornV1beta2().Settings),
		lhSettingClient:    fakeclients.LonghornSettingClient(clientset.LonghornV1beta2().Settings),
		managedChartCache:  fakeclients.ManagedChartCache(clientset.ManagementV3().ManagedCharts),
		managedChartClient: fakeclients.ManagedChartClient(clientset.ManagementV3().ManagedCharts),
		clusterClient:      fakeclients.ClusterClient(clientset.ProvisioningV1().Clusters),
		clusterCache:       fakeclients.ClusterCache(clientset.ProvisioningV1().Clusters),
		deploymentClient:   fakeclients.DeploymentClient(clientset.AppsV1().Deployments),
		deploymentCache:    fakeclients.DeploymentCache(clientset.AppsV1().Deployments),
		scClient:           fakeclients.StorageClassClient(clientset.StorageV1().StorageClasses),
		scCache:            fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
	}
	obj, err := handler.OnChanged("", upgradeObj)
	assert.NoError(err)
	assert.True(harvesterv1.SystemServicesUpgraded.IsTrue(obj))
}

func Test_UpgradeWithSkippedRKE2AndHarvesterOS(t *testing.T) {
	assert := require.New(t)
	upgradeObj := newTestUpgradeBuilder().
		LogReadyCondition(v1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
		InitStatus().
		ImageReadyCondition(v1.ConditionTrue, "", "").
		RepoProvisionedCondition(v1.ConditionTrue, "", "").
		NodesPreparedCondition(v1.ConditionTrue, "", "").
		WithInstructions(harvesterv1.Instructions{SkipHarvesterOS: true, SkipRKE2: true}).
		ChartUpgradeStatus(v1.ConditionTrue, "", "").
		WithAnnotation(skipVersionCheckAnnotation, "true").
		Build()
	version := newVersionBuilder(testVersion).Build()
	vmi := newTestExistingVirtualMachineImage(upgradeNamespace, testUpgradeImage, testVersion)
	cluster := newCluster(util.FleetLocalNamespaceName, util.LocalClusterName)
	nodes := []*v1.Node{
		newNodeBuilder("node-1").Managed().ControlPlane().Build(),
		newNodeBuilder("node-2").Managed().ControlPlane().Build(),
		newNodeBuilder("node-3").Managed().ControlPlane().Build(),
	}

	runtimeObjs := []runtime.Object{
		upgradeObj,
		version,
		vmi,
		cluster,
	}
	for _, node := range nodes {
		runtimeObjs = append(runtimeObjs, node)
	}

	clientset := fake.NewSimpleClientset(runtimeObjs...)

	handler := &upgradeHandler{
		namespace:          harvesterSystemNamespace,
		nodeCache:          fakeclients.NodeCache(clientset.CoreV1().Nodes),
		planClient:         fakeclients.PlanClient(clientset.UpgradeV1().Plans),
		planCache:          fakeclients.PlanCache(clientset.UpgradeV1().Plans),
		upgradeClient:      fakeclients.UpgradeClient(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeCache:       fakeclients.UpgradeCache(clientset.HarvesterhciV1beta1().Upgrades),
		upgradeLogClient:   fakeclients.UpgradeLogClient(clientset.HarvesterhciV1beta1().UpgradeLogs),
		versionClient:      fakeclients.VersionClient(clientset.HarvesterhciV1beta1().Versions),
		versionCache:       fakeclients.VersionCache(clientset.HarvesterhciV1beta1().Versions),
		vmClient:           fakeclients.VirtualMachineClient(clientset.KubevirtV1().VirtualMachines),
		vmImageClient:      fakeclients.VirtualMachineImageClient(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		vmImageCache:       fakeclients.VirtualMachineImageCache(clientset.HarvesterhciV1beta1().VirtualMachineImages),
		vmCache:            fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
		jobClient:          fakeclients.JobClient(clientset.BatchV1().Jobs),
		jobCache:           fakeclients.JobCache(clientset.BatchV1().Jobs),
		kubevirtClient:     fakeclients.KubeVirtClient(clientset.KubevirtV1().KubeVirts),
		kubevirtCache:      fakeclients.KubeVirtCache(clientset.KubevirtV1().KubeVirts),
		serviceClient:      fakeclients.ServiceClient(clientset.CoreV1().Services),
		lhSettingCache:     fakeclients.LonghornSettingCache(clientset.LonghornV1beta2().Settings),
		lhSettingClient:    fakeclients.LonghornSettingClient(clientset.LonghornV1beta2().Settings),
		managedChartCache:  fakeclients.ManagedChartCache(clientset.ManagementV3().ManagedCharts),
		managedChartClient: fakeclients.ManagedChartClient(clientset.ManagementV3().ManagedCharts),
		clusterClient:      fakeclients.ClusterClient(clientset.ProvisioningV1().Clusters),
		clusterCache:       fakeclients.ClusterCache(clientset.ProvisioningV1().Clusters),
		deploymentClient:   fakeclients.DeploymentClient(clientset.AppsV1().Deployments),
		deploymentCache:    fakeclients.DeploymentCache(clientset.AppsV1().Deployments),
		scClient:           fakeclients.StorageClassClient(clientset.StorageV1().StorageClasses),
		scCache:            fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
	}

	obj, err := handler.OnChanged("", upgradeObj)
	assert.NoError(err)
	assert.True(harvesterv1.UpgradeCompleted.IsTrue(obj))
}
