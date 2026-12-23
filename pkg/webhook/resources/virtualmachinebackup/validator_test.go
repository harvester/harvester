package virtualmachinebackup

import (
	"fmt"
	"strings"
	"testing"

	longhornv1beta2 "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	"github.com/rancher/wrangler/v3/pkg/generic"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	cdicommon "kubevirt.io/containerized-data-importer/pkg/controller/common"

	"github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/backup/common"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	backuputil "github.com/harvester/harvester/pkg/util/backup"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	werror "github.com/harvester/harvester/pkg/webhook/error"
)

func TestCreateRecoveredBackup(t *testing.T) {
	const target = `{"type":"s3","bucketName":"backups","thirdPartyBackupEnabled":true}`
	for _, engine := range []struct {
		backupType v1beta1.BackupType
		requiresLH bool
	}{
		{backupType: v1beta1.Backup, requiresLH: true},
		{backupType: v1beta1.Snapshot, requiresLH: true},
		{backupType: v1beta1.Restic},
		{backupType: v1beta1.Kopia},
	} {
		for _, tt := range []struct {
			name       string
			backupName *string
		}{
			{name: "missing Longhorn backup name"},
			{name: "empty Longhorn backup name", backupName: ptr.To("")},
			{name: "valid Longhorn backup name", backupName: ptr.To("lh-backup")},
		} {
			t.Run(fmt.Sprintf("%s/%s", engine.backupType, tt.name), func(t *testing.T) {
				validator := gateValidator(target)
				vmb := newVMBackup("default", "removed-vm", engine.backupType)
				vmb.Status.SourceSpec = &v1beta1.VirtualMachineSourceSpec{}
				vmb.Status.VolumeBackups = []v1beta1.VolumeBackup{{
					Name:               ptr.To("volume-backup"),
					LonghornBackupName: tt.backupName,
				}}

				err := validator.Create(nil, vmb)
				if engine.requiresLH && (tt.backupName == nil || *tt.backupName == "") {
					require.ErrorContains(t, err, "not from LH")
					return
				}
				require.NoError(t, err)
			})
		}
	}
}

func TestCreateSourceVolumes(t *testing.T) {
	for _, backupType := range []v1beta1.BackupType{
		v1beta1.Backup, v1beta1.Snapshot, v1beta1.Restic, v1beta1.Kopia,
	} {
		for _, tt := range []struct {
			name    string
			volumes []kubevirtv1.Volume
			dvPhase *cdiv1.DataVolumePhase
			wantErr string
		}{
			{name: "PVC only", volumes: []kubevirtv1.Volume{pvcVolume("test-pvc")}},
			{name: "populated dataVolume", volumes: []kubevirtv1.Volume{dataVolume("test-dv")}, dvPhase: ptr.To(cdiv1.Succeeded)},
			{name: "removed DataVolume object", volumes: []kubevirtv1.Volume{dataVolume("test-dv")}},
			{
				name:    "mixed",
				volumes: []kubevirtv1.Volume{pvcVolume("test-pvc"), dataVolume("test-dv")},
				dvPhase: ptr.To(cdiv1.Succeeded),
			},
			{
				name:    "import in progress",
				volumes: []kubevirtv1.Volume{pvcVolume("test-pvc"), dataVolume("test-dv")},
				dvPhase: ptr.To(cdiv1.ImportInProgress),
				wantErr: `DataVolume default/test-dv of VM test-vm is not ready, current phase: "ImportInProgress"`,
			},
			{
				name:    "import in progress, referenced as PVC",
				volumes: []kubevirtv1.Volume{pvcVolume("test-dv")},
				dvPhase: ptr.To(cdiv1.ImportInProgress),
				wantErr: `DataVolume default/test-dv of VM test-vm is not ready, current phase: "ImportInProgress"`,
			},
			{
				name:    "populated dataVolume, referenced as PVC",
				volumes: []kubevirtv1.Volume{pvcVolume("test-dv")},
				dvPhase: ptr.To(cdiv1.Succeeded),
			},
			{name: "removed DataVolume object, referenced as PVC", volumes: []kubevirtv1.Volume{pvcVolume("test-dv")}},
			{
				name:    "missing dataVolume PVC",
				volumes: []kubevirtv1.Volume{dataVolume("missing-dv")},
				wantErr: "failed to get PVC default/missing-dv",
			},
			{name: "no volumes", wantErr: "has no persistentVolumeClaim or dataVolume volumes"},
		} {
			t.Run(fmt.Sprintf("%s/%s", backupType, tt.name), func(t *testing.T) {
				validator := gateValidator(`{"type":"s3","bucketName":"backups","thirdPartyBackupEnabled":true}`)
				vm := newVM("default", "test-vm")
				vm.Spec.Template.Spec.Volumes = tt.volumes
				dvPVC := newPVCWithMode("default", "test-dv", "dv-pv", "other", ptr.To(corev1.PersistentVolumeBlock))
				dvPVC.Annotations = map[string]string{cdicommon.AnnCreatedForDataVolume: "dv-uid"}
				objects := []runtime.Object{
					vm,
					newStorageClass("other", "example.com/csi"),
					newPVCWithMode("default", "test-pvc", "test-pv", "other", ptr.To(corev1.PersistentVolumeBlock)),
					dvPVC,
				}
				if tt.dvPhase != nil {
					validator.dvCache = dataVolumeCache{"default/test-dv": *tt.dvPhase}
				}
				clientset := fake.NewSimpleClientset(objects...)
				validator.vms = fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines)
				validator.pvcCache = fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims)
				validator.scCache = fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses)

				err := validator.Create(nil, newVMBackup("default", "test-vm", backupType))
				if tt.wantErr == "" {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, tt.wantErr)
				var admitErr werror.AdmitError
				require.ErrorAs(t, err, &admitErr)
				require.Equal(t, fieldSourceName, admitErr.AsResult().Details.Causes[0].Field)
			})
		}
	}
}

// dataVolumeCache maps the namespaced name of a DataVolume to its phase. The
// generated fake client cannot be used because it ignores the namespace.
type dataVolumeCache map[string]cdiv1.DataVolumePhase

func (c dataVolumeCache) Get(namespace, name string) (*cdiv1.DataVolume, error) {
	phase, ok := c[namespace+"/"+name]
	if !ok {
		return nil, apierrors.NewNotFound(cdiv1.Resource("datavolumes"), name)
	}
	return &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status:     cdiv1.DataVolumeStatus{Phase: phase},
	}, nil
}

func (dataVolumeCache) List(string, labels.Selector) ([]*cdiv1.DataVolume, error) {
	panic("not implemented")
}

func (dataVolumeCache) AddIndexer(string, generic.Indexer[*cdiv1.DataVolume]) {
	panic("not implemented")
}

func (dataVolumeCache) GetByIndex(string, string) ([]*cdiv1.DataVolume, error) {
	panic("not implemented")
}

func pvcVolume(name string) kubevirtv1.Volume {
	return newVM("default", "test-vm", name).Spec.Template.Spec.Volumes[0]
}

func dataVolume(name string) kubevirtv1.Volume {
	return kubevirtv1.Volume{
		Name:         "data",
		VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: name}},
	}
}

func TestCreateWithLonghornV2Volumes(t *testing.T) {
	const namespace = "default"
	for _, backupType := range []v1beta1.BackupType{
		v1beta1.Backup, v1beta1.Restic, v1beta1.Kopia, v1beta1.Snapshot,
	} {
		for _, tt := range []struct {
			name     string
			pvcNames []string
		}{
			{name: "Longhorn v2 only", pvcNames: []string{"longhorn-pvc"}},
			{name: "mixed CSI volumes", pvcNames: []string{"other-pvc", "longhorn-pvc"}},
		} {
			t.Run(fmt.Sprintf("%s/%s", backupType, tt.name), func(t *testing.T) {
				clientset := fake.NewSimpleClientset(
					newVM(namespace, "test-vm", tt.pvcNames...),
					newCSIDriverConfigSetting(),
					newPVCWithMode(namespace, "longhorn-pvc", "longhorn-pv", "longhorn",
						ptr.To(corev1.PersistentVolumeBlock)),
					newPVCWithMode(namespace, "other-pvc", "other-pv", "other",
						ptr.To(corev1.PersistentVolumeBlock)),
					newStorageClass("longhorn", util.CSIProvisionerLonghorn),
					newStorageClass("other", "example.com/csi"),
					newLonghornVolume("longhorn-pv", longhornv1beta2.DataEngineTypeV2),
					&v1beta1.Setting{
						ObjectMeta: metav1.ObjectMeta{Name: settings.BackupTargetSettingName},
						Value:      `{"type":"s3","bucketName":"backups","thirdPartyBackupEnabled":true}`,
					},
				)
				validator := &virtualMachineBackupValidator{
					vms:                fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
					setting:            fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
					pvcCache:           fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
					volumeCache:        fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
					scCache:            fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
					resourceQuotaCache: absentQuotaCache{},
					vmimCache:          emptyMigrationCache{},
					vmbr:               common.NewVMBackupReader(),
				}

				err := validator.Create(nil, newVMBackup(namespace, "test-vm", backupType))
				if backupType == v1beta1.Snapshot {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "contains Longhorn v2 volume longhorn-pv")
				require.ErrorContains(t, err, "only local snapshots are supported")
			})
		}
	}
}

func TestCheckBackupVolumesLonghornV2(t *testing.T) {
	const (
		namespace = "default"
		vmName    = "test-vm"
		pvcName   = "test-pvc"
		pvName    = "pvc-123"
	)

	longhornSC := "longhorn"
	otherSC := "other"

	tests := []struct {
		name        string
		backupType  v1beta1.BackupType
		objects     []runtime.Object
		wantErr     bool
		errContains string
	}{
		{
			name:       "native backup rejects Longhorn v2 volume",
			backupType: v1beta1.Backup,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume(pvName, longhornv1beta2.DataEngineTypeV2),
			},
			wantErr:     true,
			errContains: "contains Longhorn v2 volume",
		},
		{
			name:       "allows snapshot of Longhorn v2 volume",
			backupType: v1beta1.Snapshot,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume(pvName, longhornv1beta2.DataEngineTypeV2),
			},
		},
		{
			name:       "native backup allows Longhorn v1 volume",
			backupType: v1beta1.Backup,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume(pvName, longhornv1beta2.DataEngineTypeV1),
			},
		},
		{
			name:       "allows snapshot of Longhorn v1 volume",
			backupType: v1beta1.Snapshot,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume(pvName, longhornv1beta2.DataEngineTypeV1),
			},
		},
		{
			name:       "rejects backup of unbound Longhorn PVC",
			backupType: v1beta1.Backup,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, "", longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
			},
			wantErr:     true,
			errContains: "is not bound",
		},
		{
			name:       "allows snapshot of unbound Longhorn PVC",
			backupType: v1beta1.Snapshot,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, "", longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
			},
		},
		{
			name:       "native backup ignores non-Longhorn volume",
			backupType: v1beta1.Backup,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, otherSC),
				newStorageClass(otherSC, "example.com/csi"),
			},
		},
		{
			name:       "restic backup rejects Longhorn v2 volume",
			backupType: v1beta1.Restic,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume(pvName, longhornv1beta2.DataEngineTypeV2),
			},
			wantErr:     true,
			errContains: "contains Longhorn v2 volume",
		},
		{
			name:       "kopia backup rejects Longhorn v2 volume",
			backupType: v1beta1.Kopia,
			objects: []runtime.Object{
				newCSIDriverConfigSetting(),
				newPVC(namespace, pvcName, pvName, longhornSC),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume(pvName, longhornv1beta2.DataEngineTypeV2),
			},
			wantErr:     true,
			errContains: "contains Longhorn v2 volume",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tt.objects...)
			validator := &virtualMachineBackupValidator{
				setting:     fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
				pvcCache:    fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
				volumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
				scCache:     fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
				vmbr:        common.NewVMBackupReader(),
			}

			err := validator.checkBackupVolumes(
				newVM(namespace, vmName, pvcName),
				tt.backupType,
			)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("expected error to contain %q, got %q", tt.errContains, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}

func TestCheckBackupVolumesModes(t *testing.T) {
	const (
		namespace  = "default"
		vmName     = "test-vm"
		longhornSC = "longhorn"
		lvmSC      = "lvm"
	)

	blockMode := corev1.PersistentVolumeBlock
	filesystemMode := corev1.PersistentVolumeFilesystem

	tests := []struct {
		name        string
		backupType  v1beta1.BackupType
		pvcNames    []string
		objects     []runtime.Object
		wantErr     bool
		errContains string
	}{
		{
			name:       "restic rejects filesystem volume",
			backupType: v1beta1.Restic,
			pvcNames:   []string{"lvm-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "lvm-pvc", "lvm-pv", lvmSC, &filesystemMode),
				newStorageClass(lvmSC, util.CSIProvisionerLVM),
			},
			wantErr:     true,
			errContains: "requires Block volume mode",
		},
		{
			name:       "kopia rejects default filesystem volume",
			backupType: v1beta1.Kopia,
			pvcNames:   []string{"lvm-pvc"},
			objects: []runtime.Object{
				newPVC(namespace, "lvm-pvc", "lvm-pv", lvmSC),
				newStorageClass(lvmSC, util.CSIProvisionerLVM),
			},
			wantErr:     true,
			errContains: "uses Filesystem",
		},
		{
			name:       "restic rejects Longhorn v1 volume",
			backupType: v1beta1.Restic,
			pvcNames:   []string{"longhorn-v1-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "longhorn-v1-pvc", "longhorn-v1-pv", longhornSC, &blockMode),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume("longhorn-v1-pv", longhornv1beta2.DataEngineTypeV1),
			},
			wantErr:     true,
			errContains: "Longhorn v1 PVC default/longhorn-v1-pvc is not supported",
		},
		{
			name:       "kopia rejects Longhorn v1 among other volumes",
			backupType: v1beta1.Kopia,
			pvcNames:   []string{"lvm-pvc", "longhorn-v1-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "longhorn-v1-pvc", "longhorn-v1-pv", longhornSC, &blockMode),
				newPVCWithMode(namespace, "lvm-pvc", "lvm-pv", lvmSC, &blockMode),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newStorageClass(lvmSC, util.CSIProvisionerLVM),
				newLonghornVolume("longhorn-v1-pv", longhornv1beta2.DataEngineTypeV1),
			},
			wantErr:     true,
			errContains: "Longhorn v1 PVC default/longhorn-v1-pvc is not supported",
		},
		{
			name:       "restic allows LVM block volumes",
			backupType: v1beta1.Restic,
			pvcNames:   []string{"lvm-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "lvm-pvc", "lvm-pv", lvmSC, &blockMode),
				newStorageClass(lvmSC, util.CSIProvisionerLVM),
			},
		},
		{
			name:       "kopia allows LVM volumes",
			backupType: v1beta1.Kopia,
			pvcNames:   []string{"lvm-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "lvm-pvc", "lvm-pv", lvmSC, &blockMode),
				newStorageClass(lvmSC, util.CSIProvisionerLVM),
			},
		},
		{
			name:       "native backup does not require block volumes",
			backupType: v1beta1.Backup,
			pvcNames:   []string{"longhorn-v1-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "longhorn-v1-pvc", "longhorn-v1-pv", longhornSC, &filesystemMode),
				newStorageClass(longhornSC, util.CSIProvisionerLonghorn),
				newLonghornVolume("longhorn-v1-pv", longhornv1beta2.DataEngineTypeV1),
			},
		},
		{
			name:       "snapshot allows LVM filesystem volumes",
			backupType: v1beta1.Snapshot,
			pvcNames:   []string{"lvm-pvc"},
			objects: []runtime.Object{
				newPVCWithMode(namespace, "lvm-pvc", "lvm-pv", lvmSC, &filesystemMode),
				newStorageClass(lvmSC, util.CSIProvisionerLVM),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := append([]runtime.Object{newCSIDriverConfigSetting()}, tt.objects...)
			clientset := fake.NewSimpleClientset(objects...)
			validator := &virtualMachineBackupValidator{
				setting:     fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
				pvcCache:    fakeclients.PersistentVolumeClaimCache(clientset.CoreV1().PersistentVolumeClaims),
				volumeCache: fakeclients.LonghornVolumeCache(clientset.LonghornV1beta2().Volumes),
				scCache:     fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
			}

			err := validator.checkBackupVolumes(newVM(namespace, vmName, tt.pvcNames...), tt.backupType)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("expected error to contain %q, got %q", tt.errContains, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}

func TestCheckBackupTarget(t *testing.T) {
	tests := []struct {
		name        string
		backupType  v1beta1.BackupType
		targetValue string
		wantErr     bool
		errContains string
	}{
		{
			name:        "restic rejects NFS target",
			backupType:  v1beta1.Restic,
			targetValue: `{"type":"nfs","endpoint":"server:/backups","thirdPartyBackupEnabled":true}`,
			wantErr:     true,
			errContains: "restic backup requires an S3 backup target",
		},
		{
			name:        "kopia rejects NFS target",
			backupType:  v1beta1.Kopia,
			targetValue: `{"type":"nfs","endpoint":"server:/backups","thirdPartyBackupEnabled":true}`,
			wantErr:     true,
			errContains: "kopia backup requires an S3 backup target",
		},
		{
			name:        "native backup allows NFS target",
			backupType:  v1beta1.Backup,
			targetValue: `{"type":"nfs","endpoint":"server:/backups"}`,
		},
		{
			name:        "restic allows enabled S3 target",
			backupType:  v1beta1.Restic,
			targetValue: `{"type":"s3","endpoint":"https://s3.example.com","thirdPartyBackupEnabled":true}`,
		},
		{
			name:        "kopia allows enabled S3 target",
			backupType:  v1beta1.Kopia,
			targetValue: `{"type":"s3","endpoint":"https://s3.example.com","thirdPartyBackupEnabled":true}`,
		},
		{
			name:        "data mover rejects missing target",
			backupType:  v1beta1.Restic,
			targetValue: `{}`,
			wantErr:     true,
			errContains: "backup target is not set",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setting := &v1beta1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.BackupTargetSettingName},
				Value:      tt.targetValue,
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: "harvester-backup-target-secret", Namespace: "longhorn-system", UID: "source-uid", ResourceVersion: "1",
			}}
			target, err := settings.DecodeBackupTarget(setting.Value)
			if err != nil {
				t.Fatal(err)
			}
			record, err := backuputil.RepoReadyRecord(target, secret)
			if err != nil {
				t.Fatal(err)
			}
			setting.Annotations = map[string]string{backuputil.ReadyAnnotation: record}
			v1beta1.SettingConfigured.True(setting)
			clientset := fake.NewSimpleClientset(setting, secret)
			validator := &virtualMachineBackupValidator{
				setting: fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
				targets: backuputil.TargetClient{Settings: fakeclients.HarvesterSettingClient(clientset.HarvesterhciV1beta1().Settings), Secrets: fakeclients.SecretClient(clientset.CoreV1().Secrets)},
			}

			err = validator.checkBackupTarget(tt.backupType)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("expected error to contain %q, got %q", tt.errContains, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}

func newVMBackup(namespace, sourceName string, backupType v1beta1.BackupType) *v1beta1.VirtualMachineBackup {
	return &v1beta1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "test-backup",
		},
		Spec: v1beta1.VirtualMachineBackupSpec{
			Source: corev1.TypedLocalObjectReference{
				APIGroup: &v1beta1.SchemeGroupVersion.Group,
				Kind:     "VirtualMachine",
				Name:     sourceName,
			},
			Type: backupType,
		},
	}
}

func newVM(namespace, name string, pvcNames ...string) *kubevirtv1.VirtualMachine {
	volumes := make([]kubevirtv1.Volume, 0, len(pvcNames))
	for i, pvcName := range pvcNames {
		volumes = append(volumes, kubevirtv1.Volume{
			Name: fmt.Sprintf("disk-%d", i),
			VolumeSource: kubevirtv1.VolumeSource{
				PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: pvcName,
					},
				},
			},
		})
	}

	return &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{Volumes: volumes},
			},
		},
	}
}

func newPVC(namespace, name, volumeName, storageClassName string) *corev1.PersistentVolumeClaim {
	return newPVCWithMode(namespace, name, volumeName, storageClassName, nil)
}

func newPVCWithMode(
	namespace, name, volumeName, storageClassName string,
	volumeMode *corev1.PersistentVolumeMode,
) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &storageClassName,
			VolumeName:       volumeName,
			VolumeMode:       volumeMode,
		},
	}
}

func newStorageClass(name, provisioner string) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Provisioner: provisioner,
	}
}

func newCSIDriverConfigSetting() *v1beta1.Setting {
	return &v1beta1.Setting{
		ObjectMeta: metav1.ObjectMeta{
			Name: settings.CSIDriverConfigSettingName,
		},
		Default: `{
			"driver.longhorn.io": {
				"volumeSnapshotClassName":"longhorn-snapshot",
				"backupVolumeSnapshotClassName":"longhorn"
			},
			"example.com/csi": {
				"volumeSnapshotClassName":"example-snapshot",
				"backupVolumeSnapshotClassName":"example-backup"
			},
			"lvm.driver.harvesterhci.io": {"volumeSnapshotClassName":"lvm-snapshot"}
		}`,
	}
}

func newLonghornVolume(name string, dataEngine longhornv1beta2.DataEngineType) *longhornv1beta2.Volume {
	return &longhornv1beta2.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: util.LonghornSystemNamespaceName,
			Name:      name,
		},
		Spec: longhornv1beta2.VolumeSpec{
			DataEngine: dataEngine,
		},
	}
}
