package rancher

import (
	"bytes"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"time"

	"github.com/rancher/dynamiclistener/factory"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/harvester/harvester/pkg/util"
)

const (
	vipCertificateWatcherName = "harvester-vip-certificate-watcher"

	vipCertCommonName   = "harvester-vip"
	vipCertOrganization = "harvester"

	// The VIP certificate is renewed when it expires in less than this period,
	// see vipCertRenewWindow.
	vipCertRenewBefore = 90 * 24 * time.Hour
	// The VIP certificate is checked again after this period, or when it is due
	// for renewal if that comes first.
	vipCertCheckInterval = 12 * time.Hour
)

var (
	internalCATLSSecretKey = util.CattleSystemNamespaceName + "/" + util.InternalCATLSSecretName
	vipTLSSecretKey        = util.CattleSystemNamespaceName + "/" + util.VIPTLSSecretName

	traefikTLSStoreGVR = schema.GroupVersionResource{
		Group:    util.TraefikTLSStoreGVK.Group,
		Version:  util.TraefikTLSStoreGVK.Version,
		Resource: "tlsstores",
	}
)

// TLSSecretOnChange maintains the VIP certificate. It also runs when the
// certificate is removed, when it is due for a check, and when
// resolveVIPCertificate enqueues it.
func (h *Handler) TLSSecretOnChange(key string, secret *corev1.Secret) (*corev1.Secret, error) {
	if key != vipTLSSecretKey {
		return secret, nil
	}
	return secret, h.ensureVIPCertificate()
}

// resolveVIPCertificate enqueues the VIP certificate when the internal CA of
// Rancher or the VIP is changed.
func (h *Handler) resolveVIPCertificate(namespace, name string, obj runtime.Object) ([]relatedresource.Key, error) {
	switch obj.(type) {
	case *corev1.Secret:
		if namespace != util.CattleSystemNamespaceName || name != util.InternalCATLSSecretName {
			return nil, nil
		}
	case *corev1.ConfigMap:
		if namespace != h.Namespace || name != VipConfigmapName {
			return nil, nil
		}
	default:
		return nil, nil
	}
	return []relatedresource.Key{{Namespace: util.CattleSystemNamespaceName, Name: util.VIPTLSSecretName}}, nil
}

// ensureVIPCertificate maintains the serving certificate of the VIP in its
// own secret. The certificate is signed by the internal CA of Rancher, which
// the clients of the VIP already trust.
//
// Since Rancher v2.16.0, Rancher only keeps its pod IPs and a fixed list of
// names on the tls-rancher-internal certificate, so the VIP can no longer be
// added there.
func (h *Handler) ensureVIPCertificate() error {
	vipConfig, err := h.getVipConfig()
	if err != nil {
		return err
	}
	vip := net.ParseIP(vipConfig.IP)
	if vip == nil {
		return fmt.Errorf("VIP %q is not a valid IP address", vipConfig.IP)
	}

	caSecret, err := h.SecretCache.Get(util.CattleSystemNamespaceName, util.InternalCATLSSecretName)
	if apierrors.IsNotFound(err) {
		// Rancher has not created its internal CA yet. The CA secret triggers this handler again.
		return nil
	}
	if err != nil {
		return err
	}
	caCerts, caKey, err := factory.LoadCAChain(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return fmt.Errorf("failed to load CA from secret %s: %w", internalCATLSSecretKey, err)
	}
	if len(caCerts) == 0 {
		return fmt.Errorf("no certificate in secret %s", internalCATLSSecretKey)
	}

	secret, err := h.SecretCache.Get(util.CattleSystemNamespaceName, util.VIPTLSSecretName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	exists := err == nil
	if !exists {
		secret = nil
	}

	now := time.Now()
	checkAfter := vipCertCheckInterval
	reason, renewAt := vipCertificateRenewReason(secret, caCerts[0], vip, now)
	if reason != "" {
		// The new certificate triggers this handler again, which schedules
		// the check of that certificate.
		logrus.Infof("Issuing VIP certificate %s for %s: %s", vipTLSSecretKey, vip, reason)
		if err := h.issueVIPCertificate(secret, exists, caCerts, caKey, vip); err != nil {
			return err
		}
	} else if untilRenewal := renewAt.Sub(now); untilRenewal < checkAfter {
		// A certificate with a short lifetime is due before the regular check.
		checkAfter = untilRenewal
	}

	if h.enqueueSecretAfter != nil {
		h.enqueueSecretAfter(util.CattleSystemNamespaceName, util.VIPTLSSecretName, checkAfter)
	}

	return h.migrateTraefikTLSStore()
}

// issueVIPCertificate signs a server certificate which is only valid for the
// VIP and stores it with a new private key.
func (h *Handler) issueVIPCertificate(secret *corev1.Secret, exists bool, caCerts []*x509.Certificate, caKey crypto.Signer, vip net.IP) error {
	key, err := factory.NewPrivateKey()
	if err != nil {
		return err
	}
	cert, err := factory.NewSignedCert(key, caCerts[0], caKey, vipCertCommonName, []string{vipCertOrganization}, nil, []net.IP{vip})
	if err != nil {
		return fmt.Errorf("failed to sign VIP certificate: %w", err)
	}
	keyPEM, certPEM, err := factory.MarshalChain(key, append([]*x509.Certificate{cert}, caCerts...)...)
	if err != nil {
		return err
	}

	if !exists {
		_, err = h.Secrets.Create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.VIPTLSSecretName,
				Namespace: util.CattleSystemNamespaceName,
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{
				corev1.TLSCertKey:       certPEM,
				corev1.TLSPrivateKeyKey: keyPEM,
			},
		})
		if apierrors.IsAlreadyExists(err) {
			// The cache is behind. The existing secret triggers this handler again.
			return nil
		}
		return err
	}

	toUpdate := secret.DeepCopy()
	if toUpdate.Data == nil {
		toUpdate.Data = map[string][]byte{}
	}
	toUpdate.Data[corev1.TLSCertKey] = certPEM
	toUpdate.Data[corev1.TLSPrivateKeyKey] = keyPEM
	_, err = h.Secrets.Update(toUpdate)
	return err
}

// vipCertificateRenewReason returns why the certificate in the secret can not
// be used for the VIP. If it can, the reason is empty and the time when the
// certificate is due for renewal is returned.
func vipCertificateRenewReason(secret *corev1.Secret, caCert *x509.Certificate, vip net.IP, now time.Time) (string, time.Time) {
	if secret == nil {
		return "the secret does not exist", time.Time{}
	}

	keyPair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return fmt.Sprintf("the key pair is invalid: %v", err), time.Time{}
	}
	cert, err := x509.ParseCertificate(keyPair.Certificate[0])
	if err != nil {
		return fmt.Sprintf("the certificate is invalid: %v", err), time.Time{}
	}

	if len(cert.IPAddresses) != 1 || !cert.IPAddresses[0].Equal(vip) || len(cert.DNSNames) != 0 {
		return "the VIP is changed", time.Time{}
	}
	if err := cert.CheckSignatureFrom(caCert); err != nil {
		return "the CA is changed", time.Time{}
	}
	// The CA certificate is appended to the chain, so compare it as well in
	// case the CA is renewed with the same key.
	if len(keyPair.Certificate) < 2 || !bytes.Equal(keyPair.Certificate[1], caCert.Raw) {
		return "the CA certificate is changed", time.Time{}
	}
	renewAt := cert.NotAfter.Add(-vipCertRenewWindow(cert))
	if !now.Before(renewAt) {
		return fmt.Sprintf("it expires at %s", cert.NotAfter.Format(time.RFC3339)), time.Time{}
	}
	return "", renewAt
}

// vipCertRenewWindow returns how long before its expiry the certificate is
// renewed. A certificate with a short lifetime is renewed in its last third,
// so that a new certificate is never due for renewal right away.
func vipCertRenewWindow(cert *x509.Certificate) time.Duration {
	if window := cert.NotAfter.Sub(cert.NotBefore) / 3; window < vipCertRenewBefore {
		return window
	}
	return vipCertRenewBefore
}

// migrateTraefikTLSStore points the default TLSStore of Traefik to the VIP
// certificate if it still uses the internal certificate of Rancher. The
// TLSStore of a new cluster is created by the ssl-certificates setting.
func (h *Handler) migrateTraefikTLSStore() error {
	tlsStores := h.DynamicClient.Resource(traefikTLSStoreGVR).Namespace(util.CattleSystemNamespaceName)
	tlsStore, err := tlsStores.Get(h.ctx, util.DefaultTraefikTLSStoreName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get traefik tlsstore %s: %w", util.DefaultTraefikTLSStoreName, err)
	}

	secretName, _, err := unstructured.NestedString(tlsStore.Object, "spec", "defaultCertificate", "secretName")
	if err != nil || secretName != util.InternalTLSSecretName {
		return err
	}

	logrus.Infof("Updating the default certificate of traefik tlsstore %s from %s to %s",
		util.DefaultTraefikTLSStoreName, util.InternalTLSSecretName, util.VIPTLSSecretName)
	toUpdate := tlsStore.DeepCopy()
	if err := unstructured.SetNestedField(toUpdate.Object, util.VIPTLSSecretName, "spec", "defaultCertificate", "secretName"); err != nil {
		return err
	}
	_, err = tlsStores.Update(h.ctx, toUpdate, metav1.UpdateOptions{})
	return err
}
