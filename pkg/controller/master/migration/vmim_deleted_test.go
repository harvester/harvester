//go:build linux && amd64

package migration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/fake"
	restfake "k8s.io/client-go/rest/fake"
	kubevirtv1 "kubevirt.io/api/core/v1"

	fakegenerated "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

// vmiRESTClient records the VMIs that the handler writes through the impersonating REST client
func vmiRESTClient(t *testing.T) (*restfake.RESTClient, *[]*kubevirtv1.VirtualMachineInstance) {
	scheme := runtime.NewScheme()
	require.NoError(t, kubevirtv1.AddToScheme(scheme))

	var updated []*kubevirtv1.VirtualMachineInstance
	client := &restfake.RESTClient{
		NegotiatedSerializer: serializer.NewCodecFactory(scheme).WithoutConversion(),
		GroupVersion:         kubevirtv1.SchemeGroupVersion,
		VersionedAPIPath:     "/apis/kubevirt.io/v1",
		Client: restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			vmi := &kubevirtv1.VirtualMachineInstance{}
			if err := json.Unmarshal(body, vmi); err != nil {
				return nil, err
			}
			updated = append(updated, vmi)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}
	return client, &updated
}

func TestHandler_OnVmimChanged_Deleted(t *testing.T) {
	const otherVmimUID = "9afcf4d9-b8a7-464a-a4e9-abe81fc7eacd"

	newVMI := func(migrationUID, state string) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: v1.ObjectMeta{
				Name:      "vm1",
				Namespace: resourceQuotaNamespace,
				UID:       uid,
				Annotations: map[string]string{
					util.AnnotationMigrationUID:   migrationUID,
					util.AnnotationMigrationState: state,
				},
			},
		}
	}
	newVMIM := func(phase kubevirtv1.VirtualMachineInstanceMigrationPhase, deleted bool) *kubevirtv1.VirtualMachineInstanceMigration {
		vmim := &kubevirtv1.VirtualMachineInstanceMigration{
			ObjectMeta: v1.ObjectMeta{
				Name:       "kubevirt-workload-update-abcde",
				Namespace:  resourceQuotaNamespace,
				UID:        vmimUID,
				Finalizers: []string{"kubevirt.io/migrationJobFinalize"},
			},
			Spec:   kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: "vm1"},
			Status: kubevirtv1.VirtualMachineInstanceMigrationStatus{Phase: phase},
		}
		if deleted {
			now := v1.Now()
			vmim.DeletionTimestamp = &now
		}
		return vmim
	}
	migratingRQ := func() *corev1.ResourceQuota {
		return &corev1.ResourceQuota{
			ObjectMeta: v1.ObjectMeta{
				Namespace: resourceQuotaNamespace,
				Name:      resourceQuotaName,
				Labels:    map[string]string{util.LabelManagementDefaultResourceQuota: "true"},
				Annotations: map[string]string{
					util.GenerateAnnotationKeyMigratingVMUID(uid): `{"limits.cpu":"1","limits.memory":"2Gi"}`,
				},
			},
			Spec: corev1.ResourceQuotaSpec{
				Hard: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceLimitsCPU:    *resource.NewQuantity(2, resource.DecimalSI),
					corev1.ResourceLimitsMemory: *resource.NewQuantity(memory1Gi*4, resource.BinarySI),
				},
			},
		}
	}

	tests := []struct {
		name string
		vmi  *kubevirtv1.VirtualMachineInstance
		vmim *kubevirtv1.VirtualMachineInstanceMigration
		// expectations
		wantVMIUpdated     bool
		wantRQMigratingKey bool
	}{
		{
			name:               "migration aborted (deleted) while the target pod is scheduling: state and quota are reset",
			vmi:                newVMI(vmimUID, StateMigrating),
			vmim:               newVMIM(kubevirtv1.MigrationScheduling, true),
			wantVMIUpdated:     true,
			wantRQMigratingKey: false,
		},
		{
			name:               "pending migration deleted: state and quota are reset",
			vmi:                newVMI(vmimUID, StatePending),
			vmim:               newVMIM(kubevirtv1.MigrationPending, true),
			wantVMIUpdated:     true,
			wantRQMigratingKey: false,
		},
		{
			name:               "deleted migration is not the one in the VMI annotation: nothing changes",
			vmi:                newVMI(otherVmimUID, StateMigrating),
			vmim:               newVMIM(kubevirtv1.MigrationScheduling, true),
			wantVMIUpdated:     false,
			wantRQMigratingKey: true,
		},
		{
			name:               "deleted migration in phase Running is handed off: state and quota are kept",
			vmi:                newVMI(vmimUID, StateMigrating),
			vmim:               newVMIM(kubevirtv1.MigrationRunning, true),
			wantVMIUpdated:     false,
			wantRQMigratingKey: true,
		},
		{
			name: "deleted migration synchronized with the VMI but not completed: state and quota are kept",
			vmi: func() *kubevirtv1.VirtualMachineInstance {
				vmi := newVMI(vmimUID, StateMigrating)
				vmi.Status.MigrationState = &kubevirtv1.VirtualMachineInstanceMigrationState{MigrationUID: types.UID(vmimUID)}
				return vmi
			}(),
			vmim:               newVMIM(kubevirtv1.MigrationScheduled, true),
			wantVMIUpdated:     false,
			wantRQMigratingKey: true,
		},
		{
			name: "terminal migration deleted after the VMI handler cleared the annotation: quota is restored",
			vmi: func() *kubevirtv1.VirtualMachineInstance {
				vmi := newVMI(vmimUID, StateMigrating)
				vmi.Annotations = map[string]string{"example.com/other": "value"}
				return vmi
			}(),
			vmim:               newVMIM(kubevirtv1.MigrationFailed, true),
			wantVMIUpdated:     false,
			wantRQMigratingKey: false,
		},
		{
			name: "unfinished migration deleted and the annotation is empty: nothing changes",
			vmi: func() *kubevirtv1.VirtualMachineInstance {
				vmi := newVMI(vmimUID, StateMigrating)
				vmi.Annotations = map[string]string{"example.com/other": "value"}
				return vmi
			}(),
			vmim:               newVMIM(kubevirtv1.MigrationScheduling, true),
			wantVMIUpdated:     false,
			wantRQMigratingKey: true,
		},
		{
			name:               "terminal migration deleted is not the one in the VMI annotation: nothing changes",
			vmi:                newVMI(otherVmimUID, StateMigrating),
			vmim:               newVMIM(kubevirtv1.MigrationSucceeded, true),
			wantVMIUpdated:     false,
			wantRQMigratingKey: true,
		},
		{
			name:               "running migration that is not deleted keeps its state",
			vmi:                newVMI(vmimUID, StateMigrating),
			vmim:               newVMIM(kubevirtv1.MigrationScheduling, false),
			wantVMIUpdated:     false,
			wantRQMigratingKey: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fakecore.NewSimpleClientset()
			harvFakeClient := fakegenerated.NewSimpleClientset()

			rq := migratingRQ()
			require.NoError(t, clientset.Tracker().Add(rq), errMockTrackerAdd)
			require.NoError(t, clientset.Tracker().Add(&corev1.Namespace{
				ObjectMeta: v1.ObjectMeta{
					Name: resourceQuotaNamespace,
					Annotations: map[string]string{
						util.CattleAnnotationResourceQuota: `{"limit":{"limitsCpu":"1","limitsMemory":"1Gi"}}`,
					},
				},
			}), errMockTrackerAdd)
			require.NoError(t, harvFakeClient.Tracker().Add(tt.vmi), errMockTrackerAdd)
			require.NoError(t, harvFakeClient.Tracker().Add(tt.vmim), errMockTrackerAdd)

			restClient, updated := vmiRESTClient(t)
			h := &Handler{
				rqs:        fakeclients.ResourceQuotaClient(clientset.CoreV1().ResourceQuotas),
				rqCache:    fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
				nsCache:    fakeclients.NamespaceCache(clientset.CoreV1().Namespaces),
				vmiCache:   fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
				vmCache:    fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
				restClient: restClient,
			}

			_, err := h.OnVmimChanged("", tt.vmim)
			require.NoError(t, err)

			if tt.wantVMIUpdated {
				require.Len(t, *updated, 1)
				annotations := (*updated)[0].Annotations
				assert.NotContains(t, annotations, util.AnnotationMigrationUID)
				assert.NotContains(t, annotations, util.AnnotationMigrationState)
			} else {
				assert.Empty(t, *updated)
			}

			obj, err := clientset.Tracker().Get(corev1.SchemeGroupVersion.WithResource("resourcequotas"), rq.Namespace, rq.Name)
			require.NoError(t, err, errMockTrackerGet)
			gotRQ := obj.(*corev1.ResourceQuota)
			if tt.wantRQMigratingKey {
				assert.Contains(t, gotRQ.Annotations, util.GenerateAnnotationKeyMigratingVMUID(uid))
			} else {
				assert.NotContains(t, gotRQ.Annotations, util.GenerateAnnotationKeyMigratingVMUID(uid))
				assert.Equal(t, "true", gotRQ.Annotations[util.AnnotationMigratingScalingResyncNeeded])
			}
		})
	}
}

func TestHandler_OnVmiChanged_OrphanedMigrationState(t *testing.T) {
	tests := []struct {
		name           string
		vmimExists     bool
		wantVMIUpdated bool
	}{
		{
			name:           "migration in the annotations no longer exists: state and quota are reset",
			vmimExists:     false,
			wantVMIUpdated: true,
		},
		{
			name:           "migration in the annotations still exists: nothing changes",
			vmimExists:     true,
			wantVMIUpdated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fakecore.NewSimpleClientset()
			harvFakeClient := fakegenerated.NewSimpleClientset()

			rq := &corev1.ResourceQuota{
				ObjectMeta: v1.ObjectMeta{
					Namespace: resourceQuotaNamespace,
					Name:      resourceQuotaName,
					Labels:    map[string]string{util.LabelManagementDefaultResourceQuota: "true"},
					Annotations: map[string]string{
						util.GenerateAnnotationKeyMigratingVMUID(uid): `{"limits.cpu":"1","limits.memory":"2Gi"}`,
					},
				},
			}
			require.NoError(t, clientset.Tracker().Add(rq), errMockTrackerAdd)
			require.NoError(t, clientset.Tracker().Add(&corev1.Namespace{
				ObjectMeta: v1.ObjectMeta{
					Name: resourceQuotaNamespace,
					Annotations: map[string]string{
						util.CattleAnnotationResourceQuota: `{"limit":{"limitsCpu":"1","limitsMemory":"1Gi"}}`,
					},
				},
			}), errMockTrackerAdd)
			vmi := &kubevirtv1.VirtualMachineInstance{
				ObjectMeta: v1.ObjectMeta{
					Name:      "vm1",
					Namespace: resourceQuotaNamespace,
					UID:       uid,
					Annotations: map[string]string{
						util.AnnotationMigrationUID:   vmimUID,
						util.AnnotationMigrationState: StateMigrating,
					},
				},
			}
			require.NoError(t, harvFakeClient.Tracker().Add(vmi), errMockTrackerAdd)
			if tt.vmimExists {
				require.NoError(t, harvFakeClient.Tracker().Add(&kubevirtv1.VirtualMachineInstanceMigration{
					ObjectMeta: v1.ObjectMeta{Name: "vmim1", Namespace: resourceQuotaNamespace, UID: vmimUID},
					Spec:       kubevirtv1.VirtualMachineInstanceMigrationSpec{VMIName: "vm1"},
					Status:     kubevirtv1.VirtualMachineInstanceMigrationStatus{Phase: kubevirtv1.MigrationScheduling},
				}), errMockTrackerAdd)
			}

			restClient, updated := vmiRESTClient(t)
			h := &Handler{
				rqs:        fakeclients.ResourceQuotaClient(clientset.CoreV1().ResourceQuotas),
				rqCache:    fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
				nsCache:    fakeclients.NamespaceCache(clientset.CoreV1().Namespaces),
				vmiCache:   fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
				vmimCache:  fakeclients.VirtualMachineInstanceMigrationCache(harvFakeClient.KubevirtV1().VirtualMachineInstanceMigrations),
				vmCache:    fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
				restClient: restClient,
			}

			_, err := h.OnVmiChanged("", vmi)
			require.NoError(t, err)

			obj, err := clientset.Tracker().Get(corev1.SchemeGroupVersion.WithResource("resourcequotas"), rq.Namespace, rq.Name)
			require.NoError(t, err, errMockTrackerGet)
			gotRQ := obj.(*corev1.ResourceQuota)
			if tt.wantVMIUpdated {
				require.Len(t, *updated, 1)
				assert.NotContains(t, (*updated)[0].Annotations, util.AnnotationMigrationUID)
				assert.NotContains(t, (*updated)[0].Annotations, util.AnnotationMigrationState)
				assert.NotContains(t, gotRQ.Annotations, util.GenerateAnnotationKeyMigratingVMUID(uid))
			} else {
				assert.Empty(t, *updated)
				assert.Contains(t, gotRQ.Annotations, util.GenerateAnnotationKeyMigratingVMUID(uid))
			}
		})
	}
}

// the orphan reset updates the VMI once; the completion branch must not send a second update from the stale object
func TestHandler_OnVmiChanged_OrphanedMigrationStateCompleted(t *testing.T) {
	clientset := fakecore.NewSimpleClientset()
	harvFakeClient := fakegenerated.NewSimpleClientset()

	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: v1.ObjectMeta{
			Name:      "vm1",
			Namespace: resourceQuotaNamespace,
			UID:       uid,
			Annotations: map[string]string{
				util.AnnotationMigrationUID:   vmimUID,
				util.AnnotationMigrationState: StateMigrating,
			},
		},
		Status: kubevirtv1.VirtualMachineInstanceStatus{
			MigrationState: &kubevirtv1.VirtualMachineInstanceMigrationState{
				MigrationUID: types.UID(vmimUID),
				Completed:    true,
			},
		},
	}
	require.NoError(t, harvFakeClient.Tracker().Add(vmi), errMockTrackerAdd)

	restClient, updated := vmiRESTClient(t)
	h := &Handler{
		rqCache:    fakeclients.ResourceQuotaCache(clientset.CoreV1().ResourceQuotas),
		vmiCache:   fakeclients.VirtualMachineInstanceCache(harvFakeClient.KubevirtV1().VirtualMachineInstances),
		vmimCache:  fakeclients.VirtualMachineInstanceMigrationCache(harvFakeClient.KubevirtV1().VirtualMachineInstanceMigrations),
		vmCache:    fakeclients.VirtualMachineCache(harvFakeClient.KubevirtV1().VirtualMachines),
		restClient: restClient,
	}

	_, err := h.OnVmiChanged("", vmi)
	require.NoError(t, err)
	assert.Len(t, *updated, 1)
}
