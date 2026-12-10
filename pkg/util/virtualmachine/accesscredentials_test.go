package virtualmachine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

func TestMaxAccessCredentialSecretNameLength(t *testing.T) {
	assert.Equal(t, 51, MaxAccessCredentialSecretNameLength)
}

func TestGetAccessCredentialSecretName(t *testing.T) {
	secret := &kubevirtv1.AccessCredentialSecretSource{SecretName: "s"}

	assert.Equal(t, "s", GetAccessCredentialSecretName(kubevirtv1.AccessCredential{
		SSHPublicKey: &kubevirtv1.SSHPublicKeyAccessCredential{Source: kubevirtv1.SSHPublicKeyAccessCredentialSource{Secret: secret}},
	}))
	assert.Equal(t, "s", GetAccessCredentialSecretName(kubevirtv1.AccessCredential{
		UserPassword: &kubevirtv1.UserPasswordAccessCredential{Source: kubevirtv1.UserPasswordAccessCredentialSource{Secret: secret}},
	}))
	assert.Empty(t, GetAccessCredentialSecretName(kubevirtv1.AccessCredential{}))
	assert.Empty(t, GetAccessCredentialSecretName(kubevirtv1.AccessCredential{
		SSHPublicKey: &kubevirtv1.SSHPublicKeyAccessCredential{},
	}))
}

func TestValidateAccessCredentialSecretName(t *testing.T) {
	volumeName, errs := ValidateAccessCredentialSecretName("vm-abcde")
	assert.Equal(t, "vm-abcde"+AccessCredentialVolumeSuffix, volumeName)
	assert.Empty(t, errs)

	_, errs = ValidateAccessCredentialSecretName(strings.Repeat("a", MaxAccessCredentialSecretNameLength))
	assert.Empty(t, errs)

	_, errs = ValidateAccessCredentialSecretName(strings.Repeat("a", MaxAccessCredentialSecretNameLength+1))
	assert.NotEmpty(t, errs)

	_, errs = ValidateAccessCredentialSecretName("web.example")
	assert.NotEmpty(t, errs)
}

func TestLimitName(t *testing.T) {
	assert.Equal(t, "short", LimitName("short", 51))
	assert.Equal(t, strings.Repeat("a", 51), LimitName(strings.Repeat("a", 51), 51))

	long := strings.Repeat("a", 60)
	limited := LimitName(long, 51)
	assert.Len(t, limited, 51)
	assert.Equal(t, limited, LimitName(long, 51), "must be deterministic")
	assert.NotEqual(t, limited, LimitName(long+"b", 51), "different names must stay distinct")

	// Truncation that ends on a separator must not leave it before the hash.
	withSeparator := strings.Repeat("a", 44) + "-.bbbbbbbbbb"
	limited = LimitName(withSeparator, 51)
	assert.LessOrEqual(t, len(limited), 51)
	assert.True(t, strings.HasPrefix(limited, strings.Repeat("a", 44)+"-"))
	assert.NotContains(t, limited, "--")
	assert.NotContains(t, limited, ".")
}
