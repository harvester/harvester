package cdi

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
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

func TestGetContentLength(t *testing.T) {
	cases := []struct {
		name           string
		contentLength  string
		storedEncoding string
		want           string
	}{
		{name: "prefer Content-Length", contentLength: "2048", storedEncoding: "gzip", want: "2048"},
		{name: "use stored length without encoding", want: "1024"},
		{name: "use stored length with identity encoding", storedEncoding: " Identity ", want: "1024"},
		{name: "reject gzip stored length", storedEncoding: "gzip"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rsp := &http.Response{Header: make(http.Header)}
			rsp.Header.Set("Content-Length", tc.contentLength)
			rsp.Header.Set("x-goog-stored-content-length", "1024")
			rsp.Header.Set("x-goog-stored-content-encoding", tc.storedEncoding)

			got, err := getContentLength(rsp)
			if tc.want == "" {
				require.ErrorContains(t, err, "re-upload the image without Content-Encoding")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestInitializeDownloadImageSize(t *testing.T) {
	// rc5's ISO 9660 descriptor reports 4,159,701 blocks of 2,048 bytes.
	iso := make([]byte, 17*2048)
	pvd := iso[16*2048:]
	copy(pvd, "\x01CD001\x01")
	binary.LittleEndian.PutUint32(pvd[80:84], 4159701)
	binary.BigEndian.PutUint32(pvd[84:88], 4159701)
	binary.LittleEndian.PutUint16(pvd[128:130], 2048)
	binary.BigEndian.PutUint16(pvd[130:132], 2048)
	qcow := make([]byte, 32)
	copy(qcow, "QFI\xfb")
	binary.BigEndian.PutUint64(qcow[24:32], 10<<30)

	for _, tc := range []struct {
		name          string
		image         []byte
		contentLength string
		gzipStored    bool
		headStatus    int
		wantSize      int64
		wantError     string
	}{
		{name: "ISO uses exact length", image: iso, contentLength: "8519090176", gzipStored: true, wantSize: 8519090176},
		{name: "gzip-stored ISO uses estimate", image: iso, gzipStored: true, wantSize: 8520728576},
		{name: "ISO without length uses estimate", image: iso, wantSize: 8520728576},
		{name: "truncated ISO is not estimated", image: iso[:16*2048+129], gzipStored: true, wantError: "re-upload"},
		{name: "unrecognized image is not estimated", image: make([]byte, len(iso)), gzipStored: true, wantError: "re-upload"},
		{name: "qcow2 virtual size is not an artifact size", image: qcow, gzipStored: true, wantError: "re-upload"},
		{name: "qcow2 without artifact length is rejected", image: qcow, wantError: "qcow2 artifact size unknown"},
		{name: "qcow2 virtual size from a 32-byte image", image: qcow, contentLength: "1024", wantSize: 10 << 30},
		{name: "short unrecognized image uses exact length", image: make([]byte, 24), contentLength: "24", wantSize: 24},
		{name: "ISO uses estimate when HEAD is forbidden without length", image: iso, headStatus: http.StatusForbidden, wantSize: 8520728576},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					if tc.gzipStored {
						w.Header().Set("x-goog-stored-content-encoding", "gzip")
						w.Header().Set("x-goog-stored-content-length", "8503516693")
					}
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
					t.Errorf("write image: %v", err)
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
		http.ServeContent(w, r, "image.qcow2", time.Time{}, bytes.NewReader(header))
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	gotArtifactSize, gotVirtualSize, err := resolveDownloadSizes(context.Background(), client, srv.URL)
	require.NoError(t, err)
	require.Equal(t, int64(size), gotArtifactSize)
	require.Equal(t, int64(virtualSize), gotVirtualSize)
}
