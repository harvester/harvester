package rancher

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/rancher/dynamiclistener/factory"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const (
	testNamespace = "harvester-system"
	testVIP       = "10.0.10.100"
)

func newVIPConfigMap(ip string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: VipConfigmapName, Namespace: testNamespace},
		Data:       map[string]string{"enabled": "true", "ip": ip, "serviceType": "LoadBalancer"},
	}
}

func newCASecret(t *testing.T) *corev1.Secret {
	t.Helper()
	caCert, caKey, err := factory.GenCA()
	require.NoError(t, err)
	certPEM, keyPEM, err := factory.Marshal(caCert, caKey)
	require.NoError(t, err)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: util.InternalCATLSSecretName, Namespace: util.CattleSystemNamespaceName},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
}

// newVIPSecret returns a VIP certificate which is valid in the given period.
func newVIPSecret(t *testing.T, caSecret *corev1.Secret, notBefore, notAfter time.Time) *corev1.Secret {
	t.Helper()
	caCerts, caKey, err := factory.LoadCAChain(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	key, err := factory.NewPrivateKey()
	require.NoError(t, err)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: vipCertCommonName},
		IPAddresses:  []net.IP{net.ParseIP(testVIP)},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, caCerts[0], key.Public(), caKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	keyPEM, certPEM, err := factory.MarshalChain(key, append([]*x509.Certificate{cert}, caCerts...)...)
	require.NoError(t, err)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: util.VIPTLSSecretName, Namespace: util.CattleSystemNamespaceName},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
}

func newInternalTLSSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        util.InternalTLSSecretName,
			Namespace:   util.CattleSystemNamespaceName,
			Annotations: map[string]string{"listener.cattle.io/cn-10.53.0.1": "10.53.0.1"},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
	}
}

func newTLSStore(secretName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "TLSStore",
		"metadata": map[string]interface{}{
			"name":      util.DefaultTraefikTLSStoreName,
			"namespace": util.CattleSystemNamespaceName,
		},
		"spec": map[string]interface{}{
			"defaultCertificate": map[string]interface{}{"secretName": secretName},
		},
	}}
}

func newTLSTestHandler(coreObjects []runtime.Object, dynamicObjects ...runtime.Object) (*Handler, *fake.Clientset) {
	clientset := fake.NewSimpleClientset(coreObjects...)
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{traefikTLSStoreGVR: "TLSStoreList"}, dynamicObjects...)
	return &Handler{
		Namespace:     testNamespace,
		Configmaps:    fakeclients.ConfigmapClient(clientset.CoreV1().ConfigMaps),
		Secrets:       fakeclients.SecretClient(clientset.CoreV1().Secrets),
		SecretCache:   fakeclients.SecretCache(clientset.CoreV1().Secrets),
		DynamicClient: dynamicClient,
		ctx:           context.Background(),
	}, clientset
}

func getSecret(t *testing.T, h *Handler, name string) *corev1.Secret {
	t.Helper()
	secret, err := h.Secrets.Get(util.CattleSystemNamespaceName, name, metav1.GetOptions{})
	require.NoError(t, err)
	return secret
}

func parseLeaf(t *testing.T, secret *corev1.Secret) (*x509.Certificate, [][]byte) {
	t.Helper()
	keyPair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(keyPair.Certificate[0])
	require.NoError(t, err)
	return leaf, keyPair.Certificate
}

func getTLSStoreSecretName(t *testing.T, h *Handler) string {
	t.Helper()
	tlsStore, err := h.DynamicClient.Resource(traefikTLSStoreGVR).Namespace(util.CattleSystemNamespaceName).
		Get(context.Background(), util.DefaultTraefikTLSStoreName, metav1.GetOptions{})
	require.NoError(t, err)
	secretName, _, err := unstructured.NestedString(tlsStore.Object, "spec", "defaultCertificate", "secretName")
	require.NoError(t, err)
	return secretName
}

func Test_ensureVIPCertificate_issue(t *testing.T) {
	caSecret := newCASecret(t)
	internalSecret := newInternalTLSSecret()
	h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), caSecret, internalSecret})

	require.NoError(t, h.ensureVIPCertificate())

	secret := getSecret(t, h, util.VIPTLSSecretName)
	require.Equal(t, corev1.SecretTypeTLS, secret.Type)

	leaf, chain := parseLeaf(t, secret)
	require.Len(t, leaf.IPAddresses, 1)
	require.True(t, leaf.IPAddresses[0].Equal(net.ParseIP(testVIP)))
	require.Empty(t, leaf.DNSNames)
	require.False(t, leaf.IsCA)
	require.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, leaf.ExtKeyUsage)

	// the certificate is trusted by the clients of the internal CA and the CA is part of the chain
	caCerts, _, err := factory.LoadCAChain(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(caCerts[0])
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	require.NoError(t, err)
	require.Len(t, chain, 2)
	require.Equal(t, caCerts[0].Raw, chain[1])

	// the certificate of Rancher is left alone
	require.Equal(t, internalSecret, getSecret(t, h, util.InternalTLSSecretName))
}

func Test_ensureVIPCertificate_keepValidCertificate(t *testing.T) {
	h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), newCASecret(t)})

	var enqueued []string
	var checkAfter []time.Duration
	h.enqueueSecretAfter = func(namespace, name string, duration time.Duration) {
		enqueued = append(enqueued, namespace+"/"+name)
		checkAfter = append(checkAfter, duration)
	}

	require.NoError(t, h.ensureVIPCertificate())
	issued := getSecret(t, h, util.VIPTLSSecretName)

	require.NoError(t, h.ensureVIPCertificate())
	require.Equal(t, issued.Data, getSecret(t, h, util.VIPTLSSecretName).Data)
	require.Equal(t, []string{vipTLSSecretKey, vipTLSSecretKey}, enqueued)
	require.Equal(t, []time.Duration{vipCertCheckInterval, vipCertCheckInterval}, checkAfter)
}

func Test_ensureVIPCertificate_checkAtRenewal(t *testing.T) {
	// The certificate is valid for 24 hours, so it is renewed in its last 8
	// hours. It was issued 13 hours ago and is due for renewal in 3 hours,
	// which is before the regular check and 8 hours before it expires.
	now := time.Now()
	caSecret := newCASecret(t)
	vipSecret := newVIPSecret(t, caSecret, now.Add(-13*time.Hour), now.Add(11*time.Hour))
	h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), caSecret, vipSecret})

	var checkAfter time.Duration
	h.enqueueSecretAfter = func(_, _ string, duration time.Duration) {
		checkAfter = duration
	}

	require.NoError(t, h.ensureVIPCertificate())
	require.Equal(t, vipSecret.Data, getSecret(t, h, util.VIPTLSSecretName).Data)
	require.InDelta(t, float64(3*time.Hour), float64(checkAfter), float64(time.Minute))

	// the certificate is renewed by that check
	caCerts, _, err := factory.LoadCAChain(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	reason, _ := vipCertificateRenewReason(vipSecret, caCerts[0], net.ParseIP(testVIP), time.Now().Add(checkAfter))
	require.NotEmpty(t, reason)
}

func Test_ensureVIPCertificate_renew(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, h *Handler, clientset *fake.Clientset)
		wantIP string
	}{
		{
			name: "VIP is changed",
			change: func(t *testing.T, _ *Handler, clientset *fake.Clientset) {
				_, err := clientset.CoreV1().ConfigMaps(testNamespace).Update(context.Background(), newVIPConfigMap("10.0.10.200"), metav1.UpdateOptions{})
				require.NoError(t, err)
			},
			wantIP: "10.0.10.200",
		},
		{
			name: "CA is replaced",
			change: func(t *testing.T, h *Handler, _ *fake.Clientset) {
				_, err := h.Secrets.Update(newCASecret(t))
				require.NoError(t, err)
			},
			wantIP: testVIP,
		},
		{
			name: "certificate is corrupted",
			change: func(t *testing.T, h *Handler, _ *fake.Clientset) {
				secret := getSecret(t, h, util.VIPTLSSecretName)
				secret.Data[corev1.TLSCertKey] = []byte("invalid")
				_, err := h.Secrets.Update(secret)
				require.NoError(t, err)
			},
			wantIP: testVIP,
		},
		{
			name: "secret is removed",
			change: func(t *testing.T, h *Handler, _ *fake.Clientset) {
				require.NoError(t, h.Secrets.Delete(util.CattleSystemNamespaceName, util.VIPTLSSecretName, &metav1.DeleteOptions{}))
			},
			wantIP: testVIP,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, clientset := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), newCASecret(t)})
			require.NoError(t, h.ensureVIPCertificate())
			issued, _ := parseLeaf(t, getSecret(t, h, util.VIPTLSSecretName))

			tt.change(t, h, clientset)
			require.NoError(t, h.ensureVIPCertificate())

			renewed, _ := parseLeaf(t, getSecret(t, h, util.VIPTLSSecretName))
			require.NotEqual(t, issued.SerialNumber, renewed.SerialNumber)
			require.True(t, renewed.IPAddresses[0].Equal(net.ParseIP(tt.wantIP)))

			caSecret := getSecret(t, h, util.InternalCATLSSecretName)
			caCerts, _, err := factory.LoadCAChain(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey])
			require.NoError(t, err)
			require.NoError(t, renewed.CheckSignatureFrom(caCerts[0]))
		})
	}
}

func Test_vipCertificateRenewReason_expiry(t *testing.T) {
	day := 24 * time.Hour
	tests := []struct {
		name           string
		expirationDays string
		// the certificate is renewed when less than this period is left
		renewBefore time.Duration
	}{
		{name: "default lifetime", expirationDays: "", renewBefore: 90 * day},
		{name: "short lifetime", expirationDays: "30", renewBefore: 10 * day},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CATTLE_NEW_SIGNED_CERT_EXPIRATION_DAYS", tt.expirationDays)

			caSecret := newCASecret(t)
			h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), caSecret})
			require.NoError(t, h.ensureVIPCertificate())
			secret := getSecret(t, h, util.VIPTLSSecretName)
			leaf, _ := parseLeaf(t, secret)

			caCerts, _, err := factory.LoadCAChain(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey])
			require.NoError(t, err)
			renewReason := func(now time.Time) string {
				reason, _ := vipCertificateRenewReason(secret, caCerts[0], net.ParseIP(testVIP), now)
				return reason
			}

			// a new certificate is never due for renewal
			require.Empty(t, renewReason(time.Now()))
			require.Empty(t, renewReason(leaf.NotAfter.Add(-tt.renewBefore-day)))
			require.NotEmpty(t, renewReason(leaf.NotAfter.Add(-tt.renewBefore+day)))

			// so reconciling it again does not issue another one
			require.NoError(t, h.ensureVIPCertificate())
			again, _ := parseLeaf(t, getSecret(t, h, util.VIPTLSSecretName))
			require.Equal(t, leaf.SerialNumber, again.SerialNumber)
		})
	}
}

func Test_ensureVIPCertificate_notReady(t *testing.T) {
	t.Run("internal CA is not created yet", func(t *testing.T) {
		h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP)})
		require.NoError(t, h.ensureVIPCertificate())
		_, err := h.Secrets.Get(util.CattleSystemNamespaceName, util.VIPTLSSecretName, metav1.GetOptions{})
		require.Error(t, err)
	})

	t.Run("VIP is not an IP address", func(t *testing.T) {
		for _, ip := range []string{"", "harvester.local", "*.example.com", "10.0.10.100/24"} {
			h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(ip), newCASecret(t)})
			require.Error(t, h.ensureVIPCertificate(), ip)
			_, err := h.Secrets.Get(util.CattleSystemNamespaceName, util.VIPTLSSecretName, metav1.GetOptions{})
			require.Error(t, err, ip)
		}
	})
}

func Test_ensureVIPCertificate_migrateTraefikTLSStore(t *testing.T) {
	tests := []struct {
		name       string
		secretName string
		want       string
	}{
		{name: "internal certificate of rancher", secretName: util.InternalTLSSecretName, want: util.VIPTLSSecretName},
		{name: "custom certificate", secretName: "tls-ingress", want: "tls-ingress"},
		{name: "VIP certificate", secretName: util.VIPTLSSecretName, want: util.VIPTLSSecretName},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), newCASecret(t)}, newTLSStore(tt.secretName))
			require.NoError(t, h.ensureVIPCertificate())
			require.Equal(t, tt.want, getTLSStoreSecretName(t, h))
		})
	}
}

func Test_TLSSecretOnChange(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		issued bool
	}{
		{name: "VIP certificate is removed", key: vipTLSSecretKey, issued: true},
		{name: "internal CA is handled by resolveVIPCertificate", key: internalCATLSSecretKey, issued: false},
		{name: "internal certificate of rancher", key: util.CattleSystemNamespaceName + "/" + util.InternalTLSSecretName, issued: false},
		{name: "same name in another namespace", key: "default/" + util.VIPTLSSecretName, issued: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newTLSTestHandler([]runtime.Object{newVIPConfigMap(testVIP), newCASecret(t)})
			_, err := h.TLSSecretOnChange(tt.key, nil)
			require.NoError(t, err)
			_, err = h.Secrets.Get(util.CattleSystemNamespaceName, util.VIPTLSSecretName, metav1.GetOptions{})
			require.Equal(t, tt.issued, err == nil)
		})
	}
}

func Test_resolveVIPCertificate(t *testing.T) {
	secret := func(namespace, name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	}
	configMap := func(namespace, name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	}

	tests := []struct {
		name     string
		obj      runtime.Object
		enqueued bool
	}{
		{name: "internal CA", obj: secret(util.CattleSystemNamespaceName, util.InternalCATLSSecretName), enqueued: true},
		{name: "VIP config", obj: configMap(testNamespace, VipConfigmapName), enqueued: true},
		{name: "internal certificate of rancher", obj: secret(util.CattleSystemNamespaceName, util.InternalTLSSecretName)},
		{name: "VIP certificate", obj: secret(util.CattleSystemNamespaceName, util.VIPTLSSecretName)},
		{name: "secret with the name of the internal CA in another namespace", obj: secret("default", util.InternalCATLSSecretName)},
		{name: "secret with the name of the VIP config", obj: secret(testNamespace, VipConfigmapName)},
		{name: "configmap with the name of the internal CA", obj: configMap(util.CattleSystemNamespaceName, util.InternalCATLSSecretName)},
		{name: "configmap with the name of the VIP config in another namespace", obj: configMap("default", VipConfigmapName)},
	}

	h, _ := newTLSTestHandler(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accessor, err := meta.Accessor(tt.obj)
			require.NoError(t, err)
			keys, err := h.resolveVIPCertificate(accessor.GetNamespace(), accessor.GetName(), tt.obj)
			require.NoError(t, err)
			if !tt.enqueued {
				require.Empty(t, keys)
				return
			}
			require.Equal(t, []relatedresource.Key{{Namespace: util.CattleSystemNamespaceName, Name: util.VIPTLSSecretName}}, keys)
		})
	}

	t.Run("removed object", func(t *testing.T) {
		keys, err := h.resolveVIPCertificate(testNamespace, VipConfigmapName, nil)
		require.NoError(t, err)
		require.Empty(t, keys)
	})
}
