package cdi

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	cdicommon "kubevirt.io/containerized-data-importer/pkg/controller/common"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

const (
	tickTimeout = 60 * time.Second
	tickPolling = 1 * time.Second

	isoDescriptorOffset = 16 * 2048
	isoPVDEnd           = isoDescriptorOffset + 2048
	imageProbeBytes     = isoPVDEnd
	mib                 = 1 << 20
)

type ProgressUpdater struct {
	totalBytes  int64
	targetBytes int64
	imageNS     string
	imageName   string
	lastTime    time.Time
	rwlock      sync.RWMutex

	vmImgUpdateLocker *sync.Mutex
	vmImgCond         *sync.Cond
}

// Write method for ProgressWriter, which updates the progress
func (pu *ProgressUpdater) Write(p []byte) (n int, err error) {
	pu.rwlock.Lock()
	defer pu.rwlock.Unlock()

	// Update the total bytes written
	pu.totalBytes += int64(len(p))
	almostCompleted := pu.totalBytes >= pu.targetBytes

	now := time.Now()
	if now.Sub(pu.lastTime) > 1*time.Second || almostCompleted {
		logrus.Infof("Downloaded %d bytes for image %s/%s", pu.totalBytes, pu.imageNS, pu.imageName)
		pu.vmImgUpdateLocker.Lock()
		pu.vmImgCond.Signal()
		pu.vmImgUpdateLocker.Unlock()
		pu.lastTime = now
	}

	return len(p), nil
}

func (pu *ProgressUpdater) GetCurrentBytesNoLock() int64 {
	return pu.totalBytes
}

func generateDVSource(vmImg *harvesterv1.VirtualMachineImage, sourceType harvesterv1.VirtualMachineImageSourceType, certConfigMapName string) (*cdiv1.DataVolumeSource, error) {
	dvSource := &cdiv1.DataVolumeSource{}
	switch sourceType {
	case harvesterv1.VirtualMachineImageSourceTypeDownload:
		dvSourceHTTP := generateDVSourceHTTP(vmImg, certConfigMapName)
		dvSource.HTTP = dvSourceHTTP
		return dvSource, nil
	case harvesterv1.VirtualMachineImageSourceTypeUpload:
		dvSourceUpload := &cdiv1.DataVolumeSourceUpload{}
		dvSource.Upload = dvSourceUpload
		return dvSource, nil
	case harvesterv1.VirtualMachineImageSourceTypeExportVolume:
		dvSourceExport := &cdiv1.DataVolumeSourcePVC{}
		dvSourceExport.Name = vmImg.Spec.PVCName
		dvSourceExport.Namespace = vmImg.Namespace
		dvSource.PVC = dvSourceExport
		return dvSource, nil
	default:
		return dvSource, fmt.Errorf("unsupported source type: %s", sourceType)
	}
}

func generateDVSourceHTTP(vmi *harvesterv1.VirtualMachineImage, certConfigMapName string) *cdiv1.DataVolumeSourceHTTP {
	dvSourceHTTP := &cdiv1.DataVolumeSourceHTTP{
		URL: vmi.Spec.URL,
	}
	if certConfigMapName != "" {
		dvSourceHTTP.CertConfigMap = certConfigMapName
	}
	return dvSourceHTTP
}

func GenerateDVAnnotations(sc *storagev1.StorageClass) map[string]string {
	annotations := map[string]string{}
	if sc.VolumeBindingMode == nil {
		// if volumeBindingMode is not set, means `Immediate` mode
		// do not need to set annotation
		return annotations
	}
	volBindingMode := *sc.VolumeBindingMode
	// need annotation `cdi.kubevirt.io/storage.bind.immediate.requested: "true"`
	if volBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
		annotations[cdicommon.AnnImmediateBinding] = "true"
	}
	return annotations
}

func generateDVTargetStorage(vmi *harvesterv1.VirtualMachineImage) (*cdiv1.StorageSpec, error) {
	targetDVStorage := &cdiv1.StorageSpec{}
	targetDVStorage.StorageClassName = &vmi.Spec.TargetStorageClassName
	targetDVStorage.Resources.Requests = make(corev1.ResourceList)
	minSize := util.GetImageMinimumSizeQuantity(vmi)
	if minSize.IsZero() {
		return nil, fmt.Errorf("vm image size is zero")
	}
	targetDVStorage.Resources.Requests[corev1.ResourceStorage] = *minSize
	// upgrade repo uses RWO + Recreate strategy (single replica); volume mode is left to the storage class
	// so both Filesystem (loop-mount) and Block (iso9660 direct) are handled by CreateDeployment.
	if vmi.Annotations != nil && vmi.Annotations[util.AnnotationUpgradeImage] == "True" {
		targetDVStorage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
	return targetDVStorage, nil
}

func resolveDownloadSizes(ctx context.Context, client *http.Client, url string) (int64, int64, error) {
	artifactSize, err := fetchImageContentLength(ctx, client, url)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to fetch image size: %w", err)
	}
	probe, err := readImageHeader(ctx, client, url, imageProbeBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to probe image header: %w", err)
	}
	if qcowSize, ok := qcow2Size(probe); ok {
		if artifactSize == 0 {
			artifactSize = qcowSize
		}
		return artifactSize, qcowSize, nil
	}
	if artifactSize > 0 {
		return artifactSize, artifactSize, nil
	}

	logrus.Info("Content-Length is unknown, estimating the image size from its header")
	return estimateDownloadSizes(probe)
}

// estimateDownloadSizes estimates an ISO image whose Content-Length is unknown.
func estimateDownloadSizes(probe []byte) (int64, int64, error) {
	if estimate, ok := iso9660Size(probe); ok {
		return estimate, estimate, nil
	}
	return 0, 0, fmt.Errorf("failed to fetch image size: Content-Length is unknown and the image format is not recognized")
}

// fetchImageContentLength returns 0 when the size is unknown: no Content-Length or a non-200 HEAD response.
func fetchImageContentLength(ctx context.Context, client *http.Client, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, err
	}

	rsp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer rsp.Body.Close()

	// Not 200 (e.g. 403/405 on HEAD): Content-Length may describe an error page, not the image.
	// Report the size as unknown so the caller probes the image header with GET instead.
	if rsp.StatusCode != http.StatusOK {
		logrus.Infof("HEAD returned %s, treating the image size as unknown", rsp.Status)
		return 0, nil
	}
	cl := rsp.Header.Get("Content-Length")
	if cl == "" {
		return 0, nil
	}
	return strconv.ParseInt(cl, 10, 64)
}

func readImageHeader(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// Leave Accept-Encoding unset so GCS can serve decoded bytes for gzip-stored images.
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", limit-1))

	rsp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK && rsp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("unexpected GET response: %s", rsp.Status)
	}

	// Servers may ignore Range and send the entire image.
	return io.ReadAll(io.LimitReader(rsp.Body, limit))
}

// qcow2Size reads the virtual size from bytes 24–31 of a qcow2 header.
// REF: https://www.qemu.org/docs/master/interop/qcow2.html
func qcow2Size(probe []byte) (int64, bool) {
	if len(probe) < 32 || string(probe[:4]) != "QFI\xfb" {
		return 0, false
	}
	size := binary.BigEndian.Uint64(probe[24:32])
	if size == 0 || size > math.MaxInt64 {
		return 0, false
	}
	return int64(size), true //nolint:gosec
}

// iso9660Size estimates the image size from the primary volume descriptor.
// REF: ECMA-119, Primary Volume Descriptor (https://ecma-international.org/publications-and-standards/standards/ecma-119/).
func iso9660Size(probe []byte) (int64, bool) {
	// shortcut: only check the first descriptor sector; widen the probe if releases put the primary descriptor later.
	if len(probe) < isoPVDEnd {
		return 0, false
	}
	pvd := probe[isoDescriptorOffset:isoPVDEnd]
	if string(pvd[:7]) != "\x01CD001\x01" {
		return 0, false
	}
	blocks := binary.LittleEndian.Uint32(pvd[80:84])
	blockSize := binary.LittleEndian.Uint16(pvd[128:130])
	if blocks == 0 || blocks != binary.BigEndian.Uint32(pvd[84:88]) ||
		blockSize != binary.BigEndian.Uint16(pvd[130:132]) || (blockSize != 512 && blockSize != 1024 && blockSize != 2048) {
		return 0, false
	}
	// Leave 1 MiB for data after the ISO 9660 volume, such as a hybrid ISO's backup GPT.
	size := int64(blocks)*int64(blockSize) + mib
	return (size + mib - 1) / mib * mib, true
}
