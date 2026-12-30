package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func testVolumes() installVolumes {
	return installVolumes{
		{Path: "/dev/sda", Type: "disk", Dev: "8:0"},
		{Path: "/dev/sda2", Parent: "/dev/sda", Type: "part", Dev: "8:2", Label: "COS_OEM", UUID: "oem-uuid"},
		{Path: "/dev/sdc", Type: "disk", Dev: "8:32", Label: "HARV_LH_DEFAULT", UUID: "data-uuid"},
		{Path: "/dev/sdb", Type: "disk", Dev: "8:16"}, // unrelated disk occupying the old OS path
	}
}

func TestCaptureInstallVolumes(t *testing.T) {
	vols := testVolumes()
	vols = append(vols, installVolume{Path: "/dev/sdb2", Parent: "/dev/sdb", Label: "COS_OEM", UUID: "other", Dev: "8:18", Type: "part"})
	fields, err := vols.capture([]string{"/dev/sda"}, "8:2")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"oemFsUUID": "oem-uuid", "dataFsUUID": ""}, fields)
	fields, err = vols.capture([]string{"/dev/sda", "/dev/sdc"}, "8:2")
	require.NoError(t, err)
	require.Equal(t, "data-uuid", fields["dataFsUUID"])
	_, err = vols.capture([]string{"/dev/sda"}, "8:18")
	require.Error(t, err)
	_, err = vols.capture([]string{"/dev/sda", "/dev/sda"}, "8:2")
	require.Error(t, err)
}

func TestReconcileBeforeUI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harvester.config")
	original := []byte("install:\n  mode: install\n  device: /dev/sdb\n  data_disk: /dev/sda\n  vendor: keep # retained\n")
	require.NoError(t, os.WriteFile(path, original, 0640))
	vols := testVolumes()
	fields, err := vols.capture([]string{"/dev/sda", "/dev/sdc"}, "8:2")
	require.NoError(t, err)
	require.NoError(t, updateInstallFields(path, fields))
	load := func() (*HarvesterConfig, string) {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		cfg, err := LoadHarvesterConfig(b)
		require.NoError(t, err)
		return cfg, string(b)
	}
	cfg, before := load()
	require.Equal(t, "oem-uuid", cfg.OEMFsUUID)
	require.Equal(t, "data-uuid", cfg.DataFsUUID)
	mounts := map[string]string{"/oem": "8:2", defaultDataMount: "8:32"}
	clone := append(testVolumes(), installVolume{Path: "/dev/sdd", Type: "disk", Dev: "8:48", UUID: "data-uuid"})
	require.ErrorContains(t, clone.reconcile(path, cfg, mounts), "ambiguous")
	_, after := load()
	require.Equal(t, before, after)
	require.Equal(t, "/dev/sdb", cfg.Device)
	require.Equal(t, "/dev/sda", cfg.DataDisk)
	require.Error(t, vols.reconcile(path+".missing", cfg, mounts))
	require.Equal(t, "/dev/sdb", cfg.Device)
	require.NoError(t, vols.reconcile(path, cfg, mounts))
	require.Equal(t, "/dev/sda", cfg.Device)
	require.Equal(t, "/dev/sdc", cfg.DataDisk)
	reloaded, after := load()
	require.Equal(t, cfg, reloaded)
	require.Contains(t, after, "vendor: keep # retained")
	require.Contains(t, after, "data_disk: /dev/sdc")
	ui, err := PrintInstall(*cfg)
	require.NoError(t, err)
	require.Contains(t, string(ui), "device: /dev/sda")
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0640), st.Mode().Perm())
	require.NoError(t, vols.reconcile(path, cfg, mounts))
	st2, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(st, st2), "no rewrite when paths already match")
}

func TestResolveSharedDisk(t *testing.T) {
	cfg := &HarvesterConfig{Install: Install{Device: "/dev/sdb", OEMFsUUID: "u"}}
	vols := installVolumes{
		{Path: "/dev/sda", Type: "disk", Dev: "8:0"},
		{Path: "/dev/sda2", Parent: "/dev/sda", Type: "part", Dev: "8:2", UUID: "u", Label: "COS_OEM"},
		{Path: "/dev/sda6", Parent: "/dev/sda", Type: "part", Dev: "8:6", Label: "HARV_LH_DEFAULT"},
	}
	mounts := map[string]string{"/oem": "8:2", defaultDataMount: "8:6"}
	device, data, err := vols.resolve(cfg, mounts)
	require.NoError(t, err)
	require.Equal(t, "/dev/sda", device)
	require.Empty(t, data)
	_, _, err = vols[:2].resolve(cfg, mounts)
	require.Error(t, err)
	cfg.Role = RoleWitness
	_, _, err = vols[:2].resolve(cfg, map[string]string{"/oem": "8:2"})
	require.NoError(t, err)
}

func TestResolveRefusesConflictingIdentity(t *testing.T) {
	base := Install{Device: "/dev/sdb", OEMFsUUID: "oem-uuid", DataDisk: "/dev/sda", DataFsUUID: "data-uuid"}
	for _, tc := range []struct{ name, oem, data, oemMount, dataMount string }{
		{"missing OS", "absent", "data-uuid", "8:2", ""},
		{"missing data", "oem-uuid", "absent", "8:2", ""},
		{"partial record", "oem-uuid", "", "8:2", ""},
		{"wrong OEM mount", "oem-uuid", "data-uuid", "8:18", ""},
		{"absent OEM mount", "oem-uuid", "data-uuid", "", ""},
		{"wrong data mount", "oem-uuid", "data-uuid", "8:2", "8:16"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &HarvesterConfig{Install: base}
			cfg.OEMFsUUID, cfg.DataFsUUID = tc.oem, tc.data
			_, _, err := testVolumes().resolve(cfg, map[string]string{"/oem": tc.oemMount, defaultDataMount: tc.dataMount})
			require.Error(t, err)
		})
	}
	require.NoError(t, ReconcileInstallDisks(context.Background(), "/nonexistent", NewHarvesterConfig()))
}

// Exercise both entry points without requiring block devices or mounting anything.
// Recording must limit lsblk to the selected disk; only reconciliation enumerates globally.
func TestInstalledDiskLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name string
		skip bool
	}{
		{"shared disk", false},
		{"skip Longhorn default disk", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testInstalledDiskLifecycle(t, tc.skip) })
	}
}

func testInstalledDiskLifecycle(t *testing.T, skip bool) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "harvester.config")
	selected := filepath.Join(dir, "sdb")
	require.NoError(t, os.WriteFile(selected, nil, 0600))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("SELECTED", selected)
	extraConfig := "  dataFsUUID: stale-data-uuid\n"
	dataVolume := `,{"kname":"/dev/sda6","pkname":"/dev/sda","type":"part","maj:min":"8:6","label":"HARV_LH_DEFAULT"}`
	dataMount := defaultDataMount + " 8:6"
	if skip {
		extraConfig = "  skipLonghornDefaultDisk: true\n"
		dataVolume, dataMount = "", ""
	}
	t.Setenv("DATA_VOLUME", dataVolume)
	t.Setenv("DATA_MOUNT", dataMount)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lsblk"), []byte(`#!/bin/sh
case "$*" in
  *"-- $SELECTED") disk=$SELECTED ;;
  *"--") disk=/dev/sda ;;
  *) exit 2 ;;
esac
printf '{"blockdevices":[{"kname":"%s","type":"disk","maj:min":"8:0"},{"kname":"%s2","pkname":"%s","type":"part","maj:min":"8:2","label":"COS_OEM","uuid":"oem-uuid"}%s]}' "$disk" "$disk" "$disk" "$DATA_VOLUME"
`), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "findmnt"), []byte("#!/bin/sh\nprintf '/target/oem 8:2\\n/oem 8:2\\n%s\\n' \"$DATA_MOUNT\"\n"), 0700))
	require.NoError(t, os.WriteFile(path, []byte("install:\n  mode: install\n  device: "+selected+"\n"+extraConfig), 0600))
	err := RecordInstallDisks(context.Background(), path, "/target/oem")
	require.NoError(t, err)
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	cfg, err := LoadHarvesterConfig(b)
	require.NoError(t, err)
	require.Equal(t, "oem-uuid", cfg.OEMFsUUID)
	require.Equal(t, skip, cfg.SkipLonghornDefaultDisk)
	require.Empty(t, cfg.DataFsUUID)
	require.NotContains(t, string(b), "dataFsUUID")
	require.NoError(t, ReconcileInstallDisks(context.Background(), path, cfg))
	require.Equal(t, "/dev/sda", cfg.Device)
	require.Empty(t, cfg.DataDisk)
	b, err = os.ReadFile(path)
	require.NoError(t, err)
	reloaded, err := LoadHarvesterConfig(b)
	require.NoError(t, err)
	require.Equal(t, cfg, reloaded)
}
