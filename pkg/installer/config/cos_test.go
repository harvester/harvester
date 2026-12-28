package config

import (
	"fmt"
	"log"
	"os"
	"strings"
	"testing"

	yipSchema "github.com/rancher/yip/pkg/schema"
	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v3"

	"github.com/harvester/harvester/pkg/installer/util"
)

func TestMain(m *testing.M) {
	//config.NMConnectionPath, err := os.MkdirTemp("/tmp", "cos-test-")
	dir, err := os.MkdirTemp("", "cos-test-")
	if err != nil {
		log.Fatalf("error: %v", err)
	}
	defer os.RemoveAll(dir)

	// So UpdateManagementInterfaceConfig will work
	NMConnectionPath = dir

	m.Run()
}

func TestCalcCosPersistentPartSize(t *testing.T) {
	testCases := []struct {
		diskSize      uint64
		partitionSize string
		result        uint64
		err           string
	}{
		{
			diskSize:      300,
			partitionSize: "150Gi",
			result:        153600,
		},
		{
			diskSize:      500,
			partitionSize: "153600Mi",
			result:        153600,
		},
		{
			diskSize:      250,
			partitionSize: "240Gi",
			err:           "partition size is too large. Maximum 176Gi is allowed",
		},
		{
			diskSize:      150,
			partitionSize: "100Gi",
			err:           "installation disk size is too small. Minimum 250Gi is required",
		},
		{
			diskSize:      300,
			partitionSize: "153600Ki",
			err:           "partition size must end with 'Mi' or 'Gi'. Decimals and negatives are not allowed",
		},
		{
			diskSize:      2000,
			partitionSize: "1.5Ti",
			err:           "partition size must end with 'Mi' or 'Gi'. Decimals and negatives are not allowed",
		},
		{
			diskSize:      500,
			partitionSize: "abcd",
			err:           "partition size must end with 'Mi' or 'Gi'. Decimals and negatives are not allowed",
		},
	}

	for _, tc := range testCases {
		result, err := calcCosPersistentPartSize(tc.diskSize, tc.partitionSize, false)
		assert.Equal(t, tc.result, result)
		if err != nil {
			assert.EqualError(t, err, tc.err)
		}
	}
}

func TestConvertToCos_SSHKeysInYipNetworkStage(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)

	yipConfig, err := ConvertToCOS(conf)
	assert.NoError(t, err)

	assert.Equal(t, yipConfig.Stages["network"][0].SSHKeys["rancher"], conf.OS.SSHAuthorizedKeys)
	assert.Nil(t, yipConfig.Stages["initramfs"][0].SSHKeys)
}

func TestConvertToCos_InstallModeOnly(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)
	conf.Mode = ModeInstall
	yipConfig, err := ConvertToCOS(conf)
	assert.NoError(t, err)

	assert.NotNil(t, yipConfig.Stages["rootfs"])
	assert.Len(t, yipConfig.Stages["network"][0].SSHKeys, 0)
	assert.NotNil(t, yipConfig.Stages["initramfs"])
	assert.Equal(t, yipConfig.Stages["initramfs"][0].Users[cosLoginUser], yipSchema.User{
		PasswordHash: conf.OS.Password,
	})
}

func Test_GenerateRancherdConfig(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)
	conf.Mode = ModeInstall
	yipConfig, err := GenerateRancherdConfig(conf)
	assert.NoError(t, err)
	assert.Equal(t, yipConfig.Stages["live"][0].TimeSyncd["NTP"], strings.Join(conf.OS.NTPServers, " "))
}

func TestGenBootstrapResources(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)
	bootstrapResources, err := genBootstrapResources(conf)
	assert.NoError(t, err)
	assert.True(t, len(bootstrapResources) > 0)
}

func TestConvertToCos_VerifyNetworkCreateMode(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)
	yipConfig, err := ConvertToCOS(conf)
	assert.NoError(t, err)
	assert.True(t, containsFile(yipConfig.Stages["initramfs"][0].Files, "/etc/rancher/rancherd/config.yaml"))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-mgmt.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bridge-mgmt.nmconnection")))
	assert.False(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "vlan-mgmt.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-slave-ens0.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-slave-ens3.nmconnection")))

}

func TestConvertToCos_VerifyNetworkCreateModeVlan(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	conf.ManagementInterface.VlanID = 2
	assert.NoError(t, err)
	yipConfig, err := ConvertToCOS(conf)
	assert.NoError(t, err)
	assert.True(t, containsFile(yipConfig.Stages["initramfs"][0].Files, "/etc/rancher/rancherd/config.yaml"))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-mgmt.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bridge-mgmt.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "vlan-mgmt.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-slave-ens0.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-slave-ens3.nmconnection")))

}

func TestConvertToCos_VerifyNetworkInstallMode(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)
	conf.Mode = ModeInstall
	_, err = ConvertToCOS(conf)
	assert.NoError(t, err)
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-slave-ens0.nmconnection")))
	assert.True(t, fileExists(fmt.Sprintf("%s/%s", NMConnectionPath, "bond-slave-ens3.nmconnection")))
}

func TestConvertToCos_Remove_CPUManagerState(t *testing.T) {
	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)

	yipConfig, err := ConvertToCOS(conf)
	assert.NoError(t, err)

	assert.Contains(t, yipConfig.Stages["initramfs"][0].Commands, "rm -f /var/lib/kubelet/cpu_manager_state")
}

func TestOverwriteSSHDComponent_DisablePasswordAuth(t *testing.T) {
	conf := NewHarvesterConfig()
	conf.OS.SSHD.DisablePasswordAuth = true

	overwriteSSHDComponent(conf)

	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("mkdir -p %s", SSHConfigFolder))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'PasswordAuthentication no' > %s/%s", SSHConfigFolder, SSHPasswordConfigFile))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'KbdInteractiveAuthentication no' >> %s/%s", SSHConfigFolder, SSHPasswordConfigFile))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'UsePAM no' >> %s/%s", SSHConfigFolder, SSHPasswordConfigFile))
}

func TestOverwriteSSHDComponent_DisablePasswordAuth_NotSet(t *testing.T) {
	conf := NewHarvesterConfig()
	conf.OS.SSHD.DisablePasswordAuth = false

	overwriteSSHDComponent(conf)

	for _, cmd := range conf.OS.AfterInstallChrootCommands {
		assert.NotContains(t, cmd, SSHPasswordConfigFile)
	}
}

func TestOverwriteSSHDComponent_SFTP(t *testing.T) {
	conf := NewHarvesterConfig()
	conf.OS.SSHD.SFTP = true

	overwriteSSHDComponent(conf)

	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("mkdir -p %s", SSHConfigFolder))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'Subsystem\tsftp\t/usr/libexec/ssh/sftp-server' > %s/sftp.conf", SSHConfigFolder))
}

func TestOverwriteSSHDComponent_BothEnabled(t *testing.T) {
	conf := NewHarvesterConfig()
	conf.OS.SSHD.SFTP = true
	conf.OS.SSHD.DisablePasswordAuth = true

	overwriteSSHDComponent(conf)

	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("mkdir -p %s", SSHConfigFolder))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'PasswordAuthentication no' > %s/%s", SSHConfigFolder, SSHPasswordConfigFile))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'KbdInteractiveAuthentication no' >> %s/%s", SSHConfigFolder, SSHPasswordConfigFile))
	assert.Contains(t, conf.OS.AfterInstallChrootCommands, fmt.Sprintf("echo 'UsePAM no' >> %s/%s", SSHConfigFolder, SSHPasswordConfigFile))
}

func fileExists(fileName string) bool {
	_, err := os.Stat(fileName)
	return err == nil
}

func containsFile(files []yipSchema.File, fileName string) bool {
	for _, v := range files {
		if v.Path == fileName {
			return true
		}
	}
	return false
}

func containsDirectory(dirs []yipSchema.Directory, path string) bool {
	for _, d := range dirs {
		if d.Path == path {
			return true
		}
	}
	return false
}

func TestConvertToCOS_EnableIPv6(t *testing.T) {
	testCases := []struct {
		name  string
		check func(t *testing.T, initramfs yipSchema.Stage)
	}{
		{
			name: "sysctl directory present",
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				assert.True(t, containsDirectory(initramfs.Directories, "/etc/sysctl.d"),
					"initramfs.Directories should contain /etc/sysctl.d")
			},
		},
		{
			name: "drop-in file present",
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				assert.True(t, containsFile(initramfs.Files, "/etc/sysctl.d/zz-harvester-enable-ipv6.conf"),
					"initramfs.Files should contain /etc/sysctl.d/zz-harvester-enable-ipv6.conf")
			},
		},
		{
			name: "drop-in file content",
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				for _, f := range initramfs.Files {
					if f.Path == "/etc/sysctl.d/zz-harvester-enable-ipv6.conf" {
						assert.Contains(t, f.Content, SysctlDisableIPv6All+" = 0")
						assert.Contains(t, f.Content, SysctlDisableIPv6Default+" = 0")
						assert.Contains(t, f.Content, SysctlDisableIPv6Lo+" = 0")
						assert.Equal(t, uint32(0644), f.Permissions)
						return
					}
				}
				t.Error("drop-in file not found")
			},
		},
		{
			name: "sysctl map not nil",
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				assert.NotNil(t, initramfs.Sysctl)
			},
		},
		{
			name: "sysctl map keys",
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				assert.Equal(t, "0", initramfs.Sysctl[SysctlDisableIPv6All])
				assert.Equal(t, "0", initramfs.Sysctl[SysctlDisableIPv6Default])
				assert.Equal(t, "0", initramfs.Sysctl[SysctlDisableIPv6Lo])
			},
		},
	}

	conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
	assert.NoError(t, err)
	conf.Mode = ModeInstall
	// For all modes, IPv6 is driven by the IPFamilies slice set by the installer UI
	// (or config.yaml for PXE). Set dual-stack so IsIPv6Enabled() returns true.
	conf.Install.IPFamilies = []string{IPFamilyIPv4, IPFamilyIPv6}

	yipConfig, err := ConvertToCOS(conf)
	assert.NoError(t, err)

	initramfs := yipConfig.Stages["initramfs"][0]

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, initramfs)
		})
	}
}

func TestConvertToCOS_IPv4OnlySysctl(t *testing.T) {
	testCases := []struct {
		name       string
		ipFamilies []string
		check      func(t *testing.T, initramfs yipSchema.Stage)
	}{
		{
			name:       "explicit IPv4-only: drop-in file writes disable_ipv6=1",
			ipFamilies: []string{IPFamilyIPv4},
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				for _, f := range initramfs.Files {
					if f.Path == "/etc/sysctl.d/zz-harvester-enable-ipv6.conf" {
						assert.Contains(t, f.Content, SysctlDisableIPv6All+" = 1")
						assert.Contains(t, f.Content, SysctlDisableIPv6Default+" = 1")
						assert.Contains(t, f.Content, SysctlDisableIPv6Lo+" = 1")
						assert.Contains(t, f.Content, "IPv4-only install")
						return
					}
				}
				t.Error("drop-in file not found")
			},
		},
		{
			name:       "explicit IPv4-only: sysctl map writes disable_ipv6=1",
			ipFamilies: []string{IPFamilyIPv4},
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				assert.Equal(t, "1", initramfs.Sysctl[SysctlDisableIPv6All])
				assert.Equal(t, "1", initramfs.Sysctl[SysctlDisableIPv6Default])
				assert.Equal(t, "1", initramfs.Sysctl[SysctlDisableIPv6Lo])
			},
		},
		{
			name:       "empty IPFamilies (legacy config): treated as IPv4-only",
			ipFamilies: []string{},
			check: func(t *testing.T, initramfs yipSchema.Stage) {
				assert.Equal(t, "1", initramfs.Sysctl[SysctlDisableIPv6All])
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
			assert.NoError(t, err)
			conf.Mode = ModeInstall
			conf.Install.IPFamilies = tc.ipFamilies

			yipConfig, err := ConvertToCOS(conf)
			assert.NoError(t, err)

			initramfs := yipConfig.Stages["initramfs"][0]
			tc.check(t, initramfs)
		})
	}
}

func TestBootstrapTemplates_IPFamilyPolicy(t *testing.T) {
	testCases := []struct {
		name       string
		ipFamilies []string
		want       string
	}{
		{
			name:       "IPv4-only renders SingleStack",
			ipFamilies: []string{IPFamilyIPv4},
			want:       `ipFamilyPolicy: "SingleStack"`,
		},
		{
			name:       "unset IPFamilies renders SingleStack",
			ipFamilies: nil,
			want:       `ipFamilyPolicy: "SingleStack"`,
		},
		{
			name:       "IPv6-only renders SingleStack, not PreferDualStack (IPv4 Family First: IPv6-only is single-stack)",
			ipFamilies: []string{IPFamilyIPv6},
			want:       `ipFamilyPolicy: "SingleStack"`,
		},
		{
			name:       "dual-stack IPv4+IPv6 renders PreferDualStack",
			ipFamilies: []string{IPFamilyIPv4, IPFamilyIPv6},
			want:       `ipFamilyPolicy: "PreferDualStack"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
			assert.NoError(t, err)
			conf.Mode = ModeInstall
			conf.Install.IPFamilies = tc.ipFamilies

			// harvester/harvester-webhook Service and the rke2-ingress-nginx/
			// rke2-metrics-server ManagedCharts are patched from this template.
			harvesterYaml, err := render("rancherd-10-harvester.yaml", conf)
			assert.NoError(t, err)
			assert.Contains(t, harvesterYaml, tc.want)

			// harvester-cluster-repo Service is patched from this template.
			repoYaml, err := render("rancherd-21-harvester-cluster-repo.yaml", conf)
			assert.NoError(t, err)
			assert.Contains(t, repoYaml, tc.want)
		})
	}
}

// TestBootstrapTemplates_HelmChartConfigValues parses the valuesContent of
// every HelmChartConfig as YAML. yaml.v3 rejects duplicate mapping keys at any
// level, which Helm would otherwise accept silently, keeping only the last one.
func TestBootstrapTemplates_HelmChartConfigValues(t *testing.T) {
	testCases := []struct {
		name               string
		ipFamilies         []string
		wantIPFamilyPolicy string
	}{
		{
			name:               "IPv4-only",
			ipFamilies:         []string{IPFamilyIPv4},
			wantIPFamilyPolicy: "SingleStack",
		},
		{
			name:               "dual-stack IPv4+IPv6",
			ipFamilies:         []string{IPFamilyIPv4, IPFamilyIPv6},
			wantIPFamilyPolicy: "PreferDualStack",
		},
	}

	type helmChartConfigValues struct {
		Service struct {
			Spec map[string]string `yaml:"spec"`
		} `yaml:"service"`
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conf, err := LoadHarvesterConfig(util.LoadFixture(t, "harvester-config.yaml"))
			assert.NoError(t, err)
			conf.Mode = ModeInstall
			conf.Install.IPFamilies = tc.ipFamilies

			rendered, err := render("rancherd-10-harvester.yaml", conf)
			assert.NoError(t, err)

			var bootstrap struct {
				Resources []struct {
					Kind     string `yaml:"kind"`
					Metadata struct {
						Name string `yaml:"name"`
					} `yaml:"metadata"`
					Spec struct {
						ValuesContent string `yaml:"valuesContent"`
					} `yaml:"spec"`
				} `yaml:"resources"`
			}
			assert.NoError(t, yaml.Unmarshal([]byte(rendered), &bootstrap))

			values := map[string]helmChartConfigValues{}
			for _, res := range bootstrap.Resources {
				if res.Kind != "HelmChartConfig" {
					continue
				}
				// Decode into a generic map first: a typed decode skips
				// undeclared keys without checking them for duplicates.
				var generic map[string]interface{}
				assert.NoError(t, yaml.Unmarshal([]byte(res.Spec.ValuesContent), &generic),
					"invalid valuesContent in HelmChartConfig %s", res.Metadata.Name)

				var v helmChartConfigValues
				assert.NoError(t, yaml.Unmarshal([]byte(res.Spec.ValuesContent), &v),
					"invalid valuesContent in HelmChartConfig %s", res.Metadata.Name)
				values[res.Metadata.Name] = v
			}

			traefik, ok := values["rke2-traefik"]
			if assert.True(t, ok, "HelmChartConfig rke2-traefik not found") {
				assert.Equal(t, "LoadBalancer", traefik.Service.Spec["type"])
				assert.Equal(t, tc.wantIPFamilyPolicy, traefik.Service.Spec["ipFamilyPolicy"])
			}
		})
	}
}

func TestSkipLonghornDefaultDiskSkipsLonghornStorageClasses(t *testing.T) {
	config := &HarvesterConfig{Install: Install{SkipLonghornDefaultDisk: true}}

	setConfigDefaultValues(config)

	assert.True(t, config.Harvester.StorageClass.SkipLonghornStorageClasses)
}

func TestSkipLonghornDefaultDiskDisablesLonghornStorageClass(t *testing.T) {
	config := &HarvesterConfig{Install: Install{SkipLonghornDefaultDisk: true}}

	setConfigDefaultValues(config)
	content, err := render("rancherd-10-harvester.yaml", config)

	assert.NoError(t, err)
	assert.Contains(t, content, "persistence:\n          createStorageClass: false")
}

func TestSkipLonghornDefaultDiskClearsCDIScratchStorageClass(t *testing.T) {
	config := &HarvesterConfig{Install: Install{SkipLonghornDefaultDisk: true}}

	setConfigDefaultValues(config)
	content, err := render("rancherd-10-harvester.yaml", config)

	assert.NoError(t, err)
	assert.Contains(t, content, "scratchSpaceStorageClass: \"\"")
}

func TestSkipLonghornDefaultDiskLabelRendersIntoRKE2Config(t *testing.T) {
	// The VMI mutator defaults the image backend to CDI when a management node carries this label.
	config := &HarvesterConfig{
		Install: Install{SkipLonghornDefaultDisk: true},
		OS:      OS{Labels: map[string]string{"node.longhorn.io/create-default-disk": "false"}},
	}

	for _, template := range []string{"rke2-90-harvester-server.yaml", "rke2-90-harvester-agent.yaml"} {
		t.Run(template, func(t *testing.T) {
			content, err := render(template, config)

			assert.NoError(t, err)
			assert.Contains(t, content, `"node-labels=node.longhorn.io/create-default-disk=false"`)
		})
	}
}

func TestNonSkipDoesNotSetCDIScratchStorageClass(t *testing.T) {
	content, err := render("rancherd-10-harvester.yaml", &HarvesterConfig{})

	assert.NoError(t, err)
	assert.NotContains(t, content, "scratchSpaceStorageClass")
}

func TestHarvesterChartEnablesLabeledDefaultLonghornDisks(t *testing.T) {
	content, err := render("rancherd-10-harvester.yaml", &HarvesterConfig{})

	assert.NoError(t, err)
	assert.Contains(t, content, "createDefaultDiskLabeledNodes: true")
	assert.NotContains(t, content, "createStorageClass: false")
}

func TestSkipLonghornDefaultDiskRequiresLabelForDefaultLonghornDisks(t *testing.T) {
	content, err := render("rancherd-10-harvester.yaml", &HarvesterConfig{
		Install: Install{SkipLonghornDefaultDisk: true},
	})

	assert.NoError(t, err)
	assert.Contains(t, content, "createDefaultDiskLabeledNodes: true")
}

// qemu-pr-helper (virt-handler) drops capabilities and must traverse /etc/multipath
// to read prkeys for SCSI-3 persistent reservations on multipath devices.
func TestDisableLonghornMultipathing_DirectoryIsTraversable(t *testing.T) {
	stage := yipSchema.Stage{}
	disableLonghornMultipathing(&stage)

	for _, dir := range stage.Directories {
		if dir.Path == "/etc/multipath/conf.d" {
			assert.Equal(t, uint32(0755), dir.Permissions)
			return
		}
	}
	t.Fatal("expected /etc/multipath/conf.d in the stage directories")
}
