package cdi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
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

var (
	ErrHeaderContentLengthNotFound = errors.New("Content-Length is not found in the header")
)

const (
	mib = int64(1 << 20)
	// isoPVDOffset is where the ISO 9660 primary volume descriptor starts (system area is 16 sectors)
	isoPVDOffset = 16 * 2048
	isoPVDLength = 2048
	// imageProbeBytes covers the qcow2 header and the ISO 9660 primary volume descriptor
	imageProbeBytes = int64(isoPVDOffset + isoPVDLength)
	// isoTailHeadroom covers data appended after the ISO 9660 volume in hybrid images
	isoTailHeadroom = mib

	tickTimeout = 60 * time.Second
	tickPolling = 1 * time.Second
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

func fetchImageSize(ctx context.Context, client *http.Client, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, err
	}

	rsp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer rsp.Body.Close()

	cl, err := getContentLength(rsp)
	if err != nil {
		return 0, err
	}

	contentLength, err := strconv.ParseInt(cl, 10, 64)
	if err != nil {
		return 0, err
	}
	return contentLength, nil
}

func getContentLength(rsp *http.Response) (string, error) {
	if cl := rsp.Header.Get("Content-Length"); cl != "" {
		return cl, nil
	} else if xgcl := rsp.Header.Get("x-goog-stored-content-length"); xgcl != "" {
		// fallback to x-goog-stored-content-length if Content-Length is not available.
		// When the object is stored with a content encoding (for example gzip), GCS serves it
		// decoded and this header is the encoded size, so it is only a lower bound.
		if enc := rsp.Header.Get("x-goog-stored-content-encoding"); enc != "" && enc != "identity" {
			logrus.Warnf("x-goog-stored-content-length %s is the %s-encoded size; the served image can be larger", xgcl, enc)
		}
		return xgcl, nil
	}
	// if both headers are missing, return an error
	return "", ErrHeaderContentLengthNotFound
}

// iso9660Size returns the size of an ISO 9660 image from its primary volume descriptor, or 0 if
// the probe does not contain one. Hybrid ISOs carry a few sectors after the ISO 9660 volume (for
// example the backup GPT), so the result includes isoTailHeadroom and is rounded up to a MiB.
// REF: ECMA-119, 8.4 Primary Volume Descriptor
func iso9660Size(probe []byte) int64 {
	if len(probe) < isoPVDOffset+isoPVDLength {
		return 0
	}
	pvd := probe[isoPVDOffset : isoPVDOffset+isoPVDLength]
	if pvd[0] != 1 || string(pvd[1:6]) != "CD001" {
		return 0
	}
	blocks := int64(binary.LittleEndian.Uint32(pvd[80:84]))
	blockSize := int64(binary.LittleEndian.Uint16(pvd[128:130]))
	if blocks == 0 || blockSize == 0 {
		return 0
	}
	size := blocks*blockSize + isoTailHeadroom
	return (size + mib - 1) / mib * mib
}

func fetchImageVirtualSize(ctx context.Context, client *http.Client, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", imageProbeBytes-1))

	rsp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer rsp.Body.Close()

	// Use LimitReader to prevent OOM, some http servers may ignore the Range header and return full content
	// which may lead to OOM if the image is too large
	limitedReader := io.LimitReader(rsp.Body, imageProbeBytes)
	rawContent, err := io.ReadAll(limitedReader)
	if err != nil {
		return 0, err
	}

	if len(rawContent) < 128 {
		return 0, fmt.Errorf("content length is less than 128 bytes")
	}

	// REF: https://gitlab.com/qemu-project/qemu/-/blob/master/docs/interop/qcow2.txt
	// 0-3 bytes are the magic number, should be "QFI\xfb" for qcow format
	magicNumber := rawContent[0:4]
	if string(magicNumber) != "QFI\xfb" {
		if isoSize := iso9660Size(rawContent); isoSize > 0 {
			logrus.Infof("Image is an ISO 9660 image, estimated size %d bytes", isoSize)
			return isoSize, nil
		}
		logrus.Infof("Magic number is not correct: %v, this image is not qcow format", magicNumber)
		return 0, nil
	}

	// 24-31 bytes are the virtual size
	virtualSizeRaw := rawContent[24:32]
	virtualSize := binary.BigEndian.Uint64(virtualSizeRaw)

	// ensure the virtual size is not too large, skip gosec G115
	return int64(virtualSize), nil //nolint:gosec
}
