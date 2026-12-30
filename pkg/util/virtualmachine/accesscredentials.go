package virtualmachine

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

// AccessCredentialVolumeSuffix is the suffix KubeVirt appends to an access
// credential Secret name to build the virt-launcher pod volume name.
const AccessCredentialVolumeSuffix = "-access-cred"

// MaxAccessCredentialSecretNameLength is the longest access credential Secret
// name whose KubeVirt volume name still fits in a DNS-1123 label.
const MaxAccessCredentialSecretNameLength = validation.DNS1123LabelMaxLength - len(AccessCredentialVolumeSuffix)

// GetAccessCredentialSecretName returns the Secret referenced by an access
// credential, or "" if it doesn't reference one.
func GetAccessCredentialSecretName(credential kubevirtv1.AccessCredential) string {
	if credential.SSHPublicKey != nil && credential.SSHPublicKey.Source.Secret != nil {
		return credential.SSHPublicKey.Source.Secret.SecretName
	}
	if credential.UserPassword != nil && credential.UserPassword.Source.Secret != nil {
		return credential.UserPassword.Source.Secret.SecretName
	}
	return ""
}

// ValidateAccessCredentialSecretName checks that KubeVirt can build a valid pod
// volume name from the access credential Secret name. It returns the volume
// name and the validation errors, if any.
func ValidateAccessCredentialSecretName(secretName string) (string, []string) {
	volumeName := secretName + AccessCredentialVolumeSuffix
	return volumeName, validation.IsDNS1123Label(volumeName)
}

// accessCredentialSecretNameHashLength is the length of the hash appended to
// names that SafeAccessCredentialSecretName has to change.
const accessCredentialSecretNameHashLength = 10

// SafeAccessCredentialSecretName returns a Secret name that KubeVirt can mount
// as an access credential volume.
func SafeAccessCredentialSecretName(name string) string {
	if _, errs := ValidateAccessCredentialSecretName(name); len(errs) == 0 {
		return name
	}

	digest := sha256.Sum256([]byte(name))
	hash := hex.EncodeToString(digest[:])[:accessCredentialSecretNameHashLength]

	prefix := strings.ReplaceAll(name, ".", "-")
	if maxPrefixLength := MaxAccessCredentialSecretNameLength - len(hash) - 1; len(prefix) > maxPrefixLength {
		prefix = prefix[:maxPrefixLength]
	}
	return strings.TrimRight(prefix, "-") + "-" + hash
}
