package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const defaultDataMount = "/var/lib/harvester/defaultdisk"

type installVolume struct {
	Path   string `json:"kname"`
	Parent string `json:"pkname"`
	Type   string `json:"type"`
	UUID   string `json:"uuid"`
	Label  string `json:"label"`
	Dev    string `json:"maj:min"`
}

func (v installVolume) wholeDisk() bool {
	return v.Type == "disk"
}

type installVolumes []installVolume

func (vols installVolumes) unique(description string, match func(installVolume) bool) (installVolume, error) {
	var found installVolume
	for _, v := range vols {
		if !match(v) {
			continue
		}
		if found.Path != "" && found.Dev != v.Dev {
			return installVolume{}, fmt.Errorf("ambiguous %s: %s and %s", description, found.Path, v.Path)
		}
		found = v
	}
	if found.Path == "" {
		return found, fmt.Errorf("cannot find %s", description)
	}
	return found, nil
}

func inspectInstallVolumes(ctx context.Context, paths ...string) (installVolumes, error) {
	args := []string{"--json", "--list", "--paths", "--output", "KNAME,PKNAME,TYPE,UUID,LABEL,MAJ:MIN", "--"}
	b, err := exec.CommandContext(ctx, "lsblk", append(args, paths...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("lsblk %v: %w", paths, err)
	}
	var inventory struct {
		Volumes installVolumes `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &inventory); err != nil {
		return nil, err
	}
	return inventory.Volumes, nil
}

// Match exact mountpoints by device number, not by label or /dev alias. An
// unmounted data directory must not accidentally match its enclosing rootfs.
func installMounts(ctx context.Context) (map[string]string, error) {
	b, err := exec.CommandContext(ctx, "findmnt", "--raw", "--noheadings", "--output", "TARGET,MAJ:MIN").Output()
	if err != nil {
		return nil, fmt.Errorf("read mount table: %w", err)
	}
	mounts := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			mounts[f[0]] = f[1]
		}
	}
	return mounts, nil
}

func (vols installVolumes) selectedDisk(path string) (installVolume, error) {
	return vols.unique("installation disk "+path, func(v installVolume) bool { return v.Path == path && v.wholeDisk() })
}

func (vols installVolumes) partition(disk, label string) (installVolume, error) {
	return vols.unique(label+" partition on "+disk, func(v installVolume) bool {
		return v.Parent == disk && v.Type == "part" && v.Label == label
	})
}

// RecordInstallDisks runs after mkfs and before the installer copies the config
// into the target OEM mount. Never search unrelated disks for filesystem labels.
func RecordInstallDisks(ctx context.Context, path, oemMount string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, err := LoadHarvesterConfig(b)
	if err != nil {
		return err
	}
	if cfg.Mode != ModeInstall {
		return fmt.Errorf("expected binaries-only install config, got mode %q", cfg.Mode)
	}
	osPath, err := filepath.EvalSymlinks(cfg.Device)
	if err != nil {
		return err
	}
	paths := []string{osPath}
	if cfg.DataDisk != "" && !cfg.SkipLonghornDefaultDisk {
		dataPath, err := filepath.EvalSymlinks(cfg.DataDisk)
		if err != nil {
			return err
		}
		paths = append(paths, dataPath)
	}
	vols, err := inspectInstallVolumes(ctx, paths...)
	if err != nil {
		return err
	}
	mounts, err := installMounts(ctx)
	if err != nil {
		return err
	}
	fields, err := vols.capture(paths, mounts[oemMount])
	if err != nil {
		return err
	}
	return updateInstallFields(path, fields)
}

func (vols installVolumes) capture(paths []string, mountedOEM string) (map[string]string, error) {
	osDisk, err := vols.selectedDisk(paths[0])
	if err != nil {
		return nil, err
	}
	oem, err := vols.partition(osDisk.Path, "COS_OEM")
	if err != nil {
		return nil, err
	}
	if oem.UUID == "" || mountedOEM == "" || oem.Dev != mountedOEM {
		return nil, fmt.Errorf("selected OEM partition %s (UUID=%q, device=%s) does not have a UUID or is not the mounted OEM device %q", oem.Path, oem.UUID, oem.Dev, mountedOEM)
	}
	fields := map[string]string{"oemFsUUID": oem.UUID, "dataFsUUID": ""}
	if len(paths) == 2 {
		data, err := vols.selectedDisk(paths[1])
		if err != nil {
			return nil, err
		}
		if data.Dev == osDisk.Dev || data.Label != "HARV_LH_DEFAULT" || data.UUID == "" || data.UUID == oem.UUID {
			return nil, fmt.Errorf("invalid separate data filesystem on %s (label=%q, UUID=%q)", data.Path, data.Label, data.UUID)
		}
		fields["dataFsUUID"] = data.UUID
	}
	return fields, nil
}

func (vols installVolumes) byUUID(uuid string) (installVolume, error) {
	return vols.unique("filesystem UUID "+uuid, func(v installVolume) bool { return v.UUID == uuid })
}

func (vols installVolumes) resolve(cfg *HarvesterConfig, mounts map[string]string) (string, string, error) {
	if cfg.OEMFsUUID == "" || (!cfg.SkipLonghornDefaultDisk && (cfg.DataDisk == "") != (cfg.DataFsUUID == "")) {
		return "", "", fmt.Errorf("incomplete installed disk identity: OEM UUID=%q, data disk=%q, data UUID=%q", cfg.OEMFsUUID, cfg.DataDisk, cfg.DataFsUUID)
	}
	oem, err := vols.byUUID(cfg.OEMFsUUID)
	if err != nil {
		return "", "", err
	}
	if oem.Type != "part" || oem.Label != "COS_OEM" || mounts["/oem"] == "" || oem.Dev != mounts["/oem"] {
		return "", "", fmt.Errorf("OEM UUID %s (%s) does not match the mounted OEM partition", oem.UUID, oem.Path)
	}
	osDisk, err := vols.selectedDisk(oem.Parent)
	if err != nil {
		return "", "", err
	}
	if cfg.SkipLonghornDefaultDisk {
		// No default data volume was provisioned. Only reconcile the OS disk.
		return osDisk.Path, cfg.DataDisk, nil
	}
	var data installVolume
	var dataPath string
	if cfg.DataFsUUID != "" {
		data, err = vols.byUUID(cfg.DataFsUUID)
		if err == nil && (!data.wholeDisk() || data.Dev == osDisk.Dev || data.Label != "HARV_LH_DEFAULT") {
			return "", "", fmt.Errorf("data UUID %s (%s) is not a separate Longhorn disk", data.UUID, data.Path)
		}
		dataPath = data.Path
	} else if cfg.ShouldMountDataPartition() {
		data, err = vols.partition(osDisk.Path, "HARV_LH_DEFAULT")
	}
	if err != nil {
		return "", "", err
	}
	if mounted := mounts[defaultDataMount]; data.Path != "" && mounted != "" && mounted != data.Dev {
		return "", "", fmt.Errorf("%s does not come from expected Longhorn volume %s", defaultDataMount, data.Path)
	}
	return osDisk.Path, dataPath, nil
}

// ReconcileInstallDisks runs before the configuration UI. Legacy installations
// have neither UUID; leave them on the existing validation path.
func ReconcileInstallDisks(ctx context.Context, path string, cfg *HarvesterConfig) error {
	if cfg.OEMFsUUID == "" && cfg.DataFsUUID == "" {
		return nil
	}
	vols, err := inspectInstallVolumes(ctx)
	if err != nil {
		return err
	}
	mounts, err := installMounts(ctx)
	if err != nil {
		return err
	}
	return vols.reconcile(path, cfg, mounts)
}

func (vols installVolumes) reconcile(path string, cfg *HarvesterConfig, mounts map[string]string) error {
	device, data, err := vols.resolve(cfg, mounts)
	if err != nil || (device == cfg.Device && data == cfg.DataDisk) {
		return err
	}
	fields := map[string]string{"device": device}
	if data != cfg.DataDisk {
		fields["dataDisk"] = data
	}
	if err := updateInstallFields(path, fields); err != nil {
		return err
	}
	cfg.Device, cfg.DataDisk = device, data
	return nil
}

// Patch the YAML document rather than re-serializing HarvesterConfig: OEM files
// may contain vendor extensions or older spellings not in the Go schema.
func updateInstallFields(path string, fields map[string]string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("expected config mapping in %s", path)
	}
	root := doc.Content[0]
	var install *yaml.Node
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "install" {
			install = root.Content[i+1]
		}
	}
	if install == nil || install.Kind != yaml.MappingNode {
		return fmt.Errorf("missing install mapping in %s", path)
	}
	for key, value := range fields {
		var target *yaml.Node
		targetIdx := -1
		for i := 0; i < len(install.Content); i += 2 {
			if strings.EqualFold(strings.ReplaceAll(install.Content[i].Value, "_", ""), key) {
				if target != nil {
					return fmt.Errorf("ambiguous install.%s in %s", key, path)
				}
				target = install.Content[i+1]
				targetIdx = i
			}
		}
		if target != nil && target.Kind != yaml.ScalarNode {
			return fmt.Errorf("expected scalar install.%s in %s", key, path)
		}
		if value == "" {
			if targetIdx >= 0 {
				install.Content = append(install.Content[:targetIdx], install.Content[targetIdx+2:]...)
			}
			continue
		}
		if target == nil {
			target = &yaml.Node{Kind: yaml.ScalarNode}
			install.Content = append(install.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, target)
		}
		target.Tag, target.Value = "!!str", value
	}
	b, err = yaml.Marshal(&doc)
	if err != nil {
		return err
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".install-disks-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck
	if _, err = f.Write(b); err == nil {
		err = f.Chmod(st.Mode().Perm())
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
