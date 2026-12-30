package setting

import (
	"fmt"
	"strings"
	"testing"
	"time"

	lhv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/rancher/wrangler/v3/pkg/webhook"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	networkv1 "github.com/harvester/harvester-network-controller/pkg/apis/network.harvesterhci.io/v1beta1"
	"github.com/harvester/harvester-network-controller/pkg/utils"
	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	backupcommon "github.com/harvester/harvester/pkg/backup/common"
	"github.com/harvester/harvester/pkg/controller/master/storagenetwork"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	backuputil "github.com/harvester/harvester/pkg/util/backup"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	networkutil "github.com/harvester/harvester/pkg/util/network"
	whTypes "github.com/harvester/harvester/pkg/webhook/types"
	cniv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
)

const (
	testCnName           = "test-cn"
	testNewVCName        = "newVC"
	testNewVC1Name       = "newVC1"
	testNadConfig1       = "{\"cniVersion\":\"0.3.1\",\"name\":\"net1-vlan\",\"type\":\"bridge\",\"bridge\":\"test-cn1-br\",\"promiscMode\":true,\"vlan\":300,\"ipam\":{}}"
	testNadName          = "net1-vlan"
	testNamespace        = "test"
	testKubeOVNNadName   = "vswitch1"
	testKubeOVNNamespace = "default"
	testKubeOVNNadConfig = "{\"cniVersion\":\"0.3.1\",\"name\":\"vswitch1\",\"type\":\"kube-ovn\",\"server_socket\":\"/run/openvswitch/kube-ovn-daemon.sock\", \"provider\": \"vswitch1.default.ovn\"}"
)

func TestValidateBackupTargetFieldsKopiaGC(t *testing.T) {
	validator := &settingValidator{}

	err := validator.validateBackupTargetFields(&settings.BackupTarget{
		Type:           settings.NFSBackupType,
		Endpoint:       "nfs.example.com:/backups",
		KopiaGCEnabled: true,
	})
	assert.EqualError(t, err, "Kopia GC is supported only for S3 backup targets")

	err = validator.validateBackupTargetFields(&settings.BackupTarget{
		Type:            settings.S3BackupType,
		AccessKeyID:     "access-key",
		SecretAccessKey: "secret-key",
		BucketName:      "backups",
		BucketRegion:    "test-region",
		KopiaGCEnabled:  true,
	})
	assert.NoError(t, err)
}

func TestValidateRepositoryTransition(t *testing.T) {
	targetA := &settings.BackupTarget{
		Type:         settings.S3BackupType,
		Endpoint:     "https://s3.example.com",
		BucketName:   "repository-a",
		BucketRegion: "region-a",
	}
	vmBackup := &v1beta1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "backup", Namespace: "default"},
		Spec:       v1beta1.VirtualMachineBackupSpec{Type: v1beta1.Restic},
		Status: v1beta1.VirtualMachineBackupStatus{
			BackupTarget: backuputil.BackupTargetStatus(targetA),
		},
	}
	clientset := fake.NewSimpleClientset(vmBackup)
	validator := &settingValidator{
		vmBackupCache: fakeclients.VMBackupCache(
			clientset.HarvesterhciV1beta1().VirtualMachineBackups,
		),
		vmbr: backupcommon.NewVMBackupReader(),
	}

	assert.NoError(t, validator.validateRepositoryTransition(targetA))
	targetB := *targetA
	targetB.BucketName = "repository-b"
	assert.Error(t, validator.validateRepositoryTransition(&targetB))
}

func Test_validateOvercommitConfig(t *testing.T) {
	tests := []struct {
		name   string
		args   *v1beta1.Setting
		errMsg string
	}{
		{
			name: "invalid json default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Default:    `{"cpu":100,"memory":100,"storage":100`,
			},
			errMsg: `Invalid JSON: {"cpu":100,"memory":100,"storage":100`,
		},
		{
			name: "cpu undercommmit default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Default:    `{"cpu":99,"memory":100,"storage":100}`,
			},
			errMsg: `Cannot undercommit. Should be greater than or equal to 100 but got 99`,
		},
		{
			name: "memory undercommmit default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Default:    `{"cpu":100,"memory":98,"storage":100}`,
			},
			errMsg: `Cannot undercommit. Should be greater than or equal to 100 but got 98`,
		},
		{
			name: "storage undercommmit default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Default:    `{"cpu":100,"memory":100,"storage":97}`,
			},
			errMsg: `Cannot undercommit. Should be greater than or equal to 100 but got 97`,
		},
		{
			name: "invalid json",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Value:      `{"cpu":100,"memory":100,"storage":100`,
			},
			errMsg: `Invalid JSON: {"cpu":100,"memory":100,"storage":100`,
		},
		{
			name: "cpu undercommmit",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Value:      `{"cpu":99,"memory":100,"storage":100}`,
			},
			errMsg: `Cannot undercommit. Should be greater than or equal to 100 but got 99`,
		},
		{
			name: "memory undercommmit",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Value:      `{"cpu":100,"memory":98,"storage":100}`,
			},
			errMsg: `Cannot undercommit. Should be greater than or equal to 100 but got 98`,
		},
		{
			name: "storage undercommmit",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: "overcommit-config"},
				Value:      `{"cpu":100,"memory":100,"storage":97}`,
			},
			errMsg: `Cannot undercommit. Should be greater than or equal to 100 but got 97`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOvercommitConfig(tt.args)
			if tt.errMsg != "" {
				assert.Equal(t, tt.errMsg, err.Error())
			}
		})

	}
}

func Test_validateSupportBundleTimeout(t *testing.T) {
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "invalid int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Default:    "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Default:    "-1",
			},
			expectedErr: true,
		},
		{
			name: "invalid int value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Value:      "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Value:      "-1",
			},
			expectedErr: true,
		},
		{
			name: "input 0",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Default:    "0",
				Value:      "0",
			},
			expectedErr: false,
		},
		{
			name: "empty input",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Value:      "",
			},
			expectedErr: false,
		},
		{
			name: "positive int",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleTimeoutSettingName},
				Default:    "1",
				Value:      "1",
			},
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSupportBundleTimeout(tt.args)
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestValidateMaintenanceModeDrainTimeout(t *testing.T) {
	for _, test := range []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "disabled", value: "0"},
		{name: "positive", value: "15"},
		{name: "negative", value: "-1", wantErr: true},
		{name: "not an integer", value: "1.5", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateMaintenanceModeDrainTimeout(&v1beta1.Setting{Default: "15", Value: test.value})
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_validateSupportBundleExpiration(t *testing.T) {
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "invalid int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleExpirationSettingName},
				Default:    "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleExpirationSettingName},
				Default:    "-1",
			},
			expectedErr: true,
		},
		{
			name: "invalid int",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleExpirationSettingName},
				Value:      "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleExpirationSettingName},
				Value:      "-1",
			},
			expectedErr: true,
		},
		{
			name: "empty input",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleExpirationSettingName},
				Default:    "",
				Value:      "",
			},
			expectedErr: false,
		},
		{
			name: "positive int",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleExpirationSettingName},
				Default:    "10",
				Value:      "10",
			},
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSupportBundleExpiration(tt.args)
			assert.Equal(t, tt.expectedErr, err != nil)
		})
	}
}

func Test_validateSupportBundleNodeCollectionTimeout(t *testing.T) {
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "invalid int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Default:    "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Default:    "-1",
			},
			expectedErr: true,
		},
		{
			name: "invalid int value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Value:      "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Value:      "-1",
			},
			expectedErr: true,
		},
		{
			name: "empty input",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Default:    "",
				Value:      "",
			},
			expectedErr: false,
		},
		{
			name: "positive int",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Default:    "10",
				Value:      "10",
			},
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSupportBundleNodeCollectionTimeout(tt.args)
			assert.Equal(t, tt.expectedErr, err != nil)
		})
	}
}

func Test_validateSupportBundleFileName(t *testing.T) {
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "empty default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Default:    "",
			},
			expectedErr: false,
		},
		{
			name: "valid name with hyphens",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "my-cluster-01",
			},
			expectedErr: false,
		},
		{
			name: "invalid name starting with hyphen",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "-invalid",
			},
			expectedErr: true,
		},
		{
			name: "invalid name ending with hyphen",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "invalid-",
			},
			expectedErr: true,
		},
		{
			name: "invalid name with uppercase letters",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "Invalid",
			},
			expectedErr: true,
		},
		{
			name: "invalid name with underscore",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "test_name",
			},
			expectedErr: true,
		},
		{
			name: "invalid name with special characters",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "test@name",
			},
			expectedErr: true,
		},
		{
			name: "invalid name exceeding max length (64 chars)",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "a1234567890123456789012345678901234567890123456789012345678901234",
			},
			expectedErr: true,
		},
		{
			name: "invalid name with spaces",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleFileNameSettingName},
				Value:      "my cluster",
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSupportBundleFileName(tt.args)
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func Test_validateSSLProtocols(t *testing.T) {
	tests := []struct {
		name        string
		args        *settings.SSLParameter
		expectedErr bool
	}{
		{
			name:        "Supported protocol 'TLSv1.2'",
			args:        &settings.SSLParameter{Protocols: "TLSv1.2"},
			expectedErr: false,
		},
		{
			name:        "Unsupported protocol 'MyTLSv99.9'",
			args:        &settings.SSLParameter{Protocols: "MyTLSv99.9"},
			expectedErr: true,
		},
		{
			name:        "A list of supported protocols separated by whitespace",
			args:        &settings.SSLParameter{Protocols: "TLSv1.1 TLSv1.2"},
			expectedErr: false,
		},
		{
			name:        "A list of supported protocols separated by multiple whitespace",
			args:        &settings.SSLParameter{Protocols: "  TLSv1.1    TLSv1.2  "},
			expectedErr: false,
		},
		{
			name:        "One unsupported protocol in a list",
			args:        &settings.SSLParameter{Protocols: "TLSv1.2 TLSv1.1 MyTLSv99.9"},
			expectedErr: true,
		},
		{
			name:        "Protocols separate by characters other than whitespace is invalid",
			args:        &settings.SSLParameter{Protocols: "TLSv1.1,TLSv1.2,TLSv1.3"},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSSLProtocols(tt.args)
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func Test_validateNoProxy_1(t *testing.T) {
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.0.30",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.0.31",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.0.32",
					},
				},
			},
		},
	}

	tests := []struct {
		name           string
		noProxy        string
		expectedErr    bool
		expectedErrMsg string
	}{
		{
			name:           "Empty noProxy",
			noProxy:        "",
			expectedErr:    true,
			expectedErrMsg: "noProxy should contain the node's IP addresses or CIDR. The node(s) 192.168.0.30, 192.168.0.31, 192.168.0.32 are not covered.",
		},
		{
			name:        "noProxy=192.168.0.0/24",
			noProxy:     "192.168.0.0/24",
			expectedErr: false,
		},
		{
			name:           "noProxy=10.1.2.0/24",
			noProxy:        "10.1.2.0/24,foo.bar",
			expectedErr:    true,
			expectedErrMsg: "noProxy should contain the node's IP addresses or CIDR. The node(s) 192.168.0.30, 192.168.0.31, 192.168.0.32 are not covered.",
		},
		{
			name:           "noProxy=192.168.0.0/27",
			noProxy:        "192.168.0.0/27",
			expectedErr:    true,
			expectedErrMsg: "noProxy should contain the node's IP addresses or CIDR. The node(s) 192.168.0.32 are not covered.",
		},
		{
			name:           "noProxy=192.168.0.30,192.168.0.31,",
			noProxy:        "192.168.0.30,192.168.0.31,",
			expectedErr:    true,
			expectedErrMsg: "noProxy should contain the node's IP addresses or CIDR. The node(s) 192.168.0.32 are not covered.",
		},
		{
			name:        "noProxy=192.168.0.30, 192.168.0.31 , 192.168.0.32",
			noProxy:     "192.168.0.30, 192.168.0.31 , 192.168.0.32",
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNoProxy(tt.noProxy, nodes)
			if tt.expectedErr {
				assert.Error(t, err)
				assert.Equal(t, tt.expectedErrMsg, err.Error())
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func Test_validateNoProxy_2(t *testing.T) {
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "fda2:a25d:2a87:5bf7::30",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "fda2:a25d:2a87:5bf7::31",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "fda2:a25d:2a87:5bf7::32",
					},
				},
			},
		},
	}

	tests := []struct {
		name           string
		noProxy        string
		expectedErr    bool
		expectedErrMsg string
	}{
		{
			name:           "Empty noProxy",
			noProxy:        "",
			expectedErr:    true,
			expectedErrMsg: "noProxy should contain the node's IP addresses or CIDR. The node(s) fda2:a25d:2a87:5bf7::30, fda2:a25d:2a87:5bf7::31, fda2:a25d:2a87:5bf7::32 are not covered.",
		},
		{
			name:        "noProxy=fda2:a25d:2a87:5bf7::/48",
			noProxy:     "fda2:a25d:2a87:5bf7::/48",
			expectedErr: false,
		},
		{
			name:           "noProxy=fda2:a25d:2a87:5bf7::/123",
			noProxy:        "fda2:a25d:2a87:5bf7::/123",
			expectedErr:    true,
			expectedErrMsg: "noProxy should contain the node's IP addresses or CIDR. The node(s) fda2:a25d:2a87:5bf7::30, fda2:a25d:2a87:5bf7::31, fda2:a25d:2a87:5bf7::32 are not covered.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNoProxy(tt.noProxy, nodes)
			if tt.expectedErr {
				assert.Error(t, err)
				assert.Equal(t, tt.expectedErrMsg, err.Error())
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func Test_validateHTTPProxyHelper(t *testing.T) {
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node0",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.0.30",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.0.31",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.0.32",
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		value       string
		expectedErr bool
	}{
		{
			name:        "empty string",
			value:       "",
			expectedErr: false,
		},
		{
			name:        "empty JSON object",
			value:       "{}",
			expectedErr: false,
		},
		{
			name:        "empty httpProxy/httpsProxy/noProxy",
			value:       `{"httpProxy": "", "httpsProxy": "", "noProxy": ""}`,
			expectedErr: false,
		},
		{
			name:        "empty httpProxy/httpsProxy",
			value:       `{"httpProxy": "", "httpsProxy": "", "noProxy": "xyz"}`,
			expectedErr: false,
		},
		{
			name:        "not empty httpProxy/noProxy - failure",
			value:       `{"httpProxy": "foo", "httpsProxy": "", "noProxy": "xyz"}`,
			expectedErr: true,
		},
		{
			name:        "not empty httpsProxy/noProxy - failure",
			value:       `{"httpProxy": "", "httpsProxy": "bar", "noProxy": "xyz"}`,
			expectedErr: true,
		},
		{
			name:        "not empty httpProxy/httpsProxy/noProxy - failure",
			value:       `{"httpProxy": "foo", "httpsProxy": "bar", "noProxy": "xyz"}`,
			expectedErr: true,
		},
		{
			name:        "not empty httpProxy/noProxy - success",
			value:       `{"httpProxy": "foo", "httpsProxy": "", "noProxy": "192.168.0.0/24"}`,
			expectedErr: false,
		},
		{
			name:        "not empty httpsProxy/noProxy - success",
			value:       `{"httpProxy": "", "httpsProxy": "bar", "noProxy": "192.168.0.0/24"}`,
			expectedErr: false,
		},
		{
			name:        "not empty httpProxy/httpsProxy/noProxy - success",
			value:       `{"httpProxy": "foo", "httpsProxy": "bar", "noProxy": "192.168.0.0/24"}`,
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHTTPProxyHelper(tt.value, nodes)
			assert.Equal(t, tt.expectedErr, err != nil)
		})
	}
}

func Test_validateKubeconfigTTLSetting(t *testing.T) {
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "invalid int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Default:    "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Default:    "-1",
			},
			expectedErr: true,
		},
		{
			name: "invalid int value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Value:      "not int",
			},
			expectedErr: true,
		},
		{
			name: "negative int value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Value:      "-1",
			},
			expectedErr: true,
		},
		{
			name: "empty input",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Default:    "",
				Value:      "",
			},
			expectedErr: false,
		},
		{
			name: "positive int",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Default:    "10",
				Value:      "10",
			},
			expectedErr: false,
		},
		{
			name: "exceeds 100 years",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.KubeconfigDefaultTokenTTLMinutesSettingName},
				Default:    "10",
				Value:      "52560001",
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKubeConfigTTLSetting(tt.args)
			assert.Equal(t, tt.expectedErr, err != nil)
		})
	}
}

func Test_validateNTPServers(t *testing.T) {
	testCases := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr string
	}{
		{
			name: "valid empty ntp servers",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      "",
			},
			expectedErr: "",
		},
		{
			name: "valid ntp servers - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Default:    `{"ntpServers":["0.suse.pool.ntp.org", "1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "",
		},
		{
			name: "valid ntp servers - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      `{"ntpServers":["0.suse.pool.ntp.org", "1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "",
		},
		{
			name: "invalid ntp servers json string - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Default:    `foobar`,
			},
			expectedErr: "failed to parse NTP settings: invalid character 'o' in literal false (expecting 'a')",
		},
		{
			name: "invalid ntp servers json string - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      `foobar`,
			},
			expectedErr: "failed to parse NTP settings: invalid character 'o' in literal false (expecting 'a')",
		},
		{
			name: "invalid ntp servers start with http - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Default:    `{"ntpServers":["http://1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "ntp server http://1.suse.pool.ntp.org should not start with http:// or https://",
		},
		{
			name: "invalid ntp servers start with http - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      `{"ntpServers":["http://1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "ntp server http://1.suse.pool.ntp.org should not start with http:// or https://",
		},
		{
			name: "invalid ntp servers start with https - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Default:    `{"ntpServers":["https://1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "ntp server https://1.suse.pool.ntp.org should not start with http:// or https://",
		},
		{
			name: "invalid ntp servers start with https - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      `{"ntpServers":["https://1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "ntp server https://1.suse.pool.ntp.org should not start with http:// or https://",
		},
		{
			name: "invalid ntp servers not match FQDN - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Default:    `{"ntpServers":["$.suse.pool.ntp.org"]}`,
			},
			expectedErr: "invalid NTP server: $.suse.pool.ntp.org",
		},
		{
			name: "invalid ntp servers not match FQDN - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      `{"ntpServers":["$.suse.pool.ntp.org"]}`,
			},
			expectedErr: "invalid NTP server: $.suse.pool.ntp.org",
		},
		{
			name: "duplicate ntp servers - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Default:    `{"ntpServers":["0.suse.pool.ntp.org", "0.suse.pool.ntp.org", "1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "duplicate NTP server: [0.suse.pool.ntp.org]",
		},
		{
			name: "duplicate ntp servers - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.NTPServersSettingName},
				Value:      `{"ntpServers":["0.suse.pool.ntp.org", "0.suse.pool.ntp.org", "1.suse.pool.ntp.org"]}`,
			},
			expectedErr: "duplicate NTP server: [0.suse.pool.ntp.org]",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateNTPServers(testCase.args)
			if len(testCase.expectedErr) > 0 {
				assert.Equal(t, testCase.expectedErr, err.Error())
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func Test_validateUpgradeConfig(t *testing.T) {
	givenNodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-0",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-2",
			},
		},
	}
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "empty config - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    "{}",
			},
			expectedErr: true,
		},
		{
			name: "empty config - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      "{}",
			},
			expectedErr: true,
		},
		{
			name: "invalid string - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    "random string",
			},
			expectedErr: true,
		},
		{
			name: "invalid string - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      "random string",
			},
			expectedErr: true,
		},
		{
			name: "skip image preload - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"skip"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "skip image preload - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"skip"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload node by node - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"sequential"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload node by node - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"parallel"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel with negative value for concurrency - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":-1}}}`,
			},
			expectedErr: true,
		},
		{
			name: "do image preload in parallel with negative value for concurrency - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":-1}}}`,
			},
			expectedErr: true,
		},
		{
			name: "do image preload in parallel (all nodes) - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":0}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel (all nodes) - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":0}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel with concurrency set to 1 - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":1}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel with concurrency set to 1 - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":1}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel with concurrency set to 2 - default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Default:    `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}}}`,
			},
			expectedErr: false,
		},
		{
			name: "do image preload in parallel with concurrency set to 2 - value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}}}`,
			},
			expectedErr: false,
		},
		{
			name: "node upgrade with auto mode",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}},"nodeUpgradeOption":{"strategy":{"mode":"auto"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "node upgrade with manual mode",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}},"nodeUpgradeOption":{"strategy":{"mode":"auto"}}}`,
			},
			expectedErr: false,
		},
		{
			name: "node upgrade with manual mode for node-1 only",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}},"nodeUpgradeOption":{"strategy":{"mode":"auto","pauseNodes":["node-1"]}}}`,
			},
			expectedErr: false,
		},
		{
			name: "node upgrade with duplicated pause nodes specified should be rejected",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}},"nodeUpgradeOption":{"strategy":{"mode":"auto","pauseNodes":["node-1","node-1","node-2"]}}}`,
			},
			expectedErr: true,
		},
		{
			name: "node upgrade with manual mode for a non-existing node should be rejected",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}},"nodeUpgradeOption":{"strategy":{"mode":"auto","pauseNodes":["node-100"]}}}`,
			},
			expectedErr: true,
		},
		{
			name: "enable restoreVM",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}}, "restoreVM": true}`,
			},
			expectedErr: false,
		},
		{
			name: "disable restoreVM",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}}, "restoreVM": false}`,
			},
			expectedErr: false,
		},
		{
			name: "enable shutdownVMOnMigrationFailure",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}}, "shutdownVMOnMigrationFailure": true}`,
			},
			expectedErr: false,
		},
		{
			name: "disable shutdownVMOnMigrationFailure",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}}, "shutdownVMOnMigrationFailure": false}`,
			},
			expectedErr: false,
		},
		{
			name: "non-boolean shutdownVMOnMigrationFailure should be rejected",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"sequential"}}, "shutdownVMOnMigrationFailure": "yes"}`,
			},
			expectedErr: true,
		},
		{
			name: "LogeReadyTimeout in expected range",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}},"logReadyTimeout": "10"}`,
			},
			expectedErr: false,
		},
		{
			name: "LogReadyTimeout not in expected range",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.UpgradeConfigSettingName},
				Value:      `{"imagePreloadOption":{"strategy":{"type":"parallel","concurrency":2}}, "logReadyTimeout": "21"}`,
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := make([]runtime.Object, 0, len(givenNodes))
			for _, node := range givenNodes {
				nodes = append(nodes, node)
			}

			clientset := fake.NewSimpleClientset(nodes...)
			v := &settingValidator{
				settingCache: fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
				nodeCache:    fakeclients.NodeCache(clientset.CoreV1().Nodes),
			}

			err := v.validateUpgradeConfig(tt.args)
			assert.Equal(t, tt.expectedErr, err != nil, err)
		})
	}
}

func Test_validateAdditionalGuestMemoryOverheadRatio(t *testing.T) {
	tests := []struct {
		name        string
		args        *v1beta1.Setting
		expectedErr bool
	}{
		{
			name: "valid default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.AdditionalGuestMemoryOverheadRatioName},
				Default:    settings.AdditionalGuestMemoryOverheadRatioDefault,
			},
			expectedErr: false,
		},
		{
			name: "valid value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.AdditionalGuestMemoryOverheadRatioName},
				Default:    "2.8",
			},
			expectedErr: false,
		},
		{
			name: "invalid float",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Default:    "invalid float",
			},
			expectedErr: true,
		},
		{
			name: "invalid negative value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Value:      "-1.0",
			},
			expectedErr: true,
		},
		{
			name: "invalid less than limitation",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Value:      fmt.Sprintf("%v", settings.AdditionalGuestMemoryOverheadRatioMinValue-0.1),
			},
			expectedErr: true,
		},
		{
			name: "invalid greater than limitation",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Value:      fmt.Sprintf("%v", settings.AdditionalGuestMemoryOverheadRatioMaxValue+0.1),
			},
			expectedErr: true,
		},
		{
			name: "empty input but is valid",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SupportBundleNodeCollectionTimeoutName},
				Default:    "",
				Value:      "",
			},
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAdditionalGuestMemoryOverheadRatio(tt.args)
			assert.Equal(t, tt.expectedErr, err != nil)
		})
	}
}

func Test_validateStorageNetworkConfig(t *testing.T) {
	tests := []struct {
		name      string
		args      *v1beta1.Setting
		errMsg    string
		oldNAD    *cniv1.NetworkAttachmentDefinition
		currentCN *networkv1.ClusterNetwork
		vc2       *networkv1.VlanConfig
		vs2       *networkv1.VlanStatus
		vs1       *networkv1.VlanStatus
		node1     *corev1.Node
		node2     *corev1.Node
	}{
		{
			name: "ok to create storge-network with none values",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			},
			errMsg: "",
		},
		{
			name: "ok to create storge-network with empty default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
			},
			errMsg: "",
		},
		{
			name: "ok to create storge-network with empty default and value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      "",
			},
			errMsg: "",
		},
		{
			name: "fail to create storge-network with invalid json",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"invalid"}`,
			},
			errMsg: "failed to unmarshal the setting value",
		},
		{
			name: "fail to create storge-network with invalid vlan id 4095",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":4095}`,
			},
			errMsg: "the valid value range for VLAN IDs",
		},
		{
			name: "fail to create storge-network with invalid vlan id 65536",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":65536}`, // invalid uint16
			},
			errMsg: "failed to unmarshal the setting value",
		},
		{
			name: "fail to create storge-network with invalid vlan id -1",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":-1}`, // invalid uint16
			},
			errMsg: "failed to unmarshal the setting value",
		},
		{
			name: "fail to create storge-network with mgmt clusternetwork",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":1, "clusterNetwork":"mgmt"}`,
			},
			errMsg: "not allowed on",
		},
		{
			name: "IPv6 CIDR in range field is rejected (use rangeV6 for dual-stack)",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"2001:db8::/120"}`,
			},
			errMsg: "range must be an IPv4 CIDR",
		},
		{
			name: "IPv6-only (rangeV6 without range) is rejected - IPv4 Family First required",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "rangeV6":"2001:db8::/120"}`,
			},
			errMsg: "IPv6-only is not supported",
		},
		{
			name: "IPv6 /64 CIDR in range field is rejected (use rangeV6 for dual-stack)",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"fd00::/64"}`,
			},
			errMsg: "range must be an IPv4 CIDR",
		},
		{
			name: "rangeV6 is rejected on a single-stack cluster (no node has an IPv6 address)",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"192.168.0.0/24", "rangeV6":"fd00::/120"}`,
			},
			errMsg: "this cluster was not installed with dual-stack",
			// No node1/node2 given: the cluster has no IPv6 node address, so
			// isClusterDualStack() must report false even though both CIDRs
			// are individually well-formed.
		},
		{
			name: "IPv4 CIDR in rangeV6 field is rejected (swapped family, not IPv6 Family First)",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"192.168.0.0/24", "rangeV6":"10.0.0.0/24"}`,
			},
			errMsg: "rangeV6 must be an IPv6 CIDR",
			// This cluster must be recognized as dual-stack so the failure
			// actually comes from the CIDR-family check, not the install-mode gate.
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{
						{Type: corev1.NodeInternalIP, Address: "192.168.0.5"},
						{Type: corev1.NodeInternalIP, Address: "fd00::5"},
					},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				},
			},
		},
		{
			name: "rangeV6 without rangeV6Start/rangeV6End is rejected on a dual-stack cluster",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"192.168.0.0/24", "rangeV6":"fd00::/120"}`,
			},
			errMsg: "rangeV6Start and rangeV6End are required alongside rangeV6",
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
				Status: corev1.NodeStatus{
					Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				},
			},
		},
		{
			name: "rangeV6Start outside rangeV6 is rejected",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"192.168.0.0/24", "rangeV6":"fd00::/120", "rangeV6Start":"fd01::10", "rangeV6End":"fd00::20"}`,
			},
			errMsg: "is not within rangeV6",
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
				Status: corev1.NodeStatus{
					Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				},
			},
		},
		{
			name: "rangeV6Start after rangeV6End is rejected",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":100, "clusterNetwork":"mgmt", "range":"192.168.0.0/24", "rangeV6":"fd00::/120", "rangeV6Start":"fd00::20", "rangeV6End":"fd00::10"}`,
			},
			errMsg: "must not be after rangeV6End",
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
				Status: corev1.NodeStatus{
					Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				},
			},
		},
		{
			name: "fail to create storage-network with same vlan-id as VM Network when exclusive vlan is enabled",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":300, "clusterNetwork":"test-cn","exclusiveVlan": true,"range":"192.168.201.0/24"}`,
			},
			errMsg: "storage network cannot use the same vlan",
			currentCN: &networkv1.ClusterNetwork{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testCnName,
					Annotations: map[string]string{"test": "test"},
				},
			},
			oldNAD: &cniv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNadName,
					Namespace:   testNamespace,
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: "test-cn1"},
				},
				Spec: cniv1.NetworkAttachmentDefinitionSpec{
					Config: testNadConfig1,
				},
			},
			vc2: &networkv1.VlanConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNewVC1Name,
					Annotations: map[string]string{"test": "test", utils.KeyMatchedNodes: "[\"node1\",\"node2\"]"},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: testCnName},
				},
				Spec: networkv1.VlanConfigSpec{
					ClusterNetwork: testCnName,
				},
			},
			vs2: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node1"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			vs1: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node2"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
				},
			},
			node2: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
				},
			},
		},
		{
			name: "Enabling exclusive vlan on storage network with untagged or vlan 1 should return error",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":0, "clusterNetwork":"test-cn","exclusiveVlan": true,"range":"192.168.201.0/24"}`,
			},
			errMsg: "exclusive vlan cannot be enabled for vlan",
			oldNAD: &cniv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testKubeOVNNadName,
					Namespace:   testKubeOVNNamespace,
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{util.KeyNetworkType: util.OverlayNetwork},
				},
				Spec: cniv1.NetworkAttachmentDefinitionSpec{
					Config: testKubeOVNNadConfig,
				},
			},
			currentCN: &networkv1.ClusterNetwork{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testCnName,
					Annotations: map[string]string{"test": "test"},
				},
			},
			vc2: &networkv1.VlanConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNewVC1Name,
					Annotations: map[string]string{"test": "test", utils.KeyMatchedNodes: "[\"node1\",\"node2\"]"},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: testCnName},
				},
				Spec: networkv1.VlanConfigSpec{
					ClusterNetwork: testCnName,
				},
			},
			vs2: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node1"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			vs1: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node2"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
				},
			},
			node2: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
				},
			},
		},
	}

	for _, tt := range tests {
		clientset := fake.NewSimpleClientset()
		nodeClient := fakeclients.NodeClient(clientset.CoreV1().Nodes)
		vcClient := fakeclients.VlanConfigClient(clientset.NetworkV1beta1().VlanConfigs)
		vsClient := fakeclients.VlanStatusClient(clientset.NetworkV1beta1().VlanStatuses)
		nadCache := fakeclients.NetworkAttachmentDefinitionCache(clientset.K8sCniCncfIoV1().NetworkAttachmentDefinitions)
		cnClient := fakeclients.ClusterNetworkClient(clientset.NetworkV1beta1().ClusterNetworks)
		cnCache := fakeclients.ClusterNetworkCache(clientset.NetworkV1beta1().ClusterNetworks)
		nodeCache := fakeclients.NodeCache(clientset.CoreV1().Nodes)
		vcCache := fakeclients.VlanConfigCache(clientset.NetworkV1beta1().VlanConfigs)
		vsCache := fakeclients.VlanStatusCache(clientset.NetworkV1beta1().VlanStatuses)
		vmCache := fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines)
		vmiCache := fakeclients.VirtualMachineInstanceCache(clientset.KubevirtV1().VirtualMachineInstances)
		lhNodeCache := fakeclients.LonghornNodeCache(clientset.LonghornV1beta2().Nodes)

		v := NewValidator(fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings), nodeCache, nil, nil, nil, vmCache, vmiCache, nil, nil, fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes), fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims), cnCache, vcCache, vsCache, lhNodeCache, nil, nadCache, nil, nil)

		nadGvr := schema.GroupVersionResource{
			Group:    "k8s.cni.cncf.io",
			Version:  "v1",
			Resource: "network-attachment-definitions",
		}

		if tt.currentCN != nil {
			_, err := cnClient.Create(tt.currentCN)
			assert.NoError(t, err)
		}

		if tt.oldNAD != nil {
			if err := clientset.Tracker().Create(nadGvr, tt.oldNAD.DeepCopy(), tt.oldNAD.Namespace); err != nil {
				t.Fatalf("failed to add nad %+v", tt.oldNAD)
			}
		}

		if tt.vc2 != nil {
			_, err := vcClient.Create(tt.vc2)
			assert.NoError(t, err)
		}

		if tt.vs2 != nil {
			_, err := vsClient.Create(tt.vs2)
			assert.NoError(t, err)
		}

		if tt.node1 != nil {
			_, err := nodeClient.Create(tt.node1)
			assert.NoError(t, err)
		}
		if tt.node2 != nil {
			_, err := nodeClient.Create(tt.node2)
			assert.NoError(t, err)
		}
		t.Run(tt.name, func(t *testing.T) {
			err := v.Create(nil, tt.args)
			if tt.errMsg != "" {
				assert.True(t, strings.Contains(err.Error(), tt.errMsg))
			}
		})
	}
}

func Test_validateStorageNetworkVlanConfig(t *testing.T) {
	tests := []struct {
		name      string
		args      *v1beta1.Setting
		currentCN *networkv1.ClusterNetwork
		vc1       *networkv1.VlanConfig
		vc2       *networkv1.VlanConfig
		vs2       *networkv1.VlanStatus
		vs1       *networkv1.VlanStatus
		node1     *corev1.Node
		node2     *corev1.Node
		errMsg    string
	}{
		{
			name:   "storage network with vlan config not spanning all nodes in the cluster network returns error",
			errMsg: "vlanconfig does not span",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":51,"clusterNetwork":"` + testCnName + `","range":"192.168.50.0/24","exclude":["192.168.50.1/32","192.168.50.2/32"]}`,
			},
			currentCN: &networkv1.ClusterNetwork{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testCnName,
					Annotations: map[string]string{"test": "test"},
				},
			},

			vc1: &networkv1.VlanConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNewVCName,
					Annotations: map[string]string{"test": "test", utils.KeyMatchedNodes: ""},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: testCnName},
				},
				Spec: networkv1.VlanConfigSpec{
					ClusterNetwork: testCnName,
				},
			},
			vc2: &networkv1.VlanConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNewVC1Name,
					Annotations: map[string]string{"test": "test", utils.KeyMatchedNodes: "[\"node1\"]"},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: testCnName},
				},
				Spec: networkv1.VlanConfigSpec{
					ClusterNetwork: testCnName,
				},
			},
			vs2: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node1"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
				},
			},
			node2: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
				},
			},
		},
		{
			name:   "storage network with vlan config spanning all nodes in the cluster network and vlanconfig with empty matched nodes should be accepted",
			errMsg: "",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
				Default:    "",
				Value:      `{"vlan":51,"clusterNetwork":"` + testCnName + `","range":"192.168.50.0/24","exclude":["192.168.50.1/32","192.168.50.2/32"]}`,
			},
			currentCN: &networkv1.ClusterNetwork{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testCnName,
					Annotations: map[string]string{"test": "test"},
				},
			},

			vc1: &networkv1.VlanConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNewVCName,
					Annotations: map[string]string{"test": "test", utils.KeyMatchedNodes: ""},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: testCnName},
				},
				Spec: networkv1.VlanConfigSpec{
					ClusterNetwork: testCnName,
				},
			},
			vc2: &networkv1.VlanConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNewVC1Name,
					Annotations: map[string]string{"test": "test", utils.KeyMatchedNodes: "[\"node1\",\"node2\"]"},
					Labels:      map[string]string{utils.KeyClusterNetworkLabel: testCnName},
				},
				Spec: networkv1.VlanConfigSpec{
					ClusterNetwork: testCnName,
				},
			},
			vs2: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node1"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			vs1: &networkv1.VlanStatus{
				ObjectMeta: metav1.ObjectMeta{
					Name:        utils.Name("", testCnName, "node2"),
					Annotations: map[string]string{"test": "test"},
					Labels:      map[string]string{utils.KeyVlanConfigLabel: testNewVC1Name, utils.KeyClusterNetworkLabel: testCnName},
				},
				Status: networkv1.VlStatus{
					ClusterNetwork: testCnName,
					VlanConfig:     testNewVC1Name,
					Conditions: []networkv1.Condition{
						{
							Type:   networkv1.Ready,
							Status: "True",
						},
					},
				},
			},
			node1: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
				},
			},
			node2: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
				},
			},
		},
	}

	for _, tt := range tests {
		nchclientset := fake.NewSimpleClientset()
		nodeClient := fakeclients.NodeClient(nchclientset.CoreV1().Nodes)
		vcClient := fakeclients.VlanConfigClient(nchclientset.NetworkV1beta1().VlanConfigs)
		vsClient := fakeclients.VlanStatusClient(nchclientset.NetworkV1beta1().VlanStatuses)
		cnClient := fakeclients.ClusterNetworkClient(nchclientset.NetworkV1beta1().ClusterNetworks)

		nodeCache := fakeclients.NodeCache(nchclientset.CoreV1().Nodes)
		vcCache := fakeclients.VlanConfigCache(nchclientset.NetworkV1beta1().VlanConfigs)
		vsCache := fakeclients.VlanStatusCache(nchclientset.NetworkV1beta1().VlanStatuses)
		lhNodeCache := fakeclients.LonghornNodeCache(nchclientset.LonghornV1beta2().Nodes)
		cnCache := fakeclients.ClusterNetworkCache(nchclientset.NetworkV1beta1().ClusterNetworks)
		vmCache := fakeclients.VirtualMachineCache(nchclientset.KubevirtV1().VirtualMachines)
		vmiCache := fakeclients.VirtualMachineInstanceCache(nchclientset.KubevirtV1().VirtualMachineInstances)

		v := NewValidator(fakeclients.HarvesterSettingCache(nchclientset.HarvesterhciV1beta1().Settings), nodeCache, nil, nil, nil, vmCache, vmiCache, nil, nil, fakeclients.LonghornVolumeCache(nchclientset.LonghornV1beta2().Volumes), fakeclients.PersistentVolumeClaimCache(nchclientset.CoreV1().PersistentVolumeClaims), cnCache, vcCache, vsCache, lhNodeCache, nil, nil, nil, nil)

		if tt.currentCN != nil {
			_, err := cnClient.Create(tt.currentCN)
			assert.NoError(t, err)
		}

		if tt.vc1 != nil {
			_, err := vcClient.Create(tt.vc1)
			assert.NoError(t, err)
		}

		if tt.vc2 != nil {
			_, err := vcClient.Create(tt.vc2)
			assert.NoError(t, err)
		}

		if tt.vs2 != nil {
			_, err := vsClient.Create(tt.vs2)
			assert.NoError(t, err)
		}

		if tt.node1 != nil {
			_, err := nodeClient.Create(tt.node1)
			assert.NoError(t, err)
		}
		if tt.node2 != nil {
			_, err := nodeClient.Create(tt.node2)
			assert.NoError(t, err)
		}

		t.Run(tt.name, func(t *testing.T) {
			err := v.Create(nil, tt.args)
			if err != nil {
				assert.True(t, strings.Contains(err.Error(), tt.errMsg))
			}
		})
	}
}

func Test_checkStorageNetworkNotBlockedByRWX(t *testing.T) {
	clearSetting := &v1beta1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
		Value:      "",
	}

	tests := []struct {
		name        string
		rwxValue    string
		expectedErr bool
	}{
		{
			name:        "clear storage-network while share-storage-network=true -> blocked",
			rwxValue:    `{"share-storage-network":true,"network":{}}`,
			expectedErr: true,
		},
		{
			name:        "clear storage-network while share-storage-network=false -> allowed",
			rwxValue:    `{"share-storage-network":false,"network":{}}`,
			expectedErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(&v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      tt.rwxValue,
			})
			v := &settingValidator{
				settingCache: fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
			}

			err := v.checkStorageNetworkNotBlockedByRWX(clearSetting)
			assert.Equal(t, tt.expectedErr, err != nil, err)
		})
	}
}

func Test_validateMaxHotplugRatio(t *testing.T) {
	tests := []struct {
		name   string
		args   *v1beta1.Setting
		errMsg string
	}{
		{
			name: "ok to create max-hotplug-ratio with none values",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
			},
			errMsg: "",
		},
		{
			name: "ok to create max-hotplug-ratio with empty default",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
				Default:    "",
			},
			errMsg: "",
		},
		{
			name: "ok to create max-hotplug-ratio with empty default and value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
				Default:    "",
				Value:      "",
			},
			errMsg: "",
		},
		{
			name: "fail to create max-hotplug-ratio with invalid value -1",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
				Default:    "",
				Value:      "-1",
			},
			errMsg: "failed to parse",
		},
		{
			name: "fail to create max-hotplug-ratio with invalid value 3.5",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
				Default:    "3.5",
				Value:      "",
			},
			errMsg: "failed to parse",
		},
		{
			name: "fail to create max-hotplug-ratio with invalid value 21",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
				Default:    "21",
				Value:      "",
			},
			errMsg: "must be in range",
		},
		{
			name: "ok to create max-hotplug-ratio with valid value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.MaxHotplugRatioSettingName},
				Default:    "5",
				Value:      "2",
			},
			errMsg: "",
		},
	}

	v := NewValidator(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := v.Create(nil, tt.args)
			if tt.errMsg != "" {
				assert.True(t, strings.Contains(err.Error(), tt.errMsg))
			}
		})

	}
}

func Test_validateStorageNetwork_Update_InProgress(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	v := NewValidator(fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings), nil, nil, nil, nil, fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines), nil, nil, nil, fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes), fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims), nil, nil, nil, fakeclients.LonghornNodeCache(clientset.LonghornV1beta2().Nodes), nil, nil, nil, nil)

	t.Run("reject update when 'In Progress'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
			Value:      `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":["192.168.50.1/32","192.168.50.2/32"]}`,
		}
		v1beta1.SettingConfigured.False(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonInProgress)
		v1beta1.SettingConfigured.Message(oldSetting, "waiting for all volumes detached: pvc-12375075-487e-4add-9dfb-4e9c3881370d,pvc-736e8599-daf4-458e-8af2-3bbb038b0d46,pvc-d29243f2-e8e8-408a-98cc-e441dc83085d")

		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":["192.168.50.1/32"]}`

		err := v.Update(nil, oldSetting, newSetting)
		assert.Error(t, err)
		assert.ErrorContains(t, err, "cannot update the setting \"storage-network\" because it is still being configured")
	})

	t.Run("do not reject update when 'In Progress'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
			Value:      `{"vlan":1, "clusterNetwork":"mgmt", "range":"10.0.0.0/24"}`,
		}
		v1beta1.SettingConfigured.False(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonInProgress)
		v1beta1.SettingConfigured.Message(oldSetting, "waiting for all volumes detached: pvc-12375075-487e-4add-9dfb-4e9c3881370d,pvc-736e8599-daf4-458e-8af2-3bbb038b0d46,pvc-d29243f2-e8e8-408a-98cc-e441dc83085d")

		newSetting := oldSetting.DeepCopy()
		v1beta1.SettingConfigured.True(newSetting)
		v1beta1.SettingConfigured.Reason(newSetting, storagenetwork.ReasonCompleted)

		err := v.Update(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})

	t.Run("allow update when 'Completed'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
			Value:      `{"vlan":1, "clusterNetwork":"mgmt", "range":"10.0.0.0/24"}`,
		}
		v1beta1.SettingConfigured.True(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonCompleted)

		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"vlan":2, "clusterNetwork":"mgmt", "range":"10.0.0.0/24"}`

		err := v.Update(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})

	t.Run("reject update default when 'In Progress'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
			Value:      `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":["192.168.50.1/32","192.168.50.2/32"]}`,
		}
		v1beta1.SettingConfigured.False(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonInProgress)
		v1beta1.SettingConfigured.Message(oldSetting, "waiting for all volumes detached: ...")

		newSetting := oldSetting.DeepCopy()
		newSetting.Default = `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":[]}`

		err := v.Update(nil, oldSetting, newSetting)
		assert.Error(t, err)
		assert.ErrorContains(t, err, "cannot update the setting")
	})

	t.Run("allow update default when 'Completed'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
		}
		v1beta1.SettingConfigured.True(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonCompleted)

		newSetting := oldSetting.DeepCopy()
		newSetting.Default = `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":[]}`

		err := v.Update(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})

	t.Run("allow update to default when 'In Progress'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
			Value:      `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":["192.168.50.1/32","192.168.50.2/32"]}`,
		}
		v1beta1.SettingConfigured.False(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonInProgress)
		v1beta1.SettingConfigured.Message(oldSetting, "waiting for all volumes detached: ...")

		newSetting := oldSetting.DeepCopy()
		newSetting.Value = settings.StorageNetwork.Default

		err := v.Update(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})

	t.Run("allow update to default when 'Completed'", func(t *testing.T) {
		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
			Default:    settings.StorageNetwork.Default,
			Value:      `{"vlan":50,"clusterNetwork":"mgmt","range":"192.168.50.0/24","exclude":["192.168.50.1/32","192.168.50.2/32"]}`,
		}
		v1beta1.SettingConfigured.True(oldSetting)
		v1beta1.SettingConfigured.Reason(oldSetting, storagenetwork.ReasonCompleted)

		newSetting := oldSetting.DeepCopy()
		newSetting.Value = settings.StorageNetwork.Default

		err := v.Update(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})
}

func Test_validateLHIMResources(t *testing.T) {
	tests := []struct {
		name   string
		args   *v1beta1.Setting
		errMsg string
	}{
		{
			name: "ok to create instance-manager-resources with none values",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			},
			errMsg: "",
		},
		{
			name: "ok to create instance-manager-resources with default only",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Default:    `{"cpu":{}}`,
				Value:      "",
			},
			errMsg: "",
		},
		{
			name: "ok to create instance-manager-resources with value cpu empty object",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Value:      `{"cpu":{}}`,
			},
			errMsg: "",
		},
		{
			name: "ok to create instance-manager-resources with valid value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Default:    `{"cpu":{"v1":"12","v2":"12"}}`,
				Value:      `{"cpu":{"v1":"20","v2":"30"}}`,
			},
			errMsg: "",
		},
		{
			name: "fail to create instance-manager-resources with invalid value",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Value:      `{"cpu":{"v1":"41","v2":"12"}}`,
			},
			errMsg: "failed to validate value",
		},
		{
			name: "fail to create instance-manager-resources with invalid json",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Value:      `{"memory":1024}`,
			},
			errMsg: "failed to parse value",
		},
		{
			name: "fail to create instance-manager-resources with float cpu.v1",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Value:      `{"cpu":{"v1":41.8,"v2":12}}`,
			},
			errMsg: "failed to parse value",
		},
		{
			name: "fail to create instance-manager-resources with non-numeric cpu.v1 string",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Value:      `{"cpu":{"v1":"abc","v2":12}}`,
			},
			errMsg: "failed to parse value",
		},
		{
			name: "fail to create instance-manager-resources with empty cpu.v1 string",
			args: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
				Value:      `{"cpu":{"v1":"","v2":12}}`,
			},
			errMsg: "failed to parse value",
		},
	}

	v := NewValidator(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := v.Create(nil, tt.args)
			if tt.errMsg != "" {
				assert.True(t, strings.Contains(err.Error(), tt.errMsg))
				return
			}
			assert.NoError(t, err)
		})
	}
}

func Test_settingValidator_validateUpdateLHIMResources(t *testing.T) {
	t.Run("rejects update when there are attached volumes", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		err := clientset.Tracker().Add(&lhv1beta2.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: util.LonghornSystemNamespaceName,
				Name:      "vol-attached",
			},
			Status: lhv1beta2.VolumeStatus{
				State: lhv1beta2.VolumeStateAttached,
			},
		})
		assert.NoError(t, err)

		v := &settingValidator{
			lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
		}

		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			Value:      `{"cpu":{"v1":"12","v2":"12"}}`,
		}
		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"cpu":{"v1":"20","v2":"20"}}`

		err = v.validateUpdateLHIMResources(nil, oldSetting, newSetting)
		assert.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "detach all Longhorn volumes"))
	})

	t.Run("allows update when all volumes are detached", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		err := clientset.Tracker().Add(&lhv1beta2.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: util.LonghornSystemNamespaceName,
				Name:      "vol-detached",
			},
			Status: lhv1beta2.VolumeStatus{
				State: lhv1beta2.VolumeStateDetached,
			},
		})
		assert.NoError(t, err)

		v := &settingValidator{
			lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
		}

		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			Value:      `{"cpu":{"v1":"12","v2":"12"}}`,
		}
		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"cpu":{"v1":"20","v2":"20"}}`

		err = v.validateUpdateLHIMResources(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})

	t.Run("allows update when value is empty and setting stays on default", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		err := clientset.Tracker().Add(&lhv1beta2.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: util.LonghornSystemNamespaceName,
				Name:      "vol-attached",
			},
			Status: lhv1beta2.VolumeStatus{
				State: lhv1beta2.VolumeStateAttached,
			},
		})
		assert.NoError(t, err)

		v := &settingValidator{
			lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
		}

		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			Default:    `{"cpu":{}}`,
			Value:      "",
		}
		newSetting := oldSetting.DeepCopy()
		newSetting.Default = `{"cpu":{"v1":"12","v2":"12"}}`
		newSetting.Value = ""

		err = v.validateUpdateLHIMResources(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})

	t.Run("rejects update when changing from meaningful value to empty value and there are attached volumes", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		err := clientset.Tracker().Add(&lhv1beta2.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: util.LonghornSystemNamespaceName,
				Name:      "vol-attached",
			},
			Status: lhv1beta2.VolumeStatus{
				State: lhv1beta2.VolumeStateAttached,
			},
		})
		assert.NoError(t, err)

		v := &settingValidator{
			lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
		}

		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			Value:      `{"cpu":{"v1":"12","v2":"12"}}`,
		}
		newSetting := oldSetting.DeepCopy()
		newSetting.Value = ""

		err = v.validateUpdateLHIMResources(nil, oldSetting, newSetting)
		assert.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "detach all Longhorn volumes"))
	})

	t.Run("rejects update when changing from meaningful value to cpu empty object and there are attached volumes", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		err := clientset.Tracker().Add(&lhv1beta2.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: util.LonghornSystemNamespaceName,
				Name:      "vol-attached",
			},
			Status: lhv1beta2.VolumeStatus{
				State: lhv1beta2.VolumeStateAttached,
			},
		})
		assert.NoError(t, err)

		v := &settingValidator{
			lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
		}

		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			Value:      `{"cpu":{"v1":"12","v2":"12"}}`,
		}
		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"cpu":{}}`

		err = v.validateUpdateLHIMResources(nil, oldSetting, newSetting)
		assert.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "detach all Longhorn volumes"))
	})

	t.Run("allows update when changing from meaningful value to cpu empty object and all volumes are detached", func(t *testing.T) {
		clientset := fake.NewSimpleClientset()
		err := clientset.Tracker().Add(&lhv1beta2.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: util.LonghornSystemNamespaceName,
				Name:      "vol-detached",
			},
			Status: lhv1beta2.VolumeStatus{
				State: lhv1beta2.VolumeStateDetached,
			},
		})
		assert.NoError(t, err)

		v := &settingValidator{
			lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
		}

		oldSetting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.LHIMResourcesSettingName},
			Value:      `{"cpu":{"v1":"12","v2":"12"}}`,
		}
		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"cpu":{}}`

		err = v.validateUpdateLHIMResources(nil, oldSetting, newSetting)
		assert.NoError(t, err)
	})
}

func Test_validateUpdateRWXNetwork(t *testing.T) {
	// composite format helpers
	rwxDedicated := func(vlan int, clusterNetwork, ipRange string) string {
		return fmt.Sprintf(`{"share-storage-network":false,"network":{"vlan":%d,"clusterNetwork":%q,"range":%q}}`, vlan, clusterNetwork, ipRange)
	}
	rwxShare := `{"share-storage-network":true,"network":{}}`
	storageNetworkValue := `{"vlan":100,"clusterNetwork":"vlan","range":"192.168.0.0/24"}`

	attachedRWXVolume := &lhv1beta2.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rwx-vol-attached",
			Namespace: "longhorn-system",
		},
		Spec: lhv1beta2.VolumeSpec{
			AccessMode: lhv1beta2.AccessModeReadWriteMany,
		},
		Status: lhv1beta2.VolumeStatus{
			State: lhv1beta2.VolumeStateAttached,
		},
	}

	attachedMigratableRWXVolume := &lhv1beta2.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rwx-migratable-vol-attached",
			Namespace: "longhorn-system",
		},
		Spec: lhv1beta2.VolumeSpec{
			AccessMode: lhv1beta2.AccessModeReadWriteMany,
			Migratable: true,
		},
		Status: lhv1beta2.VolumeStatus{
			State: lhv1beta2.VolumeStateAttached,
		},
	}

	tests := []struct {
		name             string
		oldSetting       *v1beta1.Setting
		newSetting       *v1beta1.Setting
		existingSettings []*v1beta1.Setting
		existingVolumes  []*lhv1beta2.Volume
		expectedErr      bool
	}{
		{
			// Same effective value -> early return, no further checks
			name: "no change -> ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			expectedErr: false,
		},
		{
			name: "dedicated->share, storage-network set, volumes attached -> not ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "vlan", "192.168.1.0/24"),
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxShare,
			},
			existingSettings: []*v1beta1.Setting{
				{
					ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
					Value:      storageNetworkValue,
				},
			},
			existingVolumes: []*lhv1beta2.Volume{attachedRWXVolume},
			expectedErr:     true,
		},
		{
			// share=false->false, network changed, no attached volumes -> ok
			name: "dedicated network changed, volumes detached -> ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "mgmt", "192.168.1.0/24"),
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(102, "mgmt", "192.168.2.0/24"),
			},
			expectedErr: false,
		},
		{
			// share=false->false, network changed, volumes attached -> not ok
			name: "dedicated network changed, volumes attached -> not ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "mgmt", "192.168.1.0/24"),
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(102, "mgmt", "192.168.2.0/24"),
			},
			existingVolumes: []*lhv1beta2.Volume{attachedRWXVolume},
			expectedErr:     true,
		},
		{
			// share=false->true: storage-network not set -> not ok
			name: "dedicated->share, storage-network not set -> not ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "vlan", "192.168.1.0/24"),
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxShare,
			},
			existingSettings: []*v1beta1.Setting{
				{
					ObjectMeta: metav1.ObjectMeta{Name: settings.StorageNetworkName},
					Value:      "",
				},
			},
			expectedErr: true,
		},
		{
			// share=true->false: no attached volumes -> ok
			name: "share->dedicated, volumes detached -> ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxShare,
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "mgmt", "192.168.1.0/24"),
			},
			expectedErr: false,
		},
		{
			// share=true->false: volumes attached -> not ok
			name: "share->dedicated, volumes attached -> not ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxShare,
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "mgmt", "192.168.1.0/24"),
			},
			existingVolumes: []*lhv1beta2.Volume{attachedRWXVolume},
			expectedErr:     true,
		},
		{
			// empty->valid dedicated JSON (mgmt cluster bypasses VlanStatus/VC checks), no volumes -> ok
			name: "empty->valid dedicated JSON, no volumes -> ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(100, "mgmt", "192.168.0.0/24"),
			},
			expectedErr: false,
		},
		{
			// empty->invalid JSON: unmarshal fails -> error
			name: "empty->invalid JSON -> error",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      `{invalid}`,
			},
			expectedErr: true,
		},
		{
			// dedicated with VLAN ID > 4094: checkNetworkVlanValid fails -> error
			name: "dedicated->invalid VLAN ID -> error",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      `{"share-storage-network":false,"network":{"vlan":5000,"clusterNetwork":"mgmt","range":"192.168.0.0/24"}}`,
			},
			expectedErr: true,
		},
		{
			// attached migratable RWX volume should NOT block the update
			name: "dedicated network changed, only migratable RWX volumes attached -> ok",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(101, "mgmt", "192.168.1.0/24"),
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      rwxDedicated(102, "mgmt", "192.168.2.0/24"),
			},
			existingVolumes: []*lhv1beta2.Volume{attachedMigratableRWXVolume},
			expectedErr:     false,
		},
		{
			// dedicated with non-CIDR range: checkNetworkRangeValid fails -> error
			name: "dedicated->invalid range -> error",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      `{"share-storage-network":false,"network":{"vlan":100,"clusterNetwork":"mgmt","range":"not-a-cidr"}}`,
			},
			expectedErr: true,
		},
		{
			name: "empty->network fields at top level instead of nested under 'network' -> error",
			oldSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      "",
			},
			newSetting: &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.RWXNetworkSettingName},
				Value:      `{"share-storage-network":false,"vlan":201,"clusterNetwork":"rwx","range":"192.168.201.0/24","exclude":["192.168.201.1/32"]}`,
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(tt.existingSettings)+len(tt.existingVolumes))
			for _, s := range tt.existingSettings {
				objects = append(objects, s)
			}
			for _, vol := range tt.existingVolumes {
				objects = append(objects, vol)
			}

			clientset := fake.NewSimpleClientset(objects...)
			v := &settingValidator{
				settingCache:  fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
				lhVolumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
				nodeCache:     fakeclients.NodeCache(clientset.CoreV1().Nodes),
			}

			req := &whTypes.Request{Request: &webhook.Request{}}
			err := v.validateUpdateRWXNetwork(req, tt.oldSetting, tt.newSetting)
			assert.Equal(t, tt.expectedErr, err != nil, err)
		})
	}
}

func Test_checkNetworkOverlap(t *testing.T) {
	tests := []struct {
		name    string
		c1Name  string
		c1      *networkutil.Config
		c2      map[string]*networkutil.Config
		wantErr bool
		errMsg  string
	}{
		{
			name:    "c1 is nil, skip check",
			c1Name:  "storage-network",
			c1:      nil,
			c2:      map[string]*networkutil.Config{"vm-migration-network": {Range: "192.168.1.0/24"}},
			wantErr: false,
		},
		{
			name:    "c2 contains only nil configs, no overlap",
			c1Name:  "storage-network",
			c1:      &networkutil.Config{Range: "192.168.1.0/24"},
			c2:      map[string]*networkutil.Config{"vm-migration-network": nil},
			wantErr: false,
		},
		{
			name:    "non-overlapping CIDRs, no error",
			c1Name:  "storage-network",
			c1:      &networkutil.Config{Range: "192.168.1.0/24"},
			c2:      map[string]*networkutil.Config{"vm-migration-network": {Range: "192.168.2.0/24"}},
			wantErr: false,
		},
		{
			name:    "overlapping CIDRs, return error",
			c1Name:  "storage-network",
			c1:      &networkutil.Config{Range: "192.168.1.0/24"},
			c2:      map[string]*networkutil.Config{"vm-migration-network": {Range: "192.168.1.0/24"}},
			wantErr: true,
			errMsg:  "storage-network: the network configuration is overlapped with vm-migration-network",
		},
		{
			name:   "c1 exclude removes overlap, no error",
			c1Name: "storage-network",
			c1: &networkutil.Config{
				Range:   "192.168.1.0/30",
				Exclude: []string{"192.168.1.1/32", "192.168.1.2/32"},
			},
			c2:      map[string]*networkutil.Config{"vm-migration-network": {Range: "192.168.1.1/32"}},
			wantErr: false,
		},
		{
			name:    "invalid CIDR in c1, return error",
			c1Name:  "storage-network",
			c1:      &networkutil.Config{Range: "not-a-cidr"},
			c2:      map[string]*networkutil.Config{"vm-migration-network": {Range: "192.168.1.0/24"}},
			wantErr: true,
		},
		{
			name:   "multiple c2 configs, one overlaps, return error",
			c1Name: "storage-network",
			c1:     &networkutil.Config{Range: "10.0.0.0/24"},
			c2: map[string]*networkutil.Config{
				"vm-migration-network": {Range: "192.168.1.0/24"},
				"rwx-network":          {Range: "10.0.0.0/24"},
			},
			wantErr: true,
			errMsg:  "storage-network: the network configuration is overlapped with rwx-network",
		},
		{
			name:   "dual-stack: non-overlapping IPv4 and non-overlapping IPv6, no error",
			c1Name: "storage-network",
			c1:     &networkutil.Config{Range: "192.168.1.0/24", RangeV6: "fd00:1::/120", RangeV6Start: "fd00:1::10", RangeV6End: "fd00:1::20"},
			c2: map[string]*networkutil.Config{
				"vm-migration-network": {Range: "192.168.2.0/24", RangeV6: "fd00:2::/120", RangeV6Start: "fd00:2::10", RangeV6End: "fd00:2::20"},
			},
			wantErr: false,
		},
		{
			name:   "dual-stack: IPv4 ranges overlap even though IPv6 windows do not, return error",
			c1Name: "storage-network",
			c1:     &networkutil.Config{Range: "192.168.1.0/24", RangeV6: "fd00:1::/120", RangeV6Start: "fd00:1::10", RangeV6End: "fd00:1::20"},
			c2: map[string]*networkutil.Config{
				"vm-migration-network": {Range: "192.168.1.0/24", RangeV6: "fd00:2::/120", RangeV6Start: "fd00:2::10", RangeV6End: "fd00:2::20"},
			},
			wantErr: true,
			errMsg:  "storage-network: the network configuration is overlapped with vm-migration-network",
		},
		{
			name:   "dual-stack: IPv6 windows overlap even though IPv4 ranges do not, return error",
			c1Name: "storage-network",
			c1:     &networkutil.Config{Range: "192.168.1.0/24", RangeV6: "fd00::/120", RangeV6Start: "fd00::10", RangeV6End: "fd00::30"},
			c2: map[string]*networkutil.Config{
				"vm-migration-network": {Range: "192.168.2.0/24", RangeV6: "fd00::/120", RangeV6Start: "fd00::20", RangeV6End: "fd00::40"},
			},
			wantErr: true,
			errMsg:  "storage-network: the network configuration is overlapped with vm-migration-network",
		},
		{
			name:   "dual-stack: adjacent IPv6 windows do not overlap, no error",
			c1Name: "storage-network",
			c1:     &networkutil.Config{Range: "192.168.1.0/24", RangeV6: "fd00::/120", RangeV6Start: "fd00::10", RangeV6End: "fd00::1f"},
			c2: map[string]*networkutil.Config{
				"vm-migration-network": {Range: "192.168.2.0/24", RangeV6: "fd00::/120", RangeV6Start: "fd00::20", RangeV6End: "fd00::30"},
			},
			wantErr: false,
		},
		{
			name:   "dual-stack: one side single-stack (no RangeV6Start/End), only IPv4 is compared",
			c1Name: "storage-network",
			c1:     &networkutil.Config{Range: "192.168.1.0/24", RangeV6: "fd00::/120", RangeV6Start: "fd00::10", RangeV6End: "fd00::20"},
			c2: map[string]*networkutil.Config{
				"vm-migration-network": {Range: "192.168.2.0/24"},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkNetworkOverlap(tt.c1Name, tt.c1, tt.c2)
			if tt.wantErr {
				assert.Error(t, err)
				if tt.errMsg != "" {
					assert.EqualError(t, err, tt.errMsg)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_isClusterDualStack(t *testing.T) {
	tests := []struct {
		name  string
		nodes []runtime.Object
		want  bool
	}{
		{
			name:  "no nodes -> not dual-stack",
			nodes: []runtime.Object{},
			want:  false,
		},
		{
			name: "nodes with IPv4-only InternalIP -> not dual-stack",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{
							{Type: corev1.NodeInternalIP, Address: "192.168.0.5"},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "one node with an IPv6 InternalIP -> dual-stack",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-2"},
					Status: corev1.NodeStatus{
						Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.6"}},
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					},
				},
			},
			want: true,
		},
		{
			name: "IPv6 ExternalIP is ignored, only InternalIP counts -> not dual-stack",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeExternalIP, Address: "fd00::5"}},
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					},
				},
			},
			want: false,
		},
		{
			name: "IPv6 node that is NotReady is ignored -> not dual-stack",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}},
					},
				},
			},
			want: false,
		},
		{
			name: "IPv6 node with no Ready condition reported at all is ignored -> not dual-stack",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
					},
				},
			},
			want: false,
		},
		{
			name: "IPv6 node being deleted is ignored -> not dual-stack",
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "node-1",
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
						Finalizers:        []string{"harvesterhci.io/test"},
					},
					Status: corev1.NodeStatus{
						Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.0.5"}, {Type: corev1.NodeInternalIP, Address: "fd00::5"}},
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tt.nodes...)
			v := &settingValidator{
				nodeCache: fakeclients.NodeCache(clientset.CoreV1().Nodes),
			}

			got, err := v.isClusterDualStack()
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_checkRWXNetworkRangeValid(t *testing.T) {
	witnessLabel := map[string]string{"node-role.harvesterhci.io/witness": "true"}

	tests := []struct {
		name        string
		nodes       []runtime.Object
		config      *networkutil.Config
		expectedErr bool
	}{
		{
			// 3 non-witness nodes, required = 3+32 = 35; /24 gives 254 usable IPs
			name: "sufficient IPs for 3 nodes -> ok",
			nodes: []runtime.Object{
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-3"}},
			},
			config:      &networkutil.Config{Range: "192.168.0.0/24"},
			expectedErr: false,
		},
		{
			// 3 non-witness nodes, required = 35; /27 gives 30 usable IPs
			name: "insufficient IPs for 3 nodes -> error",
			nodes: []runtime.Object{
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-3"}},
			},
			config:      &networkutil.Config{Range: "192.168.0.0/27"},
			expectedErr: true,
		},
		{
			// 2 non-witness + 1 witness; required = 2+32 = 34; /27 gives 30 usable IPs
			name: "witness node not counted, still insufficient -> error",
			nodes: []runtime.Object{
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "witness-1", Labels: witnessLabel}},
			},
			config:      &networkutil.Config{Range: "192.168.0.0/27"},
			expectedErr: true,
		},
		{
			// exclude reduces usable IPs below required
			name: "exclude range makes IPs insufficient -> error",
			nodes: []runtime.Object{
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-3"}},
			},
			// Use tighter: /27=30 IPs, exclude /28=14 IPs -> 16 IPs, required=35 -> error
			config:      &networkutil.Config{Range: "192.168.0.0/27", Exclude: []string{"192.168.0.0/28"}},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tt.nodes...)
			v := &settingValidator{
				nodeCache: fakeclients.NodeCache(clientset.CoreV1().Nodes),
			}
			err := v.checkRWXNetworkRangeValid(tt.config)
			assert.Equal(t, tt.expectedErr, err != nil, err)
		})
	}
}

func Test_checkExclusiveVlan(t *testing.T) {
	type nadConfig struct {
		name      string
		namespace string
		vlan      int
		isStorage bool
	}
	tests := []struct {
		name        string
		config      *networkutil.Config
		nads        []nadConfig
		expectError bool
		errorMsg    string
	}{
		{
			name: "exclusiveVlan=false, should not error",
			config: &networkutil.Config{
				ExclusiveVlan: false,
				Vlan:          100,
			},
			nads:        []nadConfig{{name: "nad1", vlan: 100, isStorage: false}},
			expectError: false,
		},
		{
			name: "exclusiveVlan=true, no NADs, should not error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          200,
			},
			nads:        nil,
			expectError: false,
		},
		{
			name: "exclusiveVlan=true, NAD with different vlan, should not error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          300,
			},
			nads: []nadConfig{
				{name: "nad1", vlan: 301, isStorage: false},
			},
			expectError: false,
		},
		{
			name: "exclusiveVlan=true, NAD with same vlan, should error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          400,
			},
			nads: []nadConfig{
				{name: "nad1", vlan: 400, isStorage: false},
			},
			expectError: true,
			errorMsg:    "storage network cannot use the same vlan 400 as VM Network vlan as exclusive vlan is enabled",
		},
		{
			name: "exclusiveVlan=true, NAD with same vlan but is storage NAD, should not error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          500,
			},
			nads: []nadConfig{
				{name: "nad1", vlan: 500, isStorage: true},
			},
			expectError: false,
		},
		{
			name: "exclusiveVlan=true, multiple NADs, one matches vlan, should error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          600,
			},
			nads: []nadConfig{
				{name: "nad1", vlan: 601, isStorage: false},
				{name: "nad2", vlan: 600, isStorage: false},
			},
			expectError: true,
			errorMsg:    "storage network cannot use the same vlan 600 as VM Network vlan as exclusive vlan is enabled",
		},
		{
			name: "exclusiveVlan=true, NAD with trunk VLANs including storage VLAN, should error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          16,
			},
			nads: []nadConfig{
				{
					name:      "nad-trunk",
					isStorage: false,
				},
			},
			expectError: true,
			errorMsg:    "storage network cannot use the same vlan 16 as VM Network vlan as exclusive vlan is enabled",
		},
		{
			name: "exclusiveVlan=true, NAD with trunk VLANs not including storage VLAN, should not error",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          26,
			},
			nads: []nadConfig{
				{
					name:      "nad-trunk",
					isStorage: false,
				},
			},
			expectError: false,
		},
		{
			name: "exclusiveVlan=true, cannot be enabled on vlan 0",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          0,
			},
			nads: []nadConfig{
				{
					name:      "nad-trunk",
					isStorage: false,
				},
			},
			expectError: true,
			errorMsg:    "exclusive vlan cannot be enabled for vlan 0",
		},
		{
			name: "exclusiveVlan=true, cannot be enabled on vlan 1",
			config: &networkutil.Config{
				ExclusiveVlan: true,
				Vlan:          1,
			},
			nads: []nadConfig{
				{
					name:      "nad-trunk",
					isStorage: false,
				},
			},
			expectError: true,
			errorMsg:    "exclusive vlan cannot be enabled for vlan 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var clientset = fake.NewSimpleClientset()

			nadGvr := schema.GroupVersionResource{
				Group:    "k8s.cni.cncf.io",
				Version:  "v1",
				Resource: "network-attachment-definitions",
			}

			for _, nad := range tt.nads {
				nadObj := &cniv1.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						Name:      nad.name,
						Namespace: nad.namespace,
					},
				}
				// Simulate util.IsStorageNetworkNad
				if nad.isStorage {
					if nadObj.Annotations == nil {
						nadObj.Annotations = map[string]string{}
					}
					nadObj.Annotations[util.StorageNetworkAnnotation] = "true"
				}
				// Simulate util.DecodeNadConfigToNetConf
				if strings.Contains(nad.name, "nad-trunk") {
					// Simulate a trunk VLAN range in the config
					nadObj.Spec.Config = `{"vlan":0,"ipam":{},"vlanTrunk":[{"minID":5,"maxID":10},{"minID":15,"maxID":20},{"minID":25,"maxID":25}]}`
				} else {
					nadObj.Spec.Config = fmt.Sprintf(`{"vlan":%d}`, nad.vlan)
				}
				if err := clientset.Tracker().Create(nadGvr, nadObj.DeepCopy(), nadObj.Namespace); err != nil {
					t.Fatalf("failed to add nad %+v", nadObj)
				}
			}

			fakeNadCache := fakeclients.NetworkAttachmentDefinitionCache(clientset.K8sCniCncfIoV1().NetworkAttachmentDefinitions)

			validator := &settingValidator{
				nadCache: fakeNadCache,
			}

			err := validator.checkExclusiveVlan(tt.config)
			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Test_validateUpdateVMMigrationNetwork_IPv6OOM demonstrates that submitting an
// IPv6 /64 range through the full webhook Update path (v.Update) hangs the
// process when the To4() guard in checkNetworkRangeValid is removed.
//
// Why minSNPrefixLength = 16 is not enough:
//
//	IPv4 /16: prefixLen=16, 16 < 16 = false -> passes -> 2^16 = 65,534 hosts -> enumerable in ms
//	IPv6 /64: prefixLen=64, 64 < 16 = false -> passes -> 2^64 ~= 1.8e19 hosts -> never enumerates
//
// The same "prefix length must be >= 16" boundary that is safe for IPv4 (32-bit
// address space) is catastrophic for IPv6 (128-bit address space). The constant
// was designed for IPv4 and provides zero protection against large IPv6 subnets.
//
// Full call chain that hangs:
//
//	v.Update
//	  -> validateUpdateVMMigrationNetwork
//	       -> validateNetworkHelper
//	            -> checkNetworkRangeValid  (guard commented out; 64 >= 16 passes)
//	            -> checkVMMigrationNetworkRangeValid
//	                 -> GetUsableIPAddressesCount("2001:db8::/64")
//	                      -> incrementIP loop  (2^64 iterations, never returns)
func Test_validateUpdateVMMigrationNetwork_IPv6OOM(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	v := NewValidator(
		fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
		fakeclients.NodeCache(clientset.CoreV1().Nodes),
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil,
	)

	oldSetting := &v1beta1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: settings.VMMigrationNetworkSettingName},
		Value:      `{"vlan":100,"clusterNetwork":"mgmt","range":"192.168.50.0/24"}`,
	}
	// Updating to an IPv6 /64 range.
	// With the To4() guard commented out, 64 < minSNPrefixLength(16) = false,
	// so checkNetworkRangeValid passes and execution reaches
	// GetUsableIPAddressesCount which tries to enumerate 2^64 host addresses.
	newSetting := &v1beta1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: settings.VMMigrationNetworkSettingName},
		Value:      `{"vlan":100,"clusterNetwork":"mgmt","range":"2001:db8::/64"}`,
	}

	done := make(chan error, 1)
	go func() {
		done <- v.Update(nil, oldSetting, newSetting)
	}()

	select {
	case err := <-done:
		// checkNetworkRangeValid rejects IPv6 in the range field immediately.
		if err != nil && strings.Contains(err.Error(), "range must be an IPv4 CIDR") {
			t.Logf("PROTECTED: v.Update rejected IPv6 /64 immediately: %v", err)
			return
		}
		// Any other return (nil or unrelated error) means the guard is gone AND
		// the enumeration somehow finished - that should never happen for /64.
		t.Fatalf("v.Update returned unexpectedly (err=%v) for IPv6 /64 - "+
			"expected either an IPv6 rejection error (guard present) or a hang (guard absent). "+
			"minSNPrefixLength=16 checks prefixLen<16; 64>=16, so without the guard "+
			"GetUsableIPAddressesCount must enumerate 2^64 addresses. "+
			"Compare: IPv4 /16 = 65,534 hosts (safe); IPv6 /64 = 2^64 hosts (catastrophic).", err)
	case <-time.After(10 * time.Second):
		// Guard is absent: v.Update is still looping inside GetUsableIPAddressesCount
		// after 10 seconds - 2^64 iterations cannot complete on any hardware.
		// This confirms the OOM/DoS risk when the To4() guard is removed.
		// The leaked goroutine exits with the test process.
		t.Log("UNPROTECTED (guard absent): v.Update hung as expected - OOM/DoS risk confirmed")
	}
}

func TestThirdPartyBackupConfigAdmission(t *testing.T) {
	validator := &settingValidator{}
	for _, value := range []string{
		`not-json`, `{"restic":{"memoryRequest":"-1Gi"}}`,
		`{"kopia":{"memoryLimit":"128Mi"}}`, `{"kopia":{"cacheSize":"4Mi"}}`,
		`{"restic":{"maxConcurrentJobs":-1}}`,
	} {
		t.Run(value, func(t *testing.T) {
			setting := &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.ThirdPartyBackupConfigSettingName}, Value: value,
			}
			_, err := decodeBackupConfig(setting)
			assert.Error(t, err)
			assert.Error(t, validator.checkConfigUpdate(nil, setting, setting))
		})
	}
	for _, value := range []string{"", "{}", settings.InitThirdPartyBackupConfig(), `{"restic":{"noCache":true}}`} {
		setting := &v1beta1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.ThirdPartyBackupConfigSettingName}, Value: value,
		}
		_, err := decodeBackupConfig(setting)
		assert.NoError(t, err)
		assert.NoError(t, validator.checkConfigUpdate(nil, setting, setting))
	}
}

func Test_validateClusterPodSecurityStandard(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		errMsg string
	}{
		{
			name:  "ok with empty value",
			value: "",
		},
		{
			name:  "ok with the default value",
			value: settings.ClusterPodSecurityStandardSetting.Default,
		},
		{
			name:  "ok with comma separated namespace lists",
			value: `{"enabled":true,"whitelistedNamespacesList":"ns1,ns2","privilegedNamespacesList":"ns3","restrictedNamespacesList":""}`,
		},
		{
			name:   "fail with namespace lists given as arrays",
			value:  `{"enabled":false,"whitelistedNamespacesList":[],"privilegedNamespacesList":[],"restrictedNamespacesList":[]}`,
			errMsg: "cannot unmarshal array",
		},
		{
			name:   "fail with a value that is not JSON",
			value:  "enabled",
			errMsg: "invalid JSON",
		},
	}

	v := NewValidator(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setting := &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.ClusterPodSecurityStandardSettingName},
				Default:    settings.ClusterPodSecurityStandardSetting.Default,
				Value:      tt.value,
			}

			oldSetting := setting.DeepCopy()
			oldSetting.Value = `{"enabled":false}`

			for name, err := range map[string]error{
				"create": v.Create(nil, setting),
				"update": v.Update(nil, oldSetting, setting),
			} {
				if tt.errMsg == "" {
					assert.NoError(t, err, name)
				} else {
					assert.ErrorContains(t, err, tt.errMsg, name)
				}
			}
		})
	}
}

func Test_validateUpdateClusterPodSecurityStandard_UnchangedValue(t *testing.T) {
	const broken = `{"enabled":false,"whitelistedNamespacesList":[],"privilegedNamespacesList":[],"restrictedNamespacesList":[]}`

	v := NewValidator(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	oldSetting := &v1beta1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: settings.ClusterPodSecurityStandardSettingName},
		Default:    settings.ClusterPodSecurityStandardSetting.Default,
		Value:      broken,
	}

	t.Run("allow an update that leaves a broken value as is", func(t *testing.T) {
		newSetting := oldSetting.DeepCopy()
		newSetting.Annotations = map[string]string{"example": "status-only update"}

		assert.NoError(t, v.Update(nil, oldSetting, newSetting))
	})

	t.Run("reject changing to another broken value", func(t *testing.T) {
		newSetting := oldSetting.DeepCopy()
		newSetting.Value = `{"enabled":true,"whitelistedNamespacesList":[]}`

		assert.ErrorContains(t, v.Update(nil, oldSetting, newSetting), "cannot unmarshal array")
	})
}
