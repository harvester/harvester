package cdi

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
)

func TestGenerateDVTargetStorageAccessModes(t *testing.T) {
	base := harvesterv1.VirtualMachineImage{
		Spec:   harvesterv1.VirtualMachineImageSpec{TargetStorageClassName: "longhorn-static"},
		Status: harvesterv1.VirtualMachineImageStatus{VirtualSize: 1073741824},
	}

	cases := []struct {
		name        string
		annotations map[string]string
		wantRWO     bool
	}{
		{
			name:        "upgrade image sets RWO",
			annotations: map[string]string{util.AnnotationUpgradeImage: "True"},
			wantRWO:     true,
		},
		{
			name:        "non-upgrade image leaves AccessModes unset",
			annotations: nil,
			wantRWO:     false,
		},
		{
			name:        "annotation value not True is ignored",
			annotations: map[string]string{util.AnnotationUpgradeImage: "false"},
			wantRWO:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vmi := base.DeepCopy()
			if tc.annotations != nil {
				vmi.Annotations = tc.annotations
			}

			storage, err := generateDVTargetStorage(vmi)
			require.NoError(t, err)
			require.Nil(t, storage.VolumeMode, "volume mode must not be forced")
			if tc.wantRWO {
				require.Equal(t, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, storage.AccessModes)
			} else {
				require.Empty(t, storage.AccessModes)
			}
		})
	}
}

func TestGenerateDVTargetStorageUsesExactImageSize(t *testing.T) {
	vmi := &harvesterv1.VirtualMachineImage{
		Spec: harvesterv1.VirtualMachineImageSpec{
			TargetStorageClassName: "test-storage-class",
		},
		Status: harvesterv1.VirtualMachineImageStatus{
			VirtualSize: 2361393152,
			Size:        735465984,
		},
	}

	storage, err := generateDVTargetStorage(vmi)
	require.NoError(t, err)
	require.Equal(t, "test-storage-class", *storage.StorageClassName)
	request := storage.Resources.Requests[corev1.ResourceStorage]
	require.Equal(t, int64(2361393152), request.Value())
}

// testdata/test.iso (kdomanski/iso9660) and testdata/test.qcow2 (`qemu-img create -f qcow2 test.qcow2 10G`)
// are real images produced by independent writers.
func TestInitializeDownloadImageSize(t *testing.T) {
	iso, err := os.ReadFile("testdata/test.iso")
	require.NoError(t, err)
	qcow, err := os.ReadFile("testdata/test.qcow2")
	require.NoError(t, err)

	for _, tc := range []struct {
		name          string
		image         []byte
		contentLength string
		headStatus    int
		wantSize      int64
		wantError     string
	}{
		{name: "ISO uses exact length", image: iso, contentLength: strconv.Itoa(len(iso)), wantSize: int64(len(iso))},
		{name: "ISO without length uses estimate", image: iso, wantSize: 2 * mib},
		{name: "truncated ISO is not estimated", image: iso[:isoDescriptorOffset+129], wantError: "not recognized"},
		{name: "unrecognized image is not estimated", image: make([]byte, len(iso)), wantError: "not recognized"},
		{name: "qcow2 with length uses virtual size for storage", image: qcow, contentLength: strconv.Itoa(len(qcow)), wantSize: 10 << 30},
		{name: "qcow2 without length uses virtual size", image: qcow, wantSize: 10 << 30},
		{name: "short unrecognized image uses exact length", image: make([]byte, 24), contentLength: "24", wantSize: 24},
		{name: "ISO uses estimate when HEAD is forbidden", image: iso, headStatus: http.StatusForbidden, wantSize: 2 * mib},
		{name: "HEAD error page length is ignored", image: iso, contentLength: "123", headStatus: http.StatusForbidden, wantSize: 2 * mib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					if tc.contentLength != "" {
						w.Header().Set("Content-Length", tc.contentLength)
					}
					if tc.headStatus != 0 {
						w.WriteHeader(tc.headStatus)
					}
					return
				}
				// GCS streams the decoded object even when the probe sends Range.
				if _, err := w.Write(tc.image); err != nil {
					t.Logf("client closed after bounded read: %v", err)
				}
			}))
			defer srv.Close()

			vmi := &harvesterv1.VirtualMachineImage{
				ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: "default"},
				Spec: harvesterv1.VirtualMachineImageSpec{
					SourceType: harvesterv1.VirtualMachineImageSourceTypeDownload, URL: srv.URL, TargetStorageClassName: "longhorn-static",
				},
			}
			sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: vmi.Spec.TargetStorageClassName}}
			b := cloneTestBackend(t, fake.NewSimpleClientset(vmi, sc))
			b.httpClient = *srv.Client()
			b.httpClient.Timeout = 5 * time.Second

			_, err := b.Initialize(vmi)
			dv, dvErr := b.dataVolumeClient.Get(vmi.Namespace, vmi.Name, metav1.GetOptions{})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.True(t, apierrors.IsNotFound(dvErr), "no DataVolume should be created")
				return
			}
			require.NoError(t, err)
			require.NoError(t, dvErr)
			require.Equal(t, tc.wantSize, dv.Spec.Storage.Resources.Requests.Storage().Value())
		})
	}
}

func TestResolveDownloadSizesQcow2WithContentLength(t *testing.T) {
	qcow, err := os.ReadFile("testdata/test.qcow2")
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "test.qcow2", time.Time{}, bytes.NewReader(qcow))
	}))
	defer srv.Close()

	artifactSize, virtualSize, err := resolveDownloadSizes(context.Background(), srv.Client(), srv.URL)
	require.NoError(t, err)
	require.Equal(t, int64(len(qcow)), artifactSize)
	require.Equal(t, int64(10<<30), virtualSize)
}

// testdata/test-hybrid.iso is a small hybrid ISO made with xorriso (`-append_partition 2 0xef efi.img -appended_part_as_gpt`),
// so the file is larger than the ISO 9660 volume the primary volume descriptor reports, like the release ISOs.
func TestHybridISOEstimateCoversWholeFile(t *testing.T) {
	hybrid, err := os.ReadFile("testdata/test-hybrid.iso")
	require.NoError(t, err)
	pvd := hybrid[isoDescriptorOffset:]
	volumeSize := int64(binary.LittleEndian.Uint32(pvd[80:84])) * int64(binary.LittleEndian.Uint16(pvd[128:130]))
	require.Less(t, volumeSize, int64(len(hybrid)), "fixture must be larger than its ISO 9660 volume")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return // no Content-Length, like gzip-stored GCS objects
		}
		if _, err := w.Write(hybrid); err != nil {
			t.Logf("client closed after bounded read: %v", err)
		}
	}))
	defer srv.Close()

	artifactSize, virtualSize, err := resolveDownloadSizes(context.Background(), srv.Client(), srv.URL)
	require.NoError(t, err)
	require.GreaterOrEqual(t, artifactSize, int64(len(hybrid)))
	require.GreaterOrEqual(t, virtualSize, int64(len(hybrid)))
}

func TestResolveDownloadSizesRejectsOversizedQcow2(t *testing.T) {
	qcow, err := os.ReadFile("testdata/test.qcow2")
	require.NoError(t, err)
	binary.BigEndian.PutUint64(qcow[24:32], 1<<63) // does not fit in int64

	for name, withLength := range map[string]bool{"unknown length": false, "known length": true} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead && !withLength {
					return
				}
				http.ServeContent(w, r, "test.qcow2", time.Time{}, bytes.NewReader(qcow))
			}))
			defer srv.Close()

			artifactSize, virtualSize, err := resolveDownloadSizes(context.Background(), srv.Client(), srv.URL)
			if withLength {
				require.NoError(t, err)
				require.Equal(t, int64(len(qcow)), artifactSize)
				require.Equal(t, int64(len(qcow)), virtualSize)
				return
			}
			require.ErrorContains(t, err, "not recognized")
		})
	}
}

func TestReadImageHeaderLimitsResponseWhenRangeIgnored(t *testing.T) {
	const limit = 34 * 1024
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The probe stops reading at limit, so a write error is expected here.
		if _, err := w.Write(make([]byte, limit+1)); err != nil {
			t.Logf("client closed after bounded read: %v", err)
		}
	}))
	defer srv.Close()

	probe, err := readImageHeader(context.Background(), srv.Client(), srv.URL, limit)
	require.NoError(t, err)
	require.Equal(t, limit, len(probe))
}

func TestFetchImageProbesTimeOutOnStalledServer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	client := &http.Client{Timeout: 200 * time.Millisecond}
	probes := map[string]func() error{
		"HEAD": func() error {
			_, err := fetchImageContentLength(context.Background(), client, srv.URL)
			return err
		},
		"GET": func() error {
			_, err := readImageHeader(context.Background(), client, srv.URL, 32)
			return err
		},
	}
	for name, probe := range probes {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				done <- probe()
			}()
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("probe did not honor the client timeout")
			}
		})
	}
}

func TestFetchImageProbes(t *testing.T) {
	const size = 1024
	const virtualSize = uint64(10 << 30)
	header := make([]byte, size)
	copy(header, "QFI\xfb")
	binary.BigEndian.PutUint64(header[24:32], virtualSize)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("Range") != "bytes=0-34815" {
			t.Errorf("image probe Range = %q, want bytes=0-34815", r.Header.Get("Range"))
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		http.ServeContent(w, r, "image.qcow2", time.Time{}, bytes.NewReader(header))
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	gotArtifactSize, gotVirtualSize, err := resolveDownloadSizes(context.Background(), client, srv.URL)
	require.NoError(t, err)
	require.Equal(t, int64(virtualSize), gotArtifactSize)
	require.Equal(t, int64(virtualSize), gotVirtualSize)
}
